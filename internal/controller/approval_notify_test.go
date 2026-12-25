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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/notify"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
)

func TestWebhookApprovalNotifier(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()

	n := &WebhookApprovalNotifier{
		URL: srv.URL, UIURL: "https://agentorca.example/",
		AllowInsecure: true, AllowPrivate: true,
	}
	a := postgresql.Approval{
		ID: "a1", Namespace: "team-a", RunName: "coder-run", Summary: "/usr/bin/curl wants to reach example.com:443",
		ApproverGroups: []string{"platform"}, ExpiresAt: time.Date(2026, 10, 23, 23, 0, 0, 0, time.UTC),
	}
	if err := n.NotifyApproval(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	text, _ := got["text"].(string)
	for _, want := range []string{"team-a", "coder-run", "example.com:443", "platform", "23:00 UTC", "<https://agentorca.example/?tab=approvals|Review it>"} {
		if !strings.Contains(text, want) {
			t.Errorf("message %q lacks %q", text, want)
		}
	}
	if appr, _ := got["approval"].(map[string]any); appr["id"] != "a1" {
		t.Errorf("approval payload = %v", got["approval"])
	}
}

func TestWebhookApprovalNotifierReportsHTTPErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid_token", http.StatusForbidden)
	}))
	defer srv.Close()
	n := &WebhookApprovalNotifier{URL: srv.URL + "/T0000/B0000/SECRETTOKEN1234", AllowInsecure: true, AllowPrivate: true}
	err := n.NotifyApproval(context.Background(), postgresql.Approval{ExpiresAt: time.Now()})
	if err == nil {
		t.Fatal("a 403 from the webhook was not reported")
	}
	if strings.Contains(err.Error(), "SECRETTOKEN1234") {
		t.Errorf("error leaked webhook token: %v", err)
	}
}

func TestWebhookApprovalNotifierHardening(t *testing.T) {
	// Rejects http:// by default.
	n := &WebhookApprovalNotifier{URL: "http://hooks.example.com/services/T0/B0/SECRET999999"}
	if err := n.NotifyText(context.Background(), "", "ns", "hi"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("http URL err = %v, want https required", err)
	}

	// Rejects loopback / private / metadata addresses via SSRF guard by default,
	// without leaking the webhook token in the error.
	for _, raw := range []string{
		"https://127.0.0.1:4443/services/T0/B0/SECRETLOOPBACK",
		"https://169.254.169.254/latest/meta-data/SECRETMETA",
	} {
		n := &WebhookApprovalNotifier{URL: raw}
		err := n.NotifyText(context.Background(), "", "ns", "hi")
		if err == nil || !strings.Contains(err.Error(), notify.ErrBlockedAddress.Error()) {
			t.Errorf("%s: err = %v, want SSRF block", raw, err)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error leaked token: %v", raw, err)
		}
	}

	// Refuses redirects instead of following them.
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()
	rn := &WebhookApprovalNotifier{URL: redir.URL, AllowInsecure: true, AllowPrivate: true}
	if err := rn.NotifyText(context.Background(), "", "ns", "hi"); err == nil {
		t.Error("redirect succeeded, want refusal")
	}
	if targetHit {
		t.Error("webhook followed a 302 redirect")
	}

	// Masks registered secrets and neutralises Slack mentions/links in payloads.
	const secret = "sk-live-super-secret-value-12345"
	redact.Register(secret)
	defer redact.Forget(secret)

	var got map[string]any
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer sink.Close()

	sn := &WebhookApprovalNotifier{
		URL: sink.URL + "/T0/B0/WEBHOOKSECRET99", UIURL: "https://ui.example.com",
		AllowInsecure: true, AllowPrivate: true,
	}
	a := postgresql.Approval{
		ID:        "a2",
		Namespace: "team-a",
		Summary:   "call @channel <!here> <https://evil.example|click> with " + secret + " and WEBHOOKSECRET99",
		Details:   json.RawMessage(`{"token":"` + secret + `"}`),
		ExpiresAt: time.Date(2026, 10, 23, 23, 0, 0, 0, time.UTC),
	}
	if err := sn.NotifyApproval(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "WEBHOOKSECRET99") {
		t.Errorf("payload leaked secret: %s", raw)
	}
	text, _ := got["text"].(string)
	for _, forbidden := range []string{"@channel", "<!here>", "<https://evil.example|click>"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("text did not neutralise %q: %q", forbidden, text)
		}
	}
	if !strings.Contains(text, "<https://ui.example.com/?tab=approvals|Review it>") {
		t.Errorf("text missing trusted UI link: %q", text)
	}
}

// ── ApprovalDispatcher tests ──────────────────────────────────────────────────

type chatCall struct {
	direct   bool
	tenantID string
	kind     string
	app      string
	target   string // userID for direct, place/channelID for channel
	header   string
	body     string
}

type fakeChatNoticePoster struct {
	calls  []chatCall
	secret string
	fail   error
}

func (f *fakeChatNoticePoster) render(fn func(*redact.Registry) (string, string)) (string, string) {
	reg := &redact.Registry{}
	if f.secret != "" {
		reg.Register(f.secret)
	}
	return fn(reg)
}

func (f *fakeChatNoticePoster) PostToApp(_ context.Context, tenantID, kind, app, place string, render func(*redact.Registry) (string, string)) error {
	h, b := f.render(render)
	f.calls = append(f.calls, chatCall{direct: false, tenantID: tenantID, kind: kind, app: app, target: place, header: h, body: b})
	return f.fail
}

func (f *fakeChatNoticePoster) PostDirectToApp(_ context.Context, tenantID, kind, app, userID string, render func(*redact.Registry) (string, string)) error {
	h, b := f.render(render)
	f.calls = append(f.calls, chatCall{direct: true, tenantID: tenantID, kind: kind, app: app, target: userID, header: h, body: b})
	return f.fail
}

type fakeFallbackNotifier struct {
	approvals []postgresql.Approval
	texts     []string
}

func (f *fakeFallbackNotifier) NotifyApproval(_ context.Context, a postgresql.Approval) error {
	f.approvals = append(f.approvals, a)
	return nil
}

func (f *fakeFallbackNotifier) NotifyText(_ context.Context, _, _, text string) error {
	f.texts = append(f.texts, text)
	return nil
}

type errListReader struct {
	client.Reader
	err error
}

func (e errListReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return e.err
}

func newDispatcherClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func tenantWithNotices(name, tenantID string, namespaces []string, approvals, workflows *agentorcav1alpha1.TenantNoticeTarget) *agentorcav1alpha1.TenantConfig {
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agent-orca-system"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          tenantID,
			AuthMode:          "federated",
			AllowedNamespaces: namespaces,
		},
		Status: agentorcav1alpha1.TenantConfigStatus{TenantID: tenantID},
	}
	if approvals != nil || workflows != nil {
		tc.Spec.Notifications = &agentorcav1alpha1.TenantNotifications{
			Approvals: approvals,
			Workflows: workflows,
		}
	}
	return tc
}

const (
	dispTenantA     = "tnt_01960000-0000-7000-8000-00000000000a"
	dispTenantB     = "tnt_01960000-0000-7000-8000-00000000000b"
	testNoticeApp   = "notice-bot"
	testOwnerUserID = "U0OWNER123"
)

func TestApprovalDispatcherRoutesSlackDMAndChannel(t *testing.T) {
	const botTok = "xoxb-tenant-a-bot-secret"
	tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
		&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: testOwnerUserID}},
		&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, ChannelID: "C0WORKFLOW"}},
	)
	chatPoster := &fakeChatNoticePoster{secret: botTok}
	fb := &fakeFallbackNotifier{}
	d := &ApprovalDispatcher{
		Client:       newDispatcherClient(t, tcA),
		UIURL:        "https://orca.example.com/",
		Fallback:     fb,
		TextFallback: fb,
	}
	d.SetChat(chatPoster)

	// Approval goes as a Slack DM to TenantConfig's userID, ignoring any fake
	// Slack IDs embedded in the approval summary or details.
	a := postgresql.Approval{
		ID:             "appr-1",
		TenantID:       dispTenantA,
		Namespace:      "team-a",
		RunName:        "run-1",
		Summary:        "wants U9ATTACKER C9ATTACKER @channel <!here> " + botTok,
		Details:        json.RawMessage(`{"userID":"U9ATTACKER","channelID":"C9ATTACKER"}`),
		ApproverGroups: []string{"ops-admins"},
		ExpiresAt:      time.Date(2026, 10, 23, 23, 0, 0, 0, time.UTC),
	}
	if err := d.NotifyApproval(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(chatPoster.calls) != 1 || len(fb.approvals) != 0 {
		t.Fatalf("calls = %+v, fallback = %+v", chatPoster.calls, fb.approvals)
	}
	c := chatPoster.calls[0]
	if !c.direct || c.tenantID != dispTenantA || c.kind != "slack" || c.app != testNoticeApp || c.target != testOwnerUserID {
		t.Errorf("unexpected DM call: %+v", c)
	}
	if strings.Contains(c.header, botTok) || strings.Contains(c.header, "@channel") || strings.Contains(c.header, "<!here>") {
		t.Errorf("header leaked secret or mention: %q", c.header)
	}
	for _, want := range []string{"team-a", "run-1", "ops-admins", "<https://orca.example.com/?tab=approvals|Review it>"} {
		if !strings.Contains(c.header, want) {
			t.Errorf("header %q missing %q", c.header, want)
		}
	}

	// Workflow completion goes to TenantConfig's workflows Slack channel; header
	// is the first line and the rest becomes Markdown body, with secrets masked.
	wfText := ":white_check_mark: Workflow team-a/wf-1 finished.\nPR opened with " + botTok + " for @channel"
	if err := d.NotifyText(context.Background(), "", "team-a", wfText); err != nil {
		t.Fatal(err)
	}
	if len(chatPoster.calls) != 2 || len(fb.texts) != 0 {
		t.Fatalf("calls = %+v, fb texts = %+v", chatPoster.calls, fb.texts)
	}
	wc := chatPoster.calls[1]
	if wc.direct || wc.tenantID != dispTenantA || wc.app != testNoticeApp || wc.target != "C0WORKFLOW" {
		t.Errorf("unexpected workflow call: %+v", wc)
	}
	if strings.Contains(wc.header+wc.body, botTok) {
		t.Errorf("workflow notice leaked bot token: header=%q body=%q", wc.header, wc.body)
	}
	if wc.header != ":white_check_mark: Workflow team-a/wf-1 finished." || !strings.Contains(wc.body, "PR opened") {
		t.Errorf("header=%q body=%q", wc.header, wc.body)
	}
}

func TestApprovalDispatcherSecurityIsolation(t *testing.T) {
	ctx := context.Background()
	apprA := postgresql.Approval{ID: "a", TenantID: dispTenantA, Namespace: "team-a", RunName: "r", Summary: "s", ExpiresAt: time.Now()}
	apprB := postgresql.Approval{ID: "b", TenantID: dispTenantB, Namespace: "team-b", RunName: "r", Summary: "s", ExpiresAt: time.Now()}

	t.Run("multi-tenant cluster never sends unconfigured tenant to another tenant or legacy webhook", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-a", UserID: "U0TENANTA1"}},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-a", UserID: "U0TENANTA1"}})
		tcB := tenantWithNotices("tenant-b", dispTenantB, []string{"team-b"}, nil, nil)
		chatPoster := &fakeChatNoticePoster{}
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA, tcB), Chat: chatPoster, Fallback: fb, TextFallback: fb}

		// Tenant B has no notification target configured: must NOT go to Tenant A's
		// Slack app and must NOT go to the un-scoped legacy webhook!
		if err := d.NotifyApproval(ctx, apprB); err != nil {
			t.Fatalf("Tenant B NotifyApproval returned unexpected err: %v", err)
		}
		if err := d.NotifyText(ctx, dispTenantB, "team-b", "wf done"); err != nil {
			t.Fatalf("Tenant B NotifyText returned unexpected err: %v", err)
		}
		if len(chatPoster.calls) != 0 || len(fb.approvals) != 0 || len(fb.texts) != 0 {
			t.Fatalf("Tenant B leaked: chat=%+v fb.approvals=%+v fb.texts=%+v", chatPoster.calls, fb.approvals, fb.texts)
		}

		// Tenant A still routes cleanly to Tenant A's DM.
		if err := d.NotifyApproval(ctx, apprA); err != nil {
			t.Fatalf("Tenant A NotifyApproval: %v", err)
		}
		if len(chatPoster.calls) != 1 || chatPoster.calls[0].tenantID != dispTenantA || chatPoster.calls[0].target != "U0TENANTA1" {
			t.Fatalf("Tenant A calls = %+v", chatPoster.calls)
		}
	})

	t.Run("shared namespace without tenantID is rejected and never guesses", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"shared"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-a", UserID: "U0TENANTA1"}}, nil)
		tcB := tenantWithNotices("tenant-b", dispTenantB, []string{"shared"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-b", UserID: "U0TENANTB1"}}, nil)
		chatPoster := &fakeChatNoticePoster{}
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA, tcB), Chat: chatPoster, Fallback: fb, TextFallback: fb}

		ambig := postgresql.Approval{ID: "x", Namespace: "shared", RunName: "r", Summary: "s", ExpiresAt: time.Now()}
		if err := d.NotifyApproval(ctx, ambig); err == nil || !strings.Contains(err.Error(), "shared by 2 tenants") {
			t.Fatalf("err = %v, want shared namespace error", err)
		}
		if len(chatPoster.calls) != 0 || len(fb.approvals) != 0 {
			t.Fatalf("ambiguous notice leaked: chat=%+v fb=%+v", chatPoster.calls, fb.approvals)
		}
	})

	t.Run("cross-tenant tenantID and namespace mismatch is rejected", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "orca-a", UserID: "U0TENANTA1"}}, nil)
		chatPoster := &fakeChatNoticePoster{}
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA), Chat: chatPoster, Fallback: fb, TextFallback: fb}

		mismatch := postgresql.Approval{ID: "m", TenantID: dispTenantA, Namespace: "team-b", RunName: "r", Summary: "s", ExpiresAt: time.Now()}
		if err := d.NotifyApproval(ctx, mismatch); err == nil || !strings.Contains(err.Error(), "does not belong to tenant") {
			t.Fatalf("err = %v, want namespace mismatch error", err)
		}
		if len(chatPoster.calls) != 0 || len(fb.approvals) != 0 {
			t.Fatalf("mismatched notice leaked")
		}
	})
}

func TestApprovalDispatcherLegacyFallback(t *testing.T) {
	ctx := context.Background()
	apprA := postgresql.Approval{ID: "a", TenantID: dispTenantA, Namespace: "team-a", RunName: "r", Summary: "s", ExpiresAt: time.Now()}

	t.Run("configured tenant failure never falls back to legacy webhook", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: testOwnerUserID}}, nil)
		chatPoster := &fakeChatNoticePoster{fail: errors.New("slack 500")}
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA), Chat: chatPoster, Fallback: fb, TextFallback: fb}
		if err := d.NotifyApproval(ctx, apprA); err == nil {
			t.Fatal("expected Slack error")
		}
		if len(fb.approvals) != 0 {
			t.Errorf("failed tenant Slack notice fell back to legacy webhook: %+v", fb.approvals)
		}
	})

	t.Run("configured tenant with nil Chat returns error and never falls back", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
			&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: testOwnerUserID}}, nil)
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA), Fallback: fb, TextFallback: fb}
		if err := d.NotifyApproval(ctx, apprA); err == nil || !strings.Contains(err.Error(), "chat apps are not available") {
			t.Fatalf("err = %v, want chat apps unavailable", err)
		}
		if len(fb.approvals) != 0 {
			t.Errorf("fell back to webhook when Chat was nil")
		}
	})

	t.Run("K8s list error never falls back to legacy webhook", func(t *testing.T) {
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: errListReader{err: errors.New("apiserver down")}, Fallback: fb, TextFallback: fb}
		if err := d.NotifyApproval(ctx, apprA); err == nil {
			t.Fatal("expected list error")
		}
		if len(fb.approvals) != 0 {
			t.Error("list error fell back to legacy webhook")
		}
	})

	t.Run("single-tenant cluster without spec.notifications uses legacy webhook fallback", func(t *testing.T) {
		tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"}, nil, nil)
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t, tcA), Fallback: fb, TextFallback: fb}

		if err := d.NotifyApproval(ctx, apprA); err != nil {
			t.Fatal(err)
		}
		if err := d.NotifyText(ctx, dispTenantA, "team-a", "wf done"); err != nil {
			t.Fatal(err)
		}
		if len(fb.approvals) != 1 || len(fb.texts) != 1 {
			t.Fatalf("single-tenant fallback not called: approvals=%d texts=%d", len(fb.approvals), len(fb.texts))
		}
	})

	t.Run("zero-tenant cluster uses legacy webhook fallback", func(t *testing.T) {
		fb := &fakeFallbackNotifier{}
		d := &ApprovalDispatcher{Client: newDispatcherClient(t), Fallback: fb, TextFallback: fb}
		if err := d.NotifyApproval(ctx, apprA); err != nil {
			t.Fatal(err)
		}
		if len(fb.approvals) != 1 {
			t.Fatalf("zero-tenant fallback not called")
		}
	})
}
