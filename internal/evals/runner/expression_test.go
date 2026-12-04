package runner

import (
	"context"
	"encoding/json"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/heddles/agent-orca/internal/evals/graders"
	"github.com/heddles/agent-orca/internal/postgresql"
)

// One expression grader decides a two-tier workflow with no decisionOutcomes:
// a closed case is graded on the route tier1 took, an escalated one on tier2's
// verdict, and a handoff to a person abstains.
func TestExpressionGraderOnAWorkflow(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{
		{ID: 1, Input: `{"alert":"mistyped password"}`, Reference: "benign"},     // closed: right
		{ID: 2, Input: `{"alert":"encoded powershell"}`, Reference: "malicious"}, // closed: wrong
		{ID: 3, Input: `{"alert":"vssadmin create"}`, Reference: "benign"},       // escalated: handed off
	}
	expr := `steps.tier1.route == "close" ? (reference == "benign" ? "pass" : "fail")
		: (json.verdict == reference ? "pass" : (json.verdict == "needs_human" ? "abstain" : "fail"))`
	cfg, _ := json.Marshal(map[string]string{"expression": expr})
	store.graders = []postgresql.EvalGrader{{ID: 1, Name: "outcome", Kind: graders.KindExpression, Weight: 1, Required: true, Config: cfg}}
	store.add(workflowExperiment(40, nil))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	finishWorkflows(t, kube, map[string]bool{"1": true, "2": true}, "needs_human")
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]graders.Outcome{1: graders.OutcomePass, 2: graders.OutcomeFail, 3: graders.OutcomeAbstain} {
		res, grades := resultFor(t, store, 40, id)
		got := graders.OutcomeFail
		switch {
		case res.CasePass:
			got = graders.OutcomePass
		case res.Abstained:
			got = graders.OutcomeAbstain
		}
		if got != want || len(grades) != 1 || grades[0].Abstained != (want == graders.OutcomeAbstain) {
			t.Errorf("case %d: outcome %s, grades %+v; want %s", id, got, grades, want)
		}
	}
}
