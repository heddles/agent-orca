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

type noticeKind string

const (
	noticeKindApprovals noticeKind = "approvals"
	noticeKindWorkflows noticeKind = "workflows"

	maxApprovalSummary = 500
	webhookTimeout     = 10 * time.Second
	schemeHTTPS        = "https"
	schemeHTTP         = "http"
)

var (
	slackNoticeUserIDRe    = regexp.MustCompile(`^[UW][A-Z0-9]{2,30}$`)
	slackNoticeChannelIDRe = regexp.MustCompile(`^[CG][A-Z0-9]{2,30}$`)
	slackMrkdwnEsc         = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// ApprovalDispatcher routes approval and workflow-completion notices to the
// owning tenant's Slack DM or channel configured in TenantConfig
// (spec.notifications.{approvals,workflows}) through that tenant's shared Slack
// app. When no per-tenant destination is configured and the cluster has at most
// one live TenantConfig, it falls back to the legacy operator-wide webhook.
//
// Security invariants:
//   - Only the notice's own tenant's TenantConfig and shared Slack app are used.
//   - A configured per-tenant destination never falls back to the legacy webhook
//     on error or when chat apps are unavailable.
//   - In a multi-tenant cluster (>1 live TenantConfig), the un-scoped legacy
//     webhook fallback is never used, so one tenant's notice can never reach
//     another tenant's channel.
//   - Destination ids come exclusively from TenantConfig in Git/Kubernetes,
//     never from approval, run, workflow or alert payloads.
type ApprovalDispatcher struct {
	Client client.Reader
	Chat   ChatNoticePoster
	// UIURL is the UI's public base URL; approval notices link to its approvals inbox.
	UIURL string
	// Fallback is the legacy operator-wide APPROVALS_NOTIFY_WEBHOOK_URL notifier.
	Fallback ApprovalNotifier
	// TextFallback is the legacy operator-wide TextNotifier (usually the same
	// WebhookApprovalNotifier as Fallback).
	TextFallback TextNotifier

	mu sync.RWMutex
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
	tenantID, target, allowFallback, err := d.resolveNoticeTarget(ctx, a.TenantID, a.Namespace, noticeKindApprovals)
	if err != nil {
		return err
	}
	if target != nil {
		return d.sendToTarget(ctx, tenantID, target, func(extra *redact.Registry) (string, string) {
			return approvalMessage(a, d.UIURL, extra), ""
		})
	}
	if allowFallback && d.Fallback != nil {
		return d.Fallback.NotifyApproval(ctx, a)
	}
	return nil
}

// NotifyText implements TextNotifier.
func (d *ApprovalDispatcher) NotifyText(ctx context.Context, tenantID, namespace, text string) error {
	resolvedTenantID, target, allowFallback, err := d.resolveNoticeTarget(ctx, tenantID, namespace, noticeKindWorkflows)
	if err != nil {
		return err
	}
	if target != nil {
		return d.sendToTarget(ctx, resolvedTenantID, target, func(extra *redact.Registry) (string, string) {
			return renderNoticeText(text, extra)
		})
	}
	if allowFallback && d.TextFallback != nil {
		return d.TextFallback.NotifyText(ctx, tenantID, namespace, text)
	}
	return nil
}

// resolveNoticeTarget finds the owning TenantConfig and its configured target
// for kind. On any ambiguity, cross-tenant mismatch, or list failure it returns
// an error with allowFallback=false so nothing leaks to another tenant or the
// legacy webhook.
func (d *ApprovalDispatcher) resolveNoticeTarget(
	ctx context.Context, tenantID, namespace string, kind noticeKind,
) (resolvedTenantID string, target *agentorcav1alpha1.TenantNoticeTarget, allowFallback bool, err error) {
	if d.Client == nil {
		return "", nil, true, nil
	}
	var list agentorcav1alpha1.TenantConfigList
	if err := d.Client.List(ctx, &list); err != nil {
		return "", nil, false, fmt.Errorf("listing TenantConfigs: %w", err)
	}
	live := make([]*agentorcav1alpha1.TenantConfig, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			live = append(live, &list.Items[i])
		}
	}

	var owner *agentorcav1alpha1.TenantConfig
	if tenantID != "" {
		for _, tc := range live {
			if tenancy.TenantIDOf(tc) == tenantID {
				owner = tc
				break
			}
		}
		if owner == nil {
			if len(live) == 0 {
				return "", nil, true, nil
			}
			return "", nil, false, fmt.Errorf("tenant %q not found", tenantID)
		}
		if namespace != "" && !slices.Contains(owner.Spec.AllowedNamespaces, namespace) {
			return "", nil, false, fmt.Errorf("namespace %q does not belong to tenant %q", namespace, tenantID)
		}
		resolvedTenantID = tenantID
	} else if namespace != "" {
		ids, claims := tenancy.NamespaceClaimants(list.Items, namespace)
		if claims > 1 {
			return "", nil, false, fmt.Errorf("namespace %q is shared by %d tenants and the notice has no tenant ID", namespace, claims)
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

	if owner != nil && owner.Spec.Notifications != nil {
		switch kind {
		case noticeKindApprovals:
			target = owner.Spec.Notifications.Approvals
		case noticeKindWorkflows:
			target = owner.Spec.Notifications.Workflows
		}
		if target != nil {
			return resolvedTenantID, target, false, nil
		}
	}

	if len(live) > 1 {
		if d.Fallback != nil || d.TextFallback != nil {
			logf.FromContext(ctx).Info(
				"skipping legacy webhook fallback in multi-tenant cluster: configure TenantConfig spec.notifications",
				"kind", string(kind), "tenantID", resolvedTenantID, "namespace", namespace,
			)
		}
		return resolvedTenantID, nil, false, nil
	}
	return resolvedTenantID, nil, true, nil
}

func (d *ApprovalDispatcher) sendToTarget(
	ctx context.Context, tenantID string, target *agentorcav1alpha1.TenantNoticeTarget,
	render func(*redact.Registry) (header, body string),
) error {
	c := d.chat()
	if c == nil {
		return errors.New("chat apps are not available on this installation: they need the database")
	}
	if tenantID == "" {
		return errors.New("the tenant has no id yet, so its chat app cannot be used")
	}
	if target.Slack == nil {
		return errors.New("notification target has no slack configuration")
	}
	s := target.Slack
	if strings.TrimSpace(s.App) == "" {
		return errors.New("notification target has no slack app name")
	}
	hasUser, hasChan := s.UserID != "", s.ChannelID != ""
	if hasUser == hasChan {
		return errors.New("notification target must set exactly one of slack.userID and slack.channelID")
	}
	if hasUser {
		if !slackNoticeUserIDRe.MatchString(s.UserID) {
			return errors.New("notification target slack.userID is not a valid Slack member id")
		}
		return c.PostDirectToApp(ctx, tenantID, chatKindSlack, s.App, s.UserID, render)
	}
	if !slackNoticeChannelIDRe.MatchString(s.ChannelID) {
		return errors.New("notification target slack.channelID is not a valid Slack channel id")
	}
	return c.PostToApp(ctx, tenantID, chatKindSlack, s.App, s.ChannelID, render)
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
	clean := func(s string) string {
		return slackSafePlain(oneLineField(maskText(s, extra)))
	}
	ns := clean(a.Namespace)
	run := clean(a.RunName)
	summary := slackSafePlain(oneLineField(truncateSummary(maskText(a.Summary, extra), maxApprovalSummary)))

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
		fmt.Fprintf(&b, " <%s/?tab=approvals|Review it>", base)
	}
	return b.String()
}

// renderNoticeText splits a plain notice (such as a workflow completion notice)
// into a Slack-safe header line and an optional Markdown body (formatted and
// mention-neutralised by the chat adapter), masking secrets before splitting.
func renderNoticeText(text string, extra *redact.Registry) (header, body string) {
	masked := maskText(text, extra)
	first, rest, hasRest := strings.Cut(masked, "\n")
	header = slackSafePlain(first)
	if hasRest {
		body = rest
	}
	return header, body
}
