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
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// msgTriggerNotFound answers a hook that names no trigger (or one the caller may
// not fire): the same words either way, so the answer says nothing about which.
const msgTriggerNotFound = "not found"

// Event sources: what POST /hooks/{id} accepts besides AgentOrca's own HMAC.
//
//	bearer             Authorization: Bearer <secret>                    (RFC 6750)
//	standard_webhooks  webhook-id, webhook-timestamp, webhook-signature  (standardwebhooks.com)
//	protocol cloudevents  CloudEvents 1.0 HTTP binding, structured or binary
//
// A request is authenticated first, over the raw body; only then is it parsed.

const (
	// Standard Webhooks headers.
	swIDHeader        = "webhook-id"
	swTimestampHeader = "webhook-timestamp"
	swSignatureHeader = "webhook-signature"

	// IdempotencyKeyHeader is honoured as a delivery id when the sender sets no
	// webhook-id or CloudEvents id.
	IdempotencyKeyHeader = "Idempotency-Key"

	cloudEventsJSON      = "application/cloudevents+json"
	cloudEventsBatchJSON = "application/cloudevents-batch+json"

	// Annotations a CloudEvent leaves on the workflow it starts.
	annotationCEID     = "agentorca.io/ce-id"
	annotationCEType   = "agentorca.io/ce-type"
	annotationCESource = "agentorca.io/ce-source"
	// AnnotationTriggerTest marks a workflow started by "Send test event".
	AnnotationTriggerTest = "agentorca.io/trigger-test"

	maxDeliveryIDLen = 200
)

// hookAuth is the outcome of authenticating a hook request.
type hookAuth struct {
	ok     bool
	status int
	msg    string
	// replayKey, when set, is remembered so the identical request cannot be replayed.
	replayKey string
	// deliveryID is the sender's id for this delivery, if it sent one.
	deliveryID string
}

func refuse(msg string) hookAuth { return hookAuth{status: http.StatusUnauthorized, msg: msg} }

// authenticateHook verifies the request the way the trigger's auth mode says.
func authenticateHook(r *http.Request, t postgresql.Trigger, body []byte, now time.Time) hookAuth {
	var a hookAuth
	switch t.AuthMode {
	case postgresql.TriggerAuthBearer:
		a = authBearer(r, t)
	case postgresql.TriggerAuthStandardWebhooks:
		a = authStandardWebhooks(r, t, body, now)
	default:
		a = authAgentOrcaHMAC(r, t, body, now)
	}
	if a.ok && a.deliveryID == "" {
		a.deliveryID = strings.TrimSpace(r.Header.Get(IdempotencyKeyHeader))
	}
	return a
}

func authAgentOrcaHMAC(r *http.Request, t postgresql.Trigger, body []byte, now time.Time) hookAuth {
	ts := r.Header.Get(HookTimestampHeader)
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return refuse("missing or malformed " + HookTimestampHeader)
	}
	if d := now.Sub(time.Unix(sec, 0)); d > HookReplayWindow || d < -HookReplayWindow {
		return refuse("timestamp outside the replay window")
	}
	sig := r.Header.Get(HookSignatureHeader)
	if !verifyHookSignature(t.SigningKey, ts, body, sig) {
		return refuse("invalid signature")
	}
	return hookAuth{ok: true, replayKey: t.ID + "|" + sig}
}

func authBearer(r *http.Request, t postgresql.Trigger) hookAuth {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	scheme, token, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return refuse("missing Authorization: Bearer <secret>")
	}
	got := postgresql.SigningKeyFor(strings.TrimSpace(token))
	if subtle.ConstantTimeCompare([]byte(got), []byte(t.SigningKey)) != 1 {
		return refuse("the bearer token is not this event source's secret")
	}
	return hookAuth{ok: true}
}

// SignStandardWebhook returns the webhook-signature value for a delivery: what a
// Standard Webhooks sender computes. key is the base64 text after "whsec_".
func SignStandardWebhook(key, id, timestamp string, body []byte) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, raw)
	m.Write([]byte(id + "." + timestamp + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil)), nil
}

func authStandardWebhooks(r *http.Request, t postgresql.Trigger, body []byte, now time.Time) hookAuth {
	id := r.Header.Get(swIDHeader)
	ts := r.Header.Get(swTimestampHeader)
	sigs := r.Header.Get(swSignatureHeader)
	if id == "" || ts == "" || sigs == "" {
		return refuse("missing webhook-id, webhook-timestamp or webhook-signature")
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return refuse("malformed " + swTimestampHeader)
	}
	if d := now.Sub(time.Unix(sec, 0)); d > HookReplayWindow || d < -HookReplayWindow {
		return refuse("timestamp outside the replay window")
	}
	want, err := SignStandardWebhook(t.SigningKey, id, ts, body)
	if err != nil {
		return refuse("invalid signature")
	}
	wantRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(want, "v1,"))
	// The header lists one or more space separated "version,signature" pairs.
	for part := range strings.FieldsSeq(sigs) {
		v, sig, ok := strings.Cut(part, ",")
		if !ok || v != "v1" {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(sig)
		if err == nil && hmac.Equal(got, wantRaw) {
			return hookAuth{ok: true, deliveryID: truncateDeliveryID(id)}
		}
	}
	return refuse("invalid signature")
}

func truncateDeliveryID(id string) string {
	if len(id) > maxDeliveryIDLen {
		return id[:maxDeliveryIDLen]
	}
	return id
}

// cloudEvent is the part of a CloudEvents 1.0 event the hook uses.
type cloudEvent struct {
	ID, Source, Type string
}

// parseCloudEvent reads a CloudEvents 1.0 HTTP message, structured or binary, and
// returns its data. ok is false (with a status and message) when it is not one.
func parseCloudEvent(r *http.Request, body []byte) (data []byte, ev cloudEvent, status int, msg string) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case ct == cloudEventsBatchJSON:
		return nil, ev, http.StatusUnsupportedMediaType, "CloudEvents batch mode is not supported; send one event per request"
	case ct == cloudEventsJSON:
		var env map[string]json.RawMessage
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, ev, http.StatusBadRequest, "the body is not a JSON CloudEvent"
		}
		str := func(k string) string {
			var s string
			_ = json.Unmarshal(env[k], &s)
			return s
		}
		if str("specversion") != "1.0" {
			return nil, ev, http.StatusBadRequest, `the CloudEvent specversion must be "1.0"`
		}
		ev = cloudEvent{ID: str("id"), Source: str("source"), Type: str("type")}
		if ev.ID == "" || ev.Source == "" || ev.Type == "" {
			return nil, ev, http.StatusBadRequest, "a CloudEvent needs id, source and type"
		}
		if _, b64 := env["data_base64"]; b64 {
			return nil, ev, http.StatusUnprocessableEntity, "data_base64 is not supported; send JSON or text in data"
		}
		raw, has := env["data"]
		if !has || string(raw) == "null" {
			return nil, ev, http.StatusUnprocessableEntity, "the CloudEvent has no data"
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return []byte(s), ev, 0, ""
		}
		return raw, ev, 0, ""
	case r.Header.Get("ce-specversion") != "":
		if r.Header.Get("ce-specversion") != "1.0" {
			return nil, ev, http.StatusBadRequest, `the CloudEvent specversion must be "1.0"`
		}
		ev = cloudEvent{ID: r.Header.Get("ce-id"), Source: r.Header.Get("ce-source"), Type: r.Header.Get("ce-type")}
		if ev.ID == "" || ev.Source == "" || ev.Type == "" {
			return nil, ev, http.StatusBadRequest, "a CloudEvent needs ce-id, ce-source and ce-type"
		}
		return body, ev, 0, ""
	}
	return nil, ev, http.StatusBadRequest, "this event source expects CloudEvents: send application/cloudevents+json or ce-* headers"
}

// wantsCloudEvent reports whether the request is read as a CloudEvent.
func wantsCloudEvent(r *http.Request, t postgresql.Trigger) bool {
	if t.Protocol == postgresql.TriggerProtocolCloudEvents {
		return true
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return ct == cloudEventsJSON || ct == cloudEventsBatchJSON
}

// hookEvent is one accepted delivery, ready to start its target.
type hookEvent struct {
	// Payload is the alert as sent (a CloudEvent's data); the trigger's input path is
	// applied to it.
	Payload     []byte
	DeliveryID  string
	Annotations map[string]string
}

// fireResult says what a delivery started.
type fireResult struct {
	Kind      string // "agent" or "workflow"
	Name      string
	Namespace string
	Duplicate bool
}

// fireTrigger starts the trigger's target for one delivery, as the tenant of the
// trigger. ctx carries that tenant. It returns an HTTP status and message when the
// delivery is refused (status != 0).
func (s *UIServer) fireTrigger(ctx context.Context, store triggerStore, t postgresql.Trigger, identity *TenantIdentity, ev hookEvent, now time.Time) (fireResult, int, string) {
	input, status, msg := hookInput(ev.Payload, t.InputPath)
	if status != 0 {
		return fireResult{}, status, msg
	}
	if t.TargetKind == postgresql.TriggerTargetWorkflow {
		return s.fireWorkflowTrigger(ctx, store, t, identity, input, ev, now)
	}
	return s.fireAgentTrigger(ctx, t, identity, input, ev, now)
}

func (s *UIServer) fireAgentTrigger(ctx context.Context, t postgresql.Trigger, identity *TenantIdentity, input string, ev hookEvent, now time.Time) (fireResult, int, string) {
	var agent agentorcav1alpha1.Agent
	if err := s.crdClient.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Agent}, &agent); err != nil {
		if apierrors.IsNotFound(err) {
			return fireResult{}, http.StatusNotFound, msgTriggerNotFound
		}
		return fireResult{}, http.StatusInternalServerError, "reading the agent failed"
	}
	if !canRead(ctx, &agent, kindAgent) || !namespaceAllowed(ctx, agent.Namespace) || !tenantCanAccessAgent(identity, agent.Name) ||
		agent.Labels[LabelTemplate] == templateMarker {
		return fireResult{}, http.StatusNotFound, msgTriggerNotFound
	}
	if qerr, ok := enforceQuotas(ctx, s.crdClient, s.externalAuth.RateLimiter(), identity).(*QuotaError); ok && qerr != nil {
		return fireResult{}, qerr.Code, qerr.Message
	}

	// A sender that names its deliveries is not run twice for one of them.
	dupKey := ""
	if ev.DeliveryID != "" {
		dupKey = "d|" + t.ID + "|" + ev.DeliveryID
		if !s.hooks.replay.add(dupKey, now, now.Add(postgresql.DeliveryRetention)) {
			return fireResult{Kind: postgresql.TriggerTargetAgent, Namespace: agent.Namespace, Duplicate: true}, 0, ""
		}
	}

	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("hook-%s-", agent.Name),
			Namespace:    agent.Namespace,
			Labels: map[string]string{
				security.LabelManagedBy: security.ManagedByValue,
				"agentorca.io/tenant":   identity.TenantName,
				LabelTriggerID:          t.ID,
			},
			Annotations: map[string]string{AnnotationCreatedBy: TriggerActorPrefix + t.ID},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: agent.Name, Input: input},
	}
	maps.Copy(run.Annotations, ev.Annotations)
	// The tenant ID comes from the trigger row, never from the request.
	tenancy.Stamp(run, t.TenantID)
	if err := s.crdClient.Create(ctx, run); err != nil {
		if dupKey != "" {
			s.hooks.replay.forget(dupKey)
		}
		slog.Error("creating a hook run", "trigger", t.ID, "err", err)
		return fireResult{}, http.StatusInternalServerError, "creating the run failed"
	}
	slog.Info("hook run created", "trigger", t.ID, "run", run.Name, "agent", agent.Name, "tenant", identity.TenantName)
	return fireResult{Kind: postgresql.TriggerTargetAgent, Name: run.Name, Namespace: run.Namespace}, 0, ""
}

func (s *UIServer) fireWorkflowTrigger(ctx context.Context, store triggerStore, t postgresql.Trigger, identity *TenantIdentity, input string, ev hookEvent, now time.Time) (fireResult, int, string) {
	var tpl agentorcav1alpha1.AgentWorkflow
	if err := s.crdClient.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.WorkflowTemplate}, &tpl); err != nil {
		if apierrors.IsNotFound(err) {
			return fireResult{}, http.StatusNotFound, msgTriggerNotFound
		}
		return fireResult{}, http.StatusInternalServerError, "reading the workflow failed"
	}
	if !canRead(ctx, &tpl, kindAgentWorkflow) || !namespaceAllowed(ctx, tpl.Namespace) || tpl.Spec.Mode != agentorcav1alpha1.WorkflowModeTemplate {
		return fireResult{}, http.StatusNotFound, msgTriggerNotFound
	}
	declared := false
	for _, p := range tpl.Spec.Parameters {
		declared = declared || p.Name == t.TargetParam
	}
	if !declared {
		return fireResult{}, http.StatusUnprocessableEntity, fmt.Sprintf("the workflow template no longer has the parameter %q", t.TargetParam)
	}
	params, err := validateWorkflowParameters(tpl.Spec.Parameters, map[string]string{t.TargetParam: input})
	if err != nil {
		return fireResult{}, http.StatusUnprocessableEntity, err.Error()
	}
	if qerr, ok := enforceQuotas(ctx, s.crdClient, s.externalAuth.RateLimiter(), identity).(*QuotaError); ok && qerr != nil {
		return fireResult{}, qerr.Code, qerr.Message
	}

	name := fmt.Sprintf("%s-%s", truncateDNSLabelPrefix(tpl.Name, 54), randomWorkflowSuffix())
	platform := postgresql.WithPlatform(ctx)
	if ev.DeliveryID != "" {
		existing, claimed, err := store.ClaimTriggerDelivery(platform, t.ID, t.TenantID, ev.DeliveryID, name, now)
		if err != nil {
			slog.Error("claiming a hook delivery", "trigger", t.ID, "err", err)
			return fireResult{}, http.StatusInternalServerError, "recording the delivery failed"
		}
		if !claimed {
			return fireResult{Kind: postgresql.TriggerTargetWorkflow, Name: existing, Namespace: tpl.Namespace, Duplicate: true}, 0, ""
		}
	}

	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: tpl.Namespace,
			Labels: map[string]string{
				security.LabelManagedBy:          security.ManagedByValue,
				"agentorca.io/tenant":            identity.TenantName,
				"agentorca.io/workflow-template": tpl.Name,
				"agentorca.io/source":            "trigger",
				LabelTriggerID:                   t.ID,
			},
			Annotations: map[string]string{AnnotationCreatedBy: TriggerActorPrefix + t.ID},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{Name: tpl.Name, Parameters: params},
		},
	}
	maps.Copy(wf.Annotations, ev.Annotations)
	tenancy.Stamp(wf, t.TenantID)
	if err := s.crdClient.Create(ctx, wf); err != nil {
		if ev.DeliveryID != "" {
			if rerr := store.ReleaseTriggerDelivery(platform, t.ID, ev.DeliveryID); rerr != nil {
				slog.Warn("releasing a hook delivery", "trigger", t.ID, "err", rerr)
			}
		}
		slog.Error("creating a hook workflow", "trigger", t.ID, "err", err)
		return fireResult{}, http.StatusInternalServerError, "creating the workflow failed"
	}
	slog.Info("hook workflow created", "trigger", t.ID, "workflow", wf.Name, "template", tpl.Name, "tenant", identity.TenantName)
	return fireResult{Kind: postgresql.TriggerTargetWorkflow, Name: wf.Name, Namespace: wf.Namespace}, 0, ""
}

// writeFireResult answers a delivery: 202 for a new run or workflow, 200 for a retry of
// one already accepted.
func writeFireResult(w http.ResponseWriter, t postgresql.Trigger, res fireResult) {
	body := map[string]any{"namespace": res.Namespace, "triggerId": t.ID}
	if res.Kind == postgresql.TriggerTargetWorkflow {
		body["workflowName"] = res.Name
	} else {
		body["runName"] = res.Name
	}
	status := http.StatusAccepted
	if res.Duplicate {
		body["duplicate"] = true
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// presetSamples are the alerts "Send test event" sends, shaped like each tool's own.
var presetSamples = map[string]string{
	"elastic": `{"rule":{"name":"Suspicious PowerShell Execution","severity":"high"},"host":{"name":"web-01"},` +
		`"event":{"action":"process_start"},"process":{"command_line":"powershell -enc SQBFAFgA"},"@timestamp":"2026-01-01T00:00:00Z"}`,
	"alertmanager": `{"receiver":"agentorca","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"HighErrorRate","severity":"critical","instance":"web-01"},` +
		`"annotations":{"summary":"5xx rate above 5%"},"startsAt":"2026-01-01T00:00:00Z"}]}`,
	"splunk":            `{"search_name":"Failed logins burst","result":{"user":"admin","src_ip":"203.0.113.9","count":"57"},"sid":"scheduler_admin_1","results_link":"https://splunk.example/app/search/@go?sid=1"}`,
	"cloudevents":       `{"alert":"Impossible travel","user":"ada","from":"US","to":"RO","severity":"high"}`,
	"standard_webhooks": `{"type":"alert.created","data":{"title":"Unusual outbound traffic","host":"db-02","severity":"medium"}}`,
	"generic":           `{"title":"Test alert from agent-orca","severity":"low","source":"agent-orca-test"}`,
}

// presetSample returns the test alert for a preset.
func presetSample(preset string) []byte {
	if s, ok := presetSamples[preset]; ok {
		return []byte(s)
	}
	return []byte(presetSamples["generic"])
}
