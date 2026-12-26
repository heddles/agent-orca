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
	"testing"
)

func TestTenantNotificationTargetsAgainstPostgres(t *testing.T) {
	s, _ := appStore(t)
	ctx := context.Background()
	a, b, plat := WithTenant(ctx, tenantA), WithTenant(ctx, tenantB), WithPlatform(ctx)

	row := TenantNotificationTarget{
		TenantID: tenantA, Event: NoticeEventApprovals, Mode: NoticeModeChat,
		ChatKind: "slack", ChatApp: "orca-bot", UserID: "U0OWNER", UserName: "Owner", SetBy: "ada",
	}
	if err := s.SaveTenantNotificationTarget(a, row); err != nil {
		t.Fatal(err)
	}
	row.UserID, row.UserName = "", ""
	row.ChannelID, row.ChannelName, row.SetBy = "C0OPS", "#ops", "editor"
	if err := s.SaveTenantNotificationTarget(a, row); err != nil {
		t.Fatal(err)
	}
	for who, c := range map[string]context.Context{"owner": a, "platform": plat} {
		got, found, err := s.GetTenantNotificationTarget(c, tenantA, NoticeEventApprovals)
		if err != nil || !found || got.ChannelID != "C0OPS" || got.SetBy != "editor" || got.SetAt.IsZero() {
			t.Fatalf("%s: %+v %v %v", who, got, found, err)
		}
	}
	// Another tenant sees, writes, and deletes nothing.
	if _, found, err := s.GetTenantNotificationTarget(b, tenantA, NoticeEventApprovals); err != nil || found {
		t.Errorf("tenant B read it: %v %v", found, err)
	}
	if list, err := s.ListTenantNotificationTargets(b, tenantA); err != nil || len(list) != 0 {
		t.Errorf("tenant B listed %v %v", list, err)
	}
	if err := s.SaveTenantNotificationTarget(b, row); err == nil {
		t.Error("tenant B saved a row of tenant A")
	}
	if gone, err := s.DeleteTenantNotificationTarget(b, tenantA, NoticeEventApprovals); err != nil || gone {
		t.Errorf("tenant B removed it: %v %v", gone, err)
	}
	// CHECK constraint rejects invalid rows (e.g., chat mode with both user and channel).
	bad := TenantNotificationTarget{
		TenantID: tenantA, Event: NoticeEventWorkflows, Mode: NoticeModeChat,
		ChatKind: "slack", ChatApp: "orca-bot", ChannelID: "C0OPS", UserID: "U0OWNER", SetBy: "ada",
	}
	if err := s.SaveTenantNotificationTarget(a, bad); err == nil {
		t.Error("expected CHECK constraint to reject chat row with both channel_id and user_id")
	}
	// Delete by owner removes the row.
	if gone, err := s.DeleteTenantNotificationTarget(a, tenantA, NoticeEventApprovals); err != nil || !gone {
		t.Fatalf("delete = %v %v", gone, err)
	}
	if list, err := s.ListTenantNotificationTargets(a, tenantA); err != nil || len(list) != 0 {
		t.Errorf("after delete list = %v %v", list, err)
	}
}
