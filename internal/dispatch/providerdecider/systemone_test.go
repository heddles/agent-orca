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

package providerdecider

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func TestSystemOneAdapterUnifiedAnswers(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14",
			"answers": {
				"unsafe": {"type": "noul", "noul": 0.97},
				"team": {"type": "choice", "choice": "ops", "confidence": 0.91, "probabilities": {"ops": 0.91, "billing": 0.09}},
				"sev": {"type": "score", "score": 1.85, "confidence": 0.88, "probabilities": [0.05, 0.10, 0.85]}
			},
			"usage": {"input_tokens": 500, "output_tokens": 0}
		}`))
	}))
	defer srv.Close()

	p := ResolvedProvider{
		Name:              "sys1",
		Model:             "jev-latest",
		BaseURL:           srv.URL, // empty path -> appends /v1/systemone
		APIKey:            "secret-token",
		CostPerInputToken: 0.042 / 1e6,
	}
	req := decision.Request{
		State: decision.TextState("prod db is down"),
		Questions: map[string]decision.Question{
			"unsafe": {Type: decision.TypeNoul, Instructions: "Is this unsafe?"},
			"team":   {Type: decision.TypeChoice, Instructions: "Which team?", Criteria: map[string]string{"ops": "infra", "billing": "invoices"}},
			"sev":    {Type: decision.TypeScore, Instructions: "Severity", Scale: []string{"low", "med", "high"}},
		},
	}

	res, err := (ProviderDecider{Provider: p}).Decide(context.Background(), req)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("auth header: got %q", gotAuth)
	}
	if gotPath != DefaultSystemOnePath {
		t.Errorf("path: got %q, want %q", gotPath, DefaultSystemOnePath)
	}
	if gotBody["model"] != "jev-latest" {
		t.Errorf("sent model: got %v", gotBody["model"])
	}
	if res.Model != "jev-1.14" || res.Provider != "sys1" {
		t.Errorf("provider/model: got %s/%s", res.Provider, res.Model)
	}

	noul, ok := res.NoulAnswer("unsafe", req.Questions["unsafe"])
	if !ok || math.Abs(*noul.Noul-0.97) > 1e-9 {
		t.Fatalf("noul answer: %+v, ok=%v", noul, ok)
	}
	ch, ok := res.ChoiceAnswer("team", req.Questions["team"])
	if !ok || ch.Choice != "ops" || ch.Confidence != 0.91 {
		t.Fatalf("choice answer: %+v, ok=%v", ch, ok)
	}
	sc, ok := res.ScoreAnswer("sev", req.Questions["sev"])
	if !ok || *sc.Score != 1.85 || len(sc.ScaleProbabilities) != 3 {
		t.Fatalf("score answer: %+v, ok=%v", sc, ok)
	}
	if res.Usage.InputTokens != 500 || math.Abs(res.Usage.CostUSD-500*(0.042/1e6)) > 1e-12 {
		t.Errorf("usage: %+v", res.Usage)
	}
}

func TestSystemOneAdapterGroupedResponseAndExplicitPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"nouls": {"urgent": {"noul": 0.98}},
			"choices": {"dept": {"choice": "tech", "probabilities": {"tech": 0.96, "sales": 0.04}, "confidence": 0.95}},
			"scores": {"sev": {"score": 1.7, "legend": ["low","med","high"], "probabilities": [0.0, 0.3, 0.7], "confidence": 0.9}},
			"usage": {"prompt_tokens": 120, "cost": 0.001}
		}`))
	}))
	defer srv.Close()

	p := ResolvedProvider{
		Name:    "openrouter-jev",
		Model:   "typesafe/jev-1.14",
		BaseURL: srv.URL + "/api/alpha/decisions",
		APIKey:  "k",
	}
	req := decision.Request{
		State: decision.ObjectState(json.RawMessage(`{"subject":"500 error"}`)),
		Questions: map[string]decision.Question{
			"urgent": {Type: decision.TypeNoul, Instructions: "Urgent?"},
			"dept":   {Type: decision.TypeChoice, Criteria: map[string]string{"tech": "bugs", "sales": "pricing"}},
			"sev":    {Type: decision.TypeScore, Scale: []string{"low", "med", "high"}},
		},
	}

	res, err := (ProviderDecider{Provider: p}).Decide(context.Background(), req)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if gotPath != "/api/alpha/decisions" {
		t.Errorf("path: got %q", gotPath)
	}
	if a, ok := res.NoulAnswer("urgent", req.Questions["urgent"]); !ok || *a.Noul != 0.98 {
		t.Errorf("noul: %+v, ok=%v", a, ok)
	}
	if a, ok := res.ChoiceAnswer("dept", req.Questions["dept"]); !ok || a.Choice != "tech" {
		t.Errorf("choice: %+v, ok=%v", a, ok)
	}
	if a, ok := res.ScoreAnswer("sev", req.Questions["sev"]); !ok || *a.Score != 1.7 {
		t.Errorf("score: %+v, ok=%v", a, ok)
	}
	if res.Usage.InputTokens != 120 || res.Usage.CostUSD != 0.001 {
		t.Errorf("usage: %+v", res.Usage)
	}
}

func TestSystemOneErrorDoesNotLeakBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sensitive user payload leaked", http.StatusBadGateway)
	}))
	defer srv.Close()

	p := ResolvedProvider{Name: "sys1", Model: "jev", BaseURL: srv.URL, APIKey: "k"}
	_, err := (ProviderDecider{Provider: p}).Decide(context.Background(), decision.Request{
		State:     decision.TextState("hi"),
		Questions: map[string]decision.Question{"q": {Type: decision.TypeNoul, Instructions: "Yes?"}},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("error leaked response body: %v", err)
	}
}

func TestProviderDeciderModalityAndBudgetGating(t *testing.T) {
	p := ResolvedProvider{
		Name:              "sys1",
		Model:             "jev",
		BaseURL:           "http://127.0.0.1:1", // must not be called
		Capabilities:      []string{agentorcav1alpha1.CapabilityDecision, agentorcav1alpha1.CapabilityText},
		CostPerInputToken: 1.0,
	}

	// Undeclared image part is rejected before any HTTP call.
	_, err := (ProviderDecider{Provider: p}).Decide(context.Background(), decision.Request{
		State: decision.PartsState(decision.Part{
			Type:  string(decision.ModalityImage),
			Media: &decision.MediaPart{URL: "https://example.com/a.png"},
		}),
		Questions: map[string]decision.Question{"q": {Type: decision.TypeNoul, Instructions: "NSFW?"}},
	})
	if !errors.Is(err, decision.ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for undeclared image, got %v", err)
	}

	// Even if provider declares image, SystemOneAdapter v1 rejects it until implemented.
	pWithImage := p
	pWithImage.Capabilities = append(pWithImage.Capabilities, agentorcav1alpha1.CapabilityImage)
	_, err = (ProviderDecider{Provider: pWithImage}).Decide(context.Background(), decision.Request{
		State: decision.PartsState(decision.Part{
			Type:  string(decision.ModalityImage),
			Media: &decision.MediaPart{URL: "https://example.com/a.png"},
		}),
		Questions: map[string]decision.Question{"q": {Type: decision.TypeNoul, Instructions: "NSFW?"}},
	})
	if !errors.Is(err, decision.ErrUnsupportedModality) {
		t.Fatalf("expected ErrUnsupportedModality for unimplemented image adapter, got %v", err)
	}

	// Budget guard blocks call before HTTP.
	_, err = (ProviderDecider{
		Provider: p,
		Guard:    func(float64) bool { return false },
	}).Decide(context.Background(), decision.Request{
		State:     decision.TextState("hello"),
		Questions: map[string]decision.Question{"q": {Type: decision.TypeNoul, Instructions: "Yes?"}},
	})
	if !errors.Is(err, ErrNoBudget) {
		t.Fatalf("expected ErrNoBudget, got %v", err)
	}
}

func TestSystemOneProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"probe":{"type":"noul","noul":0.99}}}`))
	}))
	defer srv.Close()

	adapter := SystemOneAdapter{}
	if err := adapter.Probe(context.Background(), ResolvedProvider{Name: "p", Model: "jev", BaseURL: srv.URL}); err != nil {
		t.Fatalf("default probe failed: %v", err)
	}
	if err := adapter.Probe(context.Background(), ResolvedProvider{Name: "p", Model: "jev", BaseURL: srv.URL, HealthPath: "/healthz"}); err != nil {
		t.Fatalf("healthPath probe failed: %v", err)
	}
}

func TestKubeResolver(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	owner := tenancy.Caller{TenantID: "tnt_1", Namespaces: []string{"team-a"}}
	other := tenancy.Caller{TenantID: "tnt_2", Namespaces: []string{"team-a"}}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&agentorcav1alpha1.ModelProvider{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "jev",
				Namespace: "team-a",
				Labels:    map[string]string{tenancy.LabelTenantID: "tnt_1"},
			},
			Spec: agentorcav1alpha1.ModelProviderSpec{
				Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
				Model:          "jev-latest",
				BaseURL:        "https://api.typesafe.ai/v1/systemone",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-key", Key: "api-key"},
				Capabilities:   []string{agentorcav1alpha1.CapabilityDecision, agentorcav1alpha1.CapabilityText},
				Constraints:    agentorcav1alpha1.ModelConstraints{CostPerMillionInputTokens: "0.042"},
			},
		},
		&agentorcav1alpha1.ModelProvider{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "claude",
				Namespace: "team-a",
				Labels:    map[string]string{tenancy.LabelTenantID: "tnt_1"},
			},
			Spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "anthropic/claude-sonnet-4-6",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-key", Key: "api-key"},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "jev-key", Namespace: "team-a"},
			Data:       map[string][]byte{"api-key": []byte("tok-123")},
		},
	).Build()

	r := KubeResolver{Reader: c}
	got, err := r.Resolve(context.Background(), owner, "team-a", "jev")
	if err != nil {
		t.Fatalf("Resolve jev: %v", err)
	}
	if got.APIKey != "tok-123" || got.Model != "jev-latest" || got.WireFormat != agentorcav1alpha1.WireFormatSystemOne {
		t.Fatalf("unexpected resolved provider: %+v", got)
	}

	// Rejects chat protocol provider.
	if _, err := r.Resolve(context.Background(), owner, "team-a", "claude"); !errors.Is(err, ErrProvider) {
		t.Fatalf("expected ErrProvider for chat provider, got %v", err)
	}

	// Rejects another tenant.
	if _, err := r.Resolve(context.Background(), other, "team-a", "jev"); !errors.Is(err, ErrProvider) {
		t.Fatalf("expected ErrProvider for other tenant, got %v", err)
	}
}

func TestSystemOneAdapterMLXVLMResponseFormat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "/Users/Shared/mlx-cluster/models/d1-Omni-2B-MLX-8bit",
			"answers": {
				"malicious": {"type": "bool", "value": true, "probability": 0.9208},
				"team": {"type": "choice", "value": "ops", "probabilities": {"ops": 0.9661, "billing": 0.0339}, "metadata": {"confidence": 0.9661}},
				"sev": {"type": "score", "value": 1.8721, "probabilities": {"0": 0.0254, "1": 0.0771, "2": 0.8975}, "metadata": {"confidence": 0.8975}}
			},
			"usage": {"input_tokens": 182, "output_tokens": 0}
		}`))
	}))
	defer srv.Close()

	p := ResolvedProvider{Name: "d1", Model: "/Users/Shared/mlx-cluster/models/d1-Omni-2B-MLX-8bit", BaseURL: srv.URL + "/v1/decisions"}
	req := decision.Request{
		State: decision.TextState("encoded powershell"),
		Questions: map[string]decision.Question{
			"malicious": {Type: decision.TypeNoul, Instructions: "Is this alert malicious?"},
			"team":      {Type: decision.TypeChoice, Criteria: map[string]string{"ops": "infra", "billing": "invoices"}},
			"sev":       {Type: decision.TypeScore, Scale: []string{"low", "med", "high"}},
		},
	}
	res, err := (ProviderDecider{Provider: p}).Decide(context.Background(), req)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if a, ok := res.NoulAnswer("malicious", req.Questions["malicious"]); !ok || math.Abs(*a.Noul-0.9208) > 1e-6 {
		t.Fatalf("noul: %+v, ok=%v", a, ok)
	}
	if a, ok := res.ChoiceAnswer("team", req.Questions["team"]); !ok || a.Choice != "ops" || math.Abs(a.Confidence-0.9661) > 1e-6 {
		t.Fatalf("choice: %+v, ok=%v", a, ok)
	}
	if a, ok := res.ScoreAnswer("sev", req.Questions["sev"]); !ok || math.Abs(*a.Score-1.8721) > 1e-6 || len(a.ScaleProbabilities) != 3 {
		t.Fatalf("score: %+v, ok=%v", a, ok)
	}
}
