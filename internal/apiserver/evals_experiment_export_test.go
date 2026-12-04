package apiserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func (f *fakeExperimentStore) ListEvalExperimentCases(ctx context.Context, id int64) ([]postgresql.EvalCase, error) {
	e, err := f.GetEvalExperiment(ctx, id)
	if err != nil {
		return nil, err
	}
	return f.ListEvalCases(ctx, e.DatasetID, postgresql.EvalCaseQuery{Limit: postgresql.MaxEvalCasesPerPage})
}

// The results of an experiment download as JSON lines: one result per line,
// with its case's input and reference, the outcome and every grade, so they
// can be evaluated outside agent-orca.
func TestEvalExperimentExport(t *testing.T) {
	f := newExpFixture(t)
	d, exp := f.create()
	cases := f.do(f.builder(), http.MethodGet, fmt.Sprintf("/api/evals/datasets/%d/cases", d.ID), "")
	c := evalDecode[struct {
		Cases []postgresql.EvalCase `json:"cases"`
	}](t, cases).Cases[0]
	cid := c.ID
	f.exps.results[exp.ID] = []postgresql.EvalResult{
		{ID: 1, CaseID: &cid, Arm: "base", Phase: "Succeeded", Output: "secret answer", CasePass: true, CostUSD: 0.01, LatencyMs: 900,
			RunNamespace: sharedNS, RunName: "eval-1-0-1-0", ToolCalls: []string{"search"},
			Grades: []postgresql.EvalGrade{{GraderID: 1, Grader: "has-answer", Kind: "contains", Score: 1, Pass: true, Detail: "found", Status: "ok"}}},
		{ID: 2, CaseID: &cid, Arm: "cheap", Phase: "Succeeded", Output: `{"verdict":"needs_human"}`, Abstained: true,
			Grades: []postgresql.EvalGrade{{GraderID: 2, Grader: "outcome", Kind: "expression", Abstained: true, Detail: "abstain", Status: "ok"}}},
		{ID: 3, CaseID: &cid, Arm: "cheap", Repeat: 1, Phase: "Failed", Error: "step escalate: no answer"},
	}
	url := fmt.Sprintf("/api/evals/experiments/%d/export", exp.ID)
	if rec := f.do(idFor(tenancy.RoleViewer, isoA), http.MethodGet, url, ""); rec.Code != http.StatusForbidden {
		t.Errorf("a viewer exported: %d (inputs and outputs need the builder role, like a dataset export)", rec.Code)
	}
	before := len(f.audit.events)
	rec := f.do(f.builder(), http.MethodGet, url, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != contentTypeJSONLines ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), fmt.Sprintf(`experiment-%d-`, exp.ID)) {
		t.Fatalf("export = %d %v", rec.Code, rec.Header())
	}
	var lines []experimentExportLine
	sc := bufio.NewScanner(rec.Body)
	for sc.Scan() {
		var l experimentExportLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		lines = append(lines, l)
	}
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3", len(lines))
	}
	first := lines[0]
	if first.ExperimentID != exp.ID || first.CaseID != cid || first.Input != "secret question" || first.Reference != c.Reference ||
		first.Outcome != outcomePass || first.Output != "secret answer" || first.Run.Name != "eval-1-0-1-0" ||
		len(first.Grades) != 1 || first.Grades[0].Grader != "has-answer" || !first.Grades[0].Pass {
		t.Errorf("first line = %+v", first)
	}
	if lines[1].Outcome != outcomeAbstain || !lines[1].Grades[0].Abstained {
		t.Errorf("abstained line = %+v", lines[1])
	}
	if lines[2].Outcome != outcomeRunFailed || lines[2].Error == "" || lines[2].Repeat != 1 {
		t.Errorf("failed run line = %+v", lines[2])
	}
	if got := f.audit.events[before:]; len(got) != 1 || got[0].Action != postgresql.AuditExport || strings.Contains(got[0].Summary, "secret") {
		t.Errorf("audit = %+v, want one export event without any text of the results", got)
	}
	// ?arm= narrows it.
	rec = f.do(f.builder(), http.MethodGet, url+"?arm=cheap", "")
	if n := strings.Count(strings.TrimSpace(rec.Body.String()), "\n") + 1; n != 2 {
		t.Errorf("arm=cheap gave %d lines, want 2", n)
	}
}

// An export reads every page: 600 cases are three pages of results.
func TestEvalExperimentExportPages(t *testing.T) {
	f := newExpFixture(t)
	_, exp := f.create()
	for i := int64(1); i <= 2*postgresql.MaxEvalResultsPerPage+1; i++ {
		f.exps.results[exp.ID] = append(f.exps.results[exp.ID], postgresql.EvalResult{ID: i, Arm: "base", Phase: "Succeeded"})
	}
	rec := f.do(f.builder(), http.MethodGet, fmt.Sprintf("/api/evals/experiments/%d/export", exp.ID), "")
	if n := strings.Count(rec.Body.String(), "\n"); n != 2*postgresql.MaxEvalResultsPerPage+1 {
		t.Errorf("%d lines, want %d", n, 2*postgresql.MaxEvalResultsPerPage+1)
	}
}
