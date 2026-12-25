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
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestTenantNotificationTargetsSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &Store{db: db}

	const tenantA = "tnt_01960a10-0000-7000-8000-000000000001"
	const tenantB = "tnt_01960a10-0000-7000-8000-000000000002"
	ctxA := WithTenant(context.Background(), tenantA)
	ctxB := WithTenant(context.Background(), tenantB)
	now := time.Now().UTC().Truncate(time.Second)

	// No scope fails immediately without hitting DB.
	if err := store.SaveTenantNotificationTarget(context.Background(), TenantNotificationTarget{
		TenantID: tenantA, Event: NoticeEventApprovals, Mode: NoticeModeOff, SetBy: "ada",
	}); !errors.Is(err, ErrNoTenantScope) {
		t.Fatalf("unscoped save = %v, want ErrNoTenantScope", err)
	}

	// Cross-tenant write rejected by rowTenant before hitting SQL.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantB, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	if err := store.SaveTenantNotificationTarget(ctxB, TenantNotificationTarget{
		TenantID: tenantA, Event: NoticeEventApprovals, Mode: NoticeModeOff, SetBy: "eve",
	}); err == nil {
		t.Fatal("cross-tenant save succeeded, want error")
	}

	// Valid save.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO tenant_notification_targets`)).
		WithArgs(tenantA, NoticeEventApprovals, NoticeModeChat, "slack", "orca-bot", "", "", "U0OWNER", "Owner", "", "ada").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := store.SaveTenantNotificationTarget(ctxA, TenantNotificationTarget{
		TenantID: tenantA, Event: NoticeEventApprovals, Mode: NoticeModeChat,
		ChatKind: "slack", ChatApp: "orca-bot", UserID: "U0OWNER", UserName: "Owner", SetBy: "ada",
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Get found.
	cols := []string{"tenant_id", "event", "mode", "chat_kind", "chat_app", "channel_id", "channel_name", "user_id", "user_name", "channel_ref", "set_by", "set_at"}
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT tenant_id, event, mode`).
		WithArgs(tenantA, tenantA, NoticeEventApprovals).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(tenantA, NoticeEventApprovals, NoticeModeChat, "slack", "orca-bot", "", "", "U0OWNER", "Owner", "", "ada", now))
	mock.ExpectCommit()
	got, found, err := store.GetTenantNotificationTarget(ctxA, tenantA, NoticeEventApprovals)
	if err != nil || !found || got.UserID != "U0OWNER" || got.ChatApp != "orca-bot" {
		t.Fatalf("get = %+v %v %v", got, found, err)
	}

	// Get not found.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT tenant_id, event, mode`).
		WithArgs(tenantA, tenantA, NoticeEventWorkflows).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()
	if _, found, err := store.GetTenantNotificationTarget(ctxA, tenantA, NoticeEventWorkflows); err != nil || found {
		t.Fatalf("get missing = %v %v", found, err)
	}

	// List.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT tenant_id, event, mode`).
		WithArgs(tenantA, tenantA).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(tenantA, NoticeEventApprovals, NoticeModeOff, "", "", "", "", "", "", "", "ada", now))
	mock.ExpectCommit()
	list, err := store.ListTenantNotificationTargets(ctxA, tenantA)
	if err != nil || len(list) != 1 || list[0].Mode != NoticeModeOff {
		t.Fatalf("list = %+v %v", list, err)
	}

	// Delete.
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`DELETE FROM tenant_notification_targets`).
		WithArgs(tenantA, tenantA, NoticeEventApprovals).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if gone, err := store.DeleteTenantNotificationTarget(ctxA, tenantA, NoticeEventApprovals); err != nil || !gone {
		t.Fatalf("delete = %v %v", gone, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
