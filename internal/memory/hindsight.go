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

// Package memory provides the shared Hindsight memory client, bank/document ID
// helpers, provenance metadata, and bounded LLM-free terminal run digests used
// by both the model-router and the AgentRun controller.
package memory

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"
)

const (
	// DefaultRecallTimeout caps recall and bank-ensure calls on the LLM request
	// hot path so a slow Hindsight backend never stalls a turn.
	DefaultRecallTimeout = 2 * time.Second
	// DefaultRetainTimeout caps background and terminal-digest retain calls.
	DefaultRetainTimeout = 10 * time.Second
	// DefaultReflectTimeout caps explicit memory_reflect calls (which invoke
	// Hindsight's extraction/synthesis LLM).
	DefaultReflectTimeout = 15 * time.Second
	// DefaultMaxContentBytes caps retained document payloads to bound storage
	// and extraction latency.
	DefaultMaxContentBytes = 16 * 1024
	// DefaultBankIDTemplate scopes one bank per Agent within a namespace.
	DefaultBankIDTemplate = "{namespace}--{agent-name}"

	// Operation label values for Prometheus metrics and trace events.
	OpBank    = "bank"
	OpRecall  = "recall"
	OpRetain  = "retain"
	OpReflect = "reflect"

	// Boundary label values for Prometheus metrics, document IDs, and provenance.
	BoundaryBank       = "bank"
	BoundaryRecall     = "recall"
	BoundaryReflect    = "reflect"
	BoundaryTurn       = "turn"
	BoundaryCompact    = "compact"
	BoundaryTerminal   = "terminal"
	BoundaryClarify    = "clarify"
	BoundaryConfirmFix = "confirm_fix"
	BoundaryHandoff    = "handoff"
	BoundaryMCP        = "mcp"

	// Outcome label values for Prometheus metrics and trace events.
	OutcomeOK      = "ok"
	OutcomeTimeout = "timeout"
	OutcomeError   = "error"

	// Trust tier classifications stored in Hindsight provenance metadata.
	TrustTierTrusted   = "trusted"
	TrustTierStandard  = "standard"
	TrustTierUntrusted = "untrusted"

	// UntrustedBankSuffix isolates untrusted runs into a dedicated bank
	// partition so external/untrusted inputs cannot poison shared agent banks.
	UntrustedBankSuffix = "--untrusted"

	truncationMarker = "\n...[truncated]"
)

// BankTemplateVars holds the substitution variables used to expand a Hindsight
// bank ID template.
type BankTemplateVars struct {
	TenantID       string
	Namespace      string
	AgentName      string
	RunName        string
	DeploymentName string
	SessionID      string
	Repo           string
}

// SanitizeBankSegment normalizes a dynamic bank template segment (such as a
// "owner/repo" slug or session ID) so it cannot introduce URL path separators
// or whitespace into Hindsight's /banks/{bank_id} endpoint.
func SanitizeBankSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range s {
		switch r {
		case '/', '\\', ' ', '\t', '\n', '\r':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			b.WriteRune(r)
			lastDash = false
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// ResolveLegacyBankID expands tmpl without a tenant prefix. When tmpl is empty
// DefaultBankIDTemplate is used.
func ResolveLegacyBankID(tmpl string, vars BankTemplateVars) string {
	if tmpl == "" {
		tmpl = DefaultBankIDTemplate
	}
	session := SanitizeBankSegment(vars.SessionID)
	repo := SanitizeBankSegment(vars.Repo)
	return strings.NewReplacer(
		"{namespace}", vars.Namespace,
		"{agent-name}", vars.AgentName, "{agentName}", vars.AgentName,
		"{run-name}", vars.RunName, "{runName}", vars.RunName,
		"{deployment}", vars.DeploymentName,
		"{sessionId}", session, "{session-id}", session,
		"{repo}", repo,
	).Replace(tmpl)
}

// ResolveBankID resolves the tenant-scoped bank ID. When vars.TenantID is set
// the bank is prefixed with "<tenantID>--" so distinct tenants never share
// memories even when sharing a namespace or template.
func ResolveBankID(tmpl string, vars BankTemplateVars) string {
	legacy := ResolveLegacyBankID(tmpl, vars)
	if vars.TenantID == "" {
		return legacy
	}
	return vars.TenantID + "--" + legacy
}

// NormalizeTrustTier canonicalizes raw into one of TrustTierTrusted,
// TrustTierStandard, or TrustTierUntrusted, defaulting to TrustTierStandard.
func NormalizeTrustTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case TrustTierTrusted:
		return TrustTierTrusted
	case TrustTierUntrusted:
		return TrustTierUntrusted
	default:
		return TrustTierStandard
	}
}

// RetainBankID resolves the bank ID a run writes memories to, partitioning
// untrusted runs into "<bank>--untrusted" so untrusted one-shot or inbound
// inputs cannot poison shared agent banks read by trusted runs.
func RetainBankID(tmpl string, vars BankTemplateVars, trustTier string) string {
	base := ResolveBankID(tmpl, vars)
	if !ValidBankID(base) {
		return base
	}
	if NormalizeTrustTier(trustTier) == TrustTierUntrusted && !strings.HasSuffix(base, UntrustedBankSuffix) {
		return base + UntrustedBankSuffix
	}
	return base
}

// RecallBankID resolves the bank ID a run recalls memories from. It always
// targets the shared (trusted/standard) bank and never reads from an untrusted
// partition, keeping recalled memory free of untrusted writes.
func RecallBankID(tmpl string, vars BankTemplateVars) string {
	return ResolveBankID(tmpl, vars)
}

// ValidBankID reports whether bankID is usable in Hindsight API paths.
func ValidBankID(bankID string) bool {
	return bankID != "" && bankID != "/"
}

// DocumentID builds a unique, boundary-scoped Hindsight document ID so later
// turns and compaction summaries in the same run never overwrite earlier ones
// (Hindsight treats document_id as an upsert key).
func DocumentID(runName, boundary string, seq int64) string {
	if runName == "" {
		runName = "unnamed"
	}
	if boundary == "" {
		boundary = BoundaryTurn
	}
	return fmt.Sprintf("run:%s:%s:%d", runName, boundary, seq)
}

// TerminalDocumentID builds the deterministic, idempotent document ID for a
// run's operator-emitted terminal digest so retries upsert the same record
// without duplicating it.
func TerminalDocumentID(runName string) string {
	if runName == "" {
		runName = "unnamed"
	}
	return fmt.Sprintf("run:%s:%s", runName, BoundaryTerminal)
}

// Provenance identifies the origin and trust tier of a retained Hindsight
// memory item.
type Provenance struct {
	Run       string `json:"run,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Boundary  string `json:"boundary,omitempty"`
	TrustTier string `json:"trustTier,omitempty"`
	TenantID  string `json:"tenantId,omitempty"`
}

// Metadata returns the non-empty provenance fields formatted for Hindsight's
// MemoryItem.Metadata map.
func (p Provenance) Metadata() map[string]string {
	m := make(map[string]string, 7)
	if p.Run != "" {
		m["run"] = p.Run
	}
	if p.Agent != "" {
		m["agent"] = p.Agent
	}
	if p.Namespace != "" {
		m["namespace"] = p.Namespace
	}
	if p.Phase != "" {
		m["phase"] = p.Phase
	}
	if p.Boundary != "" {
		m["boundary"] = p.Boundary
	}
	if p.TrustTier != "" {
		m["trust_tier"] = p.TrustTier
	}
	if p.TenantID != "" {
		m["tenant_id"] = p.TenantID
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// Tags returns low-cardinality Hindsight tags derived from provenance fields
// for downstream filtering and trust-tier partitioning.
func (p Provenance) Tags() []string {
	var tags []string
	if p.Boundary != "" {
		tags = append(tags, "boundary:"+p.Boundary)
	}
	if p.TrustTier != "" {
		tags = append(tags, "trust_tier:"+p.TrustTier)
	}
	if p.Phase != "" {
		tags = append(tags, "phase:"+strings.ToLower(p.Phase))
	}
	return tags
}

// TruncateUTF8 clips s to at most maxBytes bytes without splitting a UTF-8
// rune, appending a truncation marker when clipped. A non-positive maxBytes
// disables truncation.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationMarker) {
		return cutUTF8(s, maxBytes)
	}
	return cutUTF8(s, maxBytes-len(truncationMarker)) + truncationMarker
}

func cutUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// ClassifyOutcome maps a Hindsight call error onto the low-cardinality
// Prometheus outcome label ("ok", "timeout", "error").
func ClassifyOutcome(ctx context.Context, err error) string {
	if err == nil {
		return OutcomeOK
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return OutcomeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return OutcomeTimeout
	}
	return OutcomeError
}

// ClientConfig configures a shared Hindsight Client.
type ClientConfig struct {
	URL             string
	APIKey          string
	RecallTimeout   time.Duration
	RetainTimeout   time.Duration
	MaxContentBytes int
}

// Client wraps the generated Hindsight REST API client with bounded timeouts,
// bounded payload sizes, unique document IDs, and provenance metadata.
type Client struct {
	cfg ClientConfig
	api *hindsight.APIClient
}

// NewClient constructs a bounded Hindsight client for cfg.
func NewClient(cfg ClientConfig) *Client {
	c := &Client{cfg: cfg}
	hcfg := hindsight.NewConfiguration()
	hcfg.Servers[0].URL = cfg.URL
	hcfg.HTTPClient = &http.Client{Timeout: c.HTTPClientTimeout()}
	if cfg.APIKey != "" {
		hcfg.AddDefaultHeader("Authorization", "Bearer "+cfg.APIKey)
	}
	c.api = hindsight.NewAPIClient(hcfg)
	return c
}

// APIClient returns the underlying generated Hindsight client.
func (c *Client) APIClient() *hindsight.APIClient {
	return c.api
}

// RecallTimeout returns the configured recall/bank-ensure timeout or the default.
func (c *Client) RecallTimeout() time.Duration {
	if c.cfg.RecallTimeout > 0 {
		return c.cfg.RecallTimeout
	}
	return DefaultRecallTimeout
}

// RetainTimeout returns the configured retain timeout or the default.
func (c *Client) RetainTimeout() time.Duration {
	if c.cfg.RetainTimeout > 0 {
		return c.cfg.RetainTimeout
	}
	return DefaultRetainTimeout
}

// MaxContentBytes returns the maximum retained content byte size or the default.
func (c *Client) MaxContentBytes() int {
	if c.cfg.MaxContentBytes > 0 {
		return c.cfg.MaxContentBytes
	}
	return DefaultMaxContentBytes
}

// HTTPClientTimeout returns a bounded HTTP client timeout covering recall,
// retain, and reflect calls so no call can hang indefinitely even with an
// unbounded context.
func (c *Client) HTTPClientTimeout() time.Duration {
	timeout := DefaultReflectTimeout
	if rt := c.RetainTimeout(); rt > timeout {
		timeout = rt
	}
	if rt := c.RecallTimeout(); rt > timeout {
		timeout = rt
	}
	return timeout
}

// EnsureBank creates or updates bankID using a bounded recall timeout.
func (c *Client) EnsureBank(ctx context.Context, bankID string) (time.Duration, string, error) {
	if c.cfg.URL == "" {
		return 0, OutcomeError, errors.New("hindsight URL is empty")
	}
	if !ValidBankID(bankID) {
		return 0, OutcomeError, errors.New("hindsight bankID is invalid")
	}
	bankCtx, cancel := context.WithTimeout(ctx, c.RecallTimeout())
	defer cancel()

	start := time.Now()
	_, _, err := c.api.BanksAPI.CreateOrUpdateBank(bankCtx, bankID).CreateBankRequest(hindsight.CreateBankRequest{}).Execute()
	elapsed := time.Since(start)
	outcome := ClassifyOutcome(bankCtx, err)
	return elapsed, outcome, err
}

// Recall queries bankID for up to budget memory texts within maxTokens.
// Callers are responsible for bounding ctx (e.g. via RecallTimeout) when
// combining primary and legacy bank lookups under a single deadline.
func (c *Client) Recall(ctx context.Context, bankID, query string, maxTokens int32, budget int) ([]string, time.Duration, string, error) {
	if c.cfg.URL == "" {
		return nil, 0, OutcomeError, errors.New("hindsight URL is empty")
	}
	recallReq := hindsight.NewRecallRequest(query)
	if maxTokens > 0 {
		recallReq.MaxTokens = new(maxTokens)
	}
	start := time.Now()
	resp, _, err := c.api.MemoryAPI.RecallMemories(ctx, bankID).RecallRequest(*recallReq).Execute()
	elapsed := time.Since(start)
	outcome := ClassifyOutcome(ctx, err)
	if err != nil {
		return nil, elapsed, outcome, fmt.Errorf("hindsight recall failed for url %s: %w", c.cfg.URL, err)
	}

	var texts []string
	for _, result := range resp.Results {
		if budget > 0 && len(texts) == budget {
			break
		}
		if result.Text != "" {
			texts = append(texts, result.Text)
		}
	}
	return texts, elapsed, outcome, nil
}

// Reflect asks Hindsight to synthesize an answer over bankID's world facts,
// experiences, observations, and mental models within a bounded timeout.
func (c *Client) Reflect(ctx context.Context, bankID, query, budget string, maxTokens int32) (string, time.Duration, string, error) {
	if c.cfg.URL == "" {
		return "", 0, OutcomeError, errors.New("hindsight URL is empty")
	}
	if !ValidBankID(bankID) {
		return "", 0, OutcomeError, errors.New("hindsight bankID is invalid")
	}
	reflectCtx, cancel := context.WithTimeout(ctx, DefaultReflectTimeout)
	defer cancel()

	req := hindsight.NewReflectRequest(query)
	if maxTokens > 0 {
		req.SetMaxTokens(maxTokens)
	}
	switch strings.ToLower(strings.TrimSpace(budget)) {
	case "low", "mid", "high":
		req.SetBudget(hindsight.Budget(strings.ToLower(strings.TrimSpace(budget))))
	}

	start := time.Now()
	resp, _, err := c.api.MemoryAPI.Reflect(reflectCtx, bankID).ReflectRequest(*req).Execute()
	elapsed := time.Since(start)
	outcome := ClassifyOutcome(reflectCtx, err)
	if err != nil {
		return "", elapsed, outcome, fmt.Errorf("hindsight reflect failed for url %s: %w", c.cfg.URL, err)
	}
	return resp.GetText(), elapsed, outcome, nil
}

// RetainRequest describes one bounded, provenance-tagged Hindsight retain call.
type RetainRequest struct {
	BankID     string     `json:"bankId"`
	RunName    string     `json:"runName,omitempty"`
	Boundary   string     `json:"boundary,omitempty"`
	Seq        int64      `json:"seq,omitempty"`
	DocumentID string     `json:"documentId,omitempty"`
	Content    string     `json:"content"`
	Context    string     `json:"context,omitempty"`
	Provenance Provenance `json:"provenance"`
	Async      bool       `json:"async,omitempty"`
}

// Retain stores a single memory item in bankID, enforcing MaxContentBytes and
// attaching provenance metadata and tags.
func (c *Client) Retain(ctx context.Context, req RetainRequest) (string, time.Duration, string, error) {
	if c.cfg.URL == "" {
		return "", 0, OutcomeError, errors.New("hindsight URL is empty")
	}
	if !ValidBankID(req.BankID) {
		return "", 0, OutcomeError, errors.New("hindsight bankID is invalid")
	}

	retainCtx, cancel := context.WithTimeout(ctx, c.RetainTimeout())
	defer cancel()

	docID := req.DocumentID
	if docID == "" {
		docID = DocumentID(req.RunName, req.Boundary, req.Seq)
	}
	itemCtx := req.Context
	if itemCtx == "" && req.RunName != "" {
		itemCtx = "agent-run-" + req.RunName
	}

	item := hindsight.MemoryItem{
		Content:    hindsight.Content{String: new(TruncateUTF8(req.Content, c.MaxContentBytes()))},
		DocumentId: stringToNullable(docID),
		Metadata:   req.Provenance.Metadata(),
		Tags:       req.Provenance.Tags(),
	}
	if itemCtx != "" {
		item.Context = stringToNullable(itemCtx)
	}

	retainReq := hindsight.NewRetainRequest([]hindsight.MemoryItem{item})
	retainReq.Async = new(req.Async)

	start := time.Now()
	_, _, err := c.api.MemoryAPI.RetainMemories(retainCtx, req.BankID).RetainRequest(*retainReq).Execute()
	elapsed := time.Since(start)
	outcome := ClassifyOutcome(retainCtx, err)
	if err != nil {
		return docID, elapsed, outcome, fmt.Errorf("hindsight retain failed for url %s: %w", c.cfg.URL, err)
	}
	return docID, elapsed, outcome, nil
}

func stringToNullable(s string) hindsight.NullableString {
	return *hindsight.NewNullableString(&s)
}
