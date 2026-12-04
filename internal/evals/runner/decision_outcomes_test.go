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
		if !g.NotGraded || !strings.Contains(g.Detail, `route "close"`) {
			t.Errorf("closed case grade %+v: the JSON graders must not grade a route label", g)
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
	if res, grades := resultFor(t, store, 33, 1); !res.CasePass || !grades[0].NotGraded {
		t.Errorf("decision arm: %+v %+v, want a pass by outcome with the JSON graders not graded", res, grades)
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
