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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/notify"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
)

type overrideChatCall struct {
	tenantID string
	kind     string
	app      string
	target   string
	direct   bool
}

type overrideChatRecorder struct {
	calls []overrideChatCall
}

func (r *overrideChatRecorder) PostToApp(_ context.Context, tenantID, kind, app, place string, render func(*redact.Registry) (string, string)) error {
	_, _ = render(nil)
	r.calls = append(r.calls, overrideChatCall{tenantID: tenantID, kind: kind, app: app, target: place, direct: false})
	return nil
}

func (r *overrideChatRecorder) PostDirectToApp(_ context.Context, tenantID, kind, app, userID string, render func(*redact.Registry) (string, string)) error {
	_, _ = render(nil)
	r.calls = append(r.calls, overrideChatCall{tenantID: tenantID, kind: kind, app: app, target: userID, direct: true})
	return nil
}

type fakeTargetStore struct {
	mu   sync.Mutex
	rows map[string]postgresql.TenantNotificationTarget
	err  error
}

func (f *fakeTargetStore) key(tenantID, event string) string { return tenantID + "/" + event }

func (f *fakeTargetStore) GetTenantNotificationTarget(_ context.Context, tenantID, event string) (postgresql.TenantNotificationTarget, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return postgresql.TenantNotificationTarget{}, false, f.err
	}
	row, ok := f.rows[f.key(tenantID, event)]
	return row, ok, nil
}

type stubFallback struct {
	approvals int
	texts     int
}

func (s *stubFallback) NotifyApproval(context.Context, postgresql.Approval) error {
	s.approvals++
	return nil
}

func (s *stubFallback) NotifyText(context.Context, string, string, string) error {
	s.texts++
	return nil
}

func TestApprovalDispatcherPrecedence(t *testing.T) {
	const tenantA = "tnt_01960a10-0000-7000-8000-000000000001"
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	var channelHits int
	channelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		channelHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer channelSrv.Close()

	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Namespace: "operator"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          tenantA,
			AuthMode:          "issued",
			AllowedNamespaces: []string{"team-a"},
			Notifications: &agentorcav1alpha1.TenantNotifications{
				Channels: []agentorcav1alpha1.NotificationChannel{{
					Name: "ops-webhook", Type: agentorcav1alpha1.NotificationChannelWebhook,
					SecretRef:             agentorcav1alpha1.NotificationSecretRef{Name: "ops-hook-sec"},
					Insecure:              true,
					AllowPrivateAddresses: true,
				}},
				Approvals: &agentorcav1alpha1.TenantNoticeTarget{
					Slack: &agentorcav1alpha1.SlackNoticeTarget{App: "git-bot", ChannelID: "C0GITAPP"},
				},
			},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hook-sec", Namespace: "operator"},
		Data:       map[string][]byte{"url": []byte(channelSrv.URL), "signingKey": []byte("test-signing-key-value-1234")},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc, sec).Build()
	chat := &overrideChatRecorder{}
	targets := &fakeTargetStore{rows: map[string]postgresql.TenantNotificationTarget{}}
	fallback := &stubFallback{}
	disp := &ApprovalDispatcher{
		Client:       c,
		Targets:      targets,
		Notifier:     &notify.Sender{Attempts: 1},
		Chat:         chat,
		UIURL:        "https://orca.example.com",
		Fallback:     fallback,
		TextFallback: fallback,
	}

	approval := postgresql.Approval{
		ID: "apr-1", TenantID: tenantA, Namespace: "team-a", RunName: "run-1",
		Summary: "allow example.com", ExpiresAt: time.Now().Add(10 * time.Minute),
	}

	// 1. No DB override -> TenantConfig wins for approvals; legacy webhook wins for workflows (single-tenant).
	if err := disp.NotifyApproval(context.Background(), approval); err != nil {
		t.Fatalf("git approval: %v", err)
	}
	if len(chat.calls) != 1 || chat.calls[0].app != "git-bot" || chat.calls[0].target != "C0GITAPP" || chat.calls[0].direct {
		t.Fatalf("expected git-bot/C0GITAPP, got %+v", chat.calls)
	}
	if err := disp.NotifyText(context.Background(), tenantA, "team-a", "wf done"); err != nil {
		t.Fatalf("legacy workflow: %v", err)
	}
	if fallback.texts != 1 {
		t.Fatalf("expected legacy fallback for unconfigured workflows, got %d", fallback.texts)
	}

	// 2. DB override (chat DM) overrides TenantConfig.
	targets.rows[targets.key(tenantA, postgresql.NoticeEventApprovals)] = postgresql.TenantNotificationTarget{
		TenantID: tenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeChat,
		ChatKind: "slack", ChatApp: "ui-bot", UserID: "U0OWNER",
	}
	if err := disp.NotifyApproval(context.Background(), approval); err != nil {
		t.Fatalf("override DM approval: %v", err)
	}
	if len(chat.calls) != 2 || !chat.calls[1].direct || chat.calls[1].app != "ui-bot" || chat.calls[1].target != "U0OWNER" {
		t.Fatalf("expected ui-bot DM U0OWNER, got %+v", chat.calls)
	}

	// 3. DB override (chat D... conversation ID) uses PostToApp cleanly.
	targets.rows[targets.key(tenantA, postgresql.NoticeEventApprovals)] = postgresql.TenantNotificationTarget{
		TenantID: tenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeChat,
		ChatKind: "slack", ChatApp: "ui-bot", ChannelID: "D0EXISTING",
	}
	if err := disp.NotifyApproval(context.Background(), approval); err != nil {
		t.Fatalf("override D-channel approval: %v", err)
	}
	if len(chat.calls) != 3 || chat.calls[2].direct || chat.calls[2].target != "D0EXISTING" {
		t.Fatalf("expected PostToApp D0EXISTING, got %+v", chat.calls)
	}

	// 4. DB override (TenantConfig notification channel) delivers via notify.Sender.
	targets.rows[targets.key(tenantA, postgresql.NoticeEventApprovals)] = postgresql.TenantNotificationTarget{
		TenantID: tenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeChannel,
		ChannelRef: "ops-webhook",
	}
	if err := disp.NotifyApproval(context.Background(), approval); err != nil {
		t.Fatalf("override channel approval: %v", err)
	}
	if channelHits != 1 {
		t.Fatalf("channelHits = %d, want 1", channelHits)
	}

	// 5. DB override ("off") suppresses BOTH TenantConfig AND legacy webhook fallback.
	targets.rows[targets.key(tenantA, postgresql.NoticeEventApprovals)] = postgresql.TenantNotificationTarget{
		TenantID: tenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeOff,
	}
	targets.rows[targets.key(tenantA, postgresql.NoticeEventWorkflows)] = postgresql.TenantNotificationTarget{
		TenantID: tenantA, Event: postgresql.NoticeEventWorkflows, Mode: postgresql.NoticeModeOff,
	}
	if err := disp.NotifyApproval(context.Background(), approval); err != nil {
		t.Fatalf("off approval: %v", err)
	}
	if err := disp.NotifyText(context.Background(), tenantA, "team-a", "suppressed"); err != nil {
		t.Fatalf("off workflow: %v", err)
	}
	if len(chat.calls) != 3 || channelHits != 1 || fallback.approvals != 0 || fallback.texts != 1 {
		t.Fatalf("off override leaked delivery: chat=%d channel=%d fallback=%+v", len(chat.calls), channelHits, fallback)
	}

	// 6. DB read failure fails closed (no fallback to Git or legacy webhook).
	targets.err = errors.New("db unavailable")
	if err := disp.NotifyApproval(context.Background(), approval); err == nil {
		t.Fatal("expected error on DB override read failure")
	}
	if err := disp.NotifyText(context.Background(), tenantA, "team-a", "fail-closed"); err == nil {
		t.Fatal("expected error on DB override read failure for workflows")
	}
	if len(chat.calls) != 3 || fallback.approvals != 0 || fallback.texts != 1 {
		t.Fatalf("DB failure fell back unexpectedly: chat=%d fallback=%+v", len(chat.calls), fallback)
	}
}
