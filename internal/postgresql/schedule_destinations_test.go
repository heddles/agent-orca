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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestValidateScheduleDestination(t *testing.T) {
	t.Run("defaults kind to slack for channel target", func(t *testing.T) {
		d := ScheduleDestination{App: "orca-bot", ChannelID: "C0ONE"}
		if err := ValidateScheduleDestination(&d); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if d.Kind != scheduleDestKindSlack {
			t.Errorf("Kind = %q, want slack", d.Kind)
		}
	})

	t.Run("accepts DM target with explicit kind", func(t *testing.T) {
		d := ScheduleDestination{Kind: "mattermost", App: "mm-bot", UserID: "u-123", UserName: "Ada"}
		if err := ValidateScheduleDestination(&d); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if d.Kind != "mattermost" {
			t.Errorf("Kind = %q, want mattermost", d.Kind)
		}
	})

	for name, d := range map[string]ScheduleDestination{
		"missing app":            {ChannelID: "C0ONE"},
		"both channel and user":  {App: "orca-bot", ChannelID: "C0ONE", UserID: "U0123ABCD"},
		"neither channel or usr": {App: "orca-bot"},
	} {
		t.Run(name, func(t *testing.T) {
			cp := d
			if err := ValidateScheduleDestination(&cp); err == nil {
				t.Fatalf("expected error for %+v", d)
			}
		})
	}
}

func TestMigration0037Embedded(t *testing.T) {
	raw, err := migrationFiles.ReadFile("migrations/0037_schedule_destinations_chat.sql")
	if err != nil {
		t.Fatalf("migration 0037 missing from embed FS: %v", err)
	}
	sql := string(raw)
	for _, want := range []string{"kind", "user_id", "user_name", "schedule_destinations_target_xor"} {
		if !strings.Contains(sql, want) {
			t.Errorf("migration 0037 missing %q", want)
		}
	}
}

func TestScheduleDestinationsSQLRoundTrip(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &Store{db: db}

	const tenantA = "tnt_01960a10-0000-7000-8000-000000000001"
	ctxA := WithTenant(context.Background(), tenantA)
	now := time.Now().UTC().Truncate(time.Second)

	scopeSQL := regexp.QuoteMeta("SELECT set_config('agentorca.tenant_id', $1, true), set_config('agentorca.platform', $2, true)")

	mock.ExpectBegin()
	mock.ExpectExec(scopeSQL).
		WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO schedule_destinations").
		WithArgs(tenantA, "team-a", "digest", "slack", "orca-bot", "", "", "U0123ABCD", "Ada", "admin").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if err := store.SaveScheduleDestination(ctxA, ScheduleDestination{
		TenantID: tenantA, Namespace: "team-a", Name: "digest",
		App: "orca-bot", UserID: "U0123ABCD", UserName: "Ada", SetBy: "admin",
	}); err != nil {
		t.Fatalf("SaveScheduleDestination DM: %v", err)
	}

	mock.ExpectBegin()
	mock.ExpectExec(scopeSQL).
		WithArgs(tenantA, "").WillReturnResult(sqlmock.NewResult(0, 0))
	rows := sqlmock.NewRows([]string{"tenant_id", "namespace", "name", "kind", "app", "channel_id", "channel_name", "user_id", "user_name", "set_by", "set_at"}).
		AddRow(tenantA, "team-a", "digest", "slack", "orca-bot", "", "", "U0123ABCD", "Ada", "admin", now)
	mock.ExpectQuery("SELECT tenant_id, namespace, name, kind, app, channel_id, channel_name, user_id, user_name, set_by, set_at FROM schedule_destinations").
		WithArgs(tenantA, tenantA, "team-a", "digest").WillReturnRows(rows)
	mock.ExpectCommit()

	got, found, err := store.GetScheduleDestination(ctxA, tenantA, "team-a", "digest")
	if err != nil || !found || got.Kind != scheduleDestKindSlack || got.UserID != "U0123ABCD" || got.UserName != "Ada" || got.ChannelID != "" {
		t.Fatalf("GetScheduleDestination = %+v %v %v", got, found, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
