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
	"errors"
	"strings"
	"testing"

	"github.com/heddles/agent-orca/internal/execution"
)

func TestExecutionStoreMigration_ContainsTablesAndForceRLS(t *testing.T) {
	data, err := migrationFiles.ReadFile("migrations/0033_execution_runs_sessions.sql")
	if err != nil {
		t.Fatalf("reading 0033 migration: %v", err)
	}
	sqlText := string(data)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS sessions",
		"CREATE TABLE IF NOT EXISTS runs",
		"ALTER TABLE sessions ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE sessions FORCE ROW LEVEL SECURITY",
		"ALTER TABLE runs ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE runs FORCE ROW LEVEL SECURITY",
		"agentorca_tenant_visible(tenant_id)",
	} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("migration 0033 missing %q", want)
		}
	}
}

func TestExecutionStore_UnscopedFailsClosedWithoutDB(t *testing.T) {
	es := (&Store{}).ExecutionStore()
	ctx := context.Background()

	checks := []struct {
		name string
		err  error
	}{
		{"CreateRun", func() error {
			_, err := es.CreateRun(ctx, execution.CreateRunParams{
				Namespace: "default", AgentName: "a", Source: execution.RunSourceDeploymentAPI,
			})
			return err
		}()},
		{"GetRun", func() error { _, err := es.GetRun(ctx, "r1"); return err }()},
		{"ListRuns", func() error { _, err := es.ListRuns(ctx, execution.RunFilter{}); return err }()},
		{"TransitionRun", func() error {
			_, err := es.TransitionRun(ctx, execution.RunTransition{RunID: "r1", ToStatus: execution.RunStatusRunning})
			return err
		}()},
		{"UpsertCRDRun", func() error {
			_, err := es.UpsertCRDRun(ctx, execution.Run{Namespace: "default", CRDName: "c1"})
			return err
		}()},
		{"EnsureSession", func() error {
			_, err := es.EnsureSession(ctx, "s1", "default", "a", "d1")
			return err
		}()},
		{"GetSession", func() error { _, err := es.GetSession(ctx, "s1"); return err }()},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, execution.ErrNoTenantScope) || !errors.Is(tc.err, ErrNoTenantScope) {
			t.Errorf("%s unscoped err = %v, want execution.ErrNoTenantScope & postgresql.ErrNoTenantScope", tc.name, tc.err)
		}
	}
}

func TestExecutionStore_Phase2StubsReturnNotImplemented(t *testing.T) {
	es := (&Store{}).ExecutionStore()
	ctx := WithPlatform(context.Background())

	if _, err := es.SaveCheckpoint(ctx, execution.Checkpoint{}); !errors.Is(err, execution.ErrNotImplemented) {
		t.Errorf("SaveCheckpoint err = %v, want ErrNotImplemented", err)
	}
	if _, err := es.LoadLatestCheckpoint(ctx, "s1"); !errors.Is(err, execution.ErrNotImplemented) {
		t.Errorf("LoadLatestCheckpoint err = %v, want ErrNotImplemented", err)
	}
	if _, err := es.LoadCheckpointByID(ctx, "c1"); !errors.Is(err, execution.ErrNotImplemented) {
		t.Errorf("LoadCheckpointByID err = %v, want ErrNotImplemented", err)
	}
	if _, err := es.RecordSpend(ctx, execution.SpendDelta{}, 0); !errors.Is(err, execution.ErrNotImplemented) {
		t.Errorf("RecordSpend err = %v, want ErrNotImplemented", err)
	}
	if _, err := es.GetSpend(ctx, "r1"); !errors.Is(err, execution.ErrNotImplemented) {
		t.Errorf("GetSpend err = %v, want ErrNotImplemented", err)
	}
}
