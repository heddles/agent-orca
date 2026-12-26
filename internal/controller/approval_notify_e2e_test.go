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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/inbound"
	"github.com/heddles/agent-orca/internal/inbound/chat"
	inboundmm "github.com/heddles/agent-orca/internal/inbound/mattermost"
	inboundslack "github.com/heddles/agent-orca/internal/inbound/slack"
	inboundteams "github.com/heddles/agent-orca/internal/inbound/teams"
	inboundwebex "github.com/heddles/agent-orca/internal/inbound/webex"
	"github.com/heddles/agent-orca/internal/postgresql"
)

type memInboundConnStore struct {
	inbound.Store
	conns []postgresql.InboundConnection
}

func (m *memInboundConnStore) ListInboundConnections(context.Context, []string, string) ([]postgresql.InboundConnection, error) {
	return m.conns, nil
}

// TestApprovalDispatcherEndToEndThroughSlackPipeline exercises the full PR 1
// vertical slice with zero mocks between ApprovalDispatcher, inbound.Pipeline,
// and inbound/slack.Adapter against an httptest Slack Web API server.
func TestApprovalDispatcherEndToEndThroughSlackPipeline(t *testing.T) {
	const (
		tokA = "xoxb-tenant-a-real-bot-token"
		tokB = "xoxb-tenant-b-real-bot-token"
	)
	type slackReq struct {
		path string
		auth string
		body map[string]any
	}
	var (
		mu   sync.Mutex
		reqs []slackReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, slackReq{
			path: strings.TrimPrefix(r.URL.Path, "/"),
			auth: r.Header.Get("Authorization"),
			body: body,
		})
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/conversations.open"):
			_, _ = w.Write([]byte(`{"ok":true,"channel":{"id":"D0OWNERDM"}}`))
		case strings.HasSuffix(r.URL.Path, "/chat.postMessage"):
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1700.01"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reg := inbound.NewRegistry()
	reg.Register(&inboundslack.Adapter{
		APIBase: srv.URL,
		Client:  &chat.Client{AllowPrivate: true, Wait: func(context.Context, time.Duration) error { return nil }},
		Pause:   func(context.Context, time.Duration) error { return nil },
	})
	pipe := &inbound.Pipeline{
		Registry: reg,
		Store: &memInboundConnStore{
			conns: []postgresql.InboundConnection{
				{ID: "conn-a", TenantID: dispTenantA, Kind: inboundslack.Kind, Name: testNoticeApp, Enabled: true, SecretRef: "sec-a", Config: []byte(`{"adapter":{"teamId":"T0TENANTA"}}`)},
				{ID: "conn-b", TenantID: dispTenantB, Kind: inboundslack.Kind, Name: "orca-b", Enabled: true, SecretRef: "sec-b", Config: []byte(`{"adapter":{"teamId":"T0TENANTB"}}`)},
			},
		},
		Secrets: func(_ context.Context, _, name string) (map[string][]byte, error) {
			switch name {
			case "sec-a":
				return map[string][]byte{inboundslack.KeyBotToken: []byte(tokA), inboundslack.KeySigningSecret: []byte("sig-a-secret-1234")}, nil
			case "sec-b":
				return map[string][]byte{inboundslack.KeyBotToken: []byte(tokB), inboundslack.KeySigningSecret: []byte("sig-b-secret-1234")}, nil
			default:
				return nil, nil
			}
		},
	}

	tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"},
		&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: testOwnerUserID}},
		&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: testOwnerUserID}},
	)
	// Tenant B deliberately names Tenant A's app name to prove cross-tenant isolation.
	tcB := tenantWithNotices("tenant-b", dispTenantB, []string{"team-b"},
		&agentorcav1alpha1.TenantNoticeTarget{Slack: &agentorcav1alpha1.SlackNoticeTarget{App: testNoticeApp, UserID: "U0OTHER456"}},
		nil,
	)

	d := &ApprovalDispatcher{
		Client: newDispatcherClient(t, tcA, tcB),
		UIURL:  "https://orca.example.com/",
	}
	d.SetChat(pipe)

	// 1. Approval for Tenant A opens a DM with U0OWNER123 via conversations.open
	// and posts to D0OWNERDM with the UI inbox link, masked token, and inert mentions.
	err := d.NotifyApproval(context.Background(), postgresql.Approval{
		ID:             "appr-e2e",
		TenantID:       dispTenantA,
		Namespace:      "team-a",
		RunName:        "coder-1",
		Summary:        "wants to push with " + tokA + " @channel <!here>",
		ApproverGroups: []string{"admins"},
		ExpiresAt:      time.Date(2026, 10, 23, 23, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NotifyApproval: %v", err)
	}

	// 2. Workflow completion for Tenant A goes to the same DM with Markdown rendered
	// and mentions neutralised.
	err = d.NotifyText(context.Background(), dispTenantA, "team-a",
		":white_check_mark: Workflow team-a/wf-1 finished (spend $0.12).\nOpened **PR #42** for @here with "+tokA)
	if err != nil {
		t.Fatalf("NotifyText: %v", err)
	}

	// 3. Tenant B referencing Tenant A's app name fails closed without calling Slack.
	err = d.NotifyApproval(context.Background(), postgresql.Approval{
		ID: "appr-b", TenantID: dispTenantB, Namespace: "team-b", RunName: "r", Summary: "s", ExpiresAt: time.Now(),
	})
	if err == nil || !strings.Contains(err.Error(), "no shared") {
		t.Fatalf("cross-tenant app reference err = %v, want no shared app", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d Slack requests, want 4 (2x open+post): %+v", len(reqs), reqs)
	}
	if reqs[0].path != "conversations.open" || reqs[0].auth != "Bearer "+tokA || reqs[0].body["users"] != testOwnerUserID {
		t.Errorf("req[0] = %+v", reqs[0])
	}
	if reqs[1].path != "chat.postMessage" || reqs[1].body["channel"] != "D0OWNERDM" || reqs[1].body["parse"] != "none" || reqs[1].body["link_names"] != false {
		t.Errorf("req[1] = %+v", reqs[1])
	}
	apprText, _ := reqs[1].body["text"].(string)
	if strings.Contains(apprText, tokA) || strings.Contains(apprText, "@channel") || strings.Contains(apprText, "<!here>") {
		t.Errorf("approval DM text leaked secret or mention: %q", apprText)
	}
	if !strings.Contains(apprText, "<https://orca.example.com/?tab=approvals|Review it>") || !strings.Contains(apprText, "Approvers: admins.") {
		t.Errorf("approval DM text missing link or approvers: %q", apprText)
	}

	if reqs[2].path != "conversations.open" || reqs[2].body["users"] != testOwnerUserID {
		t.Errorf("req[2] = %+v", reqs[2])
	}
	if reqs[3].path != "chat.postMessage" || reqs[3].body["channel"] != "D0OWNERDM" {
		t.Errorf("req[3] = %+v", reqs[3])
	}
	wfText, _ := reqs[3].body["text"].(string)
	if strings.Contains(wfText, tokA) || strings.Contains(wfText, "@here") {
		t.Errorf("workflow DM text leaked secret or mention: %q", wfText)
	}
	if !strings.Contains(wfText, "*PR #42*") {
		t.Errorf("workflow DM text did not format markdown body: %q", wfText)
	}
}

type memTargetStore struct {
	row postgresql.TenantNotificationTarget
}

func (m *memTargetStore) GetTenantNotificationTarget(context.Context, string, string) (postgresql.TenantNotificationTarget, bool, error) {
	return m.row, true, nil
}

// TestApprovalDispatcherEndToEndAcrossPlatforms verifies proactive channel & DM
// approval notices through inbound.Pipeline for Mattermost and Webex (with
// Markdown link rendering and secret redaction) and confirms Teams refuses
// cleanly because it does not implement Poster or DirectOpener.
func TestApprovalDispatcherEndToEndAcrossPlatforms(t *testing.T) {
	const (
		mmTok    = "mm-bot-secret-token"
		mmBotID  = "botbotbotbotbotbotbotbot12"
		mmUserID = "useruseruseruseruseruser12"
		mmDMChan = "dmdmdmdmdmdmdmdmdmdmdmdm12"
		wxTok    = "wx-bot-secret-token"
		wxRoomID = "Y2lzY29zcGFyazovL3VzL1JPT00vZ3JvdXA"
	)
	var (
		mu       sync.Mutex
		mmPosted map[string]any
		wxPosted map[string]any
	)
	mmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/users/me":
			_, _ = w.Write([]byte(`{"id":"` + mmBotID + `","username":"orca","is_bot":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/channels/direct":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + mmDMChan + `","type":"D"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/posts":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			mmPosted = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"post1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mmSrv.Close()

	wxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			wxPosted = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"msg1","roomId":"` + wxRoomID + `"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer wxSrv.Close()

	noWait := func(context.Context, time.Duration) error { return nil }
	reg := inbound.NewRegistry()
	reg.Register(&inboundmm.Adapter{Client: &chat.Client{AllowPrivate: true, Wait: noWait}, Pause: noWait})
	reg.Register(&inboundwebex.Adapter{APIBase: wxSrv.URL, Client: &chat.Client{AllowPrivate: true, Wait: noWait}, Pause: noWait})
	reg.Register(&inboundteams.Adapter{})

	pipe := &inbound.Pipeline{
		Registry: reg,
		Store: &memInboundConnStore{
			conns: []postgresql.InboundConnection{
				{ID: "conn-mm", TenantID: dispTenantA, Kind: inboundmm.Kind, Name: "mm-app", Enabled: true, SecretRef: "sec-mm", Config: []byte(`{}`)},
				{ID: "conn-wx", TenantID: dispTenantA, Kind: inboundwebex.Kind, Name: "wx-app", Enabled: true, SecretRef: "sec-wx", Config: []byte(`{}`)},
				{ID: "conn-tm", TenantID: dispTenantA, Kind: inboundteams.Kind, Name: "tm-app", Enabled: true, SecretRef: "sec-tm", Config: []byte(`{}`)},
			},
		},
		Secrets: func(_ context.Context, _, name string) (map[string][]byte, error) {
			switch name {
			case "sec-mm":
				return map[string][]byte{
					inboundmm.KeyBaseURL:  []byte(mmSrv.URL),
					inboundmm.KeyBotToken: []byte(mmTok),
					inboundmm.KeyTokens:   []byte("hook-tok"),
					inboundmm.KeyInsecure: []byte("true"),
				}, nil
			case "sec-wx":
				return map[string][]byte{
					inboundwebex.KeyBotToken:      []byte(wxTok),
					inboundwebex.KeyWebhookSecret: []byte("hook-sec"),
				}, nil
			case "sec-tm":
				return map[string][]byte{
					inboundteams.KeyAppID:       []byte("11111111-2222-3333-4444-555555555555"),
					inboundteams.KeyAppPassword: []byte("pw"),
				}, nil
			default:
				return nil, nil
			}
		},
	}

	tcA := tenantWithNotices("tenant-a", dispTenantA, []string{"team-a"}, nil, nil)
	targets := &memTargetStore{}
	d := &ApprovalDispatcher{
		Client:  newDispatcherClient(t, tcA),
		Targets: targets,
		UIURL:   "https://orca.example.com/",
	}
	d.SetChat(pipe)

	appr := postgresql.Approval{
		ID:        "appr-multi",
		TenantID:  dispTenantA,
		Namespace: "team-a",
		RunName:   "deploy-1",
		Summary:   "deploy A & B with " + mmTok + " " + wxTok + " @all",
		ExpiresAt: time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC),
	}

	// 1. Mattermost DM via OpenDirect + Post.
	targets.row = postgresql.TenantNotificationTarget{
		TenantID: dispTenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeChat,
		ChatKind: inboundmm.Kind, ChatApp: "mm-app", UserID: mmUserID,
	}
	if err := d.NotifyApproval(context.Background(), appr); err != nil {
		t.Fatalf("Mattermost DM NotifyApproval: %v", err)
	}
	mu.Lock()
	mmMsg, _ := mmPosted["message"].(string)
	mmChan := mmPosted["channel_id"]
	mu.Unlock()
	if mmChan != mmDMChan || strings.Contains(mmMsg, mmTok) || strings.Contains(mmMsg, "&amp;") || !strings.Contains(mmMsg, "[Review it](https://orca.example.com/?tab=approvals)") {
		t.Errorf("Mattermost DM post = channel:%v msg:%q", mmChan, mmMsg)
	}

	// 2. Webex DM by email via OpenDirect + Post.
	targets.row = postgresql.TenantNotificationTarget{
		TenantID: dispTenantA, Event: postgresql.NoticeEventApprovals, Mode: postgresql.NoticeModeChat,
		ChatKind: inboundwebex.Kind, ChatApp: "wx-app", UserID: "ann@example.com",
	}
	if err := d.NotifyApproval(context.Background(), appr); err != nil {
		t.Fatalf("Webex DM NotifyApproval: %v", err)
	}
	mu.Lock()
	wxMD, _ := wxPosted["markdown"].(string)
	wxTo := wxPosted["toPersonEmail"]
	mu.Unlock()
	if wxTo != "ann@example.com" || strings.Contains(wxMD, wxTok) || strings.Contains(wxMD, "@all") || !strings.Contains(wxMD, "[Review it](https://orca.example.com/?tab=approvals)") {
		t.Errorf("Webex DM post = to:%v md:%q", wxTo, wxMD)
	}

	// 3. Teams refuses cleanly (neither Poster nor DirectOpener).
	if err := pipe.CheckApp(context.Background(), dispTenantA, inboundteams.Kind, "tm-app"); err == nil || !strings.Contains(err.Error(), "cannot post on their own") {
		t.Errorf("Teams CheckApp err = %v, want cannot post on their own", err)
	}
	if err := pipe.CheckDirectApp(context.Background(), dispTenantA, inboundteams.Kind, "tm-app"); err == nil || !strings.Contains(err.Error(), "cannot post on their own") {
		t.Errorf("Teams CheckDirectApp err = %v, want refusal", err)
	}
}
