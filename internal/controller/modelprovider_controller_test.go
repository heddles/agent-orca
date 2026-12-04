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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

// TestModelProviderValidate covers the pure validation branches directly:
// invalid specs are rejected by CRD admission (litellmModel has MinLength=1),
// so these paths cannot be driven through envtest.
func TestModelProviderValidate(t *testing.T) {
	tests := []struct {
		name        string
		spec        agentorcav1alpha1.ModelProviderSpec
		wantReady   bool
		wantMessage string
	}{
		{
			name: "valid provider",
			spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "anthropic/claude-sonnet-4-6",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "creds", Key: "api-key"},
			},
			wantReady:   true,
			wantMessage: "provider anthropic/claude-sonnet-4-6 validated",
		},
		{
			name:        "missing litellmModel",
			spec:        agentorcav1alpha1.ModelProviderSpec{CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "creds", Key: "api-key"}},
			wantMessage: "spec.litellmModel is required",
		},
		{
			name: "litellmModel without provider prefix",
			spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "claude",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "creds", Key: "api-key"},
			},
			wantMessage: `spec.litellmModel "claude" must be in <provider>/<model> format (e.g. anthropic/claude-sonnet-4-6)`,
		},
		{
			name: "missing credentialsRef.name",
			spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "anthropic/claude",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Key: "api-key"},
			},
			wantMessage: "spec.credentialsRef.name is required",
		},
		{
			name: "missing credentialsRef.key",
			spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "anthropic/claude",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "creds"},
			},
			wantMessage: "spec.credentialsRef.key is required",
		},
		{
			name: "valid decisions provider",
			spec: agentorcav1alpha1.ModelProviderSpec{
				Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
				Model:          "jev-latest",
				BaseURL:        "https://api.typesafe.ai/v1/systemone",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
				Capabilities:   []string{agentorcav1alpha1.CapabilityDecision, agentorcav1alpha1.CapabilityText},
			},
			wantReady:   true,
			wantMessage: "decision provider jev-latest validated",
		},
		{
			name: "decisions provider missing baseURL",
			spec: agentorcav1alpha1.ModelProviderSpec{
				Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
				Model:          "jev-latest",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
			},
			wantMessage: "spec.baseURL is required for protocol: decisions",
		},
		{
			name: "decisions provider missing model",
			spec: agentorcav1alpha1.ModelProviderSpec{
				Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
				BaseURL:        "https://api.typesafe.ai/v1/systemone",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
			},
			wantMessage: "spec.model (or spec.litellmModel) is required for protocol: decisions",
		},
		{
			name: "decisions provider invalid baseURL scheme",
			spec: agentorcav1alpha1.ModelProviderSpec{
				Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
				Model:          "jev-latest",
				BaseURL:        "ftp://example.com",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "jev-creds", Key: "api-key"},
			},
			wantMessage: `spec.baseURL "ftp://example.com" must be a valid http or https URL`,
		},
	}

	r := &ModelProviderReconciler{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready, message := r.validate(&agentorcav1alpha1.ModelProvider{Spec: tt.spec})
			if ready != tt.wantReady {
				t.Errorf("ready: got %v, want %v", ready, tt.wantReady)
			}
			if message != tt.wantMessage {
				t.Errorf("message: got %q, want %q", message, tt.wantMessage)
			}
		})
	}
}

func TestDecisionsModelProviderReadinessProbe(t *testing.T) {
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if statusCode != http.StatusOK {
			http.Error(w, "down", statusCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"probe":{"type":"noul","noul":0.95}}}`))
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	mp := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "sys1", Namespace: "default"},
		Spec: agentorcav1alpha1.ModelProviderSpec{
			Protocol:       agentorcav1alpha1.ModelProviderProtocolDecisions,
			Model:          "jev-latest",
			BaseURL:        srv.URL,
			CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "sys1-creds", Key: "api-key"},
			Capabilities:   []string{agentorcav1alpha1.CapabilityDecision, agentorcav1alpha1.CapabilityText},
		},
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sys1-creds", Namespace: "default"},
		Data:       map[string][]byte{"api-key": []byte("test-key")},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(mp).WithObjects(mp, sec).Build()
	r := &ModelProviderReconciler{Client: c, Scheme: scheme}

	// 1. Endpoint healthy -> Ready=true
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "sys1", Namespace: "default"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got agentorcav1alpha1.ModelProvider
	if err := c.Get(context.Background(), types.NamespacedName{Name: "sys1", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Status.Ready {
		t.Fatalf("expected Ready=true, got Ready=false (%s)", got.Status.Message)
	}

	// 2. Endpoint returns 503 -> Ready=false
	statusCode = http.StatusServiceUnavailable
	_, err = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "sys1", Namespace: "default"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "sys1", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Ready {
		t.Fatalf("expected Ready=false when endpoint returns 503")
	}

	// 3. Missing Secret -> Ready=false with CredentialsMissing
	_ = c.Delete(context.Background(), sec)
	statusCode = http.StatusOK
	_, err = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "sys1", Namespace: "default"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "sys1", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Ready || len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Reason != "CredentialsMissing" {
		t.Fatalf("expected CredentialsMissing, got ready=%v conds=%+v", got.Status.Ready, got.Status.Conditions)
	}
}

var _ = Describe("ModelProvider Controller", func() {
	It("publishes validation results to status", func() {
		ctx := context.Background()
		name := fmt.Sprintf("test-modelprovider-%d", time.Now().UnixNano())
		namespacedName := types.NamespacedName{Name: name, Namespace: "default"}

		By("creating a valid ModelProvider")
		mp := &agentorcav1alpha1.ModelProvider{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: agentorcav1alpha1.ModelProviderSpec{
				LiteLLMModel:   "anthropic/claude-sonnet-4-6",
				CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "creds", Key: "api-key"},
			},
		}
		Expect(k8sClient.Create(ctx, mp)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mp) }()

		By("reconciling the ModelProvider")
		reconciler := &ModelProviderReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
		Expect(err).NotTo(HaveOccurred())

		updated := &agentorcav1alpha1.ModelProvider{}
		Expect(k8sClient.Get(ctx, namespacedName, updated)).To(Succeed())
		Expect(updated.Status.Ready).To(BeTrue())
		Expect(updated.Status.Message).To(Equal("provider anthropic/claude-sonnet-4-6 validated"))
		Expect(updated.Status.Conditions).To(HaveLen(1))
		Expect(updated.Status.Conditions[0].Type).To(Equal("Ready"))
		Expect(updated.Status.Conditions[0].Status).To(Equal(metav1.ConditionTrue))
	})
})
