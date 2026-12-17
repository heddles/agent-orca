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

package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResolveBankID(t *testing.T) {
	vars := BankTemplateVars{
		TenantID:       "tnt-1",
		Namespace:      "team-a",
		AgentName:      "ops",
		RunName:        "run-42",
		DeploymentName: "ops-dep",
		SessionID:      "sess-7",
		Repo:           "heddles/agent-orca",
	}

	if got := ResolveBankID("", vars); got != "tnt-1--team-a--ops" {
		t.Fatalf("ResolveBankID default = %q, want tnt-1--team-a--ops", got)
	}
	if got := ResolveLegacyBankID("", vars); got != "team-a--ops" {
		t.Fatalf("ResolveLegacyBankID default = %q, want team-a--ops", got)
	}
	if got := ResolveBankID("{namespace}--{agentName}--{sessionId}--{repo}", vars); got != "tnt-1--team-a--ops--sess-7--heddles-agent-orca" {
		t.Fatalf("ResolveBankID custom = %q", got)
	}
	if got := SanitizeBankSegment("  heddles/agent-orca  "); got != "heddles-agent-orca" {
		t.Fatalf("SanitizeBankSegment = %q", got)
	}

	varsNoTenant := vars
	varsNoTenant.TenantID = ""
	if got := ResolveBankID("", varsNoTenant); got != "team-a--ops" {
		t.Fatalf("ResolveBankID no tenant = %q, want team-a--ops", got)
	}
}

func TestDocumentIDs(t *testing.T) {
	if got := DocumentID("r1", BoundaryTurn, 3); got != "run:r1:turn:3" {
		t.Fatalf("DocumentID = %q", got)
	}
	if got := DocumentID("", "", 1); got != "run:unnamed:turn:1" {
		t.Fatalf("DocumentID defaults = %q", got)
	}
	if got := TerminalDocumentID("r1"); got != "run:r1:terminal" {
		t.Fatalf("TerminalDocumentID = %q", got)
	}
	if got := TerminalDocumentID(""); got != "run:unnamed:terminal" {
		t.Fatalf("TerminalDocumentID empty = %q", got)
	}
}

func TestTruncateUTF8(t *testing.T) {
	// Multi-byte UTF-8 characters (each 3 bytes: '€').
	s := strings.Repeat("€", 40)
	got := TruncateUTF8(s, 32)
	if len(got) > 32 {
		t.Fatalf("len(got) = %d, want <= 32", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("TruncateUTF8 produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, truncationMarker) {
		t.Fatalf("expected truncation marker suffix, got %q", got)
	}
	if unchanged := TruncateUTF8("short", 100); unchanged != "short" {
		t.Fatalf("unchanged = %q", unchanged)
	}
}

func TestClientRetainBoundsPayloadAndAttachesProvenance(t *testing.T) {
	type capturedItem struct {
		Content    string            `json:"content"`
		Context    string            `json:"context"`
		DocumentID string            `json:"document_id"`
		Metadata   map[string]string `json:"metadata"`
		Tags       []string          `json:"tags"`
	}
	type capturedReq struct {
		Async bool           `json:"async"`
		Items []capturedItem `json:"items"`
	}
	var gotAuth string
	var gotReq capturedReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"bank_id":"ns--agent","items_count":1,"async":true}`))
	}))
	defer srv.Close()

	client := NewClient(ClientConfig{
		URL:             srv.URL,
		APIKey:          "secret-token",
		MaxContentBytes: 128,
		RetainTimeout:   2 * time.Second,
	})

	docID, _, outcome, err := client.Retain(context.Background(), RetainRequest{
		BankID:     "ns--agent",
		RunName:    "run-1",
		Boundary:   BoundaryTerminal,
		DocumentID: TerminalDocumentID("run-1"),
		Content:    strings.Repeat("x", 500),
		Async:      true,
		Provenance: Provenance{
			Run:       "run-1",
			Agent:     "agent-a",
			Namespace: "ns",
			Phase:     "Succeeded",
			Boundary:  BoundaryTerminal,
			TrustTier: TrustTierTrusted,
			TenantID:  "tnt-9",
		},
	})
	if err != nil {
		t.Fatalf("Retain err = %v", err)
	}
	if outcome != OutcomeOK || docID != "run:run-1:terminal" {
		t.Fatalf("outcome=%q docID=%q", outcome, docID)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q, want Bearer secret-token", gotAuth)
	}
	if len(gotReq.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(gotReq.Items))
	}
	item := gotReq.Items[0]
	if len(item.Content) > 128 || !strings.HasSuffix(item.Content, truncationMarker) {
		t.Fatalf("content not bounded to 128: len=%d", len(item.Content))
	}
	if item.DocumentID != "run:run-1:terminal" {
		t.Fatalf("document_id = %q", item.DocumentID)
	}
	if item.Metadata["run"] != "run-1" ||
		item.Metadata["agent"] != "agent-a" ||
		item.Metadata["namespace"] != "ns" ||
		item.Metadata["phase"] != "Succeeded" ||
		item.Metadata["boundary"] != BoundaryTerminal ||
		item.Metadata["trust_tier"] != TrustTierTrusted ||
		item.Metadata["tenant_id"] != "tnt-9" {
		t.Fatalf("unexpected provenance metadata: %#v", item.Metadata)
	}
	if len(item.Tags) != 3 {
		t.Fatalf("unexpected provenance tags: %#v", item.Tags)
	}
}

func TestClientRecallTimeoutClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	client := NewClient(ClientConfig{
		URL:           srv.URL,
		RecallTimeout: 50 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), client.RecallTimeout())
	defer cancel()

	_, _, outcome, err := client.Recall(ctx, "ns--agent", "hello", 512, 5)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if outcome != OutcomeTimeout {
		t.Fatalf("outcome = %q, want %q", outcome, OutcomeTimeout)
	}
}
