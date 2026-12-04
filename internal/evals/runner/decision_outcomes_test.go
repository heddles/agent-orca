package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/evals/compare"
	"github.com/heddles/agent-orca/internal/evals/graders"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// socTemplate is a two-tier cascade: a decision step that may close the case,
// then an agent that answers in JSON.
func socTemplate() *agentorcav1alpha1.AgentWorkflow {
	return &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "soc-triage", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode:       agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{{Name: "alert_json", Type: "string", Required: true}},
			Steps:      []agentorcav1alpha1.WorkflowStep{{Name: "tier1", Type: agentorcav1alpha1.WorkflowStepTypeDecision}},
		},
	}
}

// jsonGraders are what a dataset written for the Tier 2 answer carries.
func jsonGraders() []postgresql.EvalGrader {
	return []postgresql.EvalGrader{
		{ID: 1, Name: "valid-json", Kind: graders.KindJSONSchema, Weight: 1,
			Config: json.RawMessage(`{"schema":{"type":"object","required":["verdict"]}}`)},
		{ID: 2, Name: "verdict", Kind: graders.KindJSONField, Weight: 1,
			Config: json.RawMessage(`{"path":"verdict","useReference":true}`)},
	}
}

func workflowExperiment(id int64, outcomes map[string]string) postgresql.EvalExperiment {
	return postgresql.EvalExperiment{
		ID: id, TenantID: tenant, Namespace: ns, DatasetID: 1, DatasetVersion: 1, Purpose: postgresql.PurposeCompare,
		Repeats: 1, Concurrency: 4, TimeoutSeconds: 60, BudgetUSD: 1, RunBudgetUSD: 1, CreatedBy: user,
		Arms: []postgresql.EvalArm{{Label: "workflow", Kind: postgresql.EvalArmKindWorkflow, WorkflowTemplate: "soc-triage",
			InputParam: "alert_json", DecisionOutcomes: outcomes}},
	}
}

// finishWorkflows ends every eval workflow: the case named in closes is closed
// by tier1, every other one escalated to tier2, which answers verdict.
func finishWorkflows(t *testing.T, kube client.Client, closes map[string]bool, verdict string) {
	t.Helper()
	var wfs agentorcav1alpha1.AgentWorkflowList
	if err := kube.List(context.Background(), &wfs, client.InNamespace(ns), client.MatchingLabels{tenancy.LabelEval: tenancy.LabelEvalValue}); err != nil {
		t.Fatal(err)
	}
	score := "0.4"
	for i := range wfs.Items {
		wf := &wfs.Items[i]
		if isWorkflowTerminal(wf) {
			continue
		}
		wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
		wf.Status.TotalSpendUSD = "0.0010"
		decided := &agentorcav1alpha1.DecisionStepStatus{Score: score}
		if closes[wf.Labels[tenancy.LabelEvalCase]] {
			wf.Status.Steps = []agentorcav1alpha1.WorkflowStepStatus{
				{Name: "tier1", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: "close", Decision: decided},
				{Name: "tier2", Phase: agentorcav1alpha1.WorkflowStepPhaseSkipped},
			}
		} else {
			wf.Status.Steps = []agentorcav1alpha1.WorkflowStepStatus{
				{Name: "tier1", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: "escalate", Decision: decided},
				{Name: "tier2", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: `{"verdict":"` + verdict + `"}`},
			}
		}
		if err := kube.Update(context.Background(), wf); err != nil {
			t.Fatal(err)
		}
	}
}

func resultFor(t *testing.T, store *fakeStore, expID, caseID int64) (postgresql.EvalResult, []postgresql.EvalGrade) {
	t.Helper()
	for s, res := range store.results[expID] {
		if s.caseID == caseID {
			return res, store.grades[expID][s]
		}
	}
	t.Fatalf("no result for case %d", caseID)
	return postgresql.EvalResult{}, nil
}

func TestWorkflowClosedByADecisionIsGradedByItsOutcome(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{
		{ID: 1, Input: `{"alert":"mistyped password"}`, Reference: "benign"},     // closed: right
		{ID: 2, Input: `{"alert":"encoded powershell"}`, Reference: "malicious"}, // closed: wrong
		{ID: 3, Input: `{"alert":"vssadmin create"}`, Reference: "benign"},       // escalated: JSON graders
	}
	store.graders = jsonGraders()
	store.add(workflowExperiment(30, map[string]string{"close": "Benign"}))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	finishWorkflows(t, kube, map[string]bool{"1": true, "2": true}, "benign")
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.exps[30].Status; got != postgresql.ExperimentComplete {
		t.Fatalf("status = %q (%s), want complete", got, store.exps[30].Error)
	}

	res, grades := resultFor(t, store, 30, 1)
	if res.Phase != phaseSucceeded || !res.CasePass || res.Output != "close" {
		t.Errorf("closed benign case: %+v, want a pass with output close", res)
	}
	for _, g := range grades {
		if g.NotGraded || !g.Pass || g.Score != 1 || !strings.Contains(g.Detail, `route "close"`) {
			t.Errorf("closed case grade %+v: want the route's outcome (a pass), not a JSON grade of the label", g)
		}
	}
	if res, grades := resultFor(t, store, 30, 2); res.CasePass || !strings.Contains(grades[0].Detail, `the reference is "malicious"`) {
		t.Errorf("closed malicious case passes or does not say why: %+v %+v", res, grades)
	}
	if res, grades := resultFor(t, store, 30, 3); !res.CasePass || grades[0].NotGraded {
		t.Errorf("escalated case must be graded by the JSON graders: %+v %+v", res, grades)
	}
}

func TestUnmappedRouteFailsAndNoMappingKeepsTheGraders(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{{ID: 1, Input: `{"alert":"x"}`, Reference: "benign"}}
	store.graders = jsonGraders()
	store.add(workflowExperiment(31, map[string]string{"enrich": "malicious"})) // close is not mapped
	store.add(workflowExperiment(32, nil))                                      // no mapping: graders as before
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	finishWorkflows(t, kube, map[string]bool{"1": true}, "")
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, grades := resultFor(t, store, 31, 1)
	if res.CasePass || !strings.Contains(grades[0].Detail, "does not map") {
		t.Errorf("unmapped route: %+v %+v, want a fail that says the route is not mapped", res, grades)
	}
	res, grades = resultFor(t, store, 32, 1)
	if res.CasePass || grades[0].NotGraded {
		t.Errorf("no mapping: %+v %+v, want the JSON graders to grade (and fail) the label", res, grades)
	}
}

func TestDecisionModelArmUsesOutcomes(t *testing.T) {
	mp := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "d1-omni", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec:       agentorcav1alpha1.ModelProviderSpec{Protocol: agentorcav1alpha1.ModelProviderProtocolDecisions, Model: "d1"},
	}
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(mp).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{{ID: 1, Input: "benign cron", Reference: "benign"}}
	store.graders = jsonGraders()
	store.add(postgresql.EvalExperiment{
		ID: 33, TenantID: tenant, Namespace: ns, DatasetID: 1, DatasetVersion: 1, Purpose: postgresql.PurposeCompare,
		Repeats: 1, Concurrency: 4, TimeoutSeconds: 60, BudgetUSD: 1, RunBudgetUSD: 1, CreatedBy: user,
		Arms: []postgresql.EvalArm{{Label: "d1", Kind: postgresql.EvalArmKindDecisionModel, ModelProvider: "d1-omni",
			Question:         &agentorcav1alpha1.DecisionQuestion{Type: "noul", Instructions: "Is this alert malicious?"},
			Route:            []agentorcav1alpha1.DecisionRouteRule{{Max: "0.70", Output: "close"}, {Output: "escalate"}},
			DecisionOutcomes: map[string]string{"close": "benign"}}},
	})
	p := 0.2
	r := New(store, kube, Config{Decider: stubEvalDecider{fn: func(context.Context, decision.Request) (decision.Response, error) {
		return decision.Response{Answers: map[string]decision.Answer{"q0": {Noul: &p}}}, nil
	}}})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res, grades := resultFor(t, store, 33, 1); !res.CasePass || grades[0].NotGraded || !grades[0].Pass ||
		!strings.Contains(grades[0].Detail, `route "close"`) {
		t.Errorf("decision arm: %+v %+v, want a pass graded by the route's outcome", res, grades)
	}
}

// The replay that ran one workflow at a time: a budget of 1 and a run budget of
// 1. Every case of the first batch must start in the first tick.
func TestWorkflowReplayStartsABatchOnASmallBudget(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	for i := int64(1); i <= 6; i++ {
		store.cases = append(store.cases, postgresql.EvalCase{ID: i, Input: `{"alert":"x"}`, Reference: "benign"})
	}
	store.add(workflowExperiment(34, nil))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var wfs agentorcav1alpha1.AgentWorkflowList
	if err := kube.List(context.Background(), &wfs, client.MatchingLabels{tenancy.LabelEvalExperiment: tenancy.ExperimentLabel(34)}); err != nil {
		t.Fatal(err)
	}
	if len(wfs.Items) != 4 {
		t.Fatalf("workflows started = %d, want 4 (the concurrency)", len(wfs.Items))
	}
	for i := range wfs.Items {
		if c := workflowCapOf(&wfs.Items[i]); c > 0.25+1e-9 {
			t.Errorf("%s cap = %v, want at most a quarter of the budget", wfs.Items[i].Name, c)
		}
	}
}

// Eval workflows hold the tenant's eval slots too: a second experiment sees the
// first one's workflows in flight.
func TestTenantLimitCountsEvalWorkflows(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	for i := int64(1); i <= 6; i++ {
		store.cases = append(store.cases, postgresql.EvalCase{ID: i, Input: `{"alert":"x"}`, Reference: "benign"})
	}
	store.add(workflowExperiment(35, nil))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	n, err := r.activeTenantEvalRuns(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("active tenant eval slots = %d, want the 4 workflows in flight", n)
	}
}

// summaryRows reads a fake store's results the way the experiment summary reads
// eval_results and eval_grades (postgresql.evalSummaryRows).
func summaryRows(store *fakeStore, expID int64, gs []postgresql.EvalGrader) []compare.Row {
	required := map[int64]bool{}
	for _, g := range gs {
		required[g.ID] = g.Required
	}
	rows := make([]compare.Row, 0, len(store.results[expID]))
	for s, res := range store.results[expID] {
		row := compare.Row{CaseID: s.caseID, Arm: s.arm, Repeat: s.repeat, Phase: res.Phase, CostComplete: true}
		for _, g := range store.grades[expID][s] {
			if g.NotGraded && !required[g.GraderID] {
				continue
			}
			cg := compare.Grade{GraderID: g.GraderID, Score: g.Score, Pass: g.Pass, Status: statusOf(g), Required: required[g.GraderID]}
			if g.NotGraded {
				cg.Score, cg.Pass = 0, false
			}
			row.Grades = append(row.Grades, cg)
		}
		rows = append(rows, row)
	}
	return rows
}

// Experiment 10 graded every case tier1 closed as a pass, and its summary
// counted every one as a failure: the closed cases' grades were "not graded",
// and a required grader that did not grade fails the case.
func TestDecisionOutcomesAgreeWithTheSummary(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{
		{ID: 1, Input: `{"alert":"mistyped password"}`, Reference: "benign"},     // closed: right
		{ID: 2, Input: `{"alert":"encoded powershell"}`, Reference: "malicious"}, // closed: wrong
		{ID: 3, Input: `{"alert":"vssadmin create"}`, Reference: "benign"},       // escalated: right
	}
	gs := jsonGraders()
	gs[0].Required = true
	store.graders = gs
	store.add(workflowExperiment(35, map[string]string{"close": "benign"}))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	finishWorkflows(t, kube, map[string]bool{"1": true, "2": true}, "benign")
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	sum, err := compare.Summarize(summaryRows(store, 35, gs), "workflow", compare.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if a := sum.Arms[0]; a.Cases != 3 || a.Passed != 2 {
		t.Errorf("summary: %d of %d cases pass, want 2 of 3 (the closed benign and the escalated case)", a.Passed, a.Cases)
	}
}

// When the step a decision escalated to fails and the workflow skips it, the
// workflow still succeeds and the decision's route is the last output. The case
// did not get an answer: that is a failed run, with the step's reason.
func TestEscalatedStepThatFailedIsAFailedRun(t *testing.T) {
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(socTemplate()).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{{ID: 1, Input: `{"alert":"x"}`, Reference: "benign"}}
	store.graders = jsonGraders()
	store.add(workflowExperiment(36, map[string]string{"close": "benign"}))
	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var wfs agentorcav1alpha1.AgentWorkflowList
	if err := kube.List(context.Background(), &wfs, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	for i := range wfs.Items {
		wf := &wfs.Items[i]
		if wf.Spec.Mode == agentorcav1alpha1.WorkflowModeTemplate {
			continue
		}
		wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
		wf.Status.Steps = []agentorcav1alpha1.WorkflowStepStatus{
			{Name: "tier1", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: "escalate",
				Decision: &agentorcav1alpha1.DecisionStepStatus{Score: "0.9"}},
			{Name: "tier2", Phase: agentorcav1alpha1.WorkflowStepPhaseSkipped,
				FailureReason: "agent call failed: the model returned no answer"},
		}
		if err := kube.Update(context.Background(), wf); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, grades := resultFor(t, store, 36, 1)
	if res.Phase != phaseFailed || res.CasePass || len(grades) != 0 ||
		!strings.Contains(res.Error, "tier2") || !strings.Contains(res.Error, "returned no answer") {
		t.Errorf("result %+v grades %+v, want a failed run that names tier2 and its reason", res, grades)
	}
}
