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
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/memory"
)

type routerMemOutboxStore struct {
	mu   sync.Mutex
	data map[string]map[string][]byte
}

func newRouterMemOutboxStore() *routerMemOutboxStore {
	return &routerMemOutboxStore{data: map[string]map[string][]byte{}}
}

func (m *routerMemOutboxStore) SaveKV(_ context.Context, scope, key string, value []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data[scope] == nil {
		m.data[scope] = map[string][]byte{}
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	m.data[scope][key] = cp
	return nil
}

func (m *routerMemOutboxStore) LoadKV(_ context.Context, scope, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[scope][key]
	if !ok {
		return nil, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, nil
}

func (m *routerMemOutboxStore) DeleteKV(_ context.Context, scope, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data[scope], key)
	return nil
}

func (m *routerMemOutboxStore) ListKV(_ context.Context, scope string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.data[scope]))
	for k := range m.data[scope] {
		keys = append(keys, k)
	}
	return keys, nil
}

func TestHindsightTrustTierPartitioning_UntrustedRetainIsolatedFromSharedBank(t *testing.T) {
	var recallPath string
	var mu sync.Mutex
	srv, retains, _, rmu := newRecordingHindsightServer(t, "trusted shared knowledge")
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/memories/recall") {
			mu.Lock()
			recallPath = req.URL.Path
			mu.Unlock()
		}
		srv.Config.Handler.ServeHTTP(w, req)
	}))
	defer wrapped.Close()

	cfg := &Config{
		RunName:      "run-untrusted-1",
		RunNamespace: "ops",
		AgentName:    "support",
		TenantID:     "tnt-1",
		TrustTier:    memory.TrustTierUntrusted,
		Providers:    []ProviderConfig{{Name: "p1", LiteLLMModel: "m"}},
		Hindsight: HindsightConfig{
			Enabled:           true,
			URL:               wrapped.URL,
			BankIDTemplate:    "{namespace}--{agent-name}",
			RetainOnEveryTurn: false,
		},
	}

	r, err := New(cfg, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Recall reads from shared bank (never --untrusted).
	_ = r.buildPreamble(context.Background(), "how do I reset password?")
	// Retain writes to the --untrusted partition.
	r.retainClarifyQA("Which account?", "external user input")
	r.waitHindsight()

	mu.Lock()
	gotRecallPath := recallPath
	mu.Unlock()
	if !strings.Contains(gotRecallPath, "/banks/tnt-1--ops--support/memories/recall") {
		t.Fatalf("recall path = %q, want shared bank tnt-1--ops--support", gotRecallPath)
	}

	rmu.Lock()
	gotRetains := append([]capturedHindsightRetain(nil), (*retains)...)
	rmu.Unlock()
	if len(gotRetains) != 1 {
		t.Fatalf("expected 1 retain, got %d", len(gotRetains))
	}
	if !strings.Contains(gotRetains[0].Path, "/banks/tnt-1--ops--support--untrusted/memories") {
		t.Errorf("untrusted retain path = %q, want --untrusted partition", gotRetains[0].Path)
	}
	if gotRetains[0].Metadata["trust_tier"] != memory.TrustTierUntrusted {
		t.Errorf("trust_tier metadata = %q, want untrusted", gotRetains[0].Metadata["trust_tier"])
	}
}

func TestHindsightRouterOutboxEnqueueAndDrain(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	var delivered atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPut {
			_, _ = w.Write([]byte(stubBankProfileJSON))
			return
		}
		delivered.Add(1)
		_, _ = w.Write([]byte(`{"success":true,"bank_id":"ok","items_count":1,"async":true}`))
	}))
	defer srv.Close()

	obStore := newRouterMemOutboxStore()
	cfg := &Config{
		RunName:      "run-outbox-1",
		RunNamespace: "ops",
		AgentName:    "triage",
		Providers:    []ProviderConfig{{Name: "p1", LiteLLMModel: "m"}},
		Hindsight: HindsightConfig{
			Enabled:       true,
			URL:           srv.URL,
			RetainTimeout: time.Second,
		},
	}

	r, err := New(cfg, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.SetOutboxStore(obStore)

	r.retainHandoff("specialist", "run-outbox-1-handoff-1", "escalating outage")
	r.waitHindsight()

	keys, _ := obStore.ListKV(context.Background(), memory.OutboxScope)
	if len(keys) != 1 {
		t.Fatalf("expected 1 queued outbox entry after 503, got %d", len(keys))
	}

	// Bring Hindsight back up and drain via operator-side memory.Outbox.
	down.Store(false)
	drainer := memory.NewOutbox(obStore, memory.OutboxConfig{
		DefaultURL: srv.URL,
		Now:        func() time.Time { return time.Now().Add(time.Minute) },
	})
	stats := drainer.DrainOnce(context.Background())
	if stats.Delivered != 1 || stats.Remaining != 0 || delivered.Load() != 1 {
		t.Fatalf("DrainOnce = %+v, delivered=%d", stats, delivered.Load())
	}
}
