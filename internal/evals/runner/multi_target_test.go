package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/evals/graders"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

type stubEvalDecider struct {
	fn func(ctx context.Context, req decision.Request) (decision.Response, error)
}

func (s stubEvalDecider) Decide(ctx context.Context, req decision.Request) (decision.Response, error) {
	return s.fn(ctx, req)
}

func newMultiTargetScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

func TestRunner_OneArmDecisionModelBenchmark(t *testing.T) {
	mp := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "d1-omni",
			Namespace: ns,
			Labels:    map[string]string{tenancy.LabelTenantID: tenant},
		},
		Spec: agentorcav1alpha1.ModelProviderSpec{
			Protocol: agentorcav1alpha1.ModelProviderProtocolDecisions,
			Model:    "d1-Omni-2B",
		},
	}
	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(mp).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{
		{ID: 1, Input: "benign cron job", Reference: "benign"},
		{ID: 2, Input: "suspicious powershell -enc", Reference: "malicious"},
	}
	store.graders = []postgresql.EvalGrader{
		{
			ID:     1,
			Name:   "verdict-accuracy",
			Kind:   graders.KindJSONField,
			Config: json.RawMessage(`{"path":"verdict","useReference":true,"fallbackPlain":true}`),
		},
	}
	store.add(postgresql.EvalExperiment{
		ID:             10,
		TenantID:       tenant,
		Namespace:      ns,
		DatasetID:      1,
		DatasetVersion: 1,
		Purpose:        postgresql.PurposeCompare,
		Repeats:        1,
		Concurrency:    4,
		TimeoutSeconds: 60,
		BudgetUSD:      5,
		RunBudgetUSD:   1,
		CreatedBy:      user,
		Arms: []postgresql.EvalArm{
			{
				Label:         "d1",
				Kind:          postgresql.EvalArmKindDecisionModel,
				ModelProvider: "d1-omni",
				Question:      &agentorcav1alpha1.DecisionQuestion{Type: "noul", Instructions: "Is this alert malicious?"},
				Route: []agentorcav1alpha1.DecisionRouteRule{
					{Max: "0.50", Output: "benign"},
					{Output: "malicious"},
				},
			},
		},
	})

	r := New(store, kube, Config{
		Decider: stubEvalDecider{fn: func(_ context.Context, req decision.Request) (decision.Response, error) {
			p := 0.1
			if strings.Contains(req.State.Text, "powershell") {
				p = 0.9
			}
			return decision.Response{
				Provider: "d1-omni",
				Model:    "d1-Omni-2B",
				Answers:  map[string]decision.Answer{"q0": {Noul: &p}},
				Usage:    decision.Usage{InputTokens: 100, CostUSD: 0.0005},
			}, nil
		}},
	})

	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	exp := store.exps[10]
	if exp.Status != postgresql.ExperimentComplete {
		t.Fatalf("status = %q, err = %q, want complete", exp.Status, exp.Error)
	}
	if len(store.results[10]) != 2 {
		t.Fatalf("results = %d, want 2", len(store.results[10]))
	}
	for _, res := range store.results[10] {
		if res.Phase != phaseSucceeded || !res.CasePass {
			t.Errorf("unexpected result: %+v", res)
		}
	}
}

func TestRunner_AgentVsWorkflowComparisonAndCancelCleanup(t *testing.T) {
	mp := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec:       agentorcav1alpha1.ModelProviderSpec{},
	}
	sel := &agentorcav1alpha1.ModelSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-sel", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec:       agentorcav1alpha1.ModelSelectorSpec{Providers: []agentorcav1alpha1.ProviderWeight{{Name: "claude", Weight: 100}}},
	}
	agent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "soc-tier2", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec:       agentorcav1alpha1.AgentSpec{ModelSelectorRef: "default-sel", SystemPrompt: "triage"},
	}
	tpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "soc-triage", Namespace: ns, Labels: map[string]string{tenancy.LabelTenantID: tenant}},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode:       agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{{Name: "alert_json", Type: "string", Required: true}},
			Steps:      []agentorcav1alpha1.WorkflowStep{{Name: "screen", Type: agentorcav1alpha1.WorkflowStepTypeDecision}},
		},
	}

	kube := fake.NewClientBuilder().WithScheme(newMultiTargetScheme(t)).WithObjects(mp, sel, agent, tpl).Build()
	store := newFakeStore(t)
	store.cases = []postgresql.EvalCase{
		{ID: 1, Input: `{"alert":"benign"}`, Reference: "benign"},
	}
	store.graders = []postgresql.EvalGrader{
		{
			ID:     1,
			Name:   "verdict",
			Kind:   graders.KindJSONField,
			Config: json.RawMessage(`{"path":"verdict","useReference":true,"fallbackPlain":true}`),
		},
	}
	store.add(postgresql.EvalExperiment{
		ID:             20,
		TenantID:       tenant,
		Namespace:      ns,
		DatasetID:      1,
		DatasetVersion: 1,
		Purpose:        postgresql.PurposeCompare,
		Repeats:        1,
		Concurrency:    4,
		TimeoutSeconds: 60,
		BudgetUSD:      5,
		RunBudgetUSD:   1,
		CreatedBy:      user,
		Arms: []postgresql.EvalArm{
			{Label: "tier2", Kind: postgresql.EvalArmKindAgent, Agent: "soc-tier2"},
			{Label: "cascade", Kind: postgresql.EvalArmKindWorkflow, WorkflowTemplate: "soc-triage"},
		},
	})

	r := New(store, kube, Config{})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Both an AgentRun (tier2) and an AgentWorkflow (cascade) should exist.
	var runs agentorcav1alpha1.AgentRunList
	if err := kube.List(context.Background(), &runs, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	var wfs agentorcav1alpha1.AgentWorkflowList
	if err := kube.List(context.Background(), &wfs, client.InNamespace(ns), client.MatchingLabels{tenancy.LabelEval: tenancy.LabelEvalValue}); err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 1 || len(wfs.Items) != 1 {
		t.Fatalf("created runs=%d workflows=%d, want 1 and 1", len(runs.Items), len(wfs.Items))
	}
	if wfs.Items[0].Spec.FromTemplate == nil || wfs.Items[0].Spec.FromTemplate.Parameters["alert_json"] != `{"alert":"benign"}` {
		t.Fatalf("workflow fromTemplate = %+v", wfs.Items[0].Spec.FromTemplate)
	}

	// Mark both finished and advance to completion.
	runs.Items[0].Status.Phase = agentorcav1alpha1.AgentRunPhaseSucceeded
	runs.Items[0].Status.Output = `{"verdict":"benign"}`
	runs.Items[0].Status.SpendUSD = "0.0200"
	if err := kube.Update(context.Background(), &runs.Items[0]); err != nil {
		t.Fatal(err)
	}
	wfs.Items[0].Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
	wfs.Items[0].Status.TotalSpendUSD = "0.0002"
	wfs.Items[0].Status.Steps = []agentorcav1alpha1.WorkflowStepStatus{
		{Name: "screen", Phase: agentorcav1alpha1.WorkflowStepPhaseSucceeded, Output: "benign"},
	}
	if err := kube.Update(context.Background(), &wfs.Items[0]); err != nil {
		t.Fatal(err)
	}

	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if store.exps[20].Status != postgresql.ExperimentComplete {
		t.Fatalf("status = %q, err = %q, want complete", store.exps[20].Status, store.exps[20].Error)
	}
	for _, res := range store.results[20] {
		if res.Phase != phaseSucceeded || !res.CasePass {
			t.Errorf("arm %q result = %+v, want pass", res.Arm, res)
		}
	}

	// Cancel cleanup: a second experiment with an in-flight eval workflow deletes it on cancel.
	store.add(postgresql.EvalExperiment{
		ID:             21,
		TenantID:       tenant,
		Namespace:      ns,
		DatasetID:      1,
		DatasetVersion: 1,
		Purpose:        postgresql.PurposeCompare,
		Repeats:        1,
		Concurrency:    2,
		TimeoutSeconds: 60,
		BudgetUSD:      5,
		RunBudgetUSD:   1,
		CreatedBy:      user,
		Arms:           []postgresql.EvalArm{{Label: "cascade", Kind: postgresql.EvalArmKindWorkflow, WorkflowTemplate: "soc-triage"}},
	})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("exp 21 tick 1: %v", err)
	}
	store.exps[21].CancelRequested = true
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("exp 21 cancel tick: %v", err)
	}
	if store.exps[21].Status != postgresql.ExperimentCancelled {
		t.Fatalf("exp 21 status = %q, want cancelled", store.exps[21].Status)
	}
	var left agentorcav1alpha1.AgentWorkflowList
	if err := kube.List(context.Background(), &left, client.InNamespace(ns), client.MatchingLabels{tenancy.LabelEvalExperiment: tenancy.ExperimentLabel(21)}); err != nil {
		t.Fatal(err)
	}
	if len(left.Items) != 0 {
		t.Fatalf("in-flight eval workflows left after cancel = %d, want 0", len(left.Items))
	}
}
