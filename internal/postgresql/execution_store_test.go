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

func TestExecutionStoreMigration0034_ContainsCheckpointsSpendAndForceRLS(t *testing.T) {
	data, err := migrationFiles.ReadFile("migrations/0034_execution_checkpoints_spend.sql")
	if err != nil {
		t.Fatalf("reading 0034 migration: %v", err)
	}
	sqlText := string(data)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS run_checkpoints",
		"CREATE TABLE IF NOT EXISTS run_spend",
		"CREATE TABLE IF NOT EXISTS run_spend_events",
		"ALTER TABLE run_checkpoints ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE run_checkpoints FORCE ROW LEVEL SECURITY",
		"ALTER TABLE run_spend ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE run_spend FORCE ROW LEVEL SECURITY",
		"ALTER TABLE run_spend_events ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE run_spend_events FORCE ROW LEVEL SECURITY",
		"agentorca_tenant_visible(tenant_id)",
	} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("migration 0034 missing %q", want)
		}
	}
}

func TestExecutionStore_Phase2UnscopedFailsClosedWithoutDB(t *testing.T) {
	es := (&Store{}).ExecutionStore()
	ctx := context.Background()

	checks := []struct {
		name string
		err  error
	}{
		{"SaveCheckpoint", func() error { _, err := es.SaveCheckpoint(ctx, execution.Checkpoint{RunID: "r1"}); return err }()},
		{"LoadLatestCheckpoint", func() error { _, err := es.LoadLatestCheckpoint(ctx, "s1"); return err }()},
		{"LoadCheckpointByID", func() error { _, err := es.LoadCheckpointByID(ctx, "c1"); return err }()},
		{"RecordSpend", func() error { _, err := es.RecordSpend(ctx, execution.SpendDelta{RunID: "r1"}, 1); return err }()},
		{"GetSpend", func() error { _, err := es.GetSpend(ctx, "r1"); return err }()},
		{"GetSessionSpend", func() error { _, err := es.GetSessionSpend(ctx, "s1"); return err }()},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, execution.ErrNoTenantScope) || !errors.Is(tc.err, ErrNoTenantScope) {
			t.Errorf("%s unscoped err = %v, want execution.ErrNoTenantScope & postgresql.ErrNoTenantScope", tc.name, tc.err)
		}
	}
}

func TestMaxOpenConnsFromEnv(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want int
	}{
		{name: "unset defaults to 25", val: "", want: DefaultMaxOpenConns},
		{name: "valid custom pool size", val: "45", want: 45},
		{name: "whitespace trimmed", val: " 80 ", want: 80},
		{name: "zero falls back to default", val: "0", want: DefaultMaxOpenConns},
		{name: "negative falls back to default", val: "-5", want: DefaultMaxOpenConns},
		{name: "non-numeric falls back to default", val: "abc", want: DefaultMaxOpenConns},
		{name: "clamps above maxAllowedOpenConns", val: "9999", want: maxAllowedOpenConns},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(MaxOpenConnsEnv, tc.val)
			if got := maxOpenConnsFromEnv(); got != tc.want {
				t.Errorf("maxOpenConnsFromEnv(%q) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}
}
