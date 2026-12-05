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

package security

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

func TestCheckAllowedHost(t *testing.T) {
	allowed := []string{"api.github.com:443", "*.pypi.org", "registry.npmjs.org"}
	tests := []struct {
		target string
		want   bool
	}{
		{"api.github.com:443", true},
		{"api.github.com:80", false},
		{"api.github.com", false}, // port required when entry specifies port
		{"files.pypi.org:443", true},
		{"pypi.org:443", false}, // wildcard requires subdomain
		{"registry.npmjs.org:443", true},
		{"evil.com:443", false},
		{"169.254.169.254:80", false},
	}
	for _, tc := range tests {
		if got := CheckAllowedHost(tc.target, allowed); got != tc.want {
			t.Errorf("CheckAllowedHost(%q) = %v, want %v", tc.target, got, tc.want)
		}
	}
	if CheckAllowedHost("api.github.com:443", nil) {
		t.Fatal("empty allowlist must deny by default")
	}
}

func TestStrictEgressNetworkPolicies(t *testing.T) {
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-strict", Namespace: "ns-a"},
	}

	// Combined pod in strict mode: NO direct port-443 or port-6443 rules.
	strictNP := BuildNetworkPolicy(run, "ns-a", nil, true, "", "agent-orca-system", WithStrictEgress(true))
	for _, rule := range strictNP.Spec.Egress {
		for _, p := range rule.Ports {
			if p.Port != nil && (p.Port.IntVal == 443 || p.Port.IntVal == 6443) {
				t.Fatalf("strict BuildNetworkPolicy must not allow direct port %d egress", p.Port.IntVal)
			}
		}
	}

	// Router-only pod in strict mode: 443/6443 must explicitly exclude 169.254.169.254/32.
	routerNP := BuildRouterPodNetworkPolicy(run, "ns-a", nil, true, "", "agent-orca-system", WithStrictEgress(true))
	saw443NoMeta := false
	for _, rule := range routerNP.Spec.Egress {
		for _, p := range rule.Ports {
			if p.Port != nil && p.Port.IntVal == 443 {
				if len(rule.To) == 0 || rule.To[0].IPBlock == nil || !slices.Contains(rule.To[0].IPBlock.Except, CloudMetadataCIDR) {
					t.Fatalf("strict router 443 rule must exclude %s, got %+v", CloudMetadataCIDR, rule.To)
				}
				saw443NoMeta = true
			}
		}
	}
	if !saw443NoMeta {
		t.Fatal("expected strict router NetworkPolicy to include 443 rule excluding cloud metadata CIDR")
	}
}

func TestEnforcePodSecurity_DisablesAutomountAndKeepsSATokenOffAgent(t *testing.T) {
	restartAlways := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "run-pod", Namespace: "ns-a"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "model-router", RestartPolicy: &restartAlways},
			},
			Containers: []corev1.Container{
				{Name: "agent"},
			},
		},
	}

	EnforcePodSecurity(pod, nil)

	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("expected AutomountServiceAccountToken=false, got %v", pod.Spec.AutomountServiceAccountToken)
	}
	for _, vm := range pod.Spec.Containers[0].VolumeMounts {
		if vm.Name == saTokenVolumeName {
			t.Fatalf("agent container must not mount projected SA token %q", saTokenVolumeName)
		}
	}
	hasRouterToken := false
	for _, vm := range pod.Spec.InitContainers[0].VolumeMounts {
		if vm.Name == saTokenVolumeName {
			hasRouterToken = true
		}
	}
	if !hasRouterToken {
		t.Fatalf("model-router sidecar must still mount projected SA token %q", saTokenVolumeName)
	}
}
