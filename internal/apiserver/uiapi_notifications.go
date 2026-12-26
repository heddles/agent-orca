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

// Admin API for per-tenant operational notification targets (approvals and
// workflow completions). Precedence: DB override (tenant_notification_targets)
// -> TenantConfig spec.notifications -> legacy APPROVALS_NOTIFY_WEBHOOK_URL.
//
//	GET    /api/notifications/targets          admin: current overrides, Git targets, active sources, channels
//	PUT    /api/notifications/targets          admin, audited: save a per-event DB override (off | chat | channel)
//	PUT    /api/notifications/targets/{event}  admin, audited: same, event in path
//	DELETE /api/notifications/targets          admin, audited: reset a per-event override back to Git / fallback
//	DELETE /api/notifications/targets/{event}  admin, audited: same, event in path
//	POST   /api/notifications/targets/test     admin, audited: send a test notice through the target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/inbound/chat"
	"github.com/heddles/agent-orca/internal/notify"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	kindNotificationTarget = "NotificationTarget"

	noticeSourceOverride      = "override"
	noticeSourceGit           = "git"
	noticeSourceLegacyWebhook = "legacy_webhook"
	noticeSourceNone          = "none"

	noticeChatKindSlack = "slack"
)

var (
	noticeSlackChannelIDRe = regexp.MustCompile(`^[CGD][A-Z0-9]{2,30}$`)
	noticeSlackUserIDRe    = regexp.MustCompile(`^[UW][A-Z0-9]{2,30}$`)
	noticeMrkdwnEsc        = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

type notificationTargetStore interface {
	SaveTenantNotificationTarget(ctx context.Context, t postgresql.TenantNotificationTarget) error
	ListTenantNotificationTargets(ctx context.Context, tenantID string) ([]postgresql.TenantNotificationTarget, error)
	DeleteTenantNotificationTarget(ctx context.Context, tenantID, event string) (bool, error)
}

// NoticeDelivery is the controller-side notification dispatcher interface used
// by UIServer to inspect legacy webhook fallback state and deliver test notices
// without duplicating delivery logic. *controller.ApprovalDispatcher satisfies it.
type NoticeDelivery interface {
	LegacyWebhookConfigured() bool
	SendChannelNotice(ctx context.Context, owner *agentorcav1alpha1.TenantConfig, channelName string, n notify.Notice) error
	SendLegacyTestNotice(ctx context.Context, tenantID, namespace, text string) error
}

// SetNotificationDelivery attaches the operational notice dispatcher and UI
// public URL so Settings -> Notifications reflects legacy webhook fallback and
// test-send uses the same delivery path as live notices.
func (s *UIServer) SetNotificationDelivery(d NoticeDelivery, uiURL string) {
	s.noticeDelivery = d
	s.noticeUIURL = strings.TrimSpace(uiURL)
}

func (s *UIServer) registerNotificationTargetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/notifications/targets", s.handleNotificationTargets)
	mux.HandleFunc("/api/notifications/targets/test", s.handleNotificationTargetTest)
	mux.HandleFunc("/api/notifications/targets/{event}", s.handleNotificationTargetByEvent)
}

func (s *UIServer) notificationTargetSource() notificationTargetStore {
	if s.notificationTargets != nil {
		return s.notificationTargets
	}
	if s.pgStore != nil {
		return s.pgStore
	}
	return nil
}

type chatTargetSpec struct {
	Kind        string `json:"kind"`
	App         string `json:"app"`
	ChannelID   string `json:"channelID,omitempty"`
	ChannelName string `json:"channelName,omitempty"`
	UserID      string `json:"userID,omitempty"`
	UserName    string `json:"userName,omitempty"`
}

type notificationTargetSpec struct {
	Mode    string          `json:"mode"`
	Chat    *chatTargetSpec `json:"chat,omitempty"`
	Channel string          `json:"channel,omitempty"`
}

type notificationTargetOverrideView struct {
	notificationTargetSpec
	SetBy string `json:"setBy"`
	SetAt string `json:"setAt"`
}

type notificationEventView struct {
	Event        string                          `json:"event"`
	ActiveSource string                          `json:"activeSource"`
	Effective    *notificationTargetSpec         `json:"effective,omitempty"`
	Override     *notificationTargetOverrideView `json:"override,omitempty"`
	Git          *notificationTargetSpec         `json:"git,omitempty"`
	Problem      string                          `json:"problem,omitempty"`
}

type notificationTargetsView struct {
	Approvals               notificationEventView     `json:"approvals"`
	Workflows               notificationEventView     `json:"workflows"`
	Channels                []notificationChannelView `json:"channels"`
	LegacyWebhookConfigured bool                      `json:"legacyWebhookConfigured"`
	LegacyWebhookActive     bool                      `json:"legacyWebhookActive"`
	DatabaseAvailable       bool                      `json:"databaseAvailable"`
}

type putNotificationTargetRequest struct {
	Event   string          `json:"event"`
	Mode    string          `json:"mode"`
	Chat    *chatTargetSpec `json:"chat,omitempty"`
	Channel string          `json:"channel,omitempty"`
}

type testNotificationTargetRequest struct {
	Event   string          `json:"event"`
	Mode    string          `json:"mode,omitempty"`
	Chat    *chatTargetSpec `json:"chat,omitempty"`
	Channel string          `json:"channel,omitempty"`
}

type testNotificationResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (s *UIServer) resolveCallerNotificationTenant(r *http.Request) (tc *agentorcav1alpha1.TenantConfig, tenantID string, liveCount int, err error) {
	var tcs agentorcav1alpha1.TenantConfigList
	if err := s.crdClient.List(r.Context(), &tcs); err != nil {
		return nil, "", 0, err
	}
	live := make([]*agentorcav1alpha1.TenantConfig, 0, len(tcs.Items))
	for i := range tcs.Items {
		if tcs.Items[i].DeletionTimestamp.IsZero() {
			live = append(live, &tcs.Items[i])
		}
	}
	liveCount = len(live)

	if id, ok := TenantFromContext(r.Context()); ok && id != nil {
		for _, c := range live {
			byID := id.TenantID != "" && tenancy.TenantIDOf(c) == id.TenantID
			byName := id.TenantID == "" && id.TenantName != "" && c.Name == id.TenantName
			if byID || byName {
				tc = c
				break
			}
		}
		if tc != nil {
			tenantID = tenancy.TenantIDOf(tc)
		} else {
			tenantID = id.TenantID
		}
		return tc, tenantID, liveCount, nil
	}

	if ns := r.URL.Query().Get("namespace"); ns != "" {
		tc = tenancy.TenantConfigFor(tcs.Items, &metav1.ObjectMeta{Namespace: ns})
	} else if len(live) == 1 {
		tc = live[0]
	}
	if tc != nil {
		tenantID = tenancy.TenantIDOf(tc)
	}
	return tc, tenantID, liveCount, nil
}

func (s *UIServer) buildNotificationTargetsView(
	ctx context.Context, tc *agentorcav1alpha1.TenantConfig, tenantID string, liveCount int,
) notificationTargetsView {
	store := s.notificationTargetSource()
	legacyConfigured := s.noticeDelivery != nil && s.noticeDelivery.LegacyWebhookConfigured()
	legacyActive := legacyConfigured && liveCount <= 1

	channels := []notificationChannelView{}
	if tc != nil && tc.Spec.Notifications != nil {
		for _, c := range tc.Spec.Notifications.Channels {
			channels = append(channels, notificationChannelView{Name: c.Name, Type: c.Type})
		}
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].Name < channels[j].Name })

	overrides := map[string]postgresql.TenantNotificationTarget{}
	var readProblem string
	if store != nil && tenantID != "" {
		rows, err := store.ListTenantNotificationTargets(pgScope(ctx), tenantID)
		if err != nil {
			slog.Warn("listing tenant notification target overrides", "tenantID", tenantID, "err", err)
			readProblem = "the notification overrides saved in the UI could not be read, so what is shown here may not be in force"
		} else {
			for _, row := range rows {
				if row.TenantID == tenantID {
					overrides[row.Event] = row
				}
			}
		}
	}

	return notificationTargetsView{
		Approvals:               buildNotificationEventView(postgresql.NoticeEventApprovals, tc, overrides, legacyActive, readProblem),
		Workflows:               buildNotificationEventView(postgresql.NoticeEventWorkflows, tc, overrides, legacyActive, readProblem),
		Channels:                channels,
		LegacyWebhookConfigured: legacyConfigured,
		LegacyWebhookActive:     legacyActive,
		DatabaseAvailable:       store != nil,
	}
}

func buildNotificationEventView(
	event string,
	tc *agentorcav1alpha1.TenantConfig,
	overrides map[string]postgresql.TenantNotificationTarget,
	legacyActive bool,
	readProblem string,
) notificationEventView {
	v := notificationEventView{
		Event:        event,
		ActiveSource: noticeSourceNone,
		Problem:      readProblem,
	}
	if tc != nil && tc.Spec.Notifications != nil {
		var gitTarget *agentorcav1alpha1.TenantNoticeTarget
		switch event {
		case postgresql.NoticeEventApprovals:
			gitTarget = tc.Spec.Notifications.Approvals
		case postgresql.NoticeEventWorkflows:
			gitTarget = tc.Spec.Notifications.Workflows
		}
		if gitTarget != nil && gitTarget.Slack != nil {
			v.Git = &notificationTargetSpec{
				Mode: postgresql.NoticeModeChat,
				Chat: &chatTargetSpec{
					Kind:      noticeChatKindSlack,
					App:       gitTarget.Slack.App,
					ChannelID: gitTarget.Slack.ChannelID,
					UserID:    gitTarget.Slack.UserID,
				},
			}
		}
	}

	if ov, ok := overrides[event]; ok {
		spec := targetSpecFromRow(ov)
		v.Override = &notificationTargetOverrideView{
			notificationTargetSpec: spec,
			SetBy:                  ov.SetBy,
			SetAt:                  ov.SetAt.UTC().Format(time.RFC3339),
		}
		v.ActiveSource = noticeSourceOverride
		v.Effective = &spec
		return v
	}

	if v.Git != nil {
		v.ActiveSource = noticeSourceGit
		cp := *v.Git
		v.Effective = &cp
		return v
	}

	if legacyActive {
		v.ActiveSource = noticeSourceLegacyWebhook
	}
	return v
}

func targetSpecFromRow(row postgresql.TenantNotificationTarget) notificationTargetSpec {
	spec := notificationTargetSpec{Mode: row.Mode}
	switch row.Mode {
	case postgresql.NoticeModeChat:
		spec.Chat = &chatTargetSpec{
			Kind:        row.ChatKind,
			App:         row.ChatApp,
			ChannelID:   row.ChannelID,
			ChannelName: row.ChannelName,
			UserID:      row.UserID,
			UserName:    row.UserName,
		}
	case postgresql.NoticeModeChannel:
		spec.Channel = row.ChannelRef
	}
	return spec
}

func validNoticeEvent(event string) bool {
	return event == postgresql.NoticeEventApprovals || event == postgresql.NoticeEventWorkflows
}

func (s *UIServer) handleNotificationTargets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.getNotificationTargets(w, r)
	case http.MethodPut:
		s.putNotificationTarget(w, r, "")
	case http.MethodDelete:
		s.deleteNotificationTarget(w, r, "")
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *UIServer) handleNotificationTargetByEvent(w http.ResponseWriter, r *http.Request) {
	event := r.PathValue("event")
	switch r.Method {
	case http.MethodPut:
		s.putNotificationTarget(w, r, event)
	case http.MethodDelete:
		s.deleteNotificationTarget(w, r, event)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *UIServer) getNotificationTargets(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, tenancy.RoleAdmin) {
		return
	}
	tc, tenantID, liveCount, err := s.resolveCallerNotificationTenant(r)
	if err != nil {
		writeAPIError(w, "reading notification settings", err)
		return
	}
	jsonResponse(w, s.buildNotificationTargetsView(r.Context(), tc, tenantID, liveCount))
}

func (s *UIServer) putNotificationTarget(w http.ResponseWriter, r *http.Request, pathEvent string) {
	if !requireRole(w, r, tenancy.RoleAdmin) {
		return
	}
	store := s.notificationTargetSource()
	if store == nil {
		jsonError(w, "changing notification settings here needs the database", http.StatusServiceUnavailable)
		return
	}
	tc, tenantID, liveCount, err := s.resolveCallerNotificationTenant(r)
	if err != nil {
		writeAPIError(w, "reading the tenant", err)
		return
	}
	if tenantID == "" {
		jsonError(w, "no tenant with an id owns this session", http.StatusConflict)
		return
	}

	var req putNotificationTargetRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, "request body must be valid JSON with {event, mode, chat?, channel?}", http.StatusBadRequest)
		return
	}
	if pathEvent != "" {
		if req.Event != "" && req.Event != pathEvent {
			jsonError(w, "event in body does not match path", http.StatusBadRequest)
			return
		}
		req.Event = pathEvent
	}
	if !validNoticeEvent(req.Event) {
		jsonError(w, "event must be \"approvals\" or \"workflows\"", http.StatusBadRequest)
		return
	}

	row, status, msg := s.validateNotificationTarget(r.Context(), tc, tenantID, req.Event, req.Mode, req.Chat, req.Channel)
	if status != 0 {
		jsonError(w, msg, status)
		return
	}
	row.SetBy = actorOf(r.Context())

	if err := store.SaveTenantNotificationTarget(pgScope(r.Context()), row); err != nil {
		slog.Error("saving tenant notification target", "tenantID", tenantID, "event", req.Event, "err", err)
		jsonError(w, "the notification target could not be saved", http.StatusInternalServerError)
		return
	}

	s.recordAudit(w, r, auditEventFor(
		postgresql.AuditUpdate,
		kindNotificationTarget,
		"",
		req.Event,
		"",
		fmt.Sprintf("set %s notification target to %s", req.Event, describeNoticeTarget(row)),
	))
	jsonResponse(w, s.buildNotificationTargetsView(r.Context(), tc, tenantID, liveCount))
}

func (s *UIServer) deleteNotificationTarget(w http.ResponseWriter, r *http.Request, pathEvent string) {
	if !requireRole(w, r, tenancy.RoleAdmin) {
		return
	}
	store := s.notificationTargetSource()
	if store == nil {
		jsonError(w, "changing notification settings here needs the database", http.StatusServiceUnavailable)
		return
	}
	tc, tenantID, liveCount, err := s.resolveCallerNotificationTenant(r)
	if err != nil {
		writeAPIError(w, "reading the tenant", err)
		return
	}
	if tenantID == "" {
		jsonError(w, "no tenant with an id owns this session", http.StatusConflict)
		return
	}

	event := pathEvent
	if event == "" {
		event = strings.TrimSpace(r.URL.Query().Get("event"))
	}
	if event == "" && r.Body != nil {
		var body struct {
			Event string `json:"event"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			jsonError(w, "request body must be {event}", http.StatusBadRequest)
			return
		}
		event = strings.TrimSpace(body.Event)
	}
	if !validNoticeEvent(event) {
		jsonError(w, "event must be \"approvals\" or \"workflows\"", http.StatusBadRequest)
		return
	}

	gone, err := store.DeleteTenantNotificationTarget(pgScope(r.Context()), tenantID, event)
	if err != nil {
		slog.Error("deleting tenant notification target", "tenantID", tenantID, "event", event, "err", err)
		jsonError(w, "the saved notification target could not be removed", http.StatusInternalServerError)
		return
	}
	if gone {
		s.recordAudit(w, r, auditEventFor(
			postgresql.AuditDelete,
			kindNotificationTarget,
			"",
			event,
			"",
			fmt.Sprintf("reset %s notification target to Git / default", event),
		))
	}
	jsonResponse(w, s.buildNotificationTargetsView(r.Context(), tc, tenantID, liveCount))
}

func (s *UIServer) handleNotificationTargetTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireRole(w, r, tenancy.RoleAdmin) {
		return
	}
	tc, tenantID, liveCount, err := s.resolveCallerNotificationTenant(r)
	if err != nil {
		writeAPIError(w, "reading the tenant", err)
		return
	}

	var req testNotificationTargetRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, "request body must be valid JSON with {event, mode?, chat?, channel?}", http.StatusBadRequest)
		return
	}
	if !validNoticeEvent(req.Event) {
		jsonError(w, "event must be \"approvals\" or \"workflows\"", http.StatusBadRequest)
		return
	}

	var (
		row        postgresql.TenantNotificationTarget
		useLegacy  bool
		targetDesc string
	)
	if req.Mode != "" {
		if req.Mode == postgresql.NoticeModeOff {
			jsonError(w, "notifications are turned off; choose a destination before sending a test notice", http.StatusBadRequest)
			return
		}
		if tenantID == "" {
			jsonError(w, "no tenant with an id owns this session", http.StatusConflict)
			return
		}
		var status int
		var msg string
		row, status, msg = s.validateNotificationTarget(r.Context(), tc, tenantID, req.Event, req.Mode, req.Chat, req.Channel)
		if status != 0 {
			jsonError(w, msg, status)
			return
		}
		targetDesc = describeNoticeTarget(row)
	} else {
		view := s.buildNotificationTargetsView(r.Context(), tc, tenantID, liveCount)
		ev := view.Approvals
		if req.Event == postgresql.NoticeEventWorkflows {
			ev = view.Workflows
		}
		switch ev.ActiveSource {
		case noticeSourceLegacyWebhook:
			useLegacy = true
			targetDesc = "legacy webhook fallback"
		case noticeSourceNone:
			jsonError(w, "no destination is configured for "+req.Event, http.StatusUnprocessableEntity)
			return
		default:
			if ev.Effective == nil || ev.Effective.Mode == postgresql.NoticeModeOff {
				jsonError(w, "notifications are turned off for "+req.Event, http.StatusUnprocessableEntity)
				return
			}
			var status int
			var msg string
			row, status, msg = s.validateNotificationTarget(r.Context(), tc, tenantID, req.Event, ev.Effective.Mode, ev.Effective.Chat, ev.Effective.Channel)
			if status != 0 {
				jsonError(w, msg, status)
				return
			}
			targetDesc = describeNoticeTarget(row)
		}
	}

	actor := actorOf(r.Context())
	tenantLabel := tenantID
	if tc != nil && tc.Name != "" {
		tenantLabel = tc.Name
	}
	sendErr := s.deliverTestNotice(r.Context(), tc, tenantID, tenantLabel, actor, req.Event, row, useLegacy)

	outcome := "ok"
	if sendErr != nil {
		outcome = connOutcomeFailed
	}
	s.recordAudit(w, r, auditEventFor(
		postgresql.AuditRequest,
		kindNotificationTarget,
		"",
		req.Event,
		"",
		fmt.Sprintf("sent test %s notice to %s (%s)", req.Event, targetDesc, outcome),
	))

	if sendErr != nil {
		jsonResponse(w, testNotificationResult{OK: false, Error: redact.String(sendErr.Error())})
		return
	}
	jsonResponse(w, testNotificationResult{
		OK:      true,
		Message: fmt.Sprintf("Test %s notice sent to %s.", req.Event, targetDesc),
	})
}

func (s *UIServer) validateNotificationTarget(
	ctx context.Context,
	tc *agentorcav1alpha1.TenantConfig,
	tenantID, event, mode string,
	chatSpec *chatTargetSpec,
	channelRef string,
) (postgresql.TenantNotificationTarget, int, string) {
	row := postgresql.TenantNotificationTarget{
		TenantID: tenantID,
		Event:    event,
		Mode:     mode,
	}
	switch mode {
	case postgresql.NoticeModeOff:
		if chatSpec != nil || strings.TrimSpace(channelRef) != "" {
			return row, http.StatusBadRequest, "mode \"off\" cannot specify chat or channel"
		}
		return row, 0, ""

	case postgresql.NoticeModeChannel:
		if chatSpec != nil {
			return row, http.StatusBadRequest, "mode \"channel\" cannot specify chat"
		}
		chName := strings.TrimSpace(channelRef)
		if chName == "" {
			return row, http.StatusBadRequest, "choose a notification channel"
		}
		if !tenantHasNotificationChannel(tc, chName) {
			return row, http.StatusUnprocessableEntity, fmt.Sprintf("the tenant has no notification channel %q", chName)
		}
		row.ChannelRef = chName
		return row, 0, ""

	case postgresql.NoticeModeChat:
		if strings.TrimSpace(channelRef) != "" {
			return row, http.StatusBadRequest, "mode \"chat\" cannot specify channel"
		}
		return s.validateChatNotificationTarget(ctx, row, tenantID, chatSpec)

	default:
		return row, http.StatusBadRequest, "mode must be \"off\", \"chat\", or \"channel\""
	}
}

func (s *UIServer) validateChatNotificationTarget(
	ctx context.Context,
	row postgresql.TenantNotificationTarget,
	tenantID string,
	chatSpec *chatTargetSpec,
) (postgresql.TenantNotificationTarget, int, string) {
	if chatSpec == nil {
		return row, http.StatusBadRequest, "mode \"chat\" requires chat settings"
	}
	kind := strings.TrimSpace(chatSpec.Kind)
	if kind == "" {
		kind = noticeChatKindSlack
	}
	app := strings.TrimSpace(chatSpec.App)
	if app == "" || utf8.RuneCountInString(app) > 80 || strings.IndexFunc(app, unicode.IsControl) >= 0 {
		return row, http.StatusBadRequest, "choose a connected chat app"
	}
	channelID := strings.TrimSpace(chatSpec.ChannelID)
	userID := strings.TrimSpace(chatSpec.UserID)
	hasChan, hasUser := channelID != "", userID != ""
	if hasChan == hasUser {
		return row, http.StatusBadRequest, "set exactly one of chat.channelID and chat.userID"
	}
	channelName := strings.TrimSpace(chatSpec.ChannelName)
	userName := strings.TrimSpace(chatSpec.UserName)
	if utf8.RuneCountInString(channelName) > 100 || strings.IndexFunc(channelName, unicode.IsControl) >= 0 {
		return row, http.StatusBadRequest, "channelName must be at most 100 characters on one line"
	}
	if utf8.RuneCountInString(userName) > 100 || strings.IndexFunc(userName, unicode.IsControl) >= 0 {
		return row, http.StatusBadRequest, "userName must be at most 100 characters on one line"
	}
	if msg := validateChatTargetID(kind, channelID, userID); msg != "" {
		return row, http.StatusBadRequest, msg
	}
	if s.inboundPipe == nil {
		return row, http.StatusServiceUnavailable, "chat apps are not available on this installation"
	}
	var checkErr error
	if hasUser {
		checkErr = s.inboundPipe.CheckDirectApp(pgScope(ctx), tenantID, kind, app)
	} else {
		checkErr = s.inboundPipe.CheckApp(pgScope(ctx), tenantID, kind, app)
	}
	if checkErr != nil {
		return row, http.StatusUnprocessableEntity, checkErr.Error()
	}

	row.ChatKind = kind
	row.ChatApp = app
	row.ChannelID = channelID
	row.ChannelName = channelName
	row.UserID = userID
	row.UserName = userName
	return row, 0, ""
}

func validateChatTargetID(kind, channelID, userID string) string {
	if kind == noticeChatKindSlack {
		if channelID != "" && !noticeSlackChannelIDRe.MatchString(channelID) {
			return "channelID must be a Slack channel id (C..., G..., or D...)"
		}
		if userID != "" && !noticeSlackUserIDRe.MatchString(userID) {
			return "userID must be a Slack member id (U... or W...)"
		}
		return ""
	}
	id := channelID
	if userID != "" {
		id = userID
	}
	if strings.ContainsAny(id, "*?,# \t\r\n") || len(id) > 200 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return "destination id must be an exact platform id"
	}
	return ""
}

func (s *UIServer) deliverTestNotice(
	ctx context.Context,
	tc *agentorcav1alpha1.TenantConfig,
	tenantID, tenantLabel, actor, event string,
	row postgresql.TenantNotificationTarget,
	useLegacy bool,
) error {
	chatKind := noticeChatKindSlack
	if row.Mode == postgresql.NoticeModeChat && row.ChatKind != "" {
		chatKind = row.ChatKind
	}
	render := func(extra *redact.Registry) (string, string) {
		return formatTestNoticeTextFor(chatKind, event, tenantLabel, actor, s.noticeUIURL, extra), ""
	}
	if useLegacy {
		if s.noticeDelivery == nil {
			return errors.New("legacy webhook fallback is not available")
		}
		ns := ""
		if tc != nil && len(tc.Spec.AllowedNamespaces) > 0 {
			ns = tc.Spec.AllowedNamespaces[0]
		}
		text, _ := render(nil)
		return s.noticeDelivery.SendLegacyTestNotice(ctx, tenantID, ns, text)
	}
	switch row.Mode {
	case postgresql.NoticeModeChat:
		if s.inboundPipe == nil {
			return errors.New("chat apps are not available on this installation")
		}
		if row.UserID != "" {
			return s.inboundPipe.PostDirectToApp(pgScope(ctx), tenantID, row.ChatKind, row.ChatApp, row.UserID, render)
		}
		return s.inboundPipe.PostToApp(pgScope(ctx), tenantID, row.ChatKind, row.ChatApp, row.ChannelID, render)

	case postgresql.NoticeModeChannel:
		text, _ := render(nil)
		n := notify.Notice{
			Event:   event,
			Subject: fmt.Sprintf("Agent Orca test %s notification", event),
			Text:    text,
		}
		if s.noticeDelivery != nil {
			return s.noticeDelivery.SendChannelNotice(ctx, tc, row.ChannelRef, n)
		}
		return s.sendChannelNoticeFallback(ctx, tc, row.ChannelRef, n)

	default:
		return errors.New("unsupported notification target mode")
	}
}

func (s *UIServer) sendChannelNoticeFallback(
	ctx context.Context, tc *agentorcav1alpha1.TenantConfig, channelName string, n notify.Notice,
) error {
	if tc == nil || tc.Spec.Notifications == nil {
		return fmt.Errorf("the tenant has no notification channel %q", channelName)
	}
	var def *agentorcav1alpha1.NotificationChannel
	for i := range tc.Spec.Notifications.Channels {
		if tc.Spec.Notifications.Channels[i].Name == channelName {
			def = &tc.Spec.Notifications.Channels[i]
			break
		}
	}
	if def == nil {
		return fmt.Errorf("the tenant has no notification channel %q", channelName)
	}
	ns := def.SecretRef.Namespace
	if ns == "" {
		ns = tc.Namespace
	}
	var sec corev1.Secret
	if err := s.crdClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: def.SecretRef.Name}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("the Secret of channel %q was not found", channelName)
		}
		return fmt.Errorf("the Secret of channel %q could not be read", channelName)
	}
	ch, err := notify.FromSecret(def.Name, def.Type, def.Insecure, def.AllowPrivateAddresses, sec.Data)
	if err != nil {
		return fmt.Errorf("channel %q: %w", channelName, err)
	}
	sender := &notify.Sender{}
	return sender.SendNotice(ctx, ch, n)
}

func tenantHasNotificationChannel(tc *agentorcav1alpha1.TenantConfig, name string) bool {
	if tc == nil || tc.Spec.Notifications == nil {
		return false
	}
	for _, c := range tc.Spec.Notifications.Channels {
		if c.Name == name {
			return true
		}
	}
	return false
}

func describeNoticeTarget(row postgresql.TenantNotificationTarget) string {
	switch row.Mode {
	case postgresql.NoticeModeOff:
		return "off"
	case postgresql.NoticeModeChannel:
		return fmt.Sprintf("notification channel %q", row.ChannelRef)
	case postgresql.NoticeModeChat:
		if row.UserID != "" {
			return fmt.Sprintf("%s DM %s via app %q", row.ChatKind, row.UserID, row.ChatApp)
		}
		return fmt.Sprintf("%s channel %s via app %q", row.ChatKind, row.ChannelID, row.ChatApp)
	default:
		return row.Mode
	}
}

func formatTestNoticeTextFor(kind, event, tenantLabel, actor, uiURL string, extra *redact.Registry) string {
	if kind == "" {
		kind = noticeChatKindSlack
	}
	clean := func(s string) string {
		s = redact.String(s)
		if extra != nil {
			s = extra.String(s)
		}
		s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
		s = chat.BreakMentions(s)
		if kind == noticeChatKindSlack {
			return noticeMrkdwnEsc.Replace(s)
		}
		return s
	}
	who := clean(actor)
	if who == "" {
		who = "an administrator"
	}
	ten := clean(tenantLabel)
	var b strings.Builder
	if event == postgresql.NoticeEventApprovals {
		fmt.Fprintf(&b, ":white_check_mark: Test notice: Agent Orca approval notifications are connected")
		if ten != "" {
			fmt.Fprintf(&b, " for %s", ten)
		}
		fmt.Fprintf(&b, " (sent by %s).", who)
		b.WriteString(" Approvals limited to approver groups must still be decided in the Agent Orca console.")
		if base := safeNoticeUIURL(uiURL); base != "" {
			if kind == noticeChatKindSlack || kind == "googlechat" {
				fmt.Fprintf(&b, " <%s/?tab=approvals|Open approvals>", base)
			} else {
				fmt.Fprintf(&b, " [Open approvals](%s/?tab=approvals)", base)
			}
		}
		return b.String()
	}
	fmt.Fprintf(&b, ":white_check_mark: Test notice: Agent Orca workflow completion notifications are connected")
	if ten != "" {
		fmt.Fprintf(&b, " for %s", ten)
	}
	fmt.Fprintf(&b, " (sent by %s).", who)
	return b.String()
}

func safeNoticeUIURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	if strings.ContainsAny(raw, "<>|\r\n ") {
		return ""
	}
	return strings.TrimSuffix(raw, "/")
}
