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
	"net/http"
	"strconv"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	defaultDatasetReplayBatchSize = 10
	defaultDatasetReplayBudgetUSD = 25.0
	maxDatasetReplayBody          = 32 << 10
)

type datasetReplayRequest struct {
	Namespace        string `json:"namespace,omitempty"`
	WorkflowTemplate string `json:"workflowTemplate"`
	TargetParam      string `json:"targetParam,omitempty"`
	OutputStep       string `json:"outputStep,omitempty"`
	Name             string `json:"name,omitempty"`
	// BatchSize is how many workflow runs stay in flight concurrently as the runner
	// works through every case in the dataset (1..MaxExperimentConcurrency).
	BatchSize      int     `json:"batchSize,omitempty"`
	BudgetUSD      float64 `json:"budgetUsd,omitempty"`
	RunBudgetUSD   float64 `json:"runBudgetUsd,omitempty"`
	TimeoutSeconds int     `json:"timeoutSeconds,omitempty"`
	// DecisionOutcomes maps the route a decision step can end a case on to the
	// reference it stands for (see postgresql.EvalArm.DecisionOutcomes).
	DecisionOutcomes map[string]string `json:"decisionOutcomes,omitempty"`
}

type datasetReplayResponse struct {
	ExperimentID     int64          `json:"experimentId"`
	Experiment       experimentView `json:"experiment"`
	DatasetID        int64          `json:"datasetId"`
	DatasetName      string         `json:"datasetName"`
	WorkflowTemplate string         `json:"workflowTemplate"`
	Namespace        string         `json:"namespace"`
	BatchSize        int            `json:"batchSize"`
	TotalCases       int            `json:"totalCases"`
}

// replayEvalDatasetToWorkflow queues a durable 1-arm workflow EvalExperiment so
// every case in the dataset runs through the workflow template in rolling batches
// of BatchSize, with full progress tracking, cancellation, cost accounting, and
// per-case results persisted in PostgreSQL.
func (s *UIServer) replayEvalDatasetToWorkflow(w http.ResponseWriter, r *http.Request, datasetID int64) {
	store, ok := s.experimentPreflight(w, r, tenancy.RoleRunner)
	if !ok {
		return
	}
	var req datasetReplayRequest
	if !readJSONBody(w, r, maxDatasetReplayBody, &req) {
		return
	}
	ds, err := store.GetEvalDataset(pgScope(r.Context()), datasetID)
	if err == nil && !namespaceAllowed(r.Context(), ds.Namespace) {
		err = postgresql.ErrEvalNotFound
	}
	if err != nil {
		evalFail(w, "loading the dataset", err)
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
	if ns != ds.Namespace {
		jsonError(w, "workflow template must be in the dataset's workspace", http.StatusBadRequest)
		return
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

	batchSize := req.BatchSize
	if batchSize == 0 {
		batchSize = defaultDatasetReplayBatchSize
	}
	if batchSize < 1 || batchSize > postgresql.MaxExperimentConcurrency {
		jsonError(w, fmt.Sprintf("batchSize must be between 1 and %d", postgresql.MaxExperimentConcurrency), http.StatusBadRequest)
		return
	}
	budget := req.BudgetUSD
	if budget == 0 {
		budget = defaultDatasetReplayBudgetUSD
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fmt.Sprintf("Replay %s -> %s", ds.Name, tpl.Name)
	}

	exp := postgresql.EvalExperiment{
		Namespace: ds.Namespace,
		DatasetID: ds.ID,
		Name:      name,
		Arms: []postgresql.EvalArm{
			{
				Label:            "workflow",
				Kind:             postgresql.EvalArmKindWorkflow,
				WorkflowTemplate: tpl.Name,
				InputParam:       param,
				OutputStep:       strings.TrimSpace(req.OutputStep),
				DecisionOutcomes: req.DecisionOutcomes,
			},
		},
		Repeats:        1,
		BudgetUSD:      budget,
		RunBudgetUSD:   req.RunBudgetUSD,
		TimeoutSeconds: req.TimeoutSeconds,
		Concurrency:    batchSize,
		Purpose:        postgresql.PurposeCompare,
		CreatedBy:      actorOf(r.Context()),
	}
	created, warnings, ok := s.queueExperiment(w, r, store, ds, exp)
	if !ok {
		return
	}

	s.recordAudit(w, r, auditEventFor(postgresql.AuditCreate, kindAgentWorkflow, tpl.Namespace, tpl.Name, strconv.FormatInt(created.ID, 10),
		fmt.Sprintf("queued dataset replay experiment #%d for %q (%d cases, batch size %d) on workflow %q",
			created.ID, ds.Name, created.Cases, created.Concurrency, tpl.Name)))

	view := experimentViewOf(created)
	view.Warnings = warnings
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(datasetReplayResponse{
		ExperimentID:     created.ID,
		Experiment:       view,
		DatasetID:        ds.ID,
		DatasetName:      ds.Name,
		WorkflowTemplate: tpl.Name,
		Namespace:        tpl.Namespace,
		BatchSize:        created.Concurrency,
		TotalCases:       created.Cases,
	})
}
