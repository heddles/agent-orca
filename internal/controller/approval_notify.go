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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/inbound/chat"
	"github.com/heddles/agent-orca/internal/notify"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// ApprovalNotifier tells approvers about a request waiting for them.
type ApprovalNotifier interface {
	NotifyApproval(ctx context.Context, a postgresql.Approval) error
}

// TextNotifier posts a plain message (such as a workflow completion notice)
// scoped to a tenant and namespace.
type TextNotifier interface {
	NotifyText(ctx context.Context, tenantID, namespace, text string) error
}

// ChatNoticePoster posts operational notices through a tenant's shared chat
// app. *inbound.Pipeline satisfies this interface.
type ChatNoticePoster interface {
	PostToApp(ctx context.Context, tenantID, kind, app, place string, render func(*redact.Registry) (header, body string)) error
	PostDirectToApp(ctx context.Context, tenantID, kind, app, userID string, render func(*redact.Registry) (header, body string)) error
}

// NotificationTargetStore reads per-tenant UI overrides from PostgreSQL.
// *postgresql.Store satisfies this interface.
type NotificationTargetStore interface {
	GetTenantNotificationTarget(ctx context.Context, tenantID, event string) (postgresql.TenantNotificationTarget, bool, error)
}

// NoticeSender delivers an operational notice through a TenantConfig
// notification channel (webhook, slack incoming webhook, or smtp).
// *notify.Sender satisfies this interface.
type NoticeSender interface {
	SendNotice(ctx context.Context, ch *notify.Channel, n notify.Notice) error
}

type noticeKind string

const (
	noticeKindApprovals noticeKind = postgresql.NoticeEventApprovals
	noticeKindWorkflows noticeKind = postgresql.NoticeEventWorkflows

	maxApprovalSummary = 500
	webhookTimeout     = 10 * time.Second
	schemeHTTPS        = "https"
	schemeHTTP         = "http"
)

var (
	slackNoticeUserIDRe    = regexp.MustCompile(`^[UW][A-Z0-9]{2,30}$`)
	slackNoticeChannelIDRe = regexp.MustCompile(`^[CGD][A-Z0-9]{2,30}$`)
	slackMrkdwnEsc         = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// ApprovalDispatcher routes approval and workflow-completion notices for each
// tenant using strict precedence:
//  1. Per-tenant DB override (tenant_notification_targets, managed by tenant
//     admins in Settings -> Notifications — may be off, chat app channel/DM,
//     or a TenantConfig notification channel).
//  2. TenantConfig spec.notifications.{approvals,workflows} in Git/Kubernetes.
//  3. Legacy operator-wide APPROVALS_NOTIFY_WEBHOOK_URL fallback (only when no
//     per-tenant target is set and the cluster has at most one live TenantConfig).
//
// Security invariants:
//   - Only the notice's own tenant's DB override, TenantConfig and shared chat
//     app are used.
//   - A DB read failure or configured per-tenant destination (including "off")
//     never falls back to Git or the legacy webhook.
//   - In a multi-tenant cluster (>1 live TenantConfig), the un-scoped legacy
//     webhook fallback is never used, so one tenant's notice can never reach
//     another tenant's channel.
//   - Destination ids come exclusively from the tenant's audited DB override or
//     TenantConfig in Git/Kubernetes, never from approval, run, workflow or
//     alert payloads.
type ApprovalDispatcher struct {
	Client client.Reader
	// Targets reads per-tenant UI overrides (tenant_notification_targets).
	Targets NotificationTargetStore
	// Notifier delivers notices to TenantConfig notification channels when
	// selected by a DB override.
	Notifier NoticeSender
	Chat     ChatNoticePoster
	// UIURL is the UI's public base URL; approval notices link to its approvals inbox.
	UIURL string
	// Fallback is the legacy operator-wide APPROVALS_NOTIFY_WEBHOOK_URL notifier.
	Fallback ApprovalNotifier
	// TextFallback is the legacy operator-wide TextNotifier (usually the same
	// WebhookApprovalNotifier as Fallback).
	TextFallback TextNotifier

	mu sync.RWMutex
}

// resolvedNotice describes the winning destination for one tenant notice after
// applying DB override -> TenantConfig -> legacy webhook precedence.
type resolvedNotice struct {
	tenantID      string
	owner         *agentorcav1alpha1.TenantConfig
	mode          string // "off", "chat", "channel", or "" (none)
	chatKind      string
	chatApp       string
	channelID     string
	userID        string
	channelRef    string
	allowFallback bool
}

// LegacyWebhookConfigured reports whether the operator-wide legacy
// APPROVALS_NOTIFY_WEBHOOK_URL fallback is set (without exposing the URL).
func (d *ApprovalDispatcher) LegacyWebhookConfigured() bool {
	if d == nil {
		return false
	}
	return d.Fallback != nil || d.TextFallback != nil
}

// SendChannelNotice resolves a named TenantConfig notification channel (and its
// Secret) on owner and sends n via Notifier. Used both by live dispatch and by
// the admin test-send endpoint.
func (d *ApprovalDispatcher) SendChannelNotice(
	ctx context.Context, owner *agentorcav1alpha1.TenantConfig, channelName string, n notify.Notice,
) error {
	if owner == nil {
		return errors.New("no TenantConfig owns this notice, so notification channels cannot be resolved")
	}
	if d.Client == nil {
		return errors.New("cluster client is unavailable, so notification channel secrets cannot be read")
	}
	sender := d.Notifier
	if sender == nil {
		sender = &notify.Sender{}
	}
	var def *agentorcav1alpha1.NotificationChannel
	if owner.Spec.Notifications != nil {
		for i := range owner.Spec.Notifications.Channels {
			if owner.Spec.Notifications.Channels[i].Name == channelName {
				def = &owner.Spec.Notifications.Channels[i]
				break
			}
		}
	}
	if def == nil {
		return fmt.Errorf("the tenant has no notification channel %q: an administrator adds it to the TenantConfig", channelName)
	}
	ns := def.SecretRef.Namespace
	if ns == "" {
		ns = owner.Namespace
	}
	var sec corev1.Secret
	if err := d.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: def.SecretRef.Name}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("the Secret of channel %q was not found", channelName)
		}
		return fmt.Errorf("the Secret of channel %q could not be read", channelName)
	}
	ch, err := notify.FromSecret(def.Name, def.Type, def.Insecure, def.AllowPrivateAddresses, sec.Data)
	if err != nil {
		return fmt.Errorf("channel %q: %w", channelName, err)
	}
	return sender.SendNotice(ctx, ch, n)
}

// SendLegacyTestNotice sends a plain test notice through the legacy
// operator-wide webhook fallback when configured.
func (d *ApprovalDispatcher) SendLegacyTestNotice(ctx context.Context, tenantID, namespace, text string) error {
	if d == nil || d.TextFallback == nil {
		return errors.New("legacy webhook fallback is not configured")
	}
	return d.TextFallback.NotifyText(ctx, tenantID, namespace, text)
}

var (
	_ ApprovalNotifier = (*ApprovalDispatcher)(nil)
	_ TextNotifier     = (*ApprovalDispatcher)(nil)
)

// SetChat attaches the inbound pipeline after startup wiring without racing
// concurrent API handlers.
func (d *ApprovalDispatcher) SetChat(c ChatNoticePoster) {
	d.mu.Lock()
	d.Chat = c
	d.mu.Unlock()
}

func (d *ApprovalDispatcher) chat() ChatNoticePoster {
	d.mu.RLock()
	c := d.Chat
	d.mu.RUnlock()
	return c
}

// NotifyApproval implements ApprovalNotifier.
func (d *ApprovalDispatcher) NotifyApproval(ctx context.Context, a postgresql.Approval) error {
	res, err := d.resolveNoticeTarget(ctx, a.TenantID, a.Namespace, noticeKindApprovals)
	if err != nil {
		return err
	}
	switch res.mode {
	case postgresql.NoticeModeOff:
		return nil
	case postgresql.NoticeModeChat:
		return d.sendToChat(ctx, res, func(extra *redact.Registry) (string, string) {
			return approvalMessageFor(res.chatKind, a, d.UIURL, extra), ""
		})
	case postgresql.NoticeModeChannel:
		msg := approvalMessage(a, d.UIURL, nil)
		return d.SendChannelNotice(ctx, res.owner, res.channelRef, notify.Notice{
			Event:   string(noticeKindApprovals),
			Subject: fmt.Sprintf("Approval needed in %s", a.Namespace),
			Text:    msg,
		})
	}
	if res.allowFallback && d.Fallback != nil {
		return d.Fallback.NotifyApproval(ctx, a)
	}
	return nil
}

// NotifyText implements TextNotifier.
func (d *ApprovalDispatcher) NotifyText(ctx context.Context, tenantID, namespace, text string) error {
	res, err := d.resolveNoticeTarget(ctx, tenantID, namespace, noticeKindWorkflows)
	if err != nil {
		return err
	}
	switch res.mode {
	case postgresql.NoticeModeOff:
		return nil
	case postgresql.NoticeModeChat:
		return d.sendToChat(ctx, res, func(extra *redact.Registry) (string, string) {
			return renderNoticeTextFor(res.chatKind, text, extra)
		})
	case postgresql.NoticeModeChannel:
		header, body := renderNoticeText(text, nil)
		full := header
		if body != "" {
			full = header + "\n" + body
		}
		return d.SendChannelNotice(ctx, res.owner, res.channelRef, notify.Notice{
			Event:   string(noticeKindWorkflows),
			Subject: header,
			Text:    full,
		})
	}
	if res.allowFallback && d.TextFallback != nil {
		return d.TextFallback.NotifyText(ctx, tenantID, namespace, text)
	}
	return nil
}

func (d *ApprovalDispatcher) resolveNoticeOwner(
	ctx context.Context, tenantID, namespace string,
) (owner *agentorcav1alpha1.TenantConfig, resolvedTenantID string, liveCount int, allowZeroFallback bool, err error) {
	var list agentorcav1alpha1.TenantConfigList
	if err := d.Client.List(ctx, &list); err != nil {
		return nil, "", 0, false, fmt.Errorf("listing TenantConfigs: %w", err)
	}
	live := make([]*agentorcav1alpha1.TenantConfig, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			live = append(live, &list.Items[i])
		}
	}
	liveCount = len(live)

	if tenantID != "" {
		for _, tc := range live {
			if tenancy.TenantIDOf(tc) == tenantID {
				owner = tc
				break
			}
		}
		if owner == nil {
			if liveCount == 0 {
				return nil, "", 0, true, nil
			}
			return nil, "", liveCount, false, fmt.Errorf("tenant %q not found", tenantID)
		}
		if namespace != "" && !slices.Contains(owner.Spec.AllowedNamespaces, namespace) {
			return nil, "", liveCount, false, fmt.Errorf("namespace %q does not belong to tenant %q", namespace, tenantID)
		}
		return owner, tenantID, liveCount, false, nil
	}

	if namespace != "" {
		ids, claims := tenancy.NamespaceClaimants(list.Items, namespace)
		if claims > 1 {
			return nil, "", liveCount, false, fmt.Errorf("namespace %q is shared by %d tenants and the notice has no tenant ID", namespace, claims)
		}
		if claims == 1 {
			for _, tc := range live {
				if slices.Contains(tc.Spec.AllowedNamespaces, namespace) {
					owner = tc
					break
				}
			}
			if len(ids) == 1 {
				resolvedTenantID = ids[0]
			} else if owner != nil {
				resolvedTenantID = tenancy.TenantIDOf(owner)
			}
		}
	}
	return owner, resolvedTenantID, liveCount, false, nil
}

// resolveNoticeTarget finds the owning TenantConfig and resolves the winning
// notification destination for kind using strict precedence:
//  1. tenant_notification_targets DB override (fail-closed on DB error)
//  2. TenantConfig spec.notifications.{approvals,workflows}
//  3. legacy webhook fallback (single-tenant cluster only)
//
// On any ambiguity, cross-tenant mismatch, DB error, or list failure it returns
// an error with allowFallback=false so nothing leaks to another tenant or the
// legacy webhook.
func (d *ApprovalDispatcher) resolveNoticeTarget(
	ctx context.Context, tenantID, namespace string, kind noticeKind,
) (resolvedNotice, error) {
	if d.Client == nil {
		return resolvedNotice{allowFallback: true}, nil
	}
	owner, resolvedTenantID, liveCount, allowZeroFallback, err := d.resolveNoticeOwner(ctx, tenantID, namespace)
	if err != nil {
		return resolvedNotice{}, err
	}
	if allowZeroFallback {
		return resolvedNotice{allowFallback: true}, nil
	}

	// Precedence 1: per-tenant DB override (tenant_notification_targets).
	if d.Targets != nil && resolvedTenantID != "" {
		ov, found, err := d.Targets.GetTenantNotificationTarget(ctx, resolvedTenantID, string(kind))
		if err != nil {
			logf.FromContext(ctx).Error(err, "reading tenant notification target override",
				"kind", string(kind), "tenantID", resolvedTenantID)
			return resolvedNotice{}, fmt.Errorf("reading notification override for %s: %w", kind, err)
		}
		if found {
			return resolvedNotice{
				tenantID:   resolvedTenantID,
				owner:      owner,
				mode:       ov.Mode,
				chatKind:   ov.ChatKind,
				chatApp:    ov.ChatApp,
				channelID:  ov.ChannelID,
				userID:     ov.UserID,
				channelRef: ov.ChannelRef,
			}, nil
		}
	}

	// Precedence 2: TenantConfig spec.notifications.{approvals,workflows}.
	if target := tenantNoticeTargetFor(owner, kind); target != nil {
		res := resolvedNotice{
			tenantID: resolvedTenantID,
			owner:    owner,
			mode:     postgresql.NoticeModeChat,
			chatKind: chatKindSlack,
		}
		if target.Slack != nil {
			res.chatApp = target.Slack.App
			res.channelID = target.Slack.ChannelID
			res.userID = target.Slack.UserID
		}
		return res, nil
	}

	// Precedence 3: legacy operator-wide webhook (single-tenant clusters only).
	if liveCount > 1 {
		if d.Fallback != nil || d.TextFallback != nil {
			logf.FromContext(ctx).Info(
				"skipping legacy webhook fallback in multi-tenant cluster: configure TenantConfig spec.notifications",
				"kind", string(kind), "tenantID", resolvedTenantID, "namespace", namespace,
			)
		}
		return resolvedNotice{tenantID: resolvedTenantID, owner: owner}, nil
	}
	return resolvedNotice{tenantID: resolvedTenantID, owner: owner, allowFallback: true}, nil
}

func tenantNoticeTargetFor(owner *agentorcav1alpha1.TenantConfig, kind noticeKind) *agentorcav1alpha1.TenantNoticeTarget {
	if owner == nil || owner.Spec.Notifications == nil {
		return nil
	}
	switch kind {
	case noticeKindApprovals:
		return owner.Spec.Notifications.Approvals
	case noticeKindWorkflows:
		return owner.Spec.Notifications.Workflows
	default:
		return nil
	}
}

func (d *ApprovalDispatcher) sendToChat(
	ctx context.Context, res resolvedNotice,
	render func(*redact.Registry) (header, body string),
) error {
	c := d.chat()
	if c == nil {
		return errors.New("chat apps are not available on this installation: they need the database")
	}
	if res.tenantID == "" {
		return errors.New("the tenant has no id yet, so its chat app cannot be used")
	}
	kind := strings.TrimSpace(res.chatKind)
	if kind == "" {
		kind = chatKindSlack
	}
	if strings.TrimSpace(res.chatApp) == "" {
		return errors.New("notification target has no chat app name")
	}
	hasUser, hasChan := res.userID != "", res.channelID != ""
	if hasUser == hasChan {
		return errors.New("notification target must set exactly one of userID and channelID")
	}
	if hasUser {
		if kind == chatKindSlack && !slackNoticeUserIDRe.MatchString(res.userID) {
			return errors.New("notification target slack.userID is not a valid Slack member id")
		}
		return c.PostDirectToApp(ctx, res.tenantID, kind, res.chatApp, res.userID, render)
	}
	if kind == chatKindSlack && !slackNoticeChannelIDRe.MatchString(res.channelID) {
		return errors.New("notification target slack.channelID is not a valid Slack channel id")
	}
	return c.PostToApp(ctx, res.tenantID, kind, res.chatApp, res.channelID, render)
}

// WebhookApprovalNotifier posts each new pending approval or completion notice
// to a legacy operator-wide incoming webhook (APPROVALS_NOTIFY_WEBHOOK_URL).
// The body is Slack's incoming-webhook format ({"text": ...}) plus the redacted
// approval under "approval", so other receivers can use the fields.
//
// By default it requires https://, dials through the SSRF guard
// (notify.GuardedDialer), refuses proxies and redirects, drains only a bounded
// response body, redacts secrets from payloads, and never puts the webhook URL
// or token into an error.
type WebhookApprovalNotifier struct {
	URL string
	// UIURL is the UI's public base URL; messages link to its approvals inbox.
	UIURL string
	HTTP  *http.Client
	// AllowInsecure allows http:// URLs (tests only).
	AllowInsecure bool
	// AllowPrivate allows loopback, link-local, private and other internal
	// addresses (tests only).
	AllowPrivate bool
}

var (
	_ ApprovalNotifier = (*WebhookApprovalNotifier)(nil)
	_ TextNotifier     = (*WebhookApprovalNotifier)(nil)
)

// NotifyApproval implements ApprovalNotifier.
func (n *WebhookApprovalNotifier) NotifyApproval(ctx context.Context, a postgresql.Approval) error {
	reg := webhookSecrets(n.URL)
	return n.post(ctx, reg, map[string]any{
		"text":     approvalMessage(a, n.UIURL, reg),
		"approval": scrubApproval(a, reg),
	})
}

// NotifyText implements TextNotifier.
func (n *WebhookApprovalNotifier) NotifyText(ctx context.Context, _, _, text string) error {
	reg := webhookSecrets(n.URL)
	return n.post(ctx, reg, map[string]any{
		"text": slackSafePlain(maskText(text, reg)),
	})
}

func (n *WebhookApprovalNotifier) post(ctx context.Context, reg *redact.Registry, payload map[string]any) error {
	u, err := url.Parse(n.URL)
	if err != nil || u.Host == "" {
		return errors.New("posting notification: webhook URL is not valid")
	}
	if u.Scheme != schemeHTTPS && (u.Scheme != schemeHTTP || !n.AllowInsecure) {
		return errors.New("posting notification: webhook URL must be https")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("posting notification: webhook URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agent-orca-notify")
	httpClient := n.HTTP
	var owned bool
	if httpClient == nil {
		owned = true
		httpClient = &http.Client{
			Timeout: webhookTimeout,
			Transport: &http.Transport{
				Proxy:               nil, // a proxy would dial on our behalf, past the guard
				DialContext:         notify.GuardedDialer(n.AllowPrivate, webhookTimeout).DialContext,
				TLSHandshakeTimeout: webhookTimeout,
			},
			// A redirect could lead anywhere; the destination is strictly the configured URL.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if owned {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("posting notification: %s", scrubWebhookErr(err, reg))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("posting notification: receiver answered %d", resp.StatusCode)
	}
	return nil
}

func webhookSecrets(rawURL string) *redact.Registry {
	reg := &redact.Registry{}
	if rawURL == "" {
		return reg
	}
	reg.Register(rawURL)
	if u, err := url.Parse(rawURL); err == nil {
		if path := strings.Trim(u.Path, "/"); path != "" {
			reg.Register(path)
			for seg := range strings.SplitSeq(path, "/") {
				reg.Register(seg)
			}
		}
		if u.Host != "" {
			reg.Register(u.Host)
		}
	}
	return reg
}

func scrubWebhookErr(err error, reg *redact.Registry) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, notify.ErrBlockedAddress) {
		return notify.ErrBlockedAddress.Error()
	}
	return maskText(err.Error(), reg)
}

func maskText(s string, extra *redact.Registry) string {
	s = redact.String(s)
	if extra != nil {
		s = extra.String(s)
	}
	return s
}

func slackSafePlain(s string) string {
	return slackMrkdwnEsc.Replace(chat.BreakMentions(s))
}

func oneLineField(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

func truncateSummary(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func safeUIURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != schemeHTTPS && u.Scheme != schemeHTTP) || u.Host == "" {
		return ""
	}
	if strings.ContainsAny(raw, "<>|\r\n ") {
		return ""
	}
	return strings.TrimSuffix(raw, "/")
}

func scrubApproval(a postgresql.Approval, extra *redact.Registry) postgresql.Approval {
	a.Summary = maskText(a.Summary, extra)
	a.Reason = maskText(a.Reason, extra)
	if len(a.Details) > 0 {
		masked := maskText(string(a.Details), extra)
		a.Details = json.RawMessage(masked)
	}
	return a
}

// approvalMessage is the Slack mrkdwn notification text. Untrusted fields are
// masked before truncation, escaped, and mention-neutralised; only the operator
// UIURL is emitted as a Slack link to the approvals inbox.
func approvalMessage(a postgresql.Approval, uiURL string, extra *redact.Registry) string {
	return approvalMessageFor(chatKindSlack, a, uiURL, extra)
}

func approvalMessageFor(kind string, a postgresql.Approval, uiURL string, extra *redact.Registry) string {
	if kind == "" {
		kind = chatKindSlack
	}
	esc := func(s string) string {
		s = chat.BreakMentions(s)
		if kind == chatKindSlack {
			return slackMrkdwnEsc.Replace(s)
		}
		return s
	}
	clean := func(s string) string {
		return esc(oneLineField(maskText(s, extra)))
	}
	ns := clean(a.Namespace)
	run := clean(a.RunName)
	summary := esc(oneLineField(truncateSummary(maskText(a.Summary, extra), maxApprovalSummary)))

	var b strings.Builder
	if run != "" {
		fmt.Fprintf(&b, ":warning: Approval needed in %s for run %s: %s.", ns, run, summary)
	} else {
		fmt.Fprintf(&b, ":warning: Approval needed in %s: %s.", ns, summary)
	}
	if len(a.ApproverGroups) > 0 {
		groups := make([]string, len(a.ApproverGroups))
		for i, g := range a.ApproverGroups {
			groups[i] = clean(g)
		}
		fmt.Fprintf(&b, " Approvers: %s.", strings.Join(groups, ", "))
	}
	fmt.Fprintf(&b, " Rejected automatically at %s if nobody decides.", a.ExpiresAt.UTC().Format("15:04 MST"))
	if base := safeUIURL(uiURL); base != "" {
		if kind == chatKindSlack || kind == "googlechat" {
			fmt.Fprintf(&b, " <%s/?tab=approvals|Review it>", base)
		} else {
			fmt.Fprintf(&b, " [Review it](%s/?tab=approvals)", base)
		}
	}
	return b.String()
}

// renderNoticeText splits a plain notice (such as a workflow completion notice)
// into a Slack-safe header line and an optional Markdown body (formatted and
// mention-neutralised by the chat adapter), masking secrets before splitting.
func renderNoticeText(text string, extra *redact.Registry) (header, body string) {
	return renderNoticeTextFor(chatKindSlack, text, extra)
}

func renderNoticeTextFor(kind, text string, extra *redact.Registry) (header, body string) {
	masked := maskText(text, extra)
	first, rest, hasRest := strings.Cut(masked, "\n")
	if kind == "" || kind == chatKindSlack {
		header = slackSafePlain(first)
	} else {
		header = chat.BreakMentions(first)
	}
	if hasRest {
		body = rest
	}
	return header, body
}
