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
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// External Task API for workflows, for SOAR and SIEM platforms that sign in with
// OAuth2 client credentials rather than a webhook secret:
//
//	POST /v1/workflows/{template}/runs        {"parameters": {...}, "metadata": {...}}   -> 201
//	GET  /v1/workflows/{template}/runs/{id}                                              -> status and output

// WorkflowRunSubmission is the request body for POST /v1/workflows/{template}/runs.
type WorkflowRunSubmission struct {
	Parameters map[string]string `json:"parameters,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// WorkflowRunResponse is what the workflow endpoints answer.
type WorkflowRunResponse struct {
	ID          string            `json:"id"`
	Workflow    string            `json:"workflow"`
	Status      string            `json:"status"`
	Output      string            `json:"output,omitempty"`
	SpendUSD    string            `json:"spendUSD,omitempty"`
	CreatedAt   string            `json:"createdAt,omitempty"`
	CompletedAt string            `json:"completedAt,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Links       *TaskLinks        `json:"links,omitempty"`
}

func (s *ExternalAPIServer) handleWorkflowRuns(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/workflows/"), "/"), "/")
	switch {
	case len(parts) == 2 && parts[1] == schedActionRuns && r.Method == http.MethodPost:
		s.createWorkflowRun(w, r, parts[0])
	case len(parts) == 3 && parts[1] == schedActionRuns && r.Method == http.MethodGet:
		s.getWorkflowRun(w, r, parts[0], parts[2])
	case len(parts) == 2 && parts[1] == schedActionRuns, len(parts) == 3 && parts[1] == schedActionRuns:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	default:
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}
}

// findWorkflowInNamespaces returns the AgentWorkflow named name in an authorized namespace.
func findWorkflowInNamespaces(r *http.Request, cl client.Client, t *TenantIdentity, name string) (*agentorcav1alpha1.AgentWorkflow, error) {
	for _, ns := range tenantNamespaces(t) {
		var wf agentorcav1alpha1.AgentWorkflow
		if err := cl.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, &wf); err != nil {
			continue
		}
		if tenancy.CheckAccess(callerOf(t), &wf, kindAgentWorkflow) != tenancy.AccessNone {
			return &wf, nil
		}
	}
	return nil, fmt.Errorf("workflow %q not found in any authorized namespace", name)
}

func (s *ExternalAPIServer) createWorkflowRun(w http.ResponseWriter, r *http.Request, template string) {
	if !requireRole(w, r, tenancy.RoleRunner) {
		return
	}
	tenant, ok := TenantFromContext(r.Context())
	if !ok {
		http.Error(w, `{"error":"no tenant identity"}`, http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, `{"error":"reading body"}`, http.StatusBadRequest)
		return
	}
	var req WorkflowRunSubmission
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"invalid JSON: %s"}`, err), http.StatusBadRequest)
			return
		}
	}

	tpl, err := findWorkflowInNamespaces(r, s.crdClient, tenant, template)
	if err != nil || tpl.Spec.Mode != agentorcav1alpha1.WorkflowModeTemplate {
		http.Error(w, fmt.Sprintf(`{"error":"workflow template %q not found in any authorized namespace"}`, template), http.StatusNotFound)
		return
	}
	params, err := validateWorkflowParameters(tpl.Spec.Parameters, req.Parameters)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusUnprocessableEntity)
		return
	}

	quotaErr := enforceQuotas(r.Context(), s.crdClient, s.rateLimiter, tenant)
	if qerr, ok := quotaErr.(*QuotaError); ok && qerr != nil {
		if qerr.RetryAfter > 0 {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", int(qerr.RetryAfter.Seconds())))
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, qerr.Message), qerr.Code)
		return
	}
	if quotaErr != nil {
		http.Error(w, fmt.Sprintf(`{"error":"admission failed: %s"}`, quotaErr), http.StatusInternalServerError)
		return
	}

	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", truncateDNSLabelPrefix(tpl.Name, 54), randomWorkflowSuffix()),
			Namespace: tpl.Namespace,
			Labels: map[string]string{
				security.LabelManagedBy:          security.ManagedByValue,
				"agentorca.io/external-task":     "true",
				"agentorca.io/tenant":            tenant.TenantName,
				"agentorca.io/workflow-template": tpl.Name,
				"agentorca.io/source":            "api",
			},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{Name: tpl.Name, Parameters: params},
		},
	}
	if len(req.Metadata) > 0 {
		wf.Annotations = map[string]string{}
		for k, v := range req.Metadata {
			wf.Annotations["agentorca.io/meta-"+k] = v
		}
		if cid, ok := req.Metadata["correlationId"]; ok {
			wf.Labels["agentorca.io/correlation-id"] = cid
		}
	}
	tenancy.Stamp(wf, tenant.TenantID)
	if err := s.crdClient.Create(r.Context(), wf); err != nil {
		slog.Error("creating workflow run", "err", err)
		http.Error(w, fmt.Sprintf(`{"error":"creating workflow run: %s"}`, err), http.StatusInternalServerError)
		return
	}
	slog.Info("External workflow run created", "workflow", wf.Name, "template", tpl.Name, "tenant", tenant.TenantName)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(WorkflowRunResponse{
		ID: wf.Name, Workflow: tpl.Name, Status: string(agentorcav1alpha1.AgentWorkflowPhasePending),
		CreatedAt: time.Now().UTC().Format(time.RFC3339), Metadata: req.Metadata,
		Links: &TaskLinks{Self: "/v1/workflows/" + tpl.Name + "/runs/" + wf.Name},
	})
}

func (s *ExternalAPIServer) getWorkflowRun(w http.ResponseWriter, r *http.Request, template, id string) {
	tenant, ok := TenantFromContext(r.Context())
	if !ok {
		http.Error(w, `{"error":"no tenant identity"}`, http.StatusUnauthorized)
		return
	}
	wf, err := findWorkflowInNamespaces(r, s.crdClient, tenant, id)
	if err != nil || wf.Labels["agentorca.io/workflow-template"] != template ||
		tenancy.CheckAccess(callerOf(tenant), wf, kindAgentWorkflow) != tenancy.AccessOwn {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	resp := WorkflowRunResponse{
		ID: wf.Name, Workflow: template, Status: string(wf.Status.Phase), SpendUSD: wf.Status.TotalSpendUSD,
		CreatedAt: wf.CreationTimestamp.UTC().Format(time.RFC3339),
		Links:     &TaskLinks{Self: "/v1/workflows/" + template + "/runs/" + wf.Name},
	}
	if resp.Status == "" {
		resp.Status = string(agentorcav1alpha1.AgentWorkflowPhasePending)
	}
	if wf.Status.CompletionTime != nil {
		resp.CompletedAt = wf.Status.CompletionTime.UTC().Format(time.RFC3339)
	}
	// The result is the output of the last step that finished.
	for _, st := range wf.Status.Steps {
		if st.Phase == agentorcav1alpha1.WorkflowStepPhaseSucceeded && st.Output != "" {
			resp.Output = st.Output
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
