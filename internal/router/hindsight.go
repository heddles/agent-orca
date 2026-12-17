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
	"net"
	"net/http"
	"strings"
	"time"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"
)

const (
	// defaultHindsightRecallTimeout caps recall and bank-ensure calls on the
	// LLM request hot path so a slow Hindsight backend never stalls a turn.
	defaultHindsightRecallTimeout = 2 * time.Second
	// defaultHindsightRetainTimeout caps background retain calls.
	defaultHindsightRetainTimeout = 10 * time.Second
	// hindsightFinalizeWait bounds how long Finalize waits for in-flight
	// background retain goroutines before shutting down.
	hindsightFinalizeWait = 2 * time.Second
	// maxConcurrentHindsightRetains prevents runaway goroutine growth if
	// Hindsight is slow under rapid turns.
	maxConcurrentHindsightRetains = 16

	hindsightOpBank   = "bank"
	hindsightOpRecall = "recall"
	hindsightOpRetain = "retain"

	hindsightBoundaryBank    = "bank"
	hindsightBoundaryRecall  = "recall"
	hindsightBoundaryTurn    = "turn"
	hindsightBoundaryCompact = "compact"

	hindsightOutcomeOK      = "ok"
	hindsightOutcomeTimeout = "timeout"
	hindsightOutcomeError   = "error"
)

// hindsightDocumentID builds a unique, boundary-scoped Hindsight document ID
// so later turns and compaction summaries in the same run never overwrite
// earlier ones (Hindsight treats document_id as an upsert key).
func hindsightDocumentID(runName, boundary string, seq int64) string {
	if runName == "" {
		runName = "unnamed"
	}
	if boundary == "" {
		boundary = hindsightBoundaryTurn
	}
	return fmt.Sprintf("run:%s:%s:%d", runName, boundary, seq)
}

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

// hindsightHTTPClientTimeout picks a bounded HTTP client timeout for the
// generated Hindsight client so no call can hang indefinitely even if a caller
// passes an unbounded context.
func hindsightHTTPClientTimeout(hc HindsightConfig) time.Duration {
	timeout := defaultHindsightRetainTimeout
	if hc.RetainTimeout > 0 {
		timeout = hc.RetainTimeout
	}
	if hc.RecallTimeout > timeout {
		timeout = hc.RecallTimeout
	}
	return timeout
}

// classifyHindsightOutcome maps a Hindsight call error onto the low-cardinality
// Prometheus outcome label ("ok", "timeout", "error").
func classifyHindsightOutcome(ctx context.Context, err error) string {
	if err == nil {
		return hindsightOutcomeOK
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return hindsightOutcomeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return hindsightOutcomeTimeout
	}
	return hindsightOutcomeError
}

// newHindsightClient builds a hindsight API client for the configured URL with
// a bounded HTTP timeout. When an API key is configured it is sent as a Bearer
// token on every request, which hindsight's ApiKeyTenantExtension requires for
// both REST and MCP.
func newHindsightClient(hc HindsightConfig) *hindsight.APIClient {
	cfg := hindsight.NewConfiguration()
	cfg.Servers[0].URL = hc.URL
	cfg.HTTPClient = &http.Client{Timeout: hindsightHTTPClientTimeout(hc)}
	if hc.APIKey != "" {
		cfg.AddDefaultHeader("Authorization", "Bearer "+hc.APIKey)
	}
	return hindsight.NewAPIClient(cfg)
}

// ensureHindsightBank creates the bank if it does not exist.
// If the bank already exists, it exits gracefully and continues.
func (r *Router) ensureHindsightBank(ctx context.Context) (string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", nil
	}
	bankID := r.hindsightBankID()
	if bankID == "" || bankID == "/" {
		err := errors.New("hindsight bankID Invalid")
		slog.Warn("Invalid hindsight bankID")
		return bankID, err
	}

	bankCtx, cancel := context.WithTimeout(ctx, r.hindsightRecallTimeout())
	defer cancel()

	start := time.Now()
	client := newHindsightClient(r.cfg.Hindsight)
	_, _, err := client.BanksAPI.CreateOrUpdateBank(bankCtx, bankID).CreateBankRequest(hindsight.CreateBankRequest{}).Execute()
	elapsed := time.Since(start)
	outcome := classifyHindsightOutcome(bankCtx, err)
	r.metrics.RecordHindsightOp(hindsightOpBank, hindsightBoundaryBank, outcome, elapsed)
	if err != nil {
		return bankID, err
	}

	r.hindsightMu.Lock()
	r.hindsightEnsuredBank = bankID
	r.hindsightMu.Unlock()
	return bankID, nil
}

// ensureHindsightBankOnce ensures the current bank exists at most once per
// bank ID until an attempt succeeds, avoiding a redundant round-trip on every
// LLM turn while still retrying if an earlier attempt failed.
func (r *Router) ensureHindsightBankOnce(ctx context.Context) (string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", nil
	}
	bankID := r.hindsightBankID()
	if bankID == "" || bankID == "/" {
		return bankID, errors.New("hindsight bankID Invalid")
	}
	r.hindsightMu.Lock()
	already := r.hindsightEnsuredBank == bankID
	r.hindsightMu.Unlock()
	if already {
		return bankID, nil
	}
	return r.ensureHindsightBank(ctx)
}

// hindsightBankID is the run's memory bank: the tenant's ID, then the expanded
// bank template. Every tenant gets its own banks, so a namespace two tenants
// share, or a tenant name an operator reuses, never shares memories. A run with
// no tenant ID (labels not stamped, or tenant key prefixes off) keeps the
// unprefixed bank.
func (r *Router) hindsightBankID() string {
	if r.cfg.TenantID == "" {
		return r.legacyHindsightBankID()
	}
	return r.cfg.TenantID + "--" + r.legacyHindsightBankID()
}

// legacyHindsightBankID expands the configured bank template (default
// "{namespace}--{agent-name}": one bank per Agent, scoped by namespace). It is
// the bank name before banks were scoped by tenant.
func (r *Router) legacyHindsightBankID() string {
	tmpl := r.cfg.Hindsight.BankIDTemplate
	if tmpl == "" {
		tmpl = "{namespace}--{agent-name}"
	}
	return strings.NewReplacer(
		"{namespace}", r.cfg.RunNamespace,
		"{agent-name}", r.cfg.AgentName, "{agentName}", r.cfg.AgentName,
		"{run-name}", r.cfg.RunName, "{runName}", r.cfg.RunName,
		"{deployment}", r.cfg.DeploymentName,
	).Replace(tmpl)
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

	client := newHindsightClient(r.cfg.Hindsight)

	// Build recall request.
	recallReq := hindsight.NewRecallRequest(query)
	recallReq.MaxTokens = new(int32(r.cfg.Hindsight.RecallMaxTokens))

	// Call hindsight recall API.
	resp, _, err := client.MemoryAPI.RecallMemories(ctx, bankID).RecallRequest(*recallReq).Execute()
	if err != nil {
		return "", 0, fmt.Errorf("hindsight recall failed for url %s: %w", r.cfg.Hindsight.URL, err)
	}

	// Concatenate sanitized fact texts from results up to RecallBudget.
	var results []string
	for _, result := range resp.Results {
		if r.cfg.Hindsight.RecallBudget > 0 && len(results) == r.cfg.Hindsight.RecallBudget {
			break
		}
		if result.Text != "" {
			results = append(results, stripInjectionPatterns(result.Text))
		}
	}

	return strings.Join(results, "\n\n"), len(results), nil
}

// hindsightRetain stores conversation content in hindsight under a unique
// per-turn document ID.
func (r *Router) hindsightRetain(runName, content string) error {
	seq := r.hindsightTurnSeq.Add(1)
	_, _, _, err := r.hindsightRetainBoundary(context.Background(), runName, r.hindsightBankID(), hindsightBoundaryTurn, seq, content)
	return err
}

func (r *Router) hindsightRetainBoundary(ctx context.Context, runName, bankID, boundary string, seq int64, content string) (string, time.Duration, string, error) {
	if !r.cfg.Hindsight.Enabled || r.cfg.Hindsight.URL == "" {
		return "", 0, hindsightOutcomeError, errors.New("hindsight is disabled or the URL is empty")
	}

	// Use a detached/bounded timeout so a cancelled HTTP stream does not abort
	// a background retain while still bounding how long a stuck endpoint can hold
	// a goroutine.
	retainCtx, retainCancel := context.WithTimeout(ctx, r.hindsightRetainTimeout())
	defer retainCancel()

	docID := hindsightDocumentID(runName, boundary, seq)
	client := newHindsightClient(r.cfg.Hindsight)

	async := true
	retainReq := hindsight.NewRetainRequest([]hindsight.MemoryItem{
		{
			Content:    hindsight.Content{String: new(content)},
			Context:    stringToNullable("agent-run-" + runName),
			DocumentId: stringToNullable(docID),
		},
	})
	retainReq.Async = &async

	start := time.Now()
	_, _, err := client.MemoryAPI.RetainMemories(retainCtx, bankID).RetainRequest(*retainReq).Execute()
	elapsed := time.Since(start)
	outcome := classifyHindsightOutcome(retainCtx, err)
	r.metrics.RecordHindsightOp(hindsightOpRetain, boundary, outcome, elapsed)
	if err != nil {
		return docID, elapsed, outcome, fmt.Errorf("hindsight retain failed for url %s: %w", r.cfg.Hindsight.URL, err)
	}

	return docID, elapsed, outcome, nil
}

// retainAsync dispatches a Hindsight retain call in a bounded background
// goroutine so retaining never blocks the streaming or compaction hot path.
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
	bankID := r.hindsightBankID()
	r.hindsightWg.Go(func() {
		defer r.hindsightInFlight.Add(-1)

		ctx, cancel := context.WithTimeout(context.Background(), r.hindsightRetainTimeout())
		defer cancel()

		if ensuredID, err := r.ensureHindsightBankOnce(ctx); err != nil {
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
			r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, boundary, docID, outcome, elapsed, 0, err.Error())
			return
		}
		slog.Info("hindsight retain success",
			"run", runName, "bankID", bankID,
			"boundary", boundary, "documentId", docID, "durationMs", elapsed.Milliseconds())
		r.emitHindsightTraceEventDetail(hindsightOpRetain, bankID, boundary, docID, outcome, elapsed, 0, "")
	})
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

// stringToNullable converts a string to a hindsight NullableString.
func stringToNullable(s string) hindsight.NullableString {
	return *hindsight.NewNullableString(&s)
}
