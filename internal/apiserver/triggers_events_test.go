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
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const socAlert = `{"rule":{"name":"Suspicious PowerShell"},"host":"web-01"}`

// withSocTemplate adds a workflow template with one parameter, and a plain workflow.
func (f *hookFixture) withSocTemplate(maxLength int) {
	f.t.Helper()
	ctx := context.Background()
	tpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: socTriage, Namespace: "shared", Labels: map[string]string{tenancy.LabelTenantID: isoA}},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode:       agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{{Name: "alert_json", Type: "string", Required: true, MaxLength: maxLength}},
			Steps:      []agentorcav1alpha1.WorkflowStep{{Name: "screen"}},
		},
	}
	two := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "two-params", Namespace: "shared", Labels: map[string]string{tenancy.LabelTenantID: isoA}},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode:       agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{{Name: "a"}, {Name: "b"}},
			Steps:      []agentorcav1alpha1.WorkflowStep{{Name: "s"}},
		},
	}
	plain := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "shared", Labels: map[string]string{tenancy.LabelTenantID: isoA}},
		Spec:       agentorcav1alpha1.AgentWorkflowSpec{Steps: []agentorcav1alpha1.WorkflowStep{{Name: "s"}}},
	}
	for _, o := range []*agentorcav1alpha1.AgentWorkflow{tpl, two, plain} {
		if err := f.c.Create(ctx, o); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *hookFixture) workflows() []agentorcav1alpha1.AgentWorkflow {
	f.t.Helper()
	var list agentorcav1alpha1.AgentWorkflowList
	if err := f.c.List(context.Background(), &list); err != nil {
		f.t.Fatal(err)
	}
	var out []agentorcav1alpha1.AgentWorkflow
	for _, w := range list.Items {
		if w.Labels[LabelTriggerID] != "" {
			out = append(out, w)
		}
	}
	return out
}

// createWF makes a workflow trigger as tenant A's builder.
func (f *hookFixture) createWF(name, extra string) triggerCreated {
	f.t.Helper()
	rec := f.api(idFor(tenancy.RoleBuilder, isoA), http.MethodPost, "/api/triggers",
		`{"namespace":"shared","workflowTemplate":"soc-triage","name":"`+name+`"`+extra+`}`)
	if rec.Code != http.StatusCreated {
		f.t.Fatalf("create workflow trigger = %d %s", rec.Code, rec.Body)
	}
	return evalDecode[triggerCreated](f.t, rec)
}

func (f *hookFixture) post(id, body string, headers map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/hooks/"+id, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// swHeaders signs like a Standard Webhooks sender, computing the HMAC by hand so the test
// does not share code with the verifier.
func swHeaders(t *testing.T, secret, id string, at time.Time, body string) map[string]string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatalf("secret is not whsec_<base64>: %v", err)
	}
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "." + ts + "." + body))
	return map[string]string{
		"webhook-id": id, "webhook-timestamp": ts,
		"webhook-signature": "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil)),
	}
}

func TestEventSource_BearerStartsAWorkflowFromTheTemplate(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("elastic", `,"authMode":"bearer","preset":"elastic"`)

	// A single-parameter template needs no targetParam: it is picked for the caller.
	tr := f.store.rows[c.Trigger.ID]
	if !strings.HasPrefix(c.Secret, "orca_wh_") || tr.TargetKind != "workflow" || tr.WorkflowTemplate != socTriage ||
		tr.TargetParam != "alert_json" || tr.AuthMode != "bearer" || tr.Preset != "elastic" || tr.Agent != "" {
		t.Fatalf("created = %+v secret %q", tr, c.Secret)
	}
	if tr.SigningKey == c.Secret {
		t.Fatal("the bearer secret must not be stored")
	}

	rec := f.post(c.Trigger.ID, socAlert, bearer(c.Secret))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("fire = %d %s", rec.Code, rec.Body)
	}
	got := evalDecode[map[string]any](t, rec)
	wfs := f.workflows()
	if len(wfs) != 1 || got["workflowName"] != wfs[0].Name || got["triggerId"] != c.Trigger.ID {
		t.Fatalf("answer %v, workflows %d", got, len(wfs))
	}
	w := wfs[0]
	if w.Spec.FromTemplate == nil || w.Spec.FromTemplate.Name != socTriage || w.Spec.FromTemplate.Parameters["alert_json"] != socAlert {
		t.Errorf("fromTemplate = %+v", w.Spec.FromTemplate)
	}
	if w.Labels[LabelTriggerID] != c.Trigger.ID || w.Labels[tenancy.LabelTenantID] != isoA || w.Annotations[AnnotationCreatedBy] != "trigger:"+c.Trigger.ID {
		t.Errorf("metadata: labels %v annotations %v", w.Labels, w.Annotations)
	}
	if tr.FireCount != 1 {
		t.Errorf("fire count = %d", tr.FireCount)
	}
}

func TestEventSource_BearerRefusals(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("am", `,"authMode":"bearer"`)
	for name, h := range map[string]map[string]string{
		"no header":         nil,
		"wrong token":       bearer("orca_wh_nope"),
		"basic scheme":      {"Authorization": "Basic " + c.Secret},
		"empty bearer":      {"Authorization": "Bearer "},
		"the stored key":    bearer(f.store.rows[c.Trigger.ID].SigningKey),
		"AgentOrca headers": {HookTimestampHeader: strconv.FormatInt(f.now.Unix(), 10), HookSignatureHeader: "sha256=00"},
	} {
		if rec := f.post(c.Trigger.ID, socAlert, h); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(f.workflows()) != 0 {
		t.Fatal("a refused request started a workflow")
	}
	// Refusals are counted and the latest reason is kept for the setup screen.
	tr := f.store.rows[c.Trigger.ID]
	if tr.RefusedCount < 1 || tr.LastAuthError == "" || tr.LastAuthErrorAt == nil || tr.FireCount != 0 {
		t.Errorf("refusal not recorded: %+v", tr)
	}
	rec := f.api(idFor(tenancy.RoleViewer, isoA), http.MethodGet, "/api/triggers?namespace=shared", "")
	if strings.Contains(rec.Body.String(), c.Secret) || !strings.Contains(rec.Body.String(), "lastAuthError") {
		t.Errorf("list: %s", rec.Body)
	}
}

func TestEventSource_StandardWebhooks(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("tines", `,"authMode":"standard_webhooks","preset":"standard_webhooks"`)
	if !strings.HasPrefix(c.Secret, "whsec_") {
		t.Fatalf("secret = %q", c.Secret)
	}
	if _, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(c.Secret, "whsec_")); err != nil {
		t.Fatalf("the secret must be whsec_<base64> for Standard Webhooks libraries: %v", err)
	}

	rec := f.post(c.Trigger.ID, socAlert, swHeaders(t, c.Secret, "msg_1", f.now, socAlert))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed delivery = %d %s", rec.Code, rec.Body)
	}
	first := evalDecode[map[string]any](t, rec)["workflowName"]

	// The same webhook-id again is a retry: answered with the same workflow, not run twice.
	rec = f.post(c.Trigger.ID, socAlert, swHeaders(t, c.Secret, "msg_1", f.now, socAlert))
	got := evalDecode[map[string]any](t, rec)
	if rec.Code != http.StatusOK || got["duplicate"] != true || got["workflowName"] != first || len(f.workflows()) != 1 {
		t.Fatalf("retry = %d %v, workflows %d", rec.Code, got, len(f.workflows()))
	}
	if f.store.rows[c.Trigger.ID].FireCount != 1 {
		t.Errorf("a retry counted as a fire: %d", f.store.rows[c.Trigger.ID].FireCount)
	}

	// A list of signatures (key rotation) is accepted when one of them matches.
	h := swHeaders(t, c.Secret, "msg_2", f.now, socAlert)
	h["webhook-signature"] = "v1,AAAA v2,BBBB " + h["webhook-signature"]
	if rec := f.post(c.Trigger.ID, socAlert, h); rec.Code != http.StatusAccepted {
		t.Errorf("rotated signature list = %d %s", rec.Code, rec.Body)
	}

	bad := map[string]map[string]string{
		"no headers":   nil,
		"other body":   swHeaders(t, c.Secret, "msg_3", f.now, "different"),
		"wrong secret": swHeaders(t, "whsec_"+base64.StdEncoding.EncodeToString([]byte("not the key at all, 32 bytes!!!!")), "msg_4", f.now, socAlert),
		"stale":        swHeaders(t, c.Secret, "msg_5", f.now.Add(-HookReplayWindow-time.Second), socAlert),
		"future":       swHeaders(t, c.Secret, "msg_6", f.now.Add(HookReplayWindow+time.Second), socAlert),
		"id not signed": func() map[string]string {
			h := swHeaders(t, c.Secret, "msg_7", f.now, socAlert)
			h["webhook-id"] = "msg_8"
			return h
		}(),
		"bad timestamp": func() map[string]string {
			h := swHeaders(t, c.Secret, "msg_9", f.now, socAlert)
			h["webhook-timestamp"] = "x"
			return h
		}(),
		"unknown version": func() map[string]string {
			h := swHeaders(t, c.Secret, "msg_a", f.now, socAlert)
			h["webhook-signature"] = strings.Replace(h["webhook-signature"], "v1,", "v9,", 1)
			return h
		}(),
	}
	for name, h := range bad {
		if rec := f.post(c.Trigger.ID, socAlert, h); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(f.workflows()) != 2 {
		t.Errorf("workflows = %d, want 2", len(f.workflows()))
	}
}

func TestEventSource_CloudEvents(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("ce", `,"authMode":"bearer","protocol":"cloudevents","preset":"cloudevents"`)
	structured := map[string]string{"Content-Type": cloudEventsJSON + "; charset=utf-8", "Authorization": "Bearer " + c.Secret}

	env := `{"specversion":"1.0","id":"evt-1","source":"/falco","type":"io.falco.alert","datacontenttype":"application/json","data":` + socAlert + `}`
	rec := f.post(c.Trigger.ID, env, structured)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("structured = %d %s", rec.Code, rec.Body)
	}
	wfs := f.workflows()
	if len(wfs) != 1 || wfs[0].Spec.FromTemplate.Parameters["alert_json"] != socAlert {
		t.Fatalf("the alert must be the event's data, not the envelope: %+v", wfs)
	}
	if a := wfs[0].Annotations; a[annotationCEID] != "evt-1" || a[annotationCEType] != "io.falco.alert" || a[annotationCESource] != "/falco" {
		t.Errorf("CloudEvents attributes not kept: %v", a)
	}
	// The same ce-id is the same event.
	rec = f.post(c.Trigger.ID, env, structured)
	if rec.Code != http.StatusOK || evalDecode[map[string]any](t, rec)["duplicate"] != true || len(f.workflows()) != 1 {
		t.Errorf("duplicate ce-id = %d %s", rec.Code, rec.Body)
	}

	// Binary mode: attributes in ce-* headers, the body is the data.
	binary := map[string]string{"Authorization": "Bearer " + c.Secret, "ce-specversion": "1.0", "ce-id": "evt-2", "ce-source": "/sensor", "ce-type": "alert"}
	if rec := f.post(c.Trigger.ID, socAlert, binary); rec.Code != http.StatusAccepted {
		t.Errorf("binary = %d %s", rec.Code, rec.Body)
	}

	// What is not a usable CloudEvent is refused with a reason, and starts nothing.
	cases := map[string]struct {
		body string
		h    map[string]string
		want int
	}{
		"plain JSON where CloudEvents are expected": {socAlert, bearer(c.Secret), http.StatusBadRequest},
		"wrong specversion":                         {strings.Replace(env, `"1.0"`, `"0.3"`, 1), structured, http.StatusBadRequest},
		"no id":                                     {`{"specversion":"1.0","source":"/s","type":"t","data":{}}`, structured, http.StatusBadRequest},
		"no data":                                   {`{"specversion":"1.0","id":"e","source":"/s","type":"t"}`, structured, http.StatusUnprocessableEntity},
		"data_base64":                               {`{"specversion":"1.0","id":"e","source":"/s","type":"t","data_base64":"e30="}`, structured, http.StatusUnprocessableEntity},
		"not JSON":                                  {`nope`, structured, http.StatusBadRequest},
		"batch":                                     {`[]`, map[string]string{"Content-Type": cloudEventsBatchJSON, "Authorization": "Bearer " + c.Secret}, http.StatusUnsupportedMediaType},
		"binary without ce-id":                      {socAlert, map[string]string{"Authorization": "Bearer " + c.Secret, "ce-specversion": "1.0", "ce-source": "/s", "ce-type": "t"}, http.StatusBadRequest},
	}
	for name, tc := range cases {
		if rec := f.post(c.Trigger.ID, tc.body, tc.h); rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}
	if len(f.workflows()) != 2 {
		t.Errorf("workflows = %d, want 2", len(f.workflows()))
	}
}

func TestEventSource_CloudEventsContentTypeIsRecognisedOnARawTrigger(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("rawce", `,"authMode":"bearer"`)
	env := `{"specversion":"1.0","id":"e1","source":"/s","type":"t","data":{"a":1}}`
	h := map[string]string{"Content-Type": cloudEventsJSON, "Authorization": "Bearer " + c.Secret}
	if rec := f.post(c.Trigger.ID, env, h); rec.Code != http.StatusAccepted {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if got := f.workflows()[0].Spec.FromTemplate.Parameters["alert_json"]; got != `{"a":1}` {
		t.Errorf("alert_json = %q", got)
	}
}

func TestEventSource_IdempotencyKeyAndInputPath(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("am", `,"authMode":"bearer","inputPath":"alerts.0"`)
	body := `{"alerts":[{"labels":{"alertname":"HighErrorRate"}}]}`
	h := bearer(c.Secret)
	h["Idempotency-Key"] = "k-1"
	if rec := f.post(c.Trigger.ID, body, h); rec.Code != http.StatusAccepted {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if rec := f.post(c.Trigger.ID, body, h); rec.Code != http.StatusOK {
		t.Errorf("retry = %d", rec.Code)
	}
	wfs := f.workflows()
	if len(wfs) != 1 || wfs[0].Spec.FromTemplate.Parameters["alert_json"] != `{"labels":{"alertname":"HighErrorRate"}}` {
		t.Errorf("workflows = %+v", wfs)
	}
	// Without a key every delivery is its own alert.
	for range 2 {
		if rec := f.post(c.Trigger.ID, body, bearer(c.Secret)); rec.Code != http.StatusAccepted {
			t.Fatalf("keyless = %d", rec.Code)
		}
	}
	if len(f.workflows()) != 3 {
		t.Errorf("workflows = %d, want 3", len(f.workflows()))
	}
}

func TestEventSource_ParameterLimitsApply(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(20) // the template caps the alert at 20 bytes
	c := f.createWF("small", `,"authMode":"bearer"`)
	rec := f.post(c.Trigger.ID, socAlert, bearer(c.Secret))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "max length") {
		t.Errorf("over the parameter's maxLength = %d %s", rec.Code, rec.Body)
	}
	if len(f.workflows()) != 0 {
		t.Error("a refused alert started a workflow")
	}
}

func TestEventSource_ADeliveryThatFailsCanBeRetried(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("retry", `,"authMode":"bearer"`)
	h := bearer(c.Secret)
	h["Idempotency-Key"] = "once"
	// The template disappears: the delivery is refused, and its id must not be burnt.
	var tpl agentorcav1alpha1.AgentWorkflow
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "shared", Name: socTriage}, &tpl); err != nil {
		t.Fatal(err)
	}
	saved := tpl.DeepCopy()
	if err := f.c.Delete(context.Background(), &tpl); err != nil {
		t.Fatal(err)
	}
	if rec := f.post(c.Trigger.ID, socAlert, h); rec.Code != http.StatusNotFound {
		t.Fatalf("missing template = %d", rec.Code)
	}
	saved.ResourceVersion = ""
	if err := f.c.Create(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	if rec := f.post(c.Trigger.ID, socAlert, h); rec.Code != http.StatusAccepted {
		t.Errorf("retry after the template is back = %d %s", rec.Code, rec.Body)
	}
}

func TestEventSource_AgentTriggersCanUseBearerToo(t *testing.T) {
	f := newHookFixture(t)
	c := f.create("bear", `,"authMode":"bearer"`)
	if rec := f.post(c.Trigger.ID, "alert text", bearer(c.Secret)); rec.Code != http.StatusAccepted {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if runs := f.runs(); len(runs) != 1 || runs[0].Spec.Input != "alert text" {
		t.Errorf("runs = %+v", runs)
	}
	h := bearer(c.Secret)
	h["Idempotency-Key"] = "x"
	f.post(c.Trigger.ID, "again", h)
	if rec := f.post(c.Trigger.ID, "again", h); rec.Code != http.StatusOK || len(f.runs()) != 2 {
		t.Errorf("duplicate delivery to an agent = %d, runs %d", rec.Code, len(f.runs()))
	}
}

func TestEventSource_CreateValidation(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	b := idFor(tenancy.RoleBuilder, isoA)
	post := func(body string) int {
		return f.api(b, http.MethodPost, "/api/triggers", body).Code
	}
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"unknown template":                   {`{"namespace":"shared","workflowTemplate":"nope","name":"x"}`, http.StatusNotFound},
		"not a template":                     {`{"namespace":"shared","workflowTemplate":"plain","name":"x"}`, http.StatusConflict},
		"two parameters and none named":      {`{"namespace":"shared","workflowTemplate":"two-params","name":"x"}`, http.StatusBadRequest},
		"a parameter the template lacks":     {`{"namespace":"shared","workflowTemplate":"soc-triage","targetParam":"zzz","name":"x"}`, http.StatusBadRequest},
		"an auth mode that does not exist":   {`{"namespace":"shared","workflowTemplate":"soc-triage","name":"x","authMode":"basic"}`, http.StatusBadRequest},
		"a protocol that does not exist":     {`{"namespace":"shared","workflowTemplate":"soc-triage","name":"x","protocol":"soap"}`, http.StatusBadRequest},
		"a name is required":                 {`{"namespace":"shared","workflowTemplate":"soc-triage","name":""}`, http.StatusBadRequest},
		"a namespace the tenant may not use": {`{"namespace":"a-only","workflowTemplate":"soc-triage","name":"x"}`, http.StatusNotFound},
		"the named parameter works":          {`{"namespace":"shared","workflowTemplate":"two-params","targetParam":"b","name":"y"}`, http.StatusCreated},
	} {
		if got := post(tc.body); got != tc.want {
			t.Errorf("%s = %d, want %d", name, got, tc.want)
		}
	}
	// Another tenant cannot wire an alert source to A's template.
	if rec := f.api(idFor(tenancy.RoleBuilder, isoB), http.MethodPost, "/api/triggers",
		`{"namespace":"shared","workflowTemplate":"soc-triage","name":"x"}`); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant's template = %d", rec.Code)
	}
	// Two sources of the same name on different templates do not collide; on one they do.
	if got := post(`{"namespace":"shared","workflowTemplate":"soc-triage","name":"same"}`); got != http.StatusCreated {
		t.Fatalf("first = %d", got)
	}
	if got := post(`{"namespace":"shared","workflowTemplate":"soc-triage","name":"same"}`); got != http.StatusConflict {
		t.Errorf("duplicate on one template = %d", got)
	}
	if got := post(`{"namespace":"shared","workflowTemplate":"two-params","targetParam":"a","name":"same"}`); got != http.StatusCreated {
		t.Errorf("same name on another template = %d", got)
	}
}

func TestEventSource_ListFiltersAndPublicURL(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	if err := f.s.SetInboundPublicURL("https://hooks.example.com/"); err != nil {
		t.Fatal(err)
	}
	wf := f.createWF("one", `,"authMode":"bearer"`)
	f.create("agent-one", "")
	v := idFor(tenancy.RoleViewer, isoA)

	list := func(q string) []triggerView {
		rec := f.api(v, http.MethodGet, "/api/triggers?namespace=shared"+q, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s = %d", q, rec.Code)
		}
		return evalDecode[[]triggerView](t, rec)
	}
	if all := list(""); len(all) != 2 {
		t.Fatalf("all = %d", len(all))
	}
	only := list("&workflowTemplate=soc-triage")
	if len(only) != 1 || only[0].ID != wf.Trigger.ID || only[0].HookURL != "https://hooks.example.com/hooks/"+wf.Trigger.ID {
		t.Fatalf("by template = %+v", only)
	}
	if got := list("&targetKind=agent"); len(got) != 1 || got[0].TargetKind != postgresql.TriggerTargetAgent || got[0].AuthMode != "hmac" {
		t.Errorf("by kind = %+v", got)
	}
	if wf.HookURL != only[0].HookURL {
		t.Errorf("created hookUrl = %q", wf.HookURL)
	}
}

func TestEventSource_SendTestEvent(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	c := f.createWF("probe", `,"authMode":"bearer","preset":"alertmanager"`)
	runner := idFor(tenancy.RoleRunner, isoA)

	rec := f.api(runner, http.MethodPost, "/api/triggers/"+c.Trigger.ID+"/test", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("test event = %d %s", rec.Code, rec.Body)
	}
	wfs := f.workflows()
	if len(wfs) != 1 || evalDecode[map[string]any](t, rec)["workflowName"] != wfs[0].Name {
		t.Fatalf("workflows = %+v", wfs)
	}
	if wfs[0].Annotations[AnnotationTriggerTest] != "true" || !strings.Contains(wfs[0].Spec.FromTemplate.Parameters["alert_json"], "HighErrorRate") {
		t.Errorf("the sample must be the preset's and marked as a test: %v / %q", wfs[0].Annotations, wfs[0].Spec.FromTemplate.Parameters["alert_json"])
	}
	if f.store.rows[c.Trigger.ID].FireCount != 1 {
		t.Error("the test event did not mark the source as having received something")
	}
	if n := len(f.audit.events); n != 2 || !strings.Contains(f.audit.events[1].Summary, "test event") {
		t.Errorf("audit = %+v", f.audit.events)
	}

	if rec := f.api(idFor(tenancy.RoleViewer, isoA), http.MethodPost, "/api/triggers/"+c.Trigger.ID+"/test", ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer = %d", rec.Code)
	}
	if rec := f.api(idFor(tenancy.RoleRunner, isoB), http.MethodPost, "/api/triggers/"+c.Trigger.ID+"/test", ""); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant = %d", rec.Code)
	}
	if rec := f.api(runner, http.MethodGet, "/api/triggers/"+c.Trigger.ID+"/test", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", rec.Code)
	}
	if len(f.workflows()) != 1 {
		t.Error("a refused test event started a workflow")
	}
}

func TestEventSource_EveryPresetHasASample(t *testing.T) {
	for _, p := range []string{"elastic", "alertmanager", "splunk", "cloudevents", "standard_webhooks", "generic", "unknown-preset"} {
		if _, status, msg := hookInput(presetSample(p), ""); status != 0 {
			t.Errorf("%s sample: %d %s", p, status, msg)
		}
	}
}

func TestEventSource_ExistingHMACTriggersAreUnchanged(t *testing.T) {
	var tr postgresql.Trigger
	tr.Normalize()
	if tr.TargetKind != postgresql.TriggerTargetAgent || tr.AuthMode != "hmac" || tr.Protocol != "raw" || tr.Preset != "generic" {
		t.Errorf("defaults = %+v", tr)
	}
}

func externalWorkflowCall(f *hookFixture, id *TenantIdentity, method, path, body string) *httptest.ResponseRecorder {
	s := &ExternalAPIServer{auth: &ExternalAuth{}, crdClient: f.c}
	rec := httptest.NewRecorder()
	s.handleWorkflowRuns(rec, asTenant(httptest.NewRequest(method, path, strings.NewReader(body)), id))
	return rec
}

func TestExternalAPI_WorkflowRuns(t *testing.T) {
	f := newHookFixture(t)
	f.withSocTemplate(65536)
	runner := idFor(tenancy.RoleRunner, isoA)

	rec := externalWorkflowCall(f, runner, http.MethodPost, "/v1/workflows/soc-triage/runs",
		`{"parameters":{"alert_json":"{\"id\":7}"},"metadata":{"correlationId":"INC-42"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	created := evalDecode[WorkflowRunResponse](t, rec)
	var wf agentorcav1alpha1.AgentWorkflow
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "shared", Name: created.ID}, &wf); err != nil {
		t.Fatal(err)
	}
	if wf.Spec.FromTemplate.Name != socTriage || wf.Spec.FromTemplate.Parameters["alert_json"] != `{"id":7}` ||
		wf.Labels[tenancy.LabelTenantID] != isoA || wf.Labels["agentorca.io/correlation-id"] != "INC-42" ||
		created.Links == nil || created.Links.Self != "/v1/workflows/soc-triage/runs/"+created.ID {
		t.Errorf("run = %+v labels %v links %+v", wf.Spec.FromTemplate, wf.Labels, created.Links)
	}

	// Reading it back: status, and the output of the last step that finished.
	wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
	wf.Status.Steps = []agentorcav1alpha1.WorkflowStepStatus{
		{Name: "screen", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: "escalate"},
		{Name: "tier2", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: `{"verdict":"malicious"}`},
	}
	if err := f.c.Update(context.Background(), &wf); err != nil {
		t.Fatal(err)
	}
	rec = externalWorkflowCall(f, runner, http.MethodGet, "/v1/workflows/soc-triage/runs/"+created.ID, "")
	got := evalDecode[WorkflowRunResponse](t, rec)
	if rec.Code != http.StatusOK || got.Status != "Succeeded" || got.Output != `{"verdict":"malicious"}` {
		t.Errorf("get = %d %+v", rec.Code, got)
	}
	// Another template's name in the URL does not reach it, and neither does another tenant.
	if rec := externalWorkflowCall(f, runner, http.MethodGet, "/v1/workflows/two-params/runs/"+created.ID, ""); rec.Code != http.StatusNotFound {
		t.Errorf("wrong template = %d", rec.Code)
	}
	if rec := externalWorkflowCall(f, idFor(tenancy.RoleRunner, isoB), http.MethodGet, "/v1/workflows/soc-triage/runs/"+created.ID, ""); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant = %d", rec.Code)
	}

	for name, tc := range map[string]struct {
		id           *TenantIdentity
		method, path string
		body         string
		want         int
	}{
		"viewer cannot start":      {idFor(tenancy.RoleViewer, isoA), http.MethodPost, "/v1/workflows/soc-triage/runs", `{"parameters":{"alert_json":"x"}}`, http.StatusForbidden},
		"another tenant":           {idFor(tenancy.RoleRunner, isoB), http.MethodPost, "/v1/workflows/soc-triage/runs", `{"parameters":{"alert_json":"x"}}`, http.StatusNotFound},
		"unknown template":         {runner, http.MethodPost, "/v1/workflows/nope/runs", `{}`, http.StatusNotFound},
		"not a template":           {runner, http.MethodPost, "/v1/workflows/plain/runs", `{}`, http.StatusNotFound},
		"missing required":         {runner, http.MethodPost, "/v1/workflows/soc-triage/runs", `{}`, http.StatusUnprocessableEntity},
		"unknown parameter":        {runner, http.MethodPost, "/v1/workflows/soc-triage/runs", `{"parameters":{"alert_json":"x","zzz":"1"}}`, http.StatusUnprocessableEntity},
		"malformed JSON":           {runner, http.MethodPost, "/v1/workflows/soc-triage/runs", `{`, http.StatusBadRequest},
		"PUT is not an operation":  {runner, http.MethodPut, "/v1/workflows/soc-triage/runs", `{}`, http.StatusMethodNotAllowed},
		"a path that is not a run": {runner, http.MethodPost, "/v1/workflows/soc-triage", `{}`, http.StatusNotFound},
	} {
		if rec := externalWorkflowCall(f, tc.id, tc.method, tc.path, tc.body); rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}
}
