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
	"log/slog"
	"net/http"
	"regexp"
	"strconv"

	"github.com/heddles/agent-orca/internal/evals/compare"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// GET /api/evals/experiments/{id}/export[?arm=]: an experiment's results as
// JSON lines, one result per line, for evaluating them outside agent-orca
// (builder, audited). Each line carries the case it answers, so the file stands
// alone. Results past the retention period have no output and no grades.

const segExport = "export"

// contentTypeJSONLines is the media type of a JSON lines download.
const contentTypeJSONLines = "application/x-ndjson"

// Line outcomes. A run that succeeded is graded pass, fail or abstain, or
// pending_review / error while a grade is waiting for a person or could not be
// produced; a run that failed or timed out is run_failed; a cancelled or
// skipped run is not_run.
const (
	outcomePass          = "pass"
	outcomeFail          = "fail"
	outcomeAbstain       = "abstain"
	outcomePendingReview = "pending_review"
	outcomeGradeError    = "error"
	outcomeRunFailed     = "run_failed"
	outcomeNotRun        = "not_run"
)

// experimentExportLine is one result of an experiment.
type experimentExportLine struct {
	ExperimentID   int64  `json:"experimentId"`
	DatasetID      int64  `json:"datasetId"`
	DatasetVersion int    `json:"datasetVersion"`
	CaseID         int64  `json:"caseId"`
	Arm            string `json:"arm"`
	Repeat         int    `json:"repeat"`

	Input         string   `json:"input"`
	Reference     string   `json:"reference,omitempty"`
	ReferenceKind string   `json:"referenceKind,omitempty"`
	Tags          []string `json:"tags,omitempty"`

	Outcome        string   `json:"outcome"`
	Phase          string   `json:"phase"`
	Error          string   `json:"error,omitempty"`
	Output         string   `json:"output"`
	ToolCalls      []string `json:"toolCalls"`
	CostUSD        float64  `json:"costUsd"`
	CostIncomplete bool     `json:"costIncomplete,omitempty"`
	LatencyMs      int64    `json:"latencyMs"`
	Run            struct {
		Namespace string `json:"namespace,omitempty"`
		Name      string `json:"name,omitempty"`
	} `json:"run"`
	Grades []experimentExportGrade `json:"grades"`
}

type experimentExportGrade struct {
	Grader    string  `json:"grader"`
	Kind      string  `json:"kind,omitempty"`
	Status    string  `json:"status"`
	Pass      bool    `json:"pass"`
	Score     float64 `json:"score"`
	NotGraded bool    `json:"notGraded,omitempty"`
	Abstained bool    `json:"abstained,omitempty"`
	Detail    string  `json:"detail"`
}

// exportOutcome names a result's outcome, the same reading as the summary.
func exportOutcome(r postgresql.EvalResult) string {
	switch r.Phase {
	case compare.PhaseFailed, compare.PhaseTimedOut:
		return outcomeRunFailed
	case compare.PhaseCancelled, compare.PhaseSkipped:
		return outcomeNotRun
	}
	for _, g := range r.Grades {
		switch g.Status {
		case postgresql.GradeError:
			return outcomeGradeError
		case postgresql.GradePendingReview:
			return outcomePendingReview
		}
	}
	switch {
	case r.Abstained:
		return outcomeAbstain
	case r.CasePass:
		return outcomePass
	}
	return outcomeFail
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// exportEvalExperiment needs builder (case inputs and agent outputs are user
// data, as in a dataset export) and is audited with the count, never the text.
func (s *UIServer) exportEvalExperiment(w http.ResponseWriter, r *http.Request, id int64) {
	store, ok := s.experimentPreflight(w, r, tenancy.RoleBuilder)
	if !ok {
		return
	}
	e, ok := s.loadExperiment(w, r, store, id)
	if !ok {
		return
	}
	ctx := pgScope(r.Context())
	cases, err := store.ListEvalExperimentCases(ctx, id)
	if err != nil {
		evalFail(w, "exporting the experiment", err)
		return
	}
	byID := make(map[int64]postgresql.EvalCase, len(cases))
	for _, c := range cases {
		byID[c.ID] = c
	}
	arm := r.URL.Query().Get("arm")
	q := postgresql.EvalExperimentResultQuery{Arm: arm, Limit: postgresql.MaxEvalResultsPerPage}
	// The first page is read before anything is written, so a failure is a clean error.
	page, err := store.ListEvalExperimentResults(ctx, id, q)
	if err != nil {
		evalFail(w, "exporting the experiment", err)
		return
	}
	summary := fmt.Sprintf("exported the results of experiment %d as JSON lines", e.ID)
	if arm != "" {
		summary += " for arm " + strconv.Quote(arm)
	}
	s.experimentAudit(w, r, postgresql.AuditExport, e, summary)

	name := unsafeFileChars.ReplaceAllString(e.Name, "-")
	if len(name) > 80 {
		name = name[:80]
	}
	w.Header().Set("Content-Type", contentTypeJSONLines)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="experiment-%d-%s.jsonl"`, e.ID, name))
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	for {
		for _, res := range page {
			if err := enc.Encode(experimentLine(e, res, byID)); err != nil {
				return
			}
		}
		if len(page) < q.Limit {
			return
		}
		q.After = page[len(page)-1].ID
		if page, err = store.ListEvalExperimentResults(ctx, id, q); err != nil {
			slog.Error("exporting an experiment: reading the next page", "experiment", id, "err", err)
			return
		}
	}
}

func experimentLine(e postgresql.EvalExperiment, res postgresql.EvalResult, cases map[int64]postgresql.EvalCase) experimentExportLine {
	l := experimentExportLine{
		ExperimentID: e.ID, DatasetID: e.DatasetID, DatasetVersion: e.DatasetVersion, Arm: res.Arm, Repeat: res.Repeat,
		Outcome: exportOutcome(res), Phase: res.Phase, Error: res.Error, Output: res.Output, ToolCalls: res.ToolCalls,
		CostUSD: res.CostUSD, CostIncomplete: res.CostIncomplete, LatencyMs: res.LatencyMs,
		Grades: make([]experimentExportGrade, 0, len(res.Grades)),
	}
	if l.ToolCalls == nil {
		l.ToolCalls = []string{}
	}
	l.Run.Namespace, l.Run.Name = res.RunNamespace, res.RunName
	if res.CaseID != nil {
		l.CaseID = *res.CaseID
		if c, ok := cases[l.CaseID]; ok {
			l.Input, l.Reference, l.ReferenceKind, l.Tags = c.Input, c.Reference, c.ReferenceKind, c.Tags
		}
	}
	for _, g := range res.Grades {
		status := g.Status
		if status == "" {
			status = postgresql.GradeOK
		}
		l.Grades = append(l.Grades, experimentExportGrade{Grader: g.Grader, Kind: g.Kind, Status: status, Pass: g.Pass,
			Score: g.Score, NotGraded: g.NotGraded, Abstained: g.Abstained, Detail: g.Detail})
	}
	return l
}
