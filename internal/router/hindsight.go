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

package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"

	"github.com/heddles/agent-orca/internal/memory"
)

const (
	// defaultHindsightRecallTimeout caps recall and bank-ensure calls on the
	// LLM request hot path so a slow Hindsight backend never stalls a turn.
	defaultHindsightRecallTimeout = memory.DefaultRecallTimeout
	// defaultHindsightRetainTimeout caps background retain calls.
	defaultHindsightRetainTimeout = memory.DefaultRetainTimeout
	// hindsightFinalizeWait bounds how long Finalize waits for in-flight
	// background retain goroutines before shutting down.
	hindsightFinalizeWait = 2 * time.Second
	// maxConcurrentHindsightRetains prevents runaway goroutine growth if
	// Hindsight is slow under rapid turns.
	maxConcurrentHindsightRetains = 16

	hindsightOpBank    = memory.OpBank
	hindsightOpRecall  = memory.OpRecall
	hindsightOpRetain  = memory.OpRetain
	hindsightOpReflect = memory.OpReflect

	hindsightBoundaryBank       = memory.BoundaryBank
	hindsightBoundaryRecall     = memory.BoundaryRecall
	hindsightBoundaryReflect    = memory.BoundaryReflect
	hindsightBoundaryTurn       = memory.BoundaryTurn
	hindsightBoundaryCompact    = memory.BoundaryCompact
	hindsightBoundaryClarify    = memory.BoundaryClarify
	hindsightBoundaryConfirmFix = memory.BoundaryConfirmFix
	hindsightBoundaryHandoff    = memory.BoundaryHandoff
	hindsightBoundaryMCP        = memory.BoundaryMCP

	hindsightOutcomeOK      = memory.OutcomeOK
	hindsightOutcomeTimeout = memory.OutcomeTimeout
	hindsightOutcomeError   = memory.OutcomeError
)

func (r *Router) hindsightRecallTimeout() time.Duration {
	if r.cfg != nil && r.cfg.Hindsight.RecallTimeout > 0 {
		return r.cfg.Hindsight.RecallTimeout
	}
	return defaultHindsightRecallTimeout
}

func (r *Router) hindsightRetainTimeout() time.Duration {
	if r.cfg != nil && r.cfg.Hindsight.RetainTimeout > 0 {
		return r.cfg.Hindsight.RetainTimeout
	}
	return defaultHindsightRetainTimeout
}

// classifyHindsightOutcome maps a Hindsight call error onto the low-cardinality
// Prometheus outcome label ("ok", "timeout", "error").
func classifyHindsightOutcome(ctx context.Context, err error) string {
	return memory.ClassifyOutcome(ctx, err)
}

func newMemoryClient(hc HindsightConfig) *memory.Client {
	return memory.NewClient(memory.ClientConfig{
		URL:           hc.URL,
		APIKey:        hc.APIKey,
		RecallTimeout: hc.RecallTimeout,
		RetainTimeout: hc.RetainTimeout,
	})
}

// newHindsightClient builds a hindsight API client for the configured URL with
// a bounded HTTP timeout. When an API key is configured it is sent as a Bearer
// token on every request, which hindsight's ApiKeyTenantExtension requires for
// both REST and MCP.
func newHindsightClient(hc HindsightConfig) *hindsight.APIClient {
	return newMemoryClient(hc).APIClient()
}

func (r *Router) hindsightBankVars() memory.BankTemplateVars {
	return memory.BankTemplateVars{
		TenantID:       r.cfg.TenantID,
		Namespace:      r.cfg.RunNamespace,
		AgentName:      r.cfg.AgentName,
		RunName:        r.cfg.RunName,
		DeploymentName: r.cfg.DeploymentName,
		SessionID:      r.cfg.SessionID,
		Repo:           r.cfg.Repo,
	}
}

// SetOutboxStore configures the shared KV store used to queue failed Hindsight
// retain requests for background retry by the operator's outbox drainer.
func (r *Router) SetOutboxStore(store memory.OutboxStore) {
	r.hindsightMu.Lock()
	r.hindsightOutboxStore = store
	r.hindsightMu.Unlock()
}

func (r *Router) hindsightOutbox() *memory.Outbox {
	r.hindsightMu.Lock()
	store := r.hindsightOutboxStore
	r.hindsightMu.Unlock()
	if store == nil && r.store != nil {
		store = r.store
	}
	if store == nil {
		return nil
	}
	return memory.NewOutbox(store, memory.OutboxConfig{
		DefaultURL: r.cfg.Hindsight.URL,
		APIKey:     r.cfg.Hindsight.APIKey,
	})
}

func (r *Router) hindsightTrustTier() string {
	return memory.NormalizeTrustTier(r.cfg.TrustTier)
}

// ensureHindsightBank creates the recall bank if it does not exist.
// If the bank already exists, it exits gracefully and continues.
func (r *Router) ensureHindsightBank(ctx context.Context) (string, error) {
	return r.ensureHindsightBankForID(ctx, r.hindsightBankID())
}

func (r *Router) ensureHindsightBankForID(ctx context.Context, bankID string) (string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", nil
	}
	if !memory.ValidBankID(bankID) {
		err := errors.New("hindsight bankID Invalid")
		slog.Warn("Invalid hindsight bankID")
		return bankID, err
	}

	elapsed, outcome, err := newMemoryClient(r.cfg.Hindsight).EnsureBank(ctx, bankID)
	r.metrics.RecordHindsightOp(hindsightOpBank, hindsightBoundaryBank, outcome, elapsed)
	if err != nil {
		return bankID, err
	}

	r.hindsightMu.Lock()
	r.hindsightEnsuredBank = bankID
	r.hindsightMu.Unlock()
	return bankID, nil
}

// ensureHindsightBankOnce ensures the recall bank exists at most once per
// bank ID until an attempt succeeds.
func (r *Router) ensureHindsightBankOnce(ctx context.Context) (string, error) {
	return r.ensureHindsightBankOnceForID(ctx, r.hindsightBankID())
}

func (r *Router) ensureHindsightBankOnceForID(ctx context.Context, bankID string) (string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", nil
	}
	if !memory.ValidBankID(bankID) {
		return bankID, errors.New("hindsight bankID Invalid")
	}
	r.hindsightMu.Lock()
	already := r.hindsightEnsuredBank == bankID
	r.hindsightMu.Unlock()
	if already {
		return bankID, nil
	}
	return r.ensureHindsightBankForID(ctx, bankID)
}

// hindsightBankID is the run's recall memory bank: the tenant's ID, then the
// expanded bank template. Every tenant gets its own banks, so a namespace two
// tenants share, or a tenant name an operator reuses, never shares memories.
// Recall never reads from an "--untrusted" partition.
func (r *Router) hindsightBankID() string {
	return memory.RecallBankID(r.cfg.Hindsight.BankIDTemplate, r.hindsightBankVars())
}

// hindsightRetainBankID is the run's retain memory bank. Untrusted runs write
// into "<bank>--untrusted" so external/untrusted inputs cannot poison shared
// agent banks recalled by trusted runs.
func (r *Router) hindsightRetainBankID() string {
	return memory.RetainBankID(r.cfg.Hindsight.BankIDTemplate, r.hindsightBankVars(), r.cfg.TrustTier)
}

// legacyHindsightBankID expands the configured bank template (default
// "{namespace}--{agent-name}": one bank per Agent, scoped by namespace). It is
// the bank name before banks were scoped by tenant.
func (r *Router) legacyHindsightBankID() string {
	return memory.ResolveLegacyBankID(r.cfg.Hindsight.BankIDTemplate, r.hindsightBankVars())
}

// hindsightRecall queries hindsight for relevant memories before an LLM call,
// bounded by RecallTimeout (default 2s).
//
// With a tenant ID it reads the tenant's bank first and, only when that has
// nothing yet, the pre-tenant bank, so memories retained before the upgrade stay
// available. Retains always go to the tenant's bank.
func (r *Router) hindsightRecall(ctx context.Context, query string) (string, error) {
	out, _, _, _, err := r.hindsightRecallDetailed(ctx, query)
	return out, err
}

func (r *Router) hindsightRecallDetailed(ctx context.Context, query string) (string, int, time.Duration, string, error) {
	recallCtx, cancel := context.WithTimeout(ctx, r.hindsightRecallTimeout())
	defer cancel()

	start := time.Now()
	out, count, err := r.hindsightRecallBank(recallCtx, r.hindsightBankID(), query)
	if r.cfg.TenantID != "" && (err != nil || out == "") && recallCtx.Err() == nil {
		if legacy, lcount, lerr := r.hindsightRecallBank(recallCtx, r.legacyHindsightBankID(), query); lerr == nil && legacy != "" {
			out, count, err = legacy, lcount, nil
		}
	}
	elapsed := time.Since(start)
	outcome := classifyHindsightOutcome(recallCtx, err)
	r.metrics.RecordHindsightOp(hindsightOpRecall, hindsightBoundaryRecall, outcome, elapsed)
	return out, count, elapsed, outcome, err
}

func (r *Router) hindsightRecallBank(ctx context.Context, bankID, query string) (string, int, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", 0, errors.New("hindsight is disabled or the URL is empty")
	}

	texts, _, _, err := newMemoryClient(r.cfg.Hindsight).Recall(
		ctx,
		bankID,
		query,
		int32(r.cfg.Hindsight.RecallMaxTokens),
		r.cfg.Hindsight.RecallBudget,
	)
	if err != nil {
		return "", 0, err
	}

	results := make([]string, 0, len(texts))
	for _, text := range texts {
		results = append(results, stripInjectionPatterns(text))
	}
	return strings.Join(results, "\n\n"), len(results), nil
}

// hindsightRetain stores conversation content in hindsight under a unique
// per-turn document ID.
func (r *Router) hindsightRetain(runName, content string) error {
	seq := r.hindsightTurnSeq.Add(1)
	_, _, _, err := r.hindsightRetainBoundary(context.Background(), runName, r.hindsightRetainBankID(), hindsightBoundaryTurn, seq, content)
	return err
}

func (r *Router) buildRetainRequest(runName, bankID, boundary string, seq int64, content string) memory.RetainRequest {
	return memory.RetainRequest{
		BankID:     bankID,
		RunName:    runName,
		Boundary:   boundary,
		Seq:        seq,
		DocumentID: memory.DocumentID(runName, boundary, seq),
		Content:    content,
		Async:      true,
		Provenance: memory.Provenance{
			Run:       runName,
			Agent:     r.cfg.AgentName,
			Namespace: r.cfg.RunNamespace,
			Boundary:  boundary,
			TrustTier: r.hindsightTrustTier(),
			TenantID:  r.cfg.TenantID,
		},
	}
}

func (r *Router) hindsightRetainBoundary(ctx context.Context, runName, bankID, boundary string, seq int64, content string) (string, time.Duration, string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", 0, hindsightOutcomeError, errors.New("hindsight is disabled or the URL is empty")
	}

	docID, elapsed, outcome, err := newMemoryClient(r.cfg.Hindsight).Retain(ctx, r.buildRetainRequest(runName, bankID, boundary, seq, content))
	r.metrics.RecordHindsightOp(hindsightOpRetain, boundary, outcome, elapsed)
	return docID, elapsed, outcome, err
}

// retainAsync dispatches a Hindsight retain call in a bounded background
// goroutine so retaining never blocks the streaming or compaction hot path.
// On transient failure, the request is queued into the shared Redis retry
// outbox so the operator can replay it once Hindsight recovers.
func (r *Router) retainAsync(runName, boundary string, seq int64, content string) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return
	}
	if r.hindsightInFlight.Add(1) > maxConcurrentHindsightRetains {
		r.hindsightInFlight.Add(-1)
		slog.Warn("hindsight retain skipped: too many concurrent background retains",
			"run", runName, "boundary", boundary)
		r.metrics.RecordHindsightOp(hindsightOpRetain, boundary, hindsightOutcomeError, 0)
		return
	}
	bankID := r.hindsightRetainBankID()
	r.hindsightWg.Go(func() {
		defer r.hindsightInFlight.Add(-1)

		ctx, cancel := context.WithTimeout(context.Background(), r.hindsightRetainTimeout())
		defer cancel()

		if ensuredID, err := r.ensureHindsightBankOnceForID(ctx, bankID); err != nil {
			slog.Warn("hindsight bank ensure failed before retain",
				"run", runName, "bankID", ensuredID, "boundary", boundary, "err", err)
		} else if ensuredID != "" {
			r.announceHindsightBank()
		}

		docID, elapsed, outcome, err := r.hindsightRetainBoundary(ctx, runName, bankID, boundary, seq, content)
		if err != nil {
			slog.Warn("hindsight retain failed",
				"run", runName, "bankID", bankID,
				"boundary", boundary, "documentId", docID, "outcome", outcome, "err", err)
			if ob := r.hindsightOutbox(); ob != nil {
				req := r.buildRetainRequest(runName, bankID, boundary, seq, content)
				if queued, qErr := ob.Enqueue(ctx, r.cfg.Hindsight.URL, req, err); qErr != nil {
					slog.Warn("hindsight outbox enqueue failed",
						"run", runName, "bankID", bankID, "boundary", boundary, "err", qErr)
				} else if queued {
					slog.Info("hindsight retain queued in retry outbox",
						"run", runName, "bankID", bankID, "boundary", boundary, "documentId", req.DocumentID)
				}
			}
			r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, boundary, docID, outcome, elapsed, 0, err.Error())
			return
		}
		slog.Info("hindsight retain success",
			"run", runName, "bankID", bankID,
			"boundary", boundary, "documentId", docID, "durationMs", elapsed.Milliseconds())
		r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, boundary, docID, outcome, elapsed, 0, "")
	})
}

// extractClarifyQuestion extracts the human-facing question from a _clarify
// tool call's JSON arguments, returning "" if unavailable.
func extractClarifyQuestion(args string) string {
	var p struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal([]byte(args), &p); err != nil {
		return ""
	}
	return strings.TrimSpace(p.Question)
}

// retainClarifyQA asynchronously retains a human clarification Q&A exchange to
// Hindsight at the _clarify resume boundary (independent of RetainOnEveryTurn).
func (r *Router) retainClarifyQA(question, answer string) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Clarification Q&A (run %s):\n", r.cfg.RunName)
	if q := strings.TrimSpace(question); q != "" {
		fmt.Fprintf(&b, "Question: %s\n", q)
	}
	fmt.Fprintf(&b, "Answer: %s", answer)
	seq := r.hindsightClarifySeq.Add(1)
	r.retainAsync(r.cfg.RunName, hindsightBoundaryClarify, seq, b.String())
}

// retainConfirmedFix asynchronously retains a user-confirmed fix to Hindsight
// at the _confirm_fix boundary (independent of RetainOnEveryTurn).
func (r *Router) retainConfirmedFix(fix stagedFix) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Confirmed fix (run %s, proposal %s, knowledgeBase %s):\n",
		r.cfg.RunName, fix.ProposalID, fix.KnowledgeBase)
	for i, doc := range fix.Documents {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		if doc.ID != "" {
			fmt.Fprintf(&b, "Document %s:\n", doc.ID)
		}
		b.WriteString(strings.TrimSpace(doc.Content))
	}
	seq := r.hindsightConfirmFixSeq.Add(1)
	r.retainAsync(r.cfg.RunName, hindsightBoundaryConfirmFix, seq, b.String())
}

// retainHandoff asynchronously retains an agent handoff decision and context
// summary to Hindsight at the _handoff boundary (independent of RetainOnEveryTurn).
func (r *Router) retainHandoff(targetAgent, successorRun, contextSummary string) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Agent handoff (run %s, from %s to %s, successor %s):\n",
		r.cfg.RunName, r.cfg.AgentName, targetAgent, successorRun)
	if summary := strings.TrimSpace(contextSummary); summary != "" {
		b.WriteString(summary)
	}
	seq := r.hindsightHandoffSeq.Add(1)
	r.retainAsync(r.cfg.RunName, hindsightBoundaryHandoff, seq, b.String())
}

// hindsightReflect queries Hindsight's reflect endpoint over the run's recall
// bank (never reading an "--untrusted" partition), sanitizes the result, and
// records Prometheus metrics and a trace event.
func (r *Router) hindsightReflect(ctx context.Context, query, budget string, maxTokens int32) (string, string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", "", errors.New("hindsight is disabled or the URL is empty")
	}
	bankID := r.hindsightBankID()
	if maxTokens <= 0 {
		maxTokens = int32(r.cfg.Hindsight.RecallMaxTokens)
	}
	text, elapsed, outcome, err := newMemoryClient(r.cfg.Hindsight).Reflect(ctx, bankID, query, budget, maxTokens)
	r.metrics.RecordHindsightOp(hindsightOpReflect, hindsightBoundaryReflect, outcome, elapsed)
	if err != nil {
		r.emitHindsightTraceEventDetail(hindsightOpReflect, bankID, hindsightBoundaryReflect, "", outcome, elapsed, 0, err.Error())
		return bankID, "", err
	}
	sanitized := stripInjectionPatterns(text)
	r.emitHindsightTraceEventDetail(hindsightOpReflect, bankID, hindsightBoundaryReflect, "", outcome, elapsed, 1, "")
	return bankID, sanitized, nil
}

// waitHindsight waits up to hindsightFinalizeWait for any in-flight background
// Hindsight retains to finish during shutdown (Finalize).
func (r *Router) waitHindsight() {
	done := make(chan struct{})
	go func() {
		r.hindsightWg.Wait()
		close(done)
	}()
	timer := time.NewTimer(hindsightFinalizeWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// emitHindsightTraceEvent writes a hindsight memory-system trace event
// (op: bank/recall/retain). Failed operations are surfaced too — they explain
// perceived slowness better than a spinner.
func (r *Router) emitHindsightTraceEvent(op string, failed bool, detail string) {
	outcome := hindsightOutcomeOK
	if failed {
		outcome = hindsightOutcomeError
	}
	r.emitHindsightTraceEventDetail(op, r.hindsightBankID(), op, "", outcome, 0, 0, detail)
}

func (r *Router) emitHindsightTraceEventDetail(op, bankID, boundary, docID, outcome string, duration time.Duration, items int, detail string) {
	if r.cfg.RunName == "" {
		return
	}
	ev := map[string]any{
		"type":   traceEventTypeHindsight,
		"op":     op,
		"bankID": bankID,
	}
	if boundary != "" {
		ev["boundary"] = boundary
	}
	if docID != "" {
		ev["documentId"] = docID
	}
	if outcome != "" {
		ev["outcome"] = outcome
	}
	if duration > 0 {
		ev["durationMs"] = duration.Milliseconds()
	}
	if items > 0 {
		ev["items"] = items
	}
	if outcome != "" && outcome != hindsightOutcomeOK {
		ev["failed"] = true
		ev["reason"] = detail
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	r.emitTraceEventBoth(string(data))
}

// announceHindsightBank emits the one-time bank-ready trace event per run:
// ensureHindsightBank runs on startup/retains but the announcement should
// appear at most once in the trace stream.
func (r *Router) announceHindsightBank() {
	if !r.hindsightAnnounced.CompareAndSwap(false, true) {
		return
	}
	r.emitHindsightTraceEventDetail(hindsightOpBank, r.hindsightBankID(), hindsightBoundaryBank, "", hindsightOutcomeOK, 0, 0, "")
}
