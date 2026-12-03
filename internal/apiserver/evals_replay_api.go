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
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	defaultDatasetReplayLimit = 5
	maxDatasetReplayLimit     = 50
	maxDatasetReplayBody      = 32 << 10
)

type datasetReplayRequest struct {
	Namespace        string            `json:"namespace,omitempty"`
	WorkflowTemplate string            `json:"workflowTemplate"`
	TargetParam      string            `json:"targetParam,omitempty"`
	InputPath        string            `json:"inputPath,omitempty"`
	Limit            int               `json:"limit,omitempty"`
	After            int64             `json:"after,omitempty"`
	Tag              string            `json:"tag,omitempty"`
	CaseIDs          []int64           `json:"caseIds,omitempty"`
	ExtraParameters  map[string]string `json:"extraParameters,omitempty"`
}

type datasetReplayRun struct {
	CaseID       int64  `json:"caseId"`
	WorkflowName string `json:"workflowName"`
	Namespace    string `json:"namespace"`
}

type datasetReplayError struct {
	CaseID int64  `json:"caseId"`
	Error  string `json:"error"`
}

type datasetReplayResponse struct {
	DatasetID        int64                `json:"datasetId"`
	DatasetName      string               `json:"datasetName"`
	WorkflowTemplate string               `json:"workflowTemplate"`
	Namespace        string               `json:"namespace"`
	Started          int                  `json:"started"`
	Runs             []datasetReplayRun   `json:"runs"`
	Errors           []datasetReplayError `json:"errors,omitempty"`
}

// replayEvalDatasetToWorkflow feeds cases from an existing evaluation dataset
// into a mode: template AgentWorkflow, just like an event source does.
func (s *UIServer) replayEvalDatasetToWorkflow(w http.ResponseWriter, r *http.Request, datasetID int64) {
	store, ok := s.evalPreflight(w, r, tenancy.RoleRunner)
	if !ok {
		return
	}
	var req datasetReplayRequest
	if !readJSONBody(w, r, maxDatasetReplayBody, &req) {
		return
	}
	ds, ok := s.loadDataset(w, r, store, datasetID)
	if !ok {
		return
	}

	req.WorkflowTemplate = strings.TrimSpace(req.WorkflowTemplate)
	if req.WorkflowTemplate == "" {
		jsonError(w, "workflowTemplate is required", http.StatusBadRequest)
		return
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		ns = ds.Namespace
	}
	if !namespaceAllowed(r.Context(), ns) {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}

	var tpl agentorcav1alpha1.AgentWorkflow
	if err := s.crdClient.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: req.WorkflowTemplate}, &tpl); err != nil ||
		!canRead(r.Context(), &tpl, kindAgentWorkflow) {
		jsonError(w, "workflow template not found", http.StatusNotFound)
		return
	}
	if tpl.Spec.Mode != agentorcav1alpha1.WorkflowModeTemplate {
		jsonError(w, "this workflow is not a template (mode: template)", http.StatusConflict)
		return
	}

	param := strings.TrimSpace(req.TargetParam)
	switch {
	case param == "" && len(tpl.Spec.Parameters) == 1:
		param = tpl.Spec.Parameters[0].Name
	case param == "":
		jsonError(w, "targetParam is required: name the template parameter that receives each case", http.StatusBadRequest)
		return
	}
	paramDeclared := false
	for _, p := range tpl.Spec.Parameters {
		if p.Name == param {
			paramDeclared = true
			break
		}
	}
	if !paramDeclared {
		jsonError(w, fmt.Sprintf("the template has no parameter %q", param), http.StatusBadRequest)
		return
	}

	limit := req.Limit
	if limit == 0 {
		limit = defaultDatasetReplayLimit
	}
	if limit < 1 || limit > maxDatasetReplayLimit {
		jsonError(w, fmt.Sprintf("limit must be between 1 and %d", maxDatasetReplayLimit), http.StatusBadRequest)
		return
	}
	if len(req.CaseIDs) > maxDatasetReplayLimit {
		jsonError(w, fmt.Sprintf("caseIds may contain at most %d cases", maxDatasetReplayLimit), http.StatusBadRequest)
		return
	}

	listLimit := limit
	if len(req.CaseIDs) > 0 {
		listLimit = postgresql.MaxEvalCasesPerPage
	}
	cases, err := store.ListEvalCases(pgScope(r.Context()), ds.ID, postgresql.EvalCaseQuery{
		Tag:   strings.TrimSpace(req.Tag),
		After: req.After,
		Limit: listLimit,
	})
	if err != nil {
		evalFail(w, "listing dataset cases", err)
		return
	}
	if len(req.CaseIDs) > 0 {
		selected := make([]postgresql.EvalCase, 0, len(req.CaseIDs))
		for _, c := range cases {
			if slices.Contains(req.CaseIDs, c.ID) {
				selected = append(selected, c)
			}
		}
		cases = selected
	}
	if len(cases) == 0 {
		jsonError(w, "no matching cases in dataset", http.StatusUnprocessableEntity)
		return
	}

	resp := datasetReplayResponse{
		DatasetID:        ds.ID,
		DatasetName:      ds.Name,
		WorkflowTemplate: tpl.Name,
		Namespace:        tpl.Namespace,
		Runs:             make([]datasetReplayRun, 0, len(cases)),
	}
	inputPath := strings.TrimSpace(req.InputPath)
	prefix := truncateDNSLabelPrefix(tpl.Name, 36)
	actor := actorOf(r.Context())

	for _, c := range cases {
		payload, status, msg := hookInput([]byte(c.Input), inputPath)
		if status != 0 {
			resp.Errors = append(resp.Errors, datasetReplayError{CaseID: c.ID, Error: msg})
			continue
		}
		rawParams := make(map[string]string, len(req.ExtraParameters)+1)
		maps.Copy(rawParams, req.ExtraParameters)
		rawParams[param] = payload
		params, err := validateWorkflowParameters(tpl.Spec.Parameters, rawParams)
		if err != nil {
			resp.Errors = append(resp.Errors, datasetReplayError{CaseID: c.ID, Error: err.Error()})
			continue
		}

		wf := &agentorcav1alpha1.AgentWorkflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-ds%d-c%d-%s", prefix, ds.ID, c.ID, randomWorkflowSuffix()),
				Namespace: tpl.Namespace,
				Labels: map[string]string{
					security.LabelManagedBy:          security.ManagedByValue,
					"agentorca.io/workflow-template": tpl.Name,
					"agentorca.io/source":            "dataset-replay",
					"agentorca.io/dataset":           strconv.FormatInt(ds.ID, 10),
					"agentorca.io/dataset-case":      strconv.FormatInt(c.ID, 10),
				},
				Annotations: map[string]string{
					AnnotationCreatedBy:       actor,
					"agentorca.io/dataset":    ds.Name,
				},
			},
			Spec: agentorcav1alpha1.AgentWorkflowSpec{
				FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{
					Name:       tpl.Name,
					Parameters: params,
				},
			},
		}
		if t, ok := TenantFromContext(r.Context()); ok && t != nil && t.TenantName != "" {
			wf.Labels["agentorca.io/tenant"] = t.TenantName
		}
		stampOwner(r.Context(), wf)

		if err := s.crdClient.Create(r.Context(), wf); err != nil {
			resp.Errors = append(resp.Errors, datasetReplayError{CaseID: c.ID, Error: err.Error()})
			continue
		}
		resp.Runs = append(resp.Runs, datasetReplayRun{
			CaseID:       c.ID,
			WorkflowName: wf.Name,
			Namespace:    wf.Namespace,
		})
	}
	resp.Started = len(resp.Runs)

	s.recordAudit(w, r, auditEventFor(postgresql.AuditCreate, kindAgentWorkflow, tpl.Namespace, tpl.Name, strconv.FormatInt(ds.ID, 10),
		fmt.Sprintf("replayed %d cases from dataset %q into workflow template %q", resp.Started, ds.Name, tpl.Name)))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}
