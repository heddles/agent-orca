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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memOutboxStore struct {
	mu   sync.Mutex
	data map[string]map[string][]byte
}

func newMemOutboxStore() *memOutboxStore {
	return &memOutboxStore{data: map[string]map[string][]byte{}}
}

func (m *memOutboxStore) SaveKV(_ context.Context, scope, key string, value []byte, _ time.Duration) error {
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

func (m *memOutboxStore) LoadKV(_ context.Context, scope, key string) ([]byte, error) {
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

func (m *memOutboxStore) DeleteKV(_ context.Context, scope, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data[scope], key)
	return nil
}

func (m *memOutboxStore) ListKV(_ context.Context, scope string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.data[scope]))
	for k := range m.data[scope] {
		keys = append(keys, k)
	}
	return keys, nil
}

func TestTrustTierPartitioning(t *testing.T) {
	const wantSharedBank = "tnt-1--ops--triage"
	vars := BankTemplateVars{
		TenantID:  "tnt-1",
		Namespace: "ops",
		AgentName: "triage",
	}

	if got := RetainBankID("", vars, TrustTierTrusted); got != wantSharedBank {
		t.Fatalf("trusted retain bank = %q, want %s", got, wantSharedBank)
	}
	if got := RetainBankID("", vars, TrustTierStandard); got != wantSharedBank {
		t.Fatalf("standard retain bank = %q, want %s", got, wantSharedBank)
	}
	if got := RetainBankID("", vars, TrustTierUntrusted); got != wantSharedBank+UntrustedBankSuffix {
		t.Fatalf("untrusted retain bank = %q, want %s", got, wantSharedBank+UntrustedBankSuffix)
	}
	if got := RetainBankID("{namespace}--{agent-name}--untrusted", vars, TrustTierUntrusted); got != wantSharedBank+UntrustedBankSuffix {
		t.Fatalf("already-suffixed bank should not double-suffix: %q", got)
	}
	if got := RecallBankID("", vars); got != wantSharedBank {
		t.Fatalf("recall bank = %q, want %s", got, wantSharedBank)
	}
}

func TestOutboxEnqueueAndDrainRecovery(t *testing.T) {
	var failCalls atomic.Bool
	failCalls.Store(true)

	var gotAuth string
	var deliveredDoc string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if failCalls.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut {
			_, _ = w.Write([]byte(`{"bank_id":"ok","name":"ok","disposition":{"skepticism":3,"literalism":3,"empathy":3},"background":""}`))
			return
		}
		var payload struct {
			Items []struct {
				DocumentID string `json:"document_id"`
			} `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if len(payload.Items) > 0 {
			mu.Lock()
			deliveredDoc = payload.Items[0].DocumentID
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"success":true,"bank_id":"ok","items_count":1,"async":true}`))
	}))
	defer srv.Close()

	store := newMemOutboxStore()
	now := time.Date(2026, 12, 17, 19, 0, 0, 0, time.UTC)
	events := map[string]int{}
	lastDepth := -1

	outbox := NewOutbox(store, OutboxConfig{
		DefaultURL:  srv.URL,
		APIKey:      "super-secret-api-key",
		MaxAttempts: 3,
		BaseBackoff: 30 * time.Second,
		MaxBackoff:  5 * time.Minute,
		Now:         func() time.Time { return now },
		OnEvent:     func(ev string) { events[ev]++ },
		OnDepth:     func(d int) { lastDepth = d },
	})

	req := RetainRequest{
		BankID:     "ops--triage",
		RunName:    "run-1",
		Boundary:   BoundaryTerminal,
		DocumentID: TerminalDocumentID("run-1"),
		Content:    "Terminal digest payload",
		Async:      true,
		Provenance: Provenance{Run: "run-1", Boundary: BoundaryTerminal, TrustTier: TrustTierTrusted},
	}

	queued, err := outbox.Enqueue(context.Background(), srv.URL, req, errors.New("503 unavailable"))
	if err != nil || !queued {
		t.Fatalf("Enqueue = (%v, %v), want (true, nil)", queued, err)
	}

	// Ensure APIKey is never persisted in Redis payload.
	keys, _ := store.ListKV(context.Background(), OutboxScope)
	if len(keys) != 1 {
		t.Fatalf("expected 1 outbox key, got %d", len(keys))
	}
	raw, _ := store.LoadKV(context.Background(), OutboxScope, keys[0])
	if strings.Contains(string(raw), "super-secret-api-key") {
		t.Fatalf("outbox leaked APIKey into Redis: %s", string(raw))
	}

	// Before NextRetryAt: DrainOnce skips without attempting delivery.
	stats := outbox.DrainOnce(context.Background())
	if stats.Due != 0 || stats.Remaining != 1 || lastDepth != 1 {
		t.Fatalf("early DrainOnce = %+v (lastDepth=%d)", stats, lastDepth)
	}

	// Advance past backoff while Hindsight is still down -> retry_failed, attempt 2.
	now = now.Add(31 * time.Second)
	stats = outbox.DrainOnce(context.Background())
	if stats.Due != 1 || stats.RetryFailed != 1 || stats.Remaining != 1 {
		t.Fatalf("failing DrainOnce = %+v", stats)
	}

	// Recover Hindsight and advance past 2nd backoff (60s) -> delivered and deleted!
	failCalls.Store(false)
	now = now.Add(61 * time.Second)
	stats = outbox.DrainOnce(context.Background())
	if stats.Delivered != 1 || stats.Remaining != 0 || lastDepth != 0 {
		t.Fatalf("recovery DrainOnce = %+v (lastDepth=%d)", stats, lastDepth)
	}

	mu.Lock()
	if gotAuth != "Bearer super-secret-api-key" {
		t.Errorf("Authorization header = %q, want Bearer super-secret-api-key", gotAuth)
	}
	if deliveredDoc != TerminalDocumentID("run-1") {
		t.Errorf("deliveredDoc = %q, want %s", deliveredDoc, TerminalDocumentID("run-1"))
	}
	mu.Unlock()

	if events[OutboxEventEnqueued] != 1 || events[OutboxEventRetryFailed] != 1 || events[OutboxEventDelivered] != 1 {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestOutboxDeadLettersAfterMaxAttemptsAndCapsCapacity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	store := newMemOutboxStore()
	now := time.Date(2026, 12, 17, 19, 0, 0, 0, time.UTC)
	events := map[string]int{}

	outbox := NewOutbox(store, OutboxConfig{
		DefaultURL:  srv.URL,
		MaxAttempts: 2,
		BaseBackoff: 10 * time.Second,
		MaxEntries:  1,
		Now:         func() time.Time { return now },
		OnEvent:     func(ev string) { events[ev]++ },
	})

	req1 := RetainRequest{BankID: "ops--a", RunName: "r1", Boundary: BoundaryTerminal, Content: "one"}
	req2 := RetainRequest{BankID: "ops--a", RunName: "r2", Boundary: BoundaryTerminal, Content: "two"}

	if ok, err := outbox.Enqueue(context.Background(), srv.URL, req1, errors.New("boom")); err != nil || !ok {
		t.Fatalf("Enqueue req1 = (%v, %v)", ok, err)
	}
	// Capacity is 1: req2 should be rejected with OutboxEventFull.
	if ok, err := outbox.Enqueue(context.Background(), srv.URL, req2, errors.New("boom")); err != nil || ok {
		t.Fatalf("Enqueue req2 = (%v, %v), want (false, nil)", ok, err)
	}
	if events[OutboxEventFull] != 1 {
		t.Fatalf("expected full event, got %+v", events)
	}

	// Advance past backoff: attempt 2 fails and hits MaxAttempts=2 -> dropped.
	now = now.Add(15 * time.Second)
	stats := outbox.DrainOnce(context.Background())
	if stats.Dropped != 1 || stats.Remaining != 0 || events[OutboxEventDropped] != 1 {
		t.Fatalf("dead-letter DrainOnce = %+v, events=%+v", stats, events)
	}
}
