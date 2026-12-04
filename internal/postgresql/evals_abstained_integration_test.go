package postgresql

import (
	"context"
	"testing"

	"github.com/heddles/agent-orca/internal/evals/compare"
)

// An abstention is stored on the grade and on the result, read back by the
// experiment's results, and counted apart by its summary.
func TestEvalAbstentionAgainstPostgres(t *testing.T) {
	s, _ := appStore(t)
	ctx := WithTenant(context.Background(), tenantA)
	d, cases := evalExpFixture(ctx, t, s, "exp-abstain")
	e, err := s.CreateEvalExperiment(ctx, EvalExperiment{DatasetID: d.ID, Arms: twoArms(), BudgetUSD: 2, CreatedBy: evalUser},
		EvalExperimentLimits{})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := s.UpsertEvalGrader(ctx, d.ID, EvalGrader{Name: "outcome", Kind: "expression", Required: true,
		Config: []byte(`{"expression":"json.verdict == 'needs_human' ? 'abstain' : 'pass'"}`), CreatedBy: evalUser})
	if err != nil {
		t.Fatal(err)
	}
	cid := cases[0].ID
	res := EvalResult{CaseID: &cid, Arm: "base", RunNamespace: evalNSA, RunName: "eval-x", Phase: "Succeeded",
		Output: `{"verdict":"needs_human"}`, Abstained: true, CreatedBy: "runner"}
	if ok, err := s.RecordEvalRunResult(ctx, e.ID, res, []EvalGrade{{GraderID: g.ID, Abstained: true, Detail: "abstain"}}); err != nil || !ok {
		t.Fatalf("record = %v, %v", ok, err)
	}
	list, err := s.ListEvalExperimentResults(ctx, e.ID, EvalExperimentResultQuery{})
	if err != nil || len(list) != 1 || !list[0].Abstained || list[0].CasePass || len(list[0].Grades) != 1 || !list[0].Grades[0].Abstained {
		t.Fatalf("results = %+v, %v", list, err)
	}
	rows, err := s.EvalSummaryRows(ctx, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := compare.Summarize(rows, "base", compare.Options{})
	if err != nil || sum.Arms[0].Abstained != 1 || sum.Arms[0].Cases != 0 {
		t.Errorf("summary = %+v, %v; want one abstained case", sum.Arms, err)
	}
}
