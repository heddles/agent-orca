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

package webhook

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/security"
)

func TestAgentValidator_RequireSandboxEnforcement(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = agentorcav1alpha1.AddToScheme(scheme)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "tenant-strict",
			Labels: map[string]string{security.LabelEnableSandboxes: "true"},
		},
	}
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "strict-co", Namespace: "agent-orca-system"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			AllowedNamespaces: []string{"tenant-strict"},
			RequireSandbox:    true,
		},
	}
	sc := &agentorcav1alpha1.SandboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: "restricted-dev"},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, tc, sc).Build()
	v := &AgentValidator{Client: c}

	// 1. Unsandboxed Agent must be rejected.
	unsandboxed := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "unsafe-bot", Namespace: "tenant-strict"},
		Spec: agentorcav1alpha1.AgentSpec{
			ModelSelectorRef: "default-selector",
			Runtime: agentorcav1alpha1.AgentRuntime{
				OCIRef: "ghcr.io/heddles/agent:latest",
			},
		},
	}
	err := v.validate(context.Background(), unsandboxed)
	if err == nil || !strings.Contains(err.Error(), "requireSandbox=true") {
		t.Fatalf("expected requireSandbox rejection, got err=%v", err)
	}

	// 2. Sandboxed Agent with SandboxClass must be allowed.
	sandboxed := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "safe-bot", Namespace: "tenant-strict"},
		Spec: agentorcav1alpha1.AgentSpec{
			ModelSelectorRef:   "default-selector",
			GuardrailPolicyRef: "strict-guard",
			NetworkIsolation:   &agentorcav1alpha1.NetworkIsolationSpec{SplitPod: true},
			Runtime: agentorcav1alpha1.AgentRuntime{
				OCIRef:  "ghcr.io/heddles/agent:latest",
				Command: []string{"/app/agent"},
				Sandbox: &agentorcav1alpha1.SandboxSpec{
					ClassRef: "restricted-dev",
				},
			},
		},
	}
	if err := v.validate(context.Background(), sandboxed); err != nil {
		t.Fatalf("expected sandboxed agent to pass validation, got err=%v", err)
	}
}
