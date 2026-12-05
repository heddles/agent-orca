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

package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

type testScopeKey struct{}

func withTestScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, testScopeKey{}, scope)
}

func extractTestScope(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(testScopeKey{}).(string)
	return v, ok && v != ""
}

func TestValidTransition(t *testing.T) {
	tests := []struct {
		from RunStatus
		to   RunStatus
		want bool
	}{
		{RunStatusPending, RunStatusRunning, true},
		{RunStatusPending, RunStatusFailed, true},
		{RunStatusPending, RunStatusCancelled, true},
		{RunStatusPending, RunStatusSucceeded, false},
		{RunStatusRunning, RunStatusWaitingForInput, true},
		{RunStatusRunning, RunStatusSucceeded, true},
		{RunStatusRunning, RunStatusFailed, true},
		{RunStatusRunning, RunStatusCancelled, true},
		{RunStatusRunning, RunStatusPending, false},
		{RunStatusWaitingForInput, RunStatusRunning, true},
		{RunStatusWaitingForInput, RunStatusSucceeded, true},
		{RunStatusSucceeded, RunStatusRunning, false},
		{RunStatusFailed, RunStatusRunning, false},
		{RunStatusCancelled, RunStatusRunning, false},
		{RunStatusRunning, RunStatusRunning, false},
	}
	for _, tc := range tests {
		if got := ValidTransition(tc.from, tc.to); got != tc.want {
			t.Errorf("ValidTransition(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	enc := EncodeCursor(now, "run-123")
	gotTime, gotID, err := DecodeCursor(enc)
	if err != nil {
		t.Fatalf("DecodeCursor: %v", err)
	}
	if !gotTime.Equal(now) || gotID != "run-123" {
		t.Fatalf("got (%v, %q), want (%v, %q)", gotTime, gotID, now, "run-123")
	}
	if _, _, err := DecodeCursor("not-valid-base64!!!"); err == nil {
		t.Fatal("expected error for invalid cursor")
	}
}

func TestMemoryStore_TenantIsolationAndLifecycle(t *testing.T) {
	store := NewMemoryStore(extractTestScope)

	// Unscoped calls must fail closed.
	if _, err := store.CreateRun(context.Background(), CreateRunParams{Namespace: "default", AgentName: "a", Source: RunSourceDeploymentAPI}); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped CreateRun err = %v, want ErrNoTenantScope", err)
	}
	if _, err := store.GetRun(context.Background(), "run-1"); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped GetRun err = %v, want ErrNoTenantScope", err)
	}

	ctxA := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000001")
	ctxB := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000002")
	ctxPlat := withTestScope(context.Background(), "*")

	sess, err := store.EnsureSession(ctxA, "sess-1", "ns-a", "agent-a", "deploy-a")
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if sess.ID != "sess-1" || sess.TenantID == "" {
		t.Fatalf("unexpected session: %+v", sess)
	}

	run, err := store.CreateRun(ctxA, CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         RunSourceDeploymentAPI,
		DeploymentName: "deploy-a",
		SessionID:      "sess-1",
		InputPayload:   []byte("hello"),
		IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if run.Status != RunStatusPending || run.Version != 1 {
		t.Fatalf("unexpected run: %+v", run)
	}

	// Idempotent replay returns same run.
	dup, err := store.CreateRun(ctxA, CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         RunSourceDeploymentAPI,
		IdempotencyKey: "idem-1",
	})
	if err != nil || dup.ID != run.ID {
		t.Fatalf("idempotent CreateRun = (%+v, %v), want ID %q", dup, err, run.ID)
	}

	// Session active_run_id updated.
	gotSess, err := store.GetSession(ctxA, "sess-1")
	if err != nil || gotSess.ActiveRunID != run.ID {
		t.Fatalf("GetSession = (%+v, %v), want ActiveRunID %q", gotSess, err, run.ID)
	}

	// Tenant B cannot see or mutate Tenant A's run or session.
	if _, err := store.GetRun(ctxB, run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B GetRun err = %v, want ErrNotFound", err)
	}
	if _, err := store.GetSession(ctxB, "sess-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B GetSession err = %v, want ErrNotFound", err)
	}
	if _, err := store.TransitionRun(ctxB, RunTransition{RunID: run.ID, ExpectedVersion: 1, ToStatus: RunStatusRunning}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B TransitionRun err = %v, want ErrNotFound", err)
	}

	// Optimistic concurrency check.
	if _, err := store.TransitionRun(ctxA, RunTransition{RunID: run.ID, ExpectedVersion: 99, ToStatus: RunStatusRunning}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale version TransitionRun err = %v, want ErrConflict", err)
	}

	// Valid transitions: Pending -> Running -> Succeeded.
	running, err := store.TransitionRun(ctxA, RunTransition{RunID: run.ID, ExpectedVersion: 1, ToStatus: RunStatusRunning})
	if err != nil || running.Status != RunStatusRunning || running.Version != 2 {
		t.Fatalf("Pending->Running = (%+v, %v)", running, err)
	}
	done, err := store.TransitionRun(ctxA, RunTransition{
		RunID:           run.ID,
		ExpectedVersion: 2,
		ToStatus:        RunStatusSucceeded,
		OutputPayload:   []byte("world"),
	})
	if err != nil || done.Status != RunStatusSucceeded || done.CompletedAt == nil || string(done.OutputPayload) != "world" {
		t.Fatalf("Running->Succeeded = (%+v, %v)", done, err)
	}

	// Terminal state cannot transition further.
	if _, err := store.TransitionRun(ctxA, RunTransition{RunID: run.ID, ExpectedVersion: 3, ToStatus: RunStatusFailed}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Succeeded->Failed err = %v, want ErrInvalidTransition", err)
	}

	// Platform scope sees Tenant A's run.
	platRun, err := store.GetRun(ctxPlat, run.ID)
	if err != nil || platRun.ID != run.ID {
		t.Fatalf("platform GetRun = (%+v, %v)", platRun, err)
	}
}

func TestMemoryStore_UpsertCRDRunAndPagination(t *testing.T) {
	store := NewMemoryStore(extractTestScope)
	ctxA := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000001")

	// UpsertCRDRun mirrors declarative CRD runs.
	crdRun, err := store.UpsertCRDRun(ctxA, Run{
		Namespace: "ns-a",
		AgentName: "batch-agent",
		CRDName:   "batch-1",
		Status:    RunStatusRunning,
	})
	if err != nil || crdRun.Source != RunSourceCRD || crdRun.Version != 1 {
		t.Fatalf("UpsertCRDRun = (%+v, %v)", crdRun, err)
	}
	crdRun2, err := store.UpsertCRDRun(ctxA, Run{
		Namespace: "ns-a",
		AgentName: "batch-agent",
		CRDName:   "batch-1",
		Status:    RunStatusSucceeded,
	})
	if err != nil || crdRun2.Version != 2 || crdRun2.Status != RunStatusSucceeded {
		t.Fatalf("second UpsertCRDRun = (%+v, %v)", crdRun2, err)
	}

	// Second run so ListRuns exercises keyset pagination across 2 rows.
	if _, err := store.CreateRun(ctxA, CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         RunSourceDeploymentAPI,
		DeploymentName: "deploy-a",
		SessionID:      "sess-page",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Pagination via ListRuns.
	page1, err := store.ListRuns(ctxA, RunFilter{Limit: 1})
	if err != nil || len(page1.Items) != 1 || page1.NextCursor == "" {
		t.Fatalf("page1 = (%+v, %v)", page1, err)
	}
	page2, err := store.ListRuns(ctxA, RunFilter{Limit: 1, Cursor: page1.NextCursor})
	if err != nil || len(page2.Items) != 1 || page2.Items[0].ID == page1.Items[0].ID {
		t.Fatalf("page2 = (%+v, %v)", page2, err)
	}
}

func TestMemoryStore_Checkpoints(t *testing.T) {
	store := NewMemoryStore(extractTestScope)
	ctxA := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000001")
	ctxB := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000002")

	// Unscoped fails closed.
	if _, err := store.SaveCheckpoint(context.Background(), Checkpoint{RunID: "r1"}); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped SaveCheckpoint err = %v, want ErrNoTenantScope", err)
	}

	_, _ = store.EnsureSession(ctxA, "sess-cp", "ns-a", "agent-a", "deploy-a")
	cp1, err := store.SaveCheckpoint(ctxA, Checkpoint{
		RunID:         "run-1",
		SessionID:     "sess-cp",
		MessagesZstd:  []byte("zstd-v1"),
		ContextTokens: 120,
	})
	if err != nil || cp1.Version != 1 {
		t.Fatalf("SaveCheckpoint v1 = (%+v, %v)", cp1, err)
	}
	cp2, err := store.SaveCheckpoint(ctxA, Checkpoint{
		RunID:              "run-1",
		SessionID:          "sess-cp",
		ParentCheckpointID: cp1.ID,
		MessagesZstd:       []byte("zstd-v2"),
		SummaryText:        "compacted",
		ContextTokens:      250,
	})
	if err != nil || cp2.Version != 2 || cp2.ParentCheckpointID != cp1.ID {
		t.Fatalf("SaveCheckpoint v2 = (%+v, %v)", cp2, err)
	}

	latest, err := store.LoadLatestCheckpoint(ctxA, "sess-cp")
	if err != nil || latest.ID != cp2.ID || string(latest.MessagesZstd) != "zstd-v2" {
		t.Fatalf("LoadLatestCheckpoint = (%+v, %v)", latest, err)
	}
	byID, err := store.LoadCheckpointByID(ctxA, cp1.ID)
	if err != nil || string(byID.MessagesZstd) != "zstd-v1" {
		t.Fatalf("LoadCheckpointByID = (%+v, %v)", byID, err)
	}
	if _, err := store.LoadLatestCheckpoint(ctxB, "sess-cp"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B LoadLatestCheckpoint err = %v, want ErrNotFound", err)
	}
	if _, err := store.LoadCheckpointByID(ctxB, cp1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B LoadCheckpointByID err = %v, want ErrNotFound", err)
	}
}

func TestMemoryStore_SpendAndSessionRollup(t *testing.T) {
	store := NewMemoryStore(extractTestScope)
	ctxA := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000001")
	ctxB := withTestScope(context.Background(), "tnt_01960000-0000-7000-8000-000000000002")

	// Unscoped fails closed.
	if _, err := store.RecordSpend(context.Background(), SpendDelta{RunID: "r1", CostUSD: 1}, 0); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped RecordSpend err = %v, want ErrNoTenantScope", err)
	}

	// Atomic spend with idempotency and budget enforcement.
	tot1, err := store.RecordSpend(ctxA, SpendDelta{
		RunID:            "run-1",
		SessionID:        "sess-cp",
		CostUSD:          0.40,
		PromptTokens:     100,
		CompletionTokens: 50,
		IdempotencyKey:   "call-1",
	}, 1.00)
	if err != nil || tot1.TotalCostUSD < 0.39 || tot1.TotalCostUSD > 0.41 {
		t.Fatalf("RecordSpend 1 = (%+v, %v)", tot1, err)
	}
	// Duplicate idempotency key does NOT double-charge.
	totDup, err := store.RecordSpend(ctxA, SpendDelta{
		RunID:          "run-1",
		CostUSD:        0.40,
		IdempotencyKey: "call-1",
	}, 1.00)
	if err != nil || totDup.TotalCostUSD != tot1.TotalCostUSD {
		t.Fatalf("idempotent RecordSpend = (%+v, %v), want %v", totDup, err, tot1.TotalCostUSD)
	}
	// Breaching budget returns ErrBudgetExceeded without mutating totals.
	if _, err := store.RecordSpend(ctxA, SpendDelta{
		RunID:          "run-1",
		CostUSD:        0.75,
		IdempotencyKey: "call-2",
	}, 1.00); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("budget breach err = %v, want ErrBudgetExceeded", err)
	}
	gotSpend, err := store.GetSpend(ctxA, "run-1")
	if err != nil || gotSpend.TotalCostUSD != tot1.TotalCostUSD {
		t.Fatalf("GetSpend after breach = (%+v, %v), want unchanged %v", gotSpend, err, tot1.TotalCostUSD)
	}
	if _, err := store.GetSpend(ctxB, "run-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B GetSpend err = %v, want ErrNotFound", err)
	}

	// Session spend rolls up distinct child runs under the same session while enforcing tenancy.
	if _, err := store.RecordSpend(ctxA, SpendDelta{
		RunID:            "run-2",
		SessionID:        "sess-cp",
		CostUSD:          0.60,
		PromptTokens:     200,
		CompletionTokens: 75,
		IdempotencyKey:   "call-run-2",
	}, 1.00); err != nil {
		t.Fatalf("RecordSpend run-2 = %v", err)
	}
	sessSpend, err := store.GetSessionSpend(ctxA, "sess-cp")
	if err != nil {
		t.Fatalf("GetSessionSpend = %v", err)
	}
	if sessSpend.TotalCostUSD < 0.99 || sessSpend.TotalCostUSD > 1.01 ||
		sessSpend.PromptTokens != 300 || sessSpend.CompletionTokens != 125 {
		t.Fatalf("GetSessionSpend = %+v, want cost ~1.00, tokens 300/125", sessSpend)
	}
	if _, err := store.GetSessionSpend(ctxB, "sess-cp"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B GetSessionSpend err = %v, want ErrNotFound", err)
	}
	if _, err := store.GetSessionSpend(ctxA, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty session GetSessionSpend err = %v, want ErrNotFound", err)
	}
}
