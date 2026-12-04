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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// POST /hooks/{id}: start a run of one agent from outside. There is no session:
// the request is authenticated by an HMAC over the timestamp and body, made
// with the key derived from the trigger's secret (docs/integrations.md).
//
// Order of the checks, cheapest and least revealing first. An unknown, disabled
// or deleted trigger is the same 404, so ids cannot be probed; a bad
// timestamp or signature is 401 and reaches neither the rate limiter nor the
// cluster. Everything after the lookup runs as the tenant the trigger row names,
// with the runner role at most, in the trigger's namespace only.

const (
	// HookSignatureHeader carries "sha256=" and the hex HMAC-SHA256 of
	// "<timestamp>.<body>".
	HookSignatureHeader = "X-AgentOrca-Signature"
	// HookTimestampHeader carries the Unix time, in seconds, the sender signed.
	HookTimestampHeader = "X-AgentOrca-Timestamp"

	// HookMaxBodyBytes is the largest body a hook takes.
	HookMaxBodyBytes = 64 << 10
	// HookReplayWindow is how far a timestamp may be from the operator's clock.
	HookReplayWindow = 5 * time.Minute

	// LabelTriggerID marks a run a trigger started.
	LabelTriggerID = "agentorca.io/trigger"
	// TriggerActorPrefix starts the created-by value of such a run.
	TriggerActorPrefix = "trigger:"
)

// hookState is what the hook endpoint keeps between requests.
type hookState struct {
	once    sync.Once
	limiter *RateLimiter
	replay  *replayCache

	refusalMu   sync.Mutex
	lastRefusal map[string]time.Time

	// now and tenant are replaced in tests. A nil tenant resolves through the
	// TenantConfig registry.
	now    func() time.Time
	tenant func(tenantID string) (*TenantIdentity, bool)
}

func (h *hookState) init() {
	h.once.Do(func() {
		h.limiter = NewRateLimiter()
		h.replay = &replayCache{seen: map[string]time.Time{}}
		h.lastRefusal = map[string]time.Time{}
		if h.now == nil {
			h.now = time.Now
		}
	})
}

// refusalDue reports whether a refused request of trigger id should be written to the
// store now: at most one write a second per trigger.
func (h *hookState) refusalDue(id string, now time.Time) bool {
	h.refusalMu.Lock()
	defer h.refusalMu.Unlock()
	if last, ok := h.lastRefusal[id]; ok && now.Sub(last) < time.Second {
		return false
	}
	if len(h.lastRefusal) > 4096 {
		clear(h.lastRefusal)
	}
	h.lastRefusal[id] = now
	return true
}

// replayCache remembers the signatures accepted inside the replay window, so an
// intercepted request cannot be sent again while its timestamp is still fresh.
// It is per process: with several replicas a replay may land on another one
// (documented in docs/integrations.md).
type replayCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// add records key until expires and reports false when it was already there.
func (c *replayCache) add(key string, now, expires time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, exp := range c.seen {
		if now.After(exp) {
			delete(c.seen, k)
		}
	}
	if _, dup := c.seen[key]; dup {
		return false
	}
	c.seen[key] = expires
	return true
}

func (c *replayCache) forget(key string) {
	c.mu.Lock()
	delete(c.seen, key)
	c.mu.Unlock()
}

// SignHook returns the signature header value for a request: what a sender
// computes. key is postgresql.SigningKeyFor(secret).
func SignHook(key, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(timestamp))
	m.Write([]byte("."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// verifyHookSignature compares header with the signature of the request in constant time.
func verifyHookSignature(key, timestamp string, body []byte, header string) bool {
	got, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if err != nil || !strings.HasPrefix(header, "sha256=") {
		return false
	}
	want, _ := hex.DecodeString(strings.TrimPrefix(SignHook(key, timestamp, body), "sha256="))
	return hmac.Equal(got, want)
}

// tenantForHook is the identity a trigger's runs are made under: the tenant the
// trigger row names if it is still active, limited to the runner role. A
// suspended or deleted tenant yields false.
func (s *UIServer) tenantForHook(tenantID string) (*TenantIdentity, bool) {
	if s.hooks.tenant != nil {
		return s.hooks.tenant(tenantID)
	}
	a := s.externalAuth
	tc := a.tenantConfigByID(tenantID)
	if tc == nil || a.checkTenant(tenantID, tc.Name) != nil {
		return nil, false
	}
	namespaces := slices.Clone(tc.Spec.AllowedNamespaces)
	id := &TenantIdentity{
		TenantID:      tenantID,
		TenantName:    tc.Name,
		Namespaces:    namespaces,
		AllowedAgents: slices.Clone(tc.Spec.AllowedAgents),
		Roles:         tenancy.RoleRunner.Expand(),
	}
	if len(namespaces) > 0 {
		id.Namespace = namespaces[0]
	}
	return attachQuotaFields(id, tc), true
}

func (s *UIServer) handleHook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.hooks.init()
	id := r.PathValue("id")
	store := s.triggerSource()
	if store == nil || !postgresql.ValidTriggerID(id) {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	t, err := store.GetTrigger(postgresql.WithPlatform(r.Context()), id)
	if errors.Is(err, postgresql.ErrTriggerNotFound) || (err == nil && !t.Enabled) {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("reading a trigger", "trigger", id, "err", err)
		jsonError(w, "trigger lookup failed", http.StatusInternalServerError)
		return
	}

	if r.ContentLength > HookMaxBodyBytes {
		jsonError(w, fmt.Sprintf("the body is over %d bytes", HookMaxBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}
	body, err := readAllLimited(w, r, HookMaxBodyBytes)
	if err != nil {
		jsonError(w, fmt.Sprintf("the body is unreadable or over %d bytes", HookMaxBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}

	now := s.hooks.now()
	auth := authenticateHook(r, t, body, now)
	if !auth.ok {
		s.refuseHook(r, store, t, auth.msg, now)
		jsonError(w, auth.msg, auth.status)
		return
	}
	// AgentOrca's own signature may be used once; the other schemes name their
	// deliveries and are de-duplicated by that name instead (below).
	replayKey := auth.replayKey
	if replayKey != "" && !s.hooks.replay.add(replayKey, now, now.Add(2*HookReplayWindow)) {
		jsonError(w, "this request was already received", http.StatusUnauthorized)
		return
	}
	if wait, ok := s.hooks.limiter.Allow("trigger:"+t.ID, t.RateLimitPerMin); !ok {
		if replayKey != "" {
			s.hooks.replay.forget(replayKey)
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
		jsonError(w, "rate limit of this trigger exceeded", http.StatusTooManyRequests)
		return
	}

	ev := hookEvent{Payload: body, DeliveryID: auth.deliveryID}
	if wantsCloudEvent(r, t) {
		data, ce, status, msg := parseCloudEvent(r, body)
		if status != 0 {
			jsonError(w, msg, status)
			return
		}
		ev.Payload = data
		ev.DeliveryID = truncateDeliveryID(ce.ID)
		ev.Annotations = map[string]string{annotationCEID: ce.ID, annotationCEType: ce.Type, annotationCESource: ce.Source}
	}

	identity, ok := s.tenantForHook(t.TenantID)
	if !ok {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	ctx := contextWithTenant(r.Context(), identity)
	res, status, msg := s.fireTrigger(ctx, store, t, identity, ev, now)
	if status != 0 {
		if replayKey != "" && (status >= http.StatusInternalServerError || status == http.StatusTooManyRequests) {
			s.hooks.replay.forget(replayKey)
		}
		jsonError(w, msg, status)
		return
	}
	if !res.Duplicate {
		if err := store.RecordTriggerFire(postgresql.WithPlatform(r.Context()), t.ID, now); err != nil {
			slog.Warn("recording a trigger fire", "trigger", t.ID, "err", err)
		}
	}
	writeFireResult(w, t, res)
}

// refuseHook counts a request that failed authentication, at most once a second per
// trigger so an unsigned flood cannot turn into a flood of writes.
func (s *UIServer) refuseHook(r *http.Request, store triggerStore, t postgresql.Trigger, reason string, now time.Time) {
	if !s.hooks.refusalDue(t.ID, now) {
		return
	}
	if err := store.RecordTriggerRefusal(postgresql.WithPlatform(r.Context()), t.ID, reason, now); err != nil {
		slog.Warn("recording a trigger refusal", "trigger", t.ID, "err", err)
	}
}

// hookInput picks the run's input from the body: all of it, or the value at
// the trigger's dotted JSON path. It returns an HTTP status (0 for none) and
// message when the body does not fit the trigger.
func hookInput(body []byte, path string) (string, int, string) {
	text := strings.TrimSpace(string(body))
	if path == "" {
		if text == "" {
			return "", http.StatusUnprocessableEntity, "the body is empty"
		}
		return text, 0, ""
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", http.StatusUnprocessableEntity, "this trigger reads the input from a JSON field, but the body is not JSON"
	}
	for seg := range strings.SplitSeq(path, ".") {
		switch v := doc.(type) {
		case map[string]any:
			next, ok := v[seg]
			if !ok {
				return "", http.StatusUnprocessableEntity, "the body has no field " + path
			}
			doc = next
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(v) {
				return "", http.StatusUnprocessableEntity, "the body has no field " + path
			}
			doc = v[i]
		default:
			return "", http.StatusUnprocessableEntity, "the body has no field " + path
		}
	}
	switch v := doc.(type) {
	case string:
		text = strings.TrimSpace(v)
	case nil:
		text = ""
	default:
		b, _ := json.Marshal(v)
		text = string(b)
	}
	if text == "" {
		return "", http.StatusUnprocessableEntity, "the field " + path + " is empty"
	}
	return text, 0, ""
}

// readAllLimited reads at most max bytes of the body and fails when there are more.
func readAllLimited(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, max))
}

// contextWithTenant puts a tenant identity on ctx, as the auth middleware does.
func contextWithTenant(ctx context.Context, t *TenantIdentity) context.Context {
	return context.WithValue(ctx, tenantIdentityKey, t)
}

// isPublicEndpoint is true for the paths that carry their own authentication
// and so are served without a session.
func isPublicEndpoint(path string) bool {
	return strings.HasPrefix(path, "/hooks/") || inboundAuthPublic(path)
}
