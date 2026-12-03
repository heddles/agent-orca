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

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	decisionapi "github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/dispatch/providerdecider"
)

func TestEvaluateDecisionRoute(t *testing.T) {
	f := func(v float64) *float64 { return &v }

	noulQ := decisionapi.Question{Type: decisionapi.TypeNoul, Instructions: "Unsafe?"}
	noulRules := []agentorcav1alpha1.DecisionRouteRule{
		{Max: "0.03", Output: "allow"},
		{Min: "0.95", Output: "block"},
		{Output: "review"},
	}
	for _, tc := range []struct {
		score float64
		want  string
	}{
		{0.01, "allow"},
		{0.03, "allow"},
		{0.50, "review"},
		{0.95, "block"},
		{0.99, "block"},
	} {
		got, ok, err := evaluateDecisionRoute(noulQ, decisionapi.Answer{Type: decisionapi.TypeNoul, Noul: f(tc.score)}, noulRules)
		if err != nil || !ok || got != tc.want {
			t.Errorf("noul %.2f: got (%q, %v, %v), want %q", tc.score, got, ok, err, tc.want)
		}
	}

	choiceQ := decisionapi.Question{Type: decisionapi.TypeChoice, Criteria: map[string]string{"infra": "servers", "billing": "invoices"}}
	choiceAns := decisionapi.Answer{Type: decisionapi.TypeChoice, Choice: "infra", Confidence: 0.9, Probabilities: map[string]float64{"infra": 0.9, "billing": 0.1}}
	// Empty route defaults to winning choice key.
	if got, ok, err := evaluateDecisionRoute(choiceQ, choiceAns, nil); err != nil || !ok || got != "infra" {
		t.Errorf("choice default: got (%q, %v, %v)", got, ok, err)
	}
	// Choice rule with minProbability threshold.
	choiceRules := []agentorcav1alpha1.DecisionRouteRule{
		{Choice: "infra", MinProbability: "0.95", Output: "page-infra"},
		{Output: "triage"},
	}
	if got, ok, err := evaluateDecisionRoute(choiceQ, choiceAns, choiceRules); err != nil || !ok || got != "triage" {
		t.Errorf("choice below minProbability: got (%q, %v, %v), want triage", got, ok, err)
	}

	scoreQ := decisionapi.Question{Type: decisionapi.TypeScore, Scale: []string{"low", "med", "high"}}
	scoreRules := []agentorcav1alpha1.DecisionRouteRule{
		{Min: "1.5", Output: "sev1"},
		{Output: "sev3"},
	}
	if got, ok, err := evaluateDecisionRoute(scoreQ, decisionapi.Answer{Type: decisionapi.TypeScore, Score: f(1.8)}, scoreRules); err != nil || !ok || got != "sev1" {
		t.Errorf("score 1.8: got (%q, %v, %v), want sev1", got, ok, err)
	}
}

func TestDecisionWorkflowBranchesWithoutAgent(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			_, _ = w.Write([]byte(`{
				"model": "jev-1.14",
				"answers": {"decision": {"type": "noul", "noul": 0.37}},
				"usage": {"input_tokens": 1000, "output_tokens": 0}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14",
			"answers": {"decision": {"type": "choice", "choice": "security", "confidence": 0.93, "probabilities": {"security": 0.93, "support": 0.07}}},
			"usage": {"input_tokens": 500, "output_tokens": 0}
		}`))
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	mp := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "jev", Namespace: "default"},
		Spec: agentorcav1alpha1.ModelProviderSpec{
			Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
			Model:          "jev-latest",
			BaseURL:        srv.URL,
			CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
			Capabilities:   []string{agentorcav1alpha1.CapabilityDecision, agentorcav1alpha1.CapabilityText},
			Constraints:    agentorcav1alpha1.ModelConstraints{CostPerMillionInputTokens: "1.00"},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "jev-creds", Namespace: "default"},
		Data:       map[string][]byte{"api-key": []byte("test-token")},
	}
	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "safety-gate", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Steps: []agentorcav1alpha1.WorkflowStep{
				{
					Name: "gate",
					Type: agentorcav1alpha1.WorkflowStepTypeDecision,
					Decision: &agentorcav1alpha1.DecisionStep{
						ProviderRef: "jev",
						Question:    agentorcav1alpha1.DecisionQuestion{Type: decisionapi.TypeNoul, Instructions: "Is this input unsafe?"},
						Input:       "suspicious payload",
						Route: []agentorcav1alpha1.DecisionRouteRule{
							{Max: "0.03", Output: "allow"},
							{Min: "0.95", Output: "block"},
							{Output: "review"},
						},
					},
				},
				{
					Name:      "allow-branch",
					Type:      agentorcav1alpha1.WorkflowStepTypeAgent,
					AgentRef:  "responder",
					Input:     "respond",
					DependsOn: []string{"gate"},
					Condition: `steps["gate"].output == "allow"`,
				},
				{
					Name:      "review-branch",
					Type:      agentorcav1alpha1.WorkflowStepTypeDecision,
					DependsOn: []string{"gate"},
					Condition: `steps["gate"].output == "review"`,
					Decision: &agentorcav1alpha1.DecisionStep{
						ProviderRef: "jev",
						Question: agentorcav1alpha1.DecisionQuestion{
							Type:         decisionapi.TypeChoice,
							Instructions: "Which team reviews this?",
							Criteria:     map[string]string{"security": "security threats", "support": "normal issues"},
						},
						Input: "gate said {{steps.gate.output}}",
					},
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wf).WithObjects(mp, sec, wf).Build()
	r := &AgentWorkflowReconciler{
		Client:            c,
		Scheme:            scheme,
		DecisionProviders: providerdecider.KubeResolver{Reader: c},
	}

	key := types.NamespacedName{Name: "safety-gate", Namespace: "default"}
	// Reconcile until terminal (2 passes: gate -> branches -> Succeeded).
	for range 4 {
		_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		var cur agentorcav1alpha1.AgentWorkflow
		_ = c.Get(context.Background(), key, &cur)
		if isWorkflowTerminal(cur.Status.Phase) {
			break
		}
	}

	var got agentorcav1alpha1.AgentWorkflow
	if err := c.Get(context.Background(), key, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != agentorcav1alpha1.AgentWorkflowPhaseSucceeded {
		t.Fatalf("workflow phase: got %s, want Succeeded (steps=%+v)", got.Status.Phase, got.Status.Steps)
	}

	// Verify zero AgentRuns were created.
	var runs agentorcav1alpha1.AgentRunList
	if err := c.List(context.Background(), &runs, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 0 {
		t.Fatalf("expected 0 AgentRuns, got %d", len(runs.Items))
	}

	byName := map[string]agentorcav1alpha1.WorkflowStepStatus{}
	for _, ss := range got.Status.Steps {
		byName[ss.Name] = ss
	}
	if byName["gate"].Output != "review" || byName["gate"].Decision == nil || byName["gate"].Decision.Score != "0.37" || byName["gate"].Decision.InputTokens != 1000 {
		t.Errorf("gate step status unexpected: %+v", byName["gate"])
	}
	if byName["allow-branch"].Phase != agentorcav1alpha1.WorkflowStepPhaseSkipped {
		t.Errorf("allow-branch phase: got %s, want Skipped", byName["allow-branch"].Phase)
	}
	if byName["review-branch"].Phase != agentorcav1alpha1.WorkflowStepPhaseSucceeded || byName["review-branch"].Output != "security" {
		t.Errorf("review-branch unexpected: %+v", byName["review-branch"])
	}
	if byName["review-branch"].Decision == nil || byName["review-branch"].Decision.Probabilities["security"] != "0.93" {
		t.Errorf("review-branch decision status unexpected: %+v", byName["review-branch"].Decision)
	}
	// Total spend: 1500 tokens @ $1/1M = $0.001500
	if got.Status.TotalSpendUSD != "0.001500" {
		t.Errorf("totalSpendUSD: got %q, want 0.001500", got.Status.TotalSpendUSD)
	}
}

func TestDecisionStepFailurePolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"decision":{"type":"refusal","reason":"ambiguous input"}}}`))
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name          string
		onStepFailure string
		wantWFPhase   agentorcav1alpha1.AgentWorkflowPhase
		wantStepPhase agentorcav1alpha1.WorkflowStepPhase
	}{
		{"stop on refusal", "", agentorcav1alpha1.AgentWorkflowPhaseFailed, agentorcav1alpha1.WorkflowStepPhaseFailed},
		{"continue on refusal", onStepFailureContinue, agentorcav1alpha1.AgentWorkflowPhaseSucceeded, agentorcav1alpha1.WorkflowStepPhaseSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = agentorcav1alpha1.AddToScheme(scheme)

			mp := &agentorcav1alpha1.ModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "jev", Namespace: "default"},
				Spec: agentorcav1alpha1.ModelProviderSpec{
					Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
					Model:          "jev-latest",
					BaseURL:        srv.URL,
					CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
				},
			}
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "jev-creds", Namespace: "default"},
				Data:       map[string][]byte{"api-key": []byte("tok")},
			}
			wf := &agentorcav1alpha1.AgentWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default"},
				Spec: agentorcav1alpha1.AgentWorkflowSpec{
					OnStepFailure: tc.onStepFailure,
					Steps: []agentorcav1alpha1.WorkflowStep{{
						Name: "gate",
						Type: agentorcav1alpha1.WorkflowStepTypeDecision,
						Decision: &agentorcav1alpha1.DecisionStep{
							ProviderRef: "jev",
							Question:    agentorcav1alpha1.DecisionQuestion{Type: decisionapi.TypeNoul, Instructions: "Unsafe?"},
							Input:       "text",
							Route:       []agentorcav1alpha1.DecisionRouteRule{{Output: "ok"}},
						},
					}},
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wf).WithObjects(mp, sec, wf).Build()
			r := &AgentWorkflowReconciler{Client: c, Scheme: scheme}
			_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "wf", Namespace: "default"}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			var got agentorcav1alpha1.AgentWorkflow
			_ = c.Get(context.Background(), types.NamespacedName{Name: "wf", Namespace: "default"}, &got)
			if got.Status.Phase != tc.wantWFPhase || got.Status.Steps[0].Phase != tc.wantStepPhase {
				t.Fatalf("got wf=%s step=%s (reason=%q), want wf=%s step=%s",
					got.Status.Phase, got.Status.Steps[0].Phase, got.Status.Steps[0].FailureReason, tc.wantWFPhase, tc.wantStepPhase)
			}
			if !strings.Contains(got.Status.Steps[0].FailureReason, "ambiguous input") {
				t.Errorf("expected refusal reason, got %q", got.Status.Steps[0].FailureReason)
			}
		})
	}
}

func TestDecisionStepTemplateValidationAndInstantiation(t *testing.T) {
	tmpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode: agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{
				{Name: "payload", Required: true},
			},
			Steps: []agentorcav1alpha1.WorkflowStep{{
				Name: "gate",
				Type: agentorcav1alpha1.WorkflowStepTypeDecision,
				Decision: &agentorcav1alpha1.DecisionStep{
					ProviderRef: "jev",
					Question:    agentorcav1alpha1.DecisionQuestion{Type: decisionapi.TypeNoul, Instructions: "Unsafe?"},
					Input:       "{{params.payload}}",
					Route:       []agentorcav1alpha1.DecisionRouteRule{{Max: "0.03", Output: "allow"}, {Output: "review"}},
				},
			}},
		},
	}
	if probs := validateTemplate(&tmpl.Spec); len(probs) > 0 {
		t.Fatalf("valid decision template had problems: %v", probs)
	}
	inst := &agentorcav1alpha1.AgentWorkflow{
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{
				Name:       "t",
				Parameters: map[string]string{"payload": "hello world"},
			},
		},
	}
	spec, err := instantiateTemplate(tmpl, inst)
	if err != nil {
		t.Fatalf("instantiateTemplate: %v", err)
	}
	if spec.Steps[0].Decision.Input != "hello world" {
		t.Fatalf("substituted input: got %q, want %q", spec.Steps[0].Decision.Input, "hello world")
	}

	// Parameters are forbidden in providerRef and instructions.
	bad := tmpl.DeepCopy()
	bad.Spec.Steps[0].Decision.ProviderRef = "{{params.payload}}"
	if probs := validateTemplate(&bad.Spec); len(probs) == 0 {
		t.Fatal("expected error for {{params.*}} in decision.providerRef")
	}
}
