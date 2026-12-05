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

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/state"
)

// roundTripFunc adapts an http.Handler directly into an http.RoundTripper so
// tests can exercise OperatorDurableStore -> Internal API without opening a TCP
// socket.
type handlerRoundTripper struct {
	handler func(w http.ResponseWriter, r *http.Request)
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler(rec, req)
	return rec.Result(), nil
}

func TestPhase2_RedisFlushDoesNotLoseCheckpointsOrSpendBudget(t *testing.T) {
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)
	const tenantA = "tnt_01960000-0000-7000-8000-000000000099"
	ctxA := postgresql.WithTenant(context.Background(), tenantA)
	_, err := execStore.EnsureSession(ctxA, "sess-p2", "ns-a", "agent-a", "deploy-a")
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	run, err := execStore.CreateRun(ctxA, execution.CreateRunParams{
		ID:             "run-p2-1",
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         execution.RunSourceDeploymentAPI,
		DeploymentName: "deploy-a",
		SessionID:      "sess-p2",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	srv := New(nil, nil).WithExecutionStore(execStore)
	caller := "system:serviceaccount:ns-a:agent-a"

	// Dispatch directly to the Internal API handlers as an authenticated ns-a caller.
	httpClient := &http.Client{
		Transport: handlerRoundTripper{
			handler: func(w http.ResponseWriter, r *http.Request) {
				parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/agentrun/"), "/")
				ns, name, action := parts[0], parts[1], parts[2]
				switch {
				case r.Method == http.MethodPost && action == agentRunActionCheckpoint:
					srv.saveExecutionCheckpoint(w, r, caller, ns, name)
				case r.Method == http.MethodGet && action == agentRunActionCheckpoint:
					srv.loadExecutionCheckpoint(w, r, caller, ns, name)
				case r.Method == http.MethodPost && action == agentRunActionSpend:
					srv.recordExecutionSpend(w, r, caller, ns, name)
				case r.Method == http.MethodGet && action == agentRunActionSpend:
					srv.getExecutionSpend(w, r, caller, ns, name)
				default:
					http.NotFound(w, r)
				}
			},
		},
	}

	// Simulate an ephemeral Redis store that gets flushed mid-conversation.
	ephemeralRedis, _ := state.NewStoreFromConfig(state.Config{}) // nopStore (empty)
	durable := state.NewOperatorDurableStore(ephemeralRedis, state.OperatorDurableConfig{
		OperatorAPIURL: "http://operator.internal:8082",
		Namespace:      "ns-a",
		RunName:        run.ID,
		SessionID:      "sess-p2",
		MaxBudgetUSD:   1.00,
		HTTPClient:     httpClient,
	})

	key := "agentorca/runs/" + run.ID + "/state"
	msgs := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"turn 1"}`),
		json.RawMessage(`{"role":"assistant","content":"reply 1"}`),
	}
	if err := durable.SaveMessages(context.Background(), key, msgs, time.Hour); err != nil {
		t.Fatalf("SaveMessages: %v", err)
	}
	if err := durable.SaveSpend(context.Background(), key, 0.65, time.Hour); err != nil {
		t.Fatalf("SaveSpend 0.65: %v", err)
	}

	// Simulate a complete Redis FLUSHALL + fresh router pod restart (new OperatorDurableStore instance).
	freshRouterStore := state.NewOperatorDurableStore(nil, state.OperatorDurableConfig{
		OperatorAPIURL: "http://operator.internal:8082",
		Namespace:      "ns-a",
		RunName:        run.ID,
		SessionID:      "sess-p2",
		MaxBudgetUSD:   1.00,
		HTTPClient:     httpClient,
	})

	loadedMsgs, err := freshRouterStore.LoadMessages(context.Background(), key)
	if err != nil {
		t.Fatalf("LoadMessages after Redis flush: %v", err)
	}
	if len(loadedMsgs) != 2 || !bytes.Contains(loadedMsgs[1], []byte("reply 1")) {
		t.Fatalf("expected 2 persisted messages after Redis flush, got %v", loadedMsgs)
	}

	loadedSpend, err := freshRouterStore.LoadSpend(context.Background(), key)
	if err != nil {
		t.Fatalf("LoadSpend after Redis flush: %v", err)
	}
	if loadedSpend < 0.64 || loadedSpend > 0.66 {
		t.Fatalf("expected persisted spend ~0.65 after Redis flush, got %v", loadedSpend)
	}

	// Next turn exceeding the $1.00 budget must still return HTTP 402 even after Redis flush!
	if err := freshRouterStore.SaveSpend(context.Background(), key, 1.25, time.Hour); err == nil || !strings.Contains(err.Error(), "402") {
		t.Fatalf("expected 402 budget exceeded after Redis flush, got err=%v", err)
	}

	// Cross-namespace caller must be rejected with 403.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/agentrun/ns-a/"+run.ID+"/checkpoint", nil)
	srv.loadExecutionCheckpoint(rec, req, "system:serviceaccount:ns-b:evil", "ns-a", run.ID)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-namespace checkpoint load status = %d, want 403", rec.Code)
	}

	// Session spend roll-up query (?sessionId=...) aggregates child runs under the same session.
	if _, err := execStore.RecordSpend(ctxA, execution.SpendDelta{
		RunID:          "child-run-1",
		SessionID:      "sess-p2",
		CostUSD:        0.35,
		IdempotencyKey: "child-1",
	}, 1.00); err != nil {
		t.Fatalf("RecordSpend child-run-1: %v", err)
	}
	sessRec := httptest.NewRecorder()
	sessReq := httptest.NewRequest(http.MethodGet, "/agentrun/ns-a/"+run.ID+"/spend?sessionId=sess-p2", nil)
	srv.getExecutionSpend(sessRec, sessReq, caller, "ns-a", run.ID)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("session spend GET status = %d, want 200", sessRec.Code)
	}
	var sessResp spendTotalsResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("decode session spend: %v", err)
	}
	if sessResp.TotalCostUSD < 0.99 || sessResp.TotalCostUSD > 1.01 {
		t.Fatalf("session spend totalCostUsd = %v, want ~1.00", sessResp.TotalCostUSD)
	}
}
