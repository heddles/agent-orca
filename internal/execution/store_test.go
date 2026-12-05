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
