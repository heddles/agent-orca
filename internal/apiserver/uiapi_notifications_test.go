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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/inbound/chat"
	inboundslack "github.com/heddles/agent-orca/internal/inbound/slack"
	"github.com/heddles/agent-orca/internal/notify"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

type memNotificationTargets struct {
	mu   sync.Mutex
	rows map[string]postgresql.TenantNotificationTarget
	fail error
}

func (m *memNotificationTargets) key(tenantID, event string) string { return tenantID + "/" + event }

func (m *memNotificationTargets) SaveTenantNotificationTarget(_ context.Context, t postgresql.TenantNotificationTarget) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	t.SetAt = time.Now().UTC()
	m.rows[m.key(t.TenantID, t.Event)] = t
	return nil
}

func (m *memNotificationTargets) ListTenantNotificationTargets(_ context.Context, tenantID string) ([]postgresql.TenantNotificationTarget, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var out []postgresql.TenantNotificationTarget
	for _, r := range m.rows {
		if tenantID == "" || r.TenantID == tenantID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memNotificationTargets) DeleteTenantNotificationTarget(_ context.Context, tenantID, event string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return false, m.fail
	}
	k := m.key(tenantID, event)
	_, ok := m.rows[k]
	delete(m.rows, k)
	return ok, nil
}

// posterOnlyAdapter supports proactive channel posting (Poster) but NOT DMs (DirectOpener).
type posterOnlyAdapter struct{ chatxAdapter }

func (posterOnlyAdapter) Kind() string { return "posteronly" }
func (posterOnlyAdapter) Capabilities() inbound.Capabilities {
	return inbound.Capabilities{Modes: []inbound.Mode{inbound.ModeMention, inbound.ModeDirect}}
}
func (posterOnlyAdapter) Post(context.Context, inbound.Connection, string, string, string) error {
	return nil
}

type fakeNoticeDelivery struct {
	legacyConfigured bool
	legacySent       []string
	legacyErr        error
	channelSent      []string
	channelErr       error
}

func (f *fakeNoticeDelivery) LegacyWebhookConfigured() bool { return f.legacyConfigured }
func (f *fakeNoticeDelivery) SendChannelNotice(_ context.Context, _ *agentorcav1alpha1.TenantConfig, ch string, n notify.Notice) error {
	f.channelSent = append(f.channelSent, ch+":"+n.Event)
	return f.channelErr
}
func (f *fakeNoticeDelivery) SendLegacyTestNotice(_ context.Context, _, _, text string) error {
	f.legacySent = append(f.legacySent, text)
	return f.legacyErr
}

type slackCall struct {
	method string
	body   map[string]any
}

func newWriteFixtureWithTCs(t *testing.T, extraTCs ...*agentorcav1alpha1.TenantConfig) (*writeFixture, *memNotificationTargets, *fakeNoticeDelivery, *[]slackCall, *string) {
	t.Helper()
	var slackCalls []slackCall
	var slackOpenErr string
	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		slackCalls = append(slackCalls, slackCall{method: method, body: body})
		w.Header().Set("Content-Type", "application/json")
		if method == "conversations.open" {
			if slackOpenErr != "" {
				_, _ = w.Write([]byte(`{"ok":false,"error":"` + slackOpenErr + `"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"D0TESTDM"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(slackSrv.Close)

	tcA := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Namespace: "operator"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          isoA,
			AuthMode:          "issued",
			AllowedNamespaces: []string{sharedNS},
			Notifications: &agentorcav1alpha1.TenantNotifications{
				Channels: []agentorcav1alpha1.NotificationChannel{{
					Name: "ops-webhook", Type: agentorcav1alpha1.NotificationChannelWebhook,
					SecretRef: agentorcav1alpha1.NotificationSecretRef{Name: "ops-secret"},
				}},
				Approvals: &agentorcav1alpha1.TenantNoticeTarget{
					Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-bot", ChannelID: "C0GITOPS"},
				},
			},
		},
	}
	f := newWriteFixture(t, tcA)
	for _, tc := range extraTCs {
		if err := f.c.Create(context.Background(), tc); err != nil {
			t.Fatal(err)
		}
	}
	store := &memNotificationTargets{rows: map[string]postgresql.TenantNotificationTarget{}}
	f.s.notificationTargets = store
	delivery := &fakeNoticeDelivery{legacyConfigured: true}
	f.s.SetNotificationDelivery(delivery, "https://orca.example.com")

	reg := inbound.NewRegistry()
	reg.Register(&inboundslack.Adapter{
		APIBase: slackSrv.URL,
		Client:  &chat.Client{AllowPrivate: true, Wait: func(context.Context, time.Duration) error { return nil }},
		Pause:   func(context.Context, time.Duration) error { return nil },
	})
	reg.Register(&posterOnlyAdapter{})
	f.s.inboundPipe = &inbound.Pipeline{
		Registry: reg,
		Store: appsStore{apps: []postgresql.InboundConnection{
			{ID: "app_slack_a", TenantID: isoA, Kind: "slack", Name: "orca-bot", Enabled: true, SecretRef: "sec-a", Config: []byte(`{"people":[{"id":"U0OWNER","name":"Owner"}]}`)},
			{ID: "app_post_a", TenantID: isoA, Kind: "posteronly", Name: "post-only", Enabled: true, Config: []byte(`{}`)},
			{ID: "app_slack_b", TenantID: isoB, Kind: "slack", Name: "tenant-b-bot", Enabled: true, SecretRef: "sec-b", Config: []byte(`{}`)},
		}},
		Secrets: func(_ context.Context, _, _ string) (map[string][]byte, error) {
			return map[string][]byte{
				inboundslack.KeyBotToken:      []byte("xoxb-secret-token-value-123456"),
				inboundslack.KeySigningSecret: []byte("sig-secret-value-123456"),
			}, nil
		},
	}
	return f, store, delivery, &slackCalls, &slackOpenErr
}

func notifReq(f *writeFixture, id *TenantIdentity, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rec, asTenant(httptest.NewRequest(method, path, strings.NewReader(body)), id))
	return rec
}

func TestChatAppsExposeCanPostAndCanDirect(t *testing.T) {
	f := newAppFixture(t)
	f.s.inboundPipe.Registry.Register(&inboundslack.Adapter{})
	f.s.inboundPipe.Registry.Register(&posterOnlyAdapter{})

	// Original chatx stub supports neither Poster nor DirectOpener.
	if f.app.CanPost || f.app.CanDirect {
		t.Fatalf("stub chat app should have canPost=false, canDirect=false; got %+v", f.app)
	}

	// Create a Slack shared app -> canPost=true, canDirect=true.
	rec := f.api(idFor(tenancy.RoleAdmin, isoA), http.MethodPost, "/api/chat-apps", `{"name":"SlackHome","kind":"slack"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create slack app = %d %s", rec.Code, rec.Body)
	}
	created := evalDecode[chatAppView](t, rec)
	if !created.CanPost || !created.CanDirect || !created.CanListPlaces {
		t.Fatalf("slack create view = canPost:%v canDirect:%v canListPlaces:%v", created.CanPost, created.CanDirect, created.CanListPlaces)
	}

	// Create a poster-only shared app -> canPost=true, canDirect=false.
	rec2 := f.api(idFor(tenancy.RoleAdmin, isoA), http.MethodPost, "/api/chat-apps", `{"name":"PostOnly","kind":"posteronly"}`)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("create posteronly app = %d %s", rec2.Code, rec2.Body)
	}
	created2 := evalDecode[chatAppView](t, rec2)
	if !created2.CanPost || created2.CanDirect {
		t.Fatalf("posteronly create view = canPost:%v canDirect:%v, want true/false", created2.CanPost, created2.CanDirect)
	}

	// GET /api/chat-apps returns matching flags.
	list := evalDecode[[]chatAppView](t, f.api(idFor(tenancy.RoleViewer, isoA), http.MethodGet, "/api/chat-apps", ""))
	byName := map[string]chatAppView{}
	for _, a := range list {
		byName[a.Name] = a
	}
	if !byName["SlackHome"].CanPost || !byName["SlackHome"].CanDirect {
		t.Errorf("GET SlackHome = %+v", byName["SlackHome"])
	}
	if !byName["PostOnly"].CanPost || byName["PostOnly"].CanDirect {
		t.Errorf("GET PostOnly = %+v", byName["PostOnly"])
	}
	if byName["Home"].CanPost || byName["Home"].CanDirect {
		t.Errorf("GET Home = %+v", byName["Home"])
	}
}

func TestNotificationTargetsRBAC(t *testing.T) {
	f, store, _, _, _ := newWriteFixtureWithTCs(t)
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/api/notifications/targets", ""},
		{http.MethodPut, "/api/notifications/targets", `{"event":"approvals","mode":"off"}`},
		{http.MethodPut, "/api/notifications/targets/approvals", `{"mode":"off"}`},
		{http.MethodDelete, "/api/notifications/targets?event=approvals", ""},
		{http.MethodDelete, "/api/notifications/targets/approvals", ""},
		{http.MethodPost, "/api/notifications/targets/test", `{"event":"approvals"}`},
	}
	for _, role := range []tenancy.Role{tenancy.RoleViewer, tenancy.RoleRunner, tenancy.RoleBuilder} {
		for _, ep := range endpoints {
			rec := notifReq(f, f.as(role), ep.method, ep.path, ep.body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s %s = %d %s, want 403", role, ep.method, ep.path, rec.Code, rec.Body)
			}
		}
	}
	if len(store.rows) != 0 {
		t.Fatalf("non-admin mutated store: %+v", store.rows)
	}
}

func TestNotificationTargetsCRUDPrecedenceAndAudit(t *testing.T) {
	f, store, _, _, _ := newWriteFixtureWithTCs(t)
	admin := f.as(tenancy.RoleAdmin)

	// 1. Initial GET: approvals comes from Git, workflows falls back to legacy webhook (single-tenant).
	rec := notifReq(f, admin, http.MethodGet, "/api/notifications/targets", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	view := evalDecode[notificationTargetsView](t, rec)
	if view.Approvals.ActiveSource != noticeSourceGit || view.Approvals.Git == nil || view.Approvals.Git.Chat.ChannelID != "C0GITOPS" {
		t.Fatalf("approvals initial = %+v", view.Approvals)
	}
	if view.Workflows.ActiveSource != noticeSourceLegacyWebhook || !view.LegacyWebhookActive {
		t.Fatalf("workflows initial = %+v (legacyActive=%v)", view.Workflows, view.LegacyWebhookActive)
	}
	if len(view.Channels) != 1 || view.Channels[0].Name != "ops-webhook" {
		t.Fatalf("channels = %+v", view.Channels)
	}

	// 2. PUT DM override for approvals -> activeSource becomes "override", audited.
	putBody := `{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","userID":"U0OWNER","userName":"Owner"}}`
	rec = notifReq(f, admin, http.MethodPut, "/api/notifications/targets", putBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT DM = %d %s", rec.Code, rec.Body)
	}
	view = evalDecode[notificationTargetsView](t, rec)
	if view.Approvals.ActiveSource != noticeSourceOverride || view.Approvals.Override == nil || view.Approvals.Override.Chat.UserID != "U0OWNER" {
		t.Fatalf("after PUT DM = %+v", view.Approvals)
	}
	if view.Approvals.Git == nil || view.Approvals.Git.Chat.ChannelID != "C0GITOPS" {
		t.Fatalf("Git target should remain visible under override: %+v", view.Approvals)
	}

	// 3. PUT channel override for workflows (TenantConfig notification channel).
	rec = notifReq(f, admin, http.MethodPut, "/api/notifications/targets/workflows", `{"mode":"channel","channel":"ops-webhook"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT channel = %d %s", rec.Code, rec.Body)
	}
	view = evalDecode[notificationTargetsView](t, rec)
	if view.Workflows.ActiveSource != noticeSourceOverride || view.Workflows.Effective.Channel != "ops-webhook" {
		t.Fatalf("after PUT channel = %+v", view.Workflows)
	}

	// 4. PUT "off" override for workflows suppresses legacy webhook.
	rec = notifReq(f, admin, http.MethodPut, "/api/notifications/targets/workflows", `{"mode":"off"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT off = %d %s", rec.Code, rec.Body)
	}
	view = evalDecode[notificationTargetsView](t, rec)
	if view.Workflows.ActiveSource != noticeSourceOverride || view.Workflows.Effective.Mode != postgresql.NoticeModeOff {
		t.Fatalf("after PUT off = %+v", view.Workflows)
	}

	// 5. DB read failure surfaces problem on GET.
	store.fail = errors.New("pg down")
	rec = notifReq(f, admin, http.MethodGet, "/api/notifications/targets", "")
	view = evalDecode[notificationTargetsView](t, rec)
	if view.Approvals.Problem == "" {
		t.Errorf("expected read problem on DB error, got %+v", view.Approvals)
	}
	store.fail = nil

	// 6. DELETE resets approvals back to Git and writes delete audit event.
	rec = notifReq(f, admin, http.MethodDelete, "/api/notifications/targets/approvals", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	view = evalDecode[notificationTargetsView](t, rec)
	if view.Approvals.ActiveSource != noticeSourceGit || view.Approvals.Override != nil {
		t.Fatalf("after DELETE = %+v", view.Approvals)
	}

	// Verify audit trail: 3 updates + 1 delete = 4 events.
	if len(f.audit.events) != 4 {
		t.Fatalf("audit events = %d, want 4: %+v", len(f.audit.events), f.audit.events)
	}
	if f.audit.events[0].Action != postgresql.AuditUpdate || f.audit.events[3].Action != postgresql.AuditDelete {
		t.Errorf("unexpected audit actions: %+v", f.audit.events)
	}
}

func TestNotificationTargetsValidationAndTenantIsolation(t *testing.T) {
	tcB := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "operator"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          isoB,
			AuthMode:          "issued",
			AllowedNamespaces: []string{"team-b"},
			Notifications: &agentorcav1alpha1.TenantNotifications{
				Channels: []agentorcav1alpha1.NotificationChannel{{
					Name: "beta-secret-chan", Type: agentorcav1alpha1.NotificationChannelWebhook,
					SecretRef: agentorcav1alpha1.NotificationSecretRef{Name: "beta-sec"},
				}},
			},
		},
	}
	f, store, _, _, _ := newWriteFixtureWithTCs(t, tcB)
	adminA := f.as(tenancy.RoleAdmin)
	adminB := idFor(tenancy.RoleAdmin, isoB)

	// Multi-tenant cluster disables legacy webhook fallback.
	rec := notifReq(f, adminA, http.MethodGet, "/api/notifications/targets", "")
	viewA := evalDecode[notificationTargetsView](t, rec)
	if viewA.LegacyWebhookActive || !viewA.LegacyWebhookConfigured {
		t.Fatalf("multi-tenant legacy flags wrong: active=%v configured=%v", viewA.LegacyWebhookActive, viewA.LegacyWebhookConfigured)
	}
	if strings.Contains(rec.Body.String(), "beta-secret-chan") || strings.Contains(rec.Body.String(), "ops-secret") {
		t.Fatalf("GET leaked another tenant channel or secret name: %s", rec.Body)
	}

	// Tenant A saves an override; Tenant B must not see or delete it.
	if rec := notifReq(f, adminA, http.MethodPut, "/api/notifications/targets/approvals", `{"mode":"off"}`); rec.Code != http.StatusOK {
		t.Fatalf("tenant A PUT = %d %s", rec.Code, rec.Body)
	}
	viewB := evalDecode[notificationTargetsView](t, notifReq(f, adminB, http.MethodGet, "/api/notifications/targets", ""))
	if viewB.Approvals.Override != nil {
		t.Fatalf("tenant B saw tenant A override: %+v", viewB.Approvals)
	}
	if rec := notifReq(f, adminB, http.MethodDelete, "/api/notifications/targets/approvals", ""); rec.Code != http.StatusOK {
		t.Fatalf("tenant B DELETE = %d", rec.Code)
	}
	if _, ok := store.rows[store.key(isoA, postgresql.NoticeEventApprovals)]; !ok {
		t.Fatal("tenant B deleted tenant A override")
	}

	// Invalid payloads and cross-tenant references rejected.
	cases := map[string]struct {
		body string
		code int
		says string
	}{
		"invalid event":           {`{"event":"other","mode":"off"}`, http.StatusBadRequest, "approvals"},
		"invalid mode":            {`{"event":"approvals","mode":"sms"}`, http.StatusBadRequest, "mode"},
		"both user and channel":   {`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","channelID":"C0123","userID":"U0123"}}`, http.StatusBadRequest, "exactly one"},
		"bad slack user id":       {`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","userID":"C0123"}}`, http.StatusBadRequest, "member id"},
		"bad slack channel id":    {`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","channelID":"#ops"}}`, http.StatusBadRequest, "channel id"},
		"dm on poster-only app":   {`{"event":"approvals","mode":"chat","chat":{"kind":"posteronly","app":"post-only","userID":"U0123"}}`, http.StatusUnprocessableEntity, "direct messages"},
		"other tenant chat app":   {`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"tenant-b-bot","channelID":"C0123"}}`, http.StatusUnprocessableEntity, "no shared"},
		"other tenant channel":    {`{"event":"approvals","mode":"channel","channel":"beta-secret-chan"}`, http.StatusUnprocessableEntity, "no notification channel"},
		"unknown json field":      {`{"event":"approvals","mode":"off","extra":true}`, http.StatusBadRequest, "JSON"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := notifReq(f, adminA, http.MethodPut, "/api/notifications/targets", tc.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("%s: got %d %s, want %d containing %q", name, rec.Code, rec.Body, tc.code, tc.says)
			}
		})
	}
}

func TestNotificationTargetTestSendAndAudit(t *testing.T) {
	f, _, delivery, slackCalls, slackOpenErr := newWriteFixtureWithTCs(t)
	admin := f.as(tenancy.RoleAdmin)

	// 1. Test DM send goes through internal/inbound/slack (conversations.open -> chat.postMessage).
	rec := notifReq(f, admin, http.MethodPost, "/api/notifications/targets/test",
		`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","userID":"U0OWNER"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("test DM = %d %s", rec.Code, rec.Body)
	}
	res := evalDecode[testNotificationResult](t, rec)
	if !res.OK {
		t.Fatalf("test DM not ok: %+v", res)
	}
	if len(*slackCalls) != 2 || (*slackCalls)[0].method != "conversations.open" || (*slackCalls)[1].method != "chat.postMessage" {
		t.Fatalf("slack calls = %+v", *slackCalls)
	}
	if (*slackCalls)[1].body["channel"] != "D0TESTDM" {
		t.Errorf("posted to channel %v, want D0TESTDM", (*slackCalls)[1].body["channel"])
	}

	// 2. Test Slack missing_scope returns ok=false with actionable help and never leaks bot token.
	*slackOpenErr = "missing_scope"
	rec = notifReq(f, admin, http.MethodPost, "/api/notifications/targets/test",
		`{"event":"approvals","mode":"chat","chat":{"kind":"slack","app":"orca-bot","userID":"U0OWNER"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("test missing_scope = %d %s", rec.Code, rec.Body)
	}
	res = evalDecode[testNotificationResult](t, rec)
	if res.OK || !strings.Contains(res.Error, "im:write") || strings.Contains(res.Error, "xoxb-") {
		t.Fatalf("missing_scope result = %+v", res)
	}
	*slackOpenErr = ""

	// 3. Test TenantConfig notification channel.
	rec = notifReq(f, admin, http.MethodPost, "/api/notifications/targets/test",
		`{"event":"workflows","mode":"channel","channel":"ops-webhook"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("test channel = %d %s", rec.Code, rec.Body)
	}
	res = evalDecode[testNotificationResult](t, rec)
	if !res.OK || len(delivery.channelSent) != 1 || delivery.channelSent[0] != "ops-webhook:workflows" {
		t.Fatalf("channel test = %+v sent=%v", res, delivery.channelSent)
	}

	// 4. Test active effective legacy webhook (omit mode for workflows).
	rec = notifReq(f, admin, http.MethodPost, "/api/notifications/targets/test", `{"event":"workflows"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("test legacy = %d %s", rec.Code, rec.Body)
	}
	res = evalDecode[testNotificationResult](t, rec)
	if !res.OK || len(delivery.legacySent) != 1 {
		t.Fatalf("legacy test = %+v sent=%v", res, delivery.legacySent)
	}

	// 5. Mode off rejected with 400.
	if rec := notifReq(f, admin, http.MethodPost, "/api/notifications/targets/test", `{"event":"approvals","mode":"off"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("test off = %d, want 400", rec.Code)
	}

	// Verify all 4 test sends were audited.
	if len(f.audit.events) != 4 {
		t.Fatalf("audit events = %d, want 4: %+v", len(f.audit.events), f.audit.events)
	}
	for _, ev := range f.audit.events {
		if ev.Action != postgresql.AuditRequest || ev.Kind != kindNotificationTarget {
			t.Errorf("unexpected audit event: %+v", ev)
		}
	}
}
