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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var testNow = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

func TestBoardsMigration_EveryTenantTableForcesRLS(t *testing.T) {
	data, err := migrationFiles.ReadFile("migrations/0035_agent_boards.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := string(data)
	tables := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS (\w+)`).FindAllStringSubmatch(sqlText, -1)
	if len(tables) != 10 {
		t.Fatalf("expected 10 tables, found %d", len(tables))
	}
	for _, m := range tables {
		name := m[1]
		if name == "board_ca_keys" { // cluster-wide, no tenant_id
			continue
		}
		for _, want := range []string{
			"ALTER TABLE " + name + " ENABLE ROW LEVEL SECURITY",
			"ALTER TABLE " + name + " FORCE ROW LEVEL SECURITY",
			"CREATE POLICY tenant_isolation ON " + name,
		} {
			if !strings.Contains(sqlText, want) {
				t.Errorf("0035 missing %q", want)
			}
		}
	}
	if strings.Count(sqlText, "USING (agentorca_tenant_visible(tenant_id))") != 9 ||
		strings.Count(sqlText, "WITH CHECK (agentorca_tenant_visible(tenant_id))") != 9 {
		t.Error("every tenant table needs USING and WITH CHECK on agentorca_tenant_visible(tenant_id)")
	}
}

func TestBoardStore_FailsClosedWithoutScope(t *testing.T) {
	s := &Store{}
	ctx := context.Background()
	if _, err := s.GetBoard(ctx, "b"); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("GetBoard: %v", err)
	}
	if err := s.InsertTenantAuditKey(ctx, BoardKeyRow{Version: 1}); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("InsertTenantAuditKey: %v", err)
	}
	if _, err := s.AppendBoardMessage(ctx, "b", BoardMessage{}, nil); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("AppendBoardMessage: %v", err)
	}
	if _, err := s.ReserveWake(ctx, WakeRequest{}); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("ReserveWake: %v", err)
	}
	if _, err := s.ListBoardsForMember(ctx, "ns", "a", BoardFilter{}); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("ListBoardsForMember: %v", err)
	}
	if _, err := s.MessageKeys(ctx, "b", []string{"m1"}); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("MessageKeys: %v", err)
	}
	if _, err := s.ListReadableArtifacts(ctx, "b", "agent:ns/a"); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("ListReadableArtifacts: %v", err)
	}
	if _, err := s.ArtifactKeys(ctx, "b", "a", 1); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("ArtifactKeys: %v", err)
	}
	if _, _, err := s.InviteBoardMember(ctx, "b", BoardMember{}, "agent:ns/a", nil, nil); !errors.Is(err, ErrNoTenantScope) {
		t.Errorf("InviteBoardMember: %v", err)
	}
}

func TestBoardCAKeys_PlatformOnly(t *testing.T) {
	s := &Store{}
	if err := s.InsertBoardCAKey(WithTenant(context.Background(), tenantA), BoardCAKeyRow{ID: "x"}); !errors.Is(err, ErrPlatformOnly) {
		t.Errorf("tenant scope must not touch CA keys: %v", err)
	}
	if _, err := s.GetBoardCAKey(WithTenant(context.Background(), tenantA), ""); !errors.Is(err, ErrPlatformOnly) {
		t.Errorf("tenant scope must not read CA keys: %v", err)
	}
}

func TestBoardStore_TenantScopeRejectsForeignRow(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	s := &Store{db: db}
	expectScopeBegin(mock)
	mock.ExpectRollback()
	err = s.InsertAgentKEMKey(WithTenant(context.Background(), tenantA), BoardKeyRow{TenantID: tenantB, Namespace: "n", AgentName: "a", Version: 1})
	if err == nil || !strings.Contains(err.Error(), "scoped to") {
		t.Fatalf("a row for another tenant must be rejected, got %v", err)
	}
}

func TestReserveWake_BlockedAtCeilingAndCoalesced(t *testing.T) {
	cols := []string{"id", "tenant_id", "namespace", "name", "topic", "kind", "root_run_id", "workflow_name", "created_by_type", "created_by_id",
		"status", "max_wakes", "wake_count", "budget_max_usd", "spent_usd", "idle_sandbox_ttl_sec", "next_seq", "created_at", "updated_at", "closed_at"}
	wakeCols := []string{"id", "tenant_id", "board_id", "namespace", "agent_name", "trigger_msg_id", "run_id", "status", "reason", "created_at", "completed_at"}
	run := func(t *testing.T, wakeCount int, active string, wantStatus, wantReason string, expectCounter bool) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		s := &Store{db: db}
		expectScopeBegin(mock)
		mock.ExpectQuery(`FROM boards WHERE id = \$1 FOR UPDATE`).WillReturnRows(sqlmock.NewRows(cols).AddRow(
			"b1", tenantA, "ns", "", "topic", "task", "", "", "agent", "ns/a", "open", 3, wakeCount, 0.0, 0.0, 900, 5, testNow, testNow, nil))
		mock.ExpectQuery(`FROM board_members`).WillReturnRows(sqlmock.NewRows([]string{"active_wake_run_id"}).AddRow(active))
		if expectCounter {
			mock.ExpectExec(`UPDATE boards SET wake_count`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(`UPDATE board_members SET active_wake_run_id`).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		mock.ExpectQuery(`INSERT INTO board_wakes`).WillReturnRows(sqlmock.NewRows(wakeCols).AddRow(
			"w1", tenantA, "b1", "ns", "b", "m1", "", wantStatus, wantReason, testNow, nil))
		mock.ExpectCommit()
		w, err := s.ReserveWake(WithTenant(context.Background(), tenantA), WakeRequest{WakeID: "w1", BoardID: "b1", Namespace: "ns", AgentName: "b", TriggerMsgID: "m1"})
		if err != nil {
			t.Fatal(err)
		}
		if w.Status != wantStatus {
			t.Fatalf("status %q want %q", w.Status, wantStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("pending increments counter", func(t *testing.T) { run(t, 1, "", WakePending, "", true) })
	t.Run("ceiling blocks", func(t *testing.T) { run(t, 3, "", WakeBlocked, "maxWakesPerBoard reached", false) })
	t.Run("in flight coalesces", func(t *testing.T) { run(t, 1, "run-9", WakeCoalesced, "wake already in flight", false) })
}

func TestAppendBoardMessage_ClosedBoard(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	s := &Store{db: db}
	expectScopeBegin(mock)
	mock.ExpectQuery(`UPDATE boards SET next_seq`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "status", "seq"}))
	mock.ExpectQuery(`SELECT status FROM boards`).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("closed"))
	mock.ExpectRollback()
	_, err = s.AppendBoardMessage(WithTenant(context.Background(), tenantA), "b1", BoardMessage{MsgID: "m"}, nil)
	if !errors.Is(err, ErrBoardClosed) {
		t.Fatalf("want ErrBoardClosed, got %v", err)
	}
}

func TestListBoards_NamespacesFilter(t *testing.T) {
	cols := []string{"id", "tenant_id", "namespace", "name", "topic", "kind", "root_run_id", "workflow_name", "created_by_type", "created_by_id",
		"status", "max_wakes", "wake_count", "budget_max_usd", "spent_usd", "idle_sandbox_ttl_sec", "next_seq", "created_at", "updated_at", "closed_at"}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	s := &Store{db: db}
	expectScopeBegin(mock)
	mock.ExpectQuery(`FROM boards WHERE true AND tenant_id = \$1 AND namespace IN \(\$2, \$3\) AND status = \$4 ORDER BY updated_at DESC LIMIT \$5`).
		WithArgs(tenantA, "ns-1", "ns-2", BoardOpen, 100).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			"b1", tenantA, "ns-1", "", "topic", "task", "", "", "agent", "ns-1/a", BoardOpen, 20, 0, 0.0, 0.0, 900, 1, testNow, testNow, nil))
	mock.ExpectCommit()

	got, err := s.ListBoards(WithTenant(context.Background(), tenantA), BoardFilter{
		Namespaces: []string{"ns-1", "ns-2"},
		Status:     BoardOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "b1" {
		t.Fatalf("got = %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
