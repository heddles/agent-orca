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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// Webhook triggers (docs/integrations.md).
//
//	POST   /api/triggers           builder, audited: create; the secret is in this answer only
//	GET    /api/triggers           viewer: ?namespace=&agent=&workflowTemplate=&targetKind=
//	POST   /api/triggers/{id}/test runner, audited: send a sample alert through the trigger
//	PATCH  /api/triggers/{id}      builder, audited: {"enabled": bool}
//	DELETE /api/triggers/{id}      builder, audited
//	POST   /hooks/{id}             signed, no session (triggers_hook.go)

const (
	kindTrigger    = "Trigger"
	maxTriggerBody = 8 << 10
	triggersNeedPG = "triggers need the PostgreSQL store"
)

// triggerStore is the slice of postgresql.Store the trigger endpoints use.
type triggerStore interface {
	CreateTrigger(ctx context.Context, t postgresql.Trigger) (postgresql.Trigger, error)
	ListTriggers(ctx context.Context, namespaces []string, agent string) ([]postgresql.Trigger, error)
	GetTrigger(ctx context.Context, id string) (postgresql.Trigger, error)
	SetTriggerEnabled(ctx context.Context, id string, enabled bool) (postgresql.Trigger, error)
	DeleteTrigger(ctx context.Context, id string) (postgresql.Trigger, error)
	RecordTriggerFire(ctx context.Context, id string, at time.Time) error
	RecordTriggerRefusal(ctx context.Context, id, reason string, at time.Time) error
	ClaimTriggerDelivery(ctx context.Context, triggerID, tenantID, deliveryID, workflowName string, now time.Time) (existing string, claimed bool, err error)
	ReleaseTriggerDelivery(ctx context.Context, triggerID, deliveryID string) error
}

func (s *UIServer) triggerSource() triggerStore {
	if s.triggers != nil {
		return s.triggers
	}
	if s.pgStore != nil {
		return s.pgStore
	}
	return nil
}

func (s *UIServer) registerTriggerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/triggers", s.handleTriggers)
	mux.HandleFunc("/api/triggers/{id}", s.handleTrigger)
	mux.HandleFunc("/api/triggers/{id}/test", s.handleTestTrigger)
	mux.HandleFunc("/hooks/{id}", s.handleHook)
}

func triggerFail(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, postgresql.ErrTriggerNotFound):
		jsonError(w, "not found", http.StatusNotFound)
	case errors.Is(err, postgresql.ErrTriggerExists), errors.Is(err, postgresql.ErrTooManyTriggers):
		jsonError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, postgresql.ErrInvalidTrigger):
		jsonError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, postgresql.ErrNoTenantScope):
		jsonError(w, "triggers need a tenant identity", http.StatusForbidden)
	default:
		jsonError(w, what+" failed", http.StatusInternalServerError)
	}
}

// triggerPreflight checks the role and the store.
func (s *UIServer) triggerPreflight(w http.ResponseWriter, r *http.Request, role tenancy.Role) (triggerStore, bool) {
	if !requireRole(w, r, role) {
		return nil, false
	}
	store := s.triggerSource()
	if store == nil {
		jsonError(w, triggersNeedPG, http.StatusServiceUnavailable)
		return nil, false
	}
	return store, true
}

type triggerRequest struct {
	Namespace string `json:"namespace"`
	// Agent starts a run of one agent. WorkflowTemplate and TargetParam start an
	// AgentWorkflow from a template instead.
	Agent            string `json:"agent"`
	WorkflowTemplate string `json:"workflowTemplate"`
	TargetParam      string `json:"targetParam"`
	Name             string `json:"name"`
	InputPath        string `json:"inputPath"`
	RateLimitPerMin  int    `json:"rateLimitPerMin"`
	// AuthMode is hmac (default), bearer or standard_webhooks; Protocol is raw
	// (default) or cloudevents; Preset is the vendor guide the setup screen used.
	AuthMode string `json:"authMode"`
	Protocol string `json:"protocol"`
	Preset   string `json:"preset"`
}

// triggerView is a trigger as the browser sees it, with the address to send to.
type triggerView struct {
	postgresql.Trigger
	HookPath string `json:"hookPath"`
	// HookURL is the full address when the installation knows its public URL.
	HookURL string `json:"hookUrl,omitempty"`
}

func (s *UIServer) viewOf(t postgresql.Trigger) triggerView {
	t.Normalize()
	v := triggerView{Trigger: t, HookPath: "/hooks/" + t.ID}
	if s.inboundPublicURL != "" {
		v.HookURL = s.inboundPublicURL + v.HookPath
	}
	return v
}

// triggerCreated is the body of POST /api/triggers: the only time the secret is shown.
type triggerCreated struct {
	Trigger  postgresql.Trigger `json:"trigger"`
	Secret   string             `json:"secret"`
	HookPath string             `json:"hookPath"`
	HookURL  string             `json:"hookUrl,omitempty"`
}

func (s *UIServer) handleTriggers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.createTrigger(w, r)
	case http.MethodGet:
		s.listTriggers(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *UIServer) handleTrigger(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPatch:
		s.patchTrigger(w, r)
	case http.MethodDelete:
		s.deleteTrigger(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *UIServer) createTrigger(w http.ResponseWriter, r *http.Request) {
	store, ok := s.triggerPreflight(w, r, tenancy.RoleBuilder)
	if !ok {
		return
	}
	var req triggerRequest
	if !readJSONBody(w, r, maxTriggerBody, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !namespaceAllowed(r.Context(), req.Namespace) {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	t := postgresql.Trigger{
		Name: req.Name, InputPath: strings.TrimSpace(req.InputPath), RateLimitPerMin: req.RateLimitPerMin,
		AuthMode: req.AuthMode, Protocol: req.Protocol, Preset: req.Preset, CreatedBy: actorOf(r.Context()),
	}
	if req.WorkflowTemplate != "" {
		tpl, param, ok := s.workflowTargetFor(w, r, req)
		if !ok {
			return
		}
		t.TargetKind, t.Namespace, t.WorkflowTemplate, t.TargetParam = postgresql.TriggerTargetWorkflow, tpl.Namespace, tpl.Name, param
	} else {
		agent, ok := s.getAgentFor(w, r, req.Namespace, req.Agent)
		if !ok {
			return
		}
		if agent.Labels[LabelTemplate] == templateMarker {
			jsonError(w, "this agent is a template: make your own copy first", http.StatusConflict)
			return
		}
		reason, err := s.notPublishedReason(r.Context(), agent)
		if err != nil {
			jsonError(w, "checking the agent failed", http.StatusInternalServerError)
			return
		}
		if reason != "" {
			jsonError(w, "the agent is not published, so a trigger cannot be added. "+reason, http.StatusConflict)
			return
		}
		t.TargetKind, t.Namespace, t.Agent = postgresql.TriggerTargetAgent, agent.Namespace, agent.Name
	}
	if t.RateLimitPerMin == 0 {
		t.RateLimitPerMin = postgresql.DefaultTriggerRatePerMin
	}
	id, secret, key, err := postgresql.NewTriggerCredentialsFor(req.AuthMode)
	if errors.Is(err, postgresql.ErrInvalidTrigger) {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		jsonError(w, "creating credentials failed", http.StatusInternalServerError)
		return
	}
	t.ID, t.SigningKey = id, key
	created, err := store.CreateTrigger(pgScope(r.Context()), t)
	if err != nil {
		triggerFail(w, "creating the trigger", err)
		return
	}
	target := created.Agent
	if created.TargetKind == postgresql.TriggerTargetWorkflow {
		target = created.WorkflowTemplate
	}
	s.recordAudit(w, r, auditEventFor(postgresql.AuditCreate, kindTrigger, created.Namespace, target, created.ID,
		fmt.Sprintf("created webhook trigger %q (%d requests per minute)", created.Name, created.RateLimitPerMin)))
	v := s.viewOf(created)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(triggerCreated{Trigger: created, Secret: secret, HookPath: v.HookPath, HookURL: v.HookURL})
}

// workflowTargetFor checks that a workflow trigger names a template the caller may
// use, and which of its parameters receives the alert.
func (s *UIServer) workflowTargetFor(w http.ResponseWriter, r *http.Request, req triggerRequest) (agentorcav1alpha1.AgentWorkflow, string, bool) {
	var tpl agentorcav1alpha1.AgentWorkflow
	if err := s.crdClient.Get(r.Context(), client.ObjectKey{Namespace: req.Namespace, Name: req.WorkflowTemplate}, &tpl); err != nil ||
		!canWrite(r.Context(), &tpl, kindAgentWorkflow) {
		jsonError(w, "not found", http.StatusNotFound)
		return tpl, "", false
	}
	if tpl.Spec.Mode != agentorcav1alpha1.WorkflowModeTemplate {
		jsonError(w, "this workflow is not a template, so alerts cannot start it", http.StatusConflict)
		return tpl, "", false
	}
	param := strings.TrimSpace(req.TargetParam)
	switch {
	case param == "" && len(tpl.Spec.Parameters) == 1:
		param = tpl.Spec.Parameters[0].Name
	case param == "":
		jsonError(w, "targetParam is required: name the template parameter that receives the alert", http.StatusBadRequest)
		return tpl, "", false
	}
	for _, p := range tpl.Spec.Parameters {
		if p.Name == param {
			return tpl, param, true
		}
	}
	jsonError(w, fmt.Sprintf("the template has no parameter %q", param), http.StatusBadRequest)
	return tpl, "", false
}

func (s *UIServer) listTriggers(w http.ResponseWriter, r *http.Request) {
	store, ok := s.triggerPreflight(w, r, tenancy.RoleViewer)
	if !ok {
		return
	}
	var namespaces []string
	if ns := r.URL.Query().Get("namespace"); ns != "" {
		if !namespaceAllowed(r.Context(), ns) {
			jsonError(w, "not found", http.StatusNotFound)
			return
		}
		namespaces = []string{ns}
	} else if t, ok := TenantFromContext(r.Context()); ok && t != nil {
		if namespaces = tenantNamespaces(t); len(namespaces) == 0 {
			jsonResponse(w, []triggerView{})
			return
		}
	}
	q := r.URL.Query()
	list, err := store.ListTriggers(pgScope(r.Context()), namespaces, q.Get("agent"))
	if err != nil {
		triggerFail(w, "listing triggers", err)
		return
	}
	out := make([]triggerView, 0, len(list))
	for _, t := range list {
		t.Normalize()
		if tpl := q.Get("workflowTemplate"); tpl != "" && t.WorkflowTemplate != tpl {
			continue
		}
		if kind := q.Get("targetKind"); kind != "" && t.TargetKind != kind {
			continue
		}
		out = append(out, s.viewOf(t))
	}
	jsonResponse(w, out)
}

// ownedTrigger loads a trigger of the caller's tenant in a namespace the caller may use.
func (s *UIServer) ownedTrigger(w http.ResponseWriter, r *http.Request, store triggerStore) (postgresql.Trigger, bool) {
	id := r.PathValue("id")
	if !postgresql.ValidTriggerID(id) {
		jsonError(w, "not found", http.StatusNotFound)
		return postgresql.Trigger{}, false
	}
	t, err := store.GetTrigger(pgScope(r.Context()), id)
	if err == nil && !namespaceAllowed(r.Context(), t.Namespace) {
		err = postgresql.ErrTriggerNotFound
	}
	if err != nil {
		triggerFail(w, "reading the trigger", err)
		return postgresql.Trigger{}, false
	}
	return t, true
}

func (s *UIServer) patchTrigger(w http.ResponseWriter, r *http.Request) {
	store, ok := s.triggerPreflight(w, r, tenancy.RoleBuilder)
	if !ok {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !readJSONBody(w, r, maxTriggerBody, &req) {
		return
	}
	if req.Enabled == nil {
		jsonError(w, "enabled is required", http.StatusBadRequest)
		return
	}
	cur, ok := s.ownedTrigger(w, r, store)
	if !ok {
		return
	}
	t, err := store.SetTriggerEnabled(pgScope(r.Context()), cur.ID, *req.Enabled)
	if err != nil {
		triggerFail(w, "updating the trigger", err)
		return
	}
	state := "disabled"
	if t.Enabled {
		state = "enabled"
	}
	s.recordAudit(w, r, auditEventFor(postgresql.AuditUpdate, kindTrigger, t.Namespace, triggerTarget(t), t.ID, state+" webhook trigger "+fmt.Sprintf("%q", t.Name)))
	jsonResponse(w, s.viewOf(t))
}

func (s *UIServer) deleteTrigger(w http.ResponseWriter, r *http.Request) {
	store, ok := s.triggerPreflight(w, r, tenancy.RoleBuilder)
	if !ok {
		return
	}
	cur, ok := s.ownedTrigger(w, r, store)
	if !ok {
		return
	}
	t, err := store.DeleteTrigger(pgScope(r.Context()), cur.ID)
	if err != nil {
		triggerFail(w, "deleting the trigger", err)
		return
	}
	s.recordAudit(w, r, auditEventFor(postgresql.AuditDelete, kindTrigger, t.Namespace, triggerTarget(t), t.ID, "deleted webhook trigger "+fmt.Sprintf("%q", t.Name)))
	w.WriteHeader(http.StatusNoContent)
}

// triggerTarget names what a trigger starts, for the audit trail.
func triggerTarget(t postgresql.Trigger) string {
	if t.TargetKind == postgresql.TriggerTargetWorkflow {
		return t.WorkflowTemplate
	}
	return t.Agent
}

// handleTestTrigger sends a sample alert, shaped like the trigger's vendor preset,
// through the same path a real delivery takes after authentication. The setup screen's
// "Send test event" button calls it so a person can see the whole wiring work.
func (s *UIServer) handleTestTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	store, ok := s.triggerPreflight(w, r, tenancy.RoleRunner)
	if !ok {
		return
	}
	s.hooks.init()
	t, ok := s.ownedTrigger(w, r, store)
	if !ok {
		return
	}
	t.Normalize()
	identity, ok := s.tenantForHook(t.TenantID)
	if !ok {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	now := s.hooks.now()
	ev := hookEvent{
		Payload:     presetSample(t.Preset),
		Annotations: map[string]string{AnnotationTriggerTest: "true"},
	}
	res, status, msg := s.fireTrigger(contextWithTenant(r.Context(), identity), store, t, identity, ev, now)
	if status != 0 {
		jsonError(w, msg, status)
		return
	}
	if err := store.RecordTriggerFire(pgScope(r.Context()), t.ID, now); err != nil {
		slog.Warn("recording a trigger fire", "trigger", t.ID, "err", err)
	}
	s.recordAudit(w, r, auditEventFor(postgresql.AuditUpdate, kindTrigger, t.Namespace, triggerTarget(t), t.ID,
		fmt.Sprintf("sent a test event through webhook trigger %q", t.Name)))
	writeFireResult(w, t, res)
}
