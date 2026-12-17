/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/memory"
)

func newMCPMemoryRAGRouter(t *testing.T, cfg *Config) *Router {
	t.Helper()
	if len(cfg.Providers) == 0 {
		cfg.Providers = []ProviderConfig{{Name: "p1", LiteLLMModel: "m"}}
	}
	r, err := New(cfg, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func TestMCP_ToolsListExposesRAGAndHindsightDynamically(t *testing.T) {
	r := newMCPMemoryRAGRouter(t, &Config{
		RunName:            "run-mcp-list",
		RunNamespace:       "ops",
		AgentName:          "assistant",
		KnowledgeBases:     []KnowledgeBaseConfig{{Name: "docs"}, {Name: "confirmed-fixes"}},
		ConfirmRequiredKBs: []string{"confirmed-fixes"},
		Hindsight: HindsightConfig{
			Enabled: true,
			URL:     "http://127.0.0.1:8888",
		},
	})

	_, listResp := callMCP(t, r, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	raw, _ := json.Marshal(listResp.Result)
	var parsed struct {
		Tools []mcpToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}

	names := map[string]bool{}
	for _, tool := range parsed.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{
		mcpToolRAGSearch, mcpToolRAGIngest,
		mcpToolMemoryRecall, mcpToolMemoryRetain, mcpToolMemoryReflect,
	} {
		if !names[want] {
			t.Errorf("tools/list missing %q; got %v", want, names)
		}
	}

	// If ALL KBs are confirm-required, rag_ingest must be omitted from tools/list.
	rConfirmOnly := newMCPMemoryRAGRouter(t, &Config{
		RunName:            "run-mcp-confirm-only",
		RunNamespace:       "ops",
		AgentName:          "assistant",
		KnowledgeBases:     []KnowledgeBaseConfig{{Name: "confirmed-fixes"}},
		ConfirmRequiredKBs: []string{"confirmed-fixes"},
	})
	_, listResp2 := callMCP(t, rConfirmOnly, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	raw2, _ := json.Marshal(listResp2.Result)
	var parsed2 struct {
		Tools []mcpToolSpec `json:"tools"`
	}
	_ = json.Unmarshal(raw2, &parsed2)
	if len(parsed2.Tools) != 1 || parsed2.Tools[0].Name != mcpToolRAGSearch {
		t.Fatalf("confirm-only tools/list = %+v, want only rag_search", parsed2.Tools)
	}
}

func TestMCP_RAGSearchAndIngestEnforceScopeAndConfirmRequired(t *testing.T) {
	var mu sync.Mutex
	var seenPaths []string
	opSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		seenPaths = append(seenPaths, req.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(req.URL.Path, "/search") {
			_, _ = w.Write([]byte(`{"results":[{"Score":0.92,"Payload":{"content":"deploy with helm upgrade"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ingested":1}`))
	}))
	defer opSrv.Close()

	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("sa-secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := newMCPMemoryRAGRouter(t, &Config{
		RunName:            "run-mcp-rag",
		RunNamespace:       "ops",
		AgentName:          "assistant",
		OperatorAPIURL:     opSrv.URL,
		SATokenFile:        tokenPath,
		KnowledgeBases:     []KnowledgeBaseConfig{{Name: "docs", CollectionName: "docs"}, {Name: "fixes", CollectionName: "fixes"}},
		ConfirmRequiredKBs: []string{"fixes"},
	})

	// 1) Allowed rag_search succeeds.
	rec, resp := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolRAGSearch,
			"arguments": map[string]any{"knowledge_base": "docs", "query": "how to deploy", "top_k": 3},
		},
	})
	if resp.Error != nil || strings.Contains(rec.Body.String(), "sa-secret-token") {
		t.Fatalf("rag_search failed or leaked token: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "deploy with helm upgrade") {
		t.Fatalf("rag_search response missing expected chunk: %s", rec.Body.String())
	}

	// 2) Unlisted KB (not in agent's allowedAgents/KnowledgeBases) is rejected.
	recDeny, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolRAGSearch,
			"arguments": map[string]any{"knowledgeBase": "secret-kb", "query": "passwords"},
		},
	})
	if !strings.Contains(recDeny.Body.String(), `"isError":true`) || !strings.Contains(recDeny.Body.String(), "not available to this agent") {
		t.Fatalf("expected error for unauthorized KB, got: %s", recDeny.Body.String())
	}

	// 3) rag_ingest into confirm-required KB is rejected.
	recConfirm, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name": mcpToolRAGIngest,
			"arguments": map[string]any{
				"knowledgeBase": "fixes",
				"documents":     []map[string]any{{"content": "unconfirmed fix"}},
			},
		},
	})
	if !strings.Contains(recConfirm.Body.String(), `"isError":true`) || !strings.Contains(recConfirm.Body.String(), "confirmed fix") {
		t.Fatalf("expected error for confirm-required KB, got: %s", recConfirm.Body.String())
	}

	// 4) rag_ingest into regular writable KB succeeds.
	recIngest, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name": mcpToolRAGIngest,
			"arguments": map[string]any{
				"knowledgeBase": "docs",
				"documents":     []map[string]any{{"id": "d1", "content": "runbook update"}},
			},
		},
	})
	if strings.Contains(recIngest.Body.String(), `"isError":true`) || !strings.Contains(recIngest.Body.String(), `ingested`) {
		t.Fatalf("expected successful rag_ingest, got: %s", recIngest.Body.String())
	}
}

func TestMCP_MemoryRecallRetainReflectAndOutboxFallback(t *testing.T) {
	const secretAPIKey = "hs-secret-bearer-token"
	var failRetain atomic.Bool
	var mu sync.Mutex
	var paths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+secretAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		paths = append(paths, req.Method+" "+req.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/banks/"):
			_, _ = w.Write([]byte(stubBankProfileJSON))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/memories/recall"):
			_, _ = w.Write([]byte(`{"results":[{"id":"m1","text":"cluster uses Cilium CNI"}]}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/memories"):
			if failRetain.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"bank_id":"ok","items_count":1,"async":true}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/reflect"):
			_, _ = w.Write([]byte(`{"text":"Cilium is the active CNI and Hindsight uses pgvector."}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	obStore := newRouterMemOutboxStore()
	r := newMCPMemoryRAGRouter(t, &Config{
		RunName:      "run-mcp-mem",
		RunNamespace: "ops",
		AgentName:    "assistant",
		TenantID:     "tnt-1",
		TrustTier:    memory.TrustTierUntrusted,
		Hindsight: HindsightConfig{
			Enabled:         true,
			URL:             srv.URL,
			APIKey:          secretAPIKey,
			BankIDTemplate:  "{namespace}--{agent-name}",
			RecallBudget:    5,
			RecallMaxTokens: 512,
			RecallTimeout:   time.Second,
			RetainTimeout:   time.Second,
		},
	})
	r.SetOutboxStore(obStore)

	// 1) memory_recall reads shared bank (never --untrusted).
	recRecall, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolMemoryRecall,
			"arguments": map[string]any{"query": "what CNI is used?"},
		},
	})
	if strings.Contains(recRecall.Body.String(), secretAPIKey) {
		t.Fatal("HINDSIGHT_API_KEY leaked in memory_recall response")
	}
	if !strings.Contains(recRecall.Body.String(), "cluster uses Cilium CNI") || !strings.Contains(recRecall.Body.String(), "tnt-1--ops--assistant") {
		t.Fatalf("unexpected memory_recall response: %s", recRecall.Body.String())
	}

	// 2) memory_retain writes to --untrusted partition for untrusted run.
	recRetain, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolMemoryRetain,
			"arguments": map[string]any{"content": "external report note", "context": "inbound-msg"},
		},
	})
	if !strings.Contains(recRetain.Body.String(), `\"retained\"`) || !strings.Contains(recRetain.Body.String(), "tnt-1--ops--assistant--untrusted") {
		t.Fatalf("unexpected memory_retain response: %s", recRetain.Body.String())
	}

	// 3) memory_retain on 503 queues into outbox and returns status=queued.
	failRetain.Store(true)
	recQueued, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolMemoryRetain,
			"arguments": map[string]any{"content": "queued during outage"},
		},
	})
	if !strings.Contains(recQueued.Body.String(), `\"queued\"`) {
		t.Fatalf("expected queued status on outbox fallback, got: %s", recQueued.Body.String())
	}

	// 4) memory_reflect synthesizes over shared bank.
	recReflect, _ := callMCP(t, r, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      mcpToolMemoryReflect,
			"arguments": map[string]any{"query": "summarize infra", "budget": "low"},
		},
	})
	if strings.Contains(recReflect.Body.String(), secretAPIKey) {
		t.Fatal("HINDSIGHT_API_KEY leaked in memory_reflect response")
	}
	if !strings.Contains(recReflect.Body.String(), "Hindsight uses pgvector") {
		t.Fatalf("unexpected memory_reflect response: %s", recReflect.Body.String())
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	joined := strings.Join(gotPaths, "\n")
	if !strings.Contains(joined, "POST /v1/default/banks/tnt-1--ops--assistant/memories/recall") ||
		!strings.Contains(joined, "POST /v1/default/banks/tnt-1--ops--assistant--untrusted/memories") ||
		!strings.Contains(joined, "POST /v1/default/banks/tnt-1--ops--assistant/reflect") {
		t.Fatalf("unexpected Hindsight API paths:\n%s", joined)
	}
}
