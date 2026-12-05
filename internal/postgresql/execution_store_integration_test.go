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

package postgresql

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/execution"
)

func TestExecutionStore_RLSIsolationAndLifecycle_Integration(t *testing.T) {
	store, appDB := appStore(t)
	execStore := store.ExecutionStore()

	ctx := context.Background()
	const tenantA = "tnt_01960000-0000-7000-8000-000000000011"
	const tenantB = "tnt_01960000-0000-7000-8000-000000000022"
	ctxA := WithTenant(ctx, tenantA)
	ctxB := WithTenant(ctx, tenantB)
	ctxPlat := WithPlatform(ctx)

	run := verifyExecutionStorePhase1RLS(t, execStore, appDB, ctx, ctxA, ctxB, ctxPlat, tenantA)
	cpID := verifyExecutionStorePhase2RLS(t, execStore, appDB, ctx, ctxA, ctxB, run.ID)
	verifyExecutionStoreSessionSpendAndRetention(t, store, execStore, ctxA, ctxB, ctxPlat, cpID)
}

func verifyExecutionStorePhase1RLS(
	t *testing.T,
	execStore *ExecutionStore,
	appDB *sql.DB,
	ctx, ctxA, ctxB, ctxPlat context.Context,
	tenantA string,
) *execution.Run {
	t.Helper()

	// 1. Unscoped calls fail closed with ErrNoTenantScope (matching both packages).
	_, err := execStore.CreateRun(ctx, execution.CreateRunParams{
		Namespace: "ns-a", AgentName: "agent-a", Source: execution.RunSourceDeploymentAPI,
	})
	if !errors.Is(err, execution.ErrNoTenantScope) || !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped CreateRun err = %v, want execution.ErrNoTenantScope & postgresql.ErrNoTenantScope", err)
	}

	// 2. Tenant A creates a session and a run with idempotency.
	sess, err := execStore.EnsureSession(ctxA, "sess-rls-1", "ns-a", "agent-a", "deploy-a")
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if sess.TenantID != tenantA {
		t.Fatalf("session tenant = %q, want %q", sess.TenantID, tenantA)
	}

	run, err := execStore.CreateRun(ctxA, execution.CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         execution.RunSourceDeploymentAPI,
		DeploymentName: "deploy-a",
		SessionID:      "sess-rls-1",
		InputPayload:   []byte("hi"),
		IdempotencyKey: "k-1",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	dup, err := execStore.CreateRun(ctxA, execution.CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         execution.RunSourceDeploymentAPI,
		IdempotencyKey: "k-1",
	})
	if err != nil || dup.ID != run.ID {
		t.Fatalf("idempotent CreateRun = (%+v, %v), want ID %q", dup, err, run.ID)
	}

	// 3. Non-superuser raw SQL with no scope sees 0 rows in runs and sessions.
	var rawCount int
	if err := appDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs`).Scan(&rawCount); err != nil {
		t.Fatalf("raw SELECT runs: %v", err)
	}
	if rawCount != 0 {
		t.Fatalf("unscoped raw SELECT runs = %d, want 0 (FORCE RLS)", rawCount)
	}
	if err := appDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&rawCount); err != nil {
		t.Fatalf("raw SELECT sessions: %v", err)
	}
	if rawCount != 0 {
		t.Fatalf("unscoped raw SELECT sessions = %d, want 0 (FORCE RLS)", rawCount)
	}

	// 4. Tenant B cannot read or mutate Tenant A's run or session.
	if _, err := execStore.GetRun(ctxB, run.ID); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B GetRun err = %v, want ErrNotFound", err)
	}
	if _, err := execStore.GetSession(ctxB, "sess-rls-1"); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B GetSession err = %v, want ErrNotFound", err)
	}
	if _, err := execStore.TransitionRun(ctxB, execution.RunTransition{
		RunID: run.ID, ExpectedVersion: 1, ToStatus: execution.RunStatusRunning,
	}); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B TransitionRun err = %v, want ErrNotFound", err)
	}

	// 5. Optimistic concurrency + state transitions.
	if _, err := execStore.TransitionRun(ctxA, execution.RunTransition{
		RunID: run.ID, ExpectedVersion: 42, ToStatus: execution.RunStatusRunning,
	}); !errors.Is(err, execution.ErrConflict) {
		t.Fatalf("wrong version TransitionRun err = %v, want ErrConflict", err)
	}
	running, err := execStore.TransitionRun(ctxA, execution.RunTransition{
		RunID: run.ID, ExpectedVersion: 1, ToStatus: execution.RunStatusRunning,
	})
	if err != nil || running.Status != execution.RunStatusRunning || running.Version != 2 {
		t.Fatalf("Pending->Running = (%+v, %v)", running, err)
	}
	done, err := execStore.TransitionRun(ctxA, execution.RunTransition{
		RunID:           run.ID,
		ExpectedVersion: 2,
		ToStatus:        execution.RunStatusSucceeded,
		OutputPayload:   []byte("answer"),
	})
	if err != nil || done.Status != execution.RunStatusSucceeded || done.CompletedAt == nil {
		t.Fatalf("Running->Succeeded = (%+v, %v)", done, err)
	}

	// 6. Platform scope sees Tenant A's run and can UpsertCRDRun.
	if got, err := execStore.GetRun(ctxPlat, run.ID); err != nil || got.ID != run.ID {
		t.Fatalf("platform GetRun = (%+v, %v)", got, err)
	}
	crdRun, err := execStore.UpsertCRDRun(ctxA, execution.Run{
		Namespace: "ns-a", AgentName: "batch", CRDName: "job-1", Status: execution.RunStatusRunning,
	})
	if err != nil || crdRun.Source != execution.RunSourceCRD {
		t.Fatalf("UpsertCRDRun = (%+v, %v)", crdRun, err)
	}
	list, err := execStore.ListRuns(ctxA, execution.RunFilter{Limit: 10})
	if err != nil || len(list.Items) != 2 {
		t.Fatalf("ListRuns = (%+v, %v), want 2 items", list, err)
	}
	return run
}

func verifyExecutionStorePhase2RLS(
	t *testing.T,
	execStore *ExecutionStore,
	appDB *sql.DB,
	ctx, ctxA, ctxB context.Context,
	runID string,
) string {
	t.Helper()

	// 7. Phase 2: Checkpoints & atomic idempotent spend with FORCE RLS.
	cp, err := execStore.SaveCheckpoint(ctxA, execution.Checkpoint{
		RunID:         runID,
		SessionID:     "sess-rls-1",
		MessagesZstd:  []byte("compressed-bytes"),
		ContextTokens: 42,
	})
	if err != nil || cp.Version != 1 {
		t.Fatalf("SaveCheckpoint = (%+v, %v)", cp, err)
	}
	if _, err := execStore.LoadLatestCheckpoint(ctxB, "sess-rls-1"); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B LoadLatestCheckpoint err = %v, want ErrNotFound", err)
	}
	var rawCount int
	if err := appDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_checkpoints`).Scan(&rawCount); err != nil || rawCount != 0 {
		t.Fatalf("unscoped raw SELECT run_checkpoints = (%d, %v), want 0", rawCount, err)
	}

	tot, err := execStore.RecordSpend(ctxA, execution.SpendDelta{
		RunID:          runID,
		SessionID:      "sess-rls-1",
		CostUSD:        0.50,
		PromptTokens:   100,
		IdempotencyKey: "sp-idem-1",
	}, 1.00)
	if err != nil || tot.TotalCostUSD < 0.49 || tot.TotalCostUSD > 0.51 {
		t.Fatalf("RecordSpend = (%+v, %v)", tot, err)
	}
	if _, err := execStore.RecordSpend(ctxA, execution.SpendDelta{
		RunID:          runID,
		CostUSD:        0.75,
		IdempotencyKey: "sp-idem-2",
	}, 1.00); !errors.Is(err, execution.ErrBudgetExceeded) {
		t.Fatalf("budget breach err = %v, want ErrBudgetExceeded", err)
	}
	if _, err := execStore.GetSpend(ctxB, runID); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B GetSpend err = %v, want ErrNotFound", err)
	}
	return cp.ID
}

func verifyExecutionStoreSessionSpendAndRetention(
	t *testing.T,
	store *Store,
	execStore *ExecutionStore,
	ctxA, ctxB, ctxPlat context.Context,
	oldCPID string,
) {
	t.Helper()

	// 8. Session spend roll-up across distinct runs and checkpoint TTL retention.
	run2, err := execStore.CreateRun(ctxA, execution.CreateRunParams{
		Namespace:      "ns-a",
		AgentName:      "agent-a",
		Source:         execution.RunSourceDeploymentAPI,
		DeploymentName: "deploy-a",
		SessionID:      "sess-rls-1",
	})
	if err != nil {
		t.Fatalf("CreateRun run2: %v", err)
	}
	if _, err := execStore.RecordSpend(ctxA, execution.SpendDelta{
		RunID:          run2.ID,
		SessionID:      "sess-rls-1",
		CostUSD:        0.25,
		PromptTokens:   40,
		IdempotencyKey: "sp-idem-run2",
	}, 1.00); err != nil {
		t.Fatalf("RecordSpend run2: %v", err)
	}
	sessTot, err := execStore.GetSessionSpend(ctxA, "sess-rls-1")
	if err != nil || sessTot.TotalCostUSD < 0.74 || sessTot.TotalCostUSD > 0.76 || sessTot.PromptTokens != 140 {
		t.Fatalf("GetSessionSpend = (%+v, %v), want cost ~0.75, promptTokens 140", sessTot, err)
	}
	if _, err := execStore.GetSessionSpend(ctxB, "sess-rls-1"); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("Tenant B GetSessionSpend err = %v, want ErrNotFound", err)
	}

	cp2, err := execStore.SaveCheckpoint(ctxA, execution.Checkpoint{
		RunID:         run2.ID,
		SessionID:     "sess-rls-1",
		MessagesZstd:  []byte("compressed-v2"),
		ContextTokens: 84,
	})
	if err != nil || cp2.Version != 2 {
		t.Fatalf("SaveCheckpoint cp2 = (%+v, %v), want version 2", cp2, err)
	}
	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour)
	if err := store.scoped(ctxPlat, func(tx dbtx, _ string) error {
		_, err := tx.ExecContext(ctxPlat, `UPDATE run_checkpoints SET created_at = $1 WHERE id = $2`, oldTime, oldCPID)
		return err
	}); err != nil {
		t.Fatalf("backdate checkpoint: %v", err)
	}
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
	if _, err := store.PruneCheckpointsBefore(ctxA, cutoff); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("tenant PruneCheckpointsBefore err = %v, want ErrNoTenantScope", err)
	}
	pruned, err := store.PruneCheckpointsBefore(ctxPlat, cutoff)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneCheckpointsBefore = (%d, %v), want (1, nil)", pruned, err)
	}
	latestAfter, err := execStore.LoadLatestCheckpoint(ctxA, "sess-rls-1")
	if err != nil || latestAfter.ID != cp2.ID {
		t.Fatalf("LoadLatestCheckpoint after prune = (%+v, %v), want %q", latestAfter, err, cp2.ID)
	}
}
