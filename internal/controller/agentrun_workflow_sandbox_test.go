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
	"strings"
	"testing"

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/openshell"
)

func externalWorkflowAgentRun(t *testing.T, gw *stubGateway, fresh bool) (*agentorcav1alpha1.AgentRun, *corev1.Secret, *agentorcav1alpha1.Agent, *agentorcav1alpha1.AgentWorkflow) {
	t.Helper()
	name := openshell.WorkflowStepSandboxName("default", "wf", "implement")
	sb, err := gw.Create(context.Background(), name, &osv1.SandboxSpec{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sb.Status.Phase = osv1.SandboxReady
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: "run-1", Namespace: "default",
			Labels: map[string]string{labelWorkflow: "wf", labelWorkflowStep: "implement"},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: "coder", Input: "line one\nline two",
			RestartPolicy:   &agentorcav1alpha1.AgentRunRestartPolicy{MaxRetries: 0},
			WorkflowSandbox: &agentorcav1alpha1.WorkflowSandboxRef{Name: name, ID: sb.ID, Fresh: fresh, ProviderOwner: "run-1"},
		},
		Status: agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseRunning, SandboxName: name},
	}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tok", Namespace: "default"}, Data: map[string][]byte{
		"OPENAI_BASE_URL": []byte("http://router/v1"), "OPENAI_API_KEY": []byte("run-token"),
	}}
	agent := sandboxedWorkflowAgent("coder", "ghcr.io/acme/coder:1.0")
	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Sandbox: &agentorcav1alpha1.WorkflowSandboxSpec{Image: agent.Spec.Runtime.OCIRef, Repo: "acme/widgets"},
			Steps:   []agentorcav1alpha1.WorkflowStep{{Name: "implement", AgentRef: "coder", Input: run.Spec.Input}},
		},
		Status: agentorcav1alpha1.AgentWorkflowStatus{
			Sandbox: &agentorcav1alpha1.WorkflowSandboxStatus{Name: name},
			Steps:   []agentorcav1alpha1.WorkflowStepStatus{{Name: "implement", AgentRunRef: run.Name}},
		},
	}
	if fresh {
		wf.Status.Sandbox.Name = openshell.WorkflowSandboxName("default", "wf")
		wf.Status.Steps[0].Sandbox = &agentorcav1alpha1.WorkflowSandboxStatus{Name: name}
	}
	return run, token, agent, wf
}

func TestEnsureWorkflowAgentJobUsesExistingCheckoutAndRunCredential(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	r, cl := sandboxReconciler(t, gw, run, token, wf)

	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatalf("ensureWorkflowAgentJob: %v", err)
	}
	if len(gw.sandboxes) != 1 {
		t.Fatalf("the AgentRun created another sandbox: %v", gw.sandboxes)
	}
	id := openshell.WorkflowJobName(run.Namespace, run.Name)
	script := jobs.script(run.Spec.WorkflowSandbox.Name, id)
	for _, want := range []string{
		"AGENTORC_RUN_ID='run-1'", "AGENTORC_INPUT='line one\nline two'", "OPENAI_API_KEY='run-token'",
		"OPENAI_BASE_URL='http://router/v1'", "cd '" + workflowCheckoutDir + "'", "exec '/usr/local/bin/coder-agent' '--strict'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("agent job script lacks %q:\n%s", want, script)
		}
	}
	var np networkingv1.NetworkPolicy
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "agentorca-router-run-1-sandbox"}, &np); err != nil {
		t.Fatalf("router ingress: %v", err)
	}
	from := np.Spec.Ingress[0].From[0]
	if from.PodSelector.MatchLabels[openshell.SandboxIDLabel] != run.Spec.WorkflowSandbox.ID {
		t.Errorf("router admits the wrong supervisor: %+v", from.PodSelector.MatchLabels)
	}
}

func TestWorkflowAgentProgressReadsJobAndPreservesSharedSandbox(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	r, cl := sandboxReconciler(t, gw, run, token, wf)
	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatal(err)
	}
	id := openshell.WorkflowJobName(run.Namespace, run.Name)
	jobs.complete(run.Spec.WorkflowSandbox.Name, id, 0, "implementation complete")
	if _, err := r.checkWorkflowAgentProgress(context.Background(), run, agent); err != nil {
		t.Fatalf("checkWorkflowAgentProgress: %v", err)
	}
	got := fetchSandboxRun(t, cl, run)
	if got.Status.Phase != agentorcav1alpha1.AgentRunPhaseSucceeded || got.Status.Output != "implementation complete" {
		t.Errorf("run phase=%q output=%q", got.Status.Phase, got.Status.Output)
	}
	r.deleteRunSandbox(context.Background(), got)
	if _, exists := gw.sandboxes[run.Spec.WorkflowSandbox.Name]; !exists {
		t.Error("an AgentRun deleted the workflow's shared sandbox")
	}
}

func TestWorkflowAgentFailureDoesNotRetrySharedJob(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	r, cl := sandboxReconciler(t, gw, run, token, wf)
	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatal(err)
	}
	id := openshell.WorkflowJobName(run.Namespace, run.Name)
	jobs.complete(run.Spec.WorkflowSandbox.Name, id, 2, "agent boom")
	if _, err := r.checkWorkflowAgentProgress(context.Background(), run, agent); err != nil {
		t.Fatalf("checkWorkflowAgentProgress: %v", err)
	}
	got := fetchSandboxRun(t, cl, run)
	if got.Status.Phase != agentorcav1alpha1.AgentRunPhaseFailed || got.Status.RestartCount != 0 || !strings.Contains(got.Status.LastRestartReason, "code 2") {
		t.Errorf("run phase=%q restarts=%d reason=%q", got.Status.Phase, got.Status.RestartCount, got.Status.LastRestartReason)
	}
}

func TestWorkflowAgentCannotStealAnotherSandbox(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	run.Spec.WorkflowSandbox.Name = "ao-someone-else"
	r, _ := sandboxReconciler(t, gw, run, token, wf)
	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err == nil || !strings.Contains(err.Error(), "does not authorize") {
		t.Fatalf("unlinked sandbox was accepted: %v", err)
	}
	if len(jobs.jobs) != 0 {
		t.Error("an unauthorized AgentRun started a sandbox job")
	}
}

func TestFreshWorkflowSandboxSurvivesUntilLastContinuation(t *testing.T) {
	gw := newStubGateway()
	run, _, _, wf := externalWorkflowAgentRun(t, gw, true)
	r, _ := sandboxReconciler(t, gw, run, wf)
	run.Status.ContinuationRunRef = "run-1-cont-a"
	r.deleteRunSandbox(context.Background(), run)
	name := run.Spec.WorkflowSandbox.Name
	if _, exists := gw.sandboxes[name]; !exists {
		t.Fatal("the original run deleted a fresh sandbox needed by its continuation")
	}
	continuation := run.DeepCopy()
	continuation.Name = run.Status.ContinuationRunRef
	continuation.Status.ContinuationRunRef = ""
	if got, want := openshell.WorkflowJobName(continuation.Namespace, continuation.Name), openshell.WorkflowJobName(run.Namespace, run.Name); got == want {
		t.Errorf("continuation job ID %q must differ from the original", got)
	}
	r.deleteRunSandbox(context.Background(), continuation)
	if _, exists := gw.sandboxes[name]; exists {
		t.Error("the final continuation did not delete its fresh sandbox")
	}
}

func TestRouterPodState(t *testing.T) {
	ready := func(s corev1.ConditionStatus) []corev1.PodCondition {
		return []corev1.PodCondition{{Type: corev1.PodReady, Status: s}}
	}
	cases := map[string]struct {
		status        corev1.PodStatus
		ready, exited bool
	}{
		"up":       {status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready(corev1.ConditionTrue)}, ready: true},
		"starting": {status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready(corev1.ConditionFalse)}},
		"crashed":  {status: corev1.PodStatus{Phase: corev1.PodFailed}, exited: true},
	}
	pods := make([]client.Object, 0, len(cases))
	for name, tc := range cases {
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Status: tc.status})
	}
	r, _ := sandboxReconciler(t, newStubGateway(), pods...)
	for name, tc := range cases {
		got, exited, err := r.routerPodState(context.Background(), "default", name)
		if err != nil || got != tc.ready || exited != tc.exited {
			t.Errorf("routerPodState(%q) = %v, %v, %v; want %v, %v", name, got, exited, err, tc.ready, tc.exited)
		}
	}
	// A pod the cache has not seen yet is waited for.
	if got, exited, err := r.routerPodState(context.Background(), "default", "missing"); got || exited || err != nil {
		t.Errorf("routerPodState(missing) = %v, %v, %v", got, exited, err)
	}
}

func TestEnsureWorkflowAgentJob_WiresHarnessMCPForKnowledgeBase(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	agent.Spec.Runtime.Command = []string{"claude"}
	agent.Spec.Runtime.Args = []string{"-p", "implement"}
	agent.Spec.KnowledgeBases = []string{"docs"}
	r, _ := sandboxReconciler(t, gw, run, token, wf)

	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatalf("ensureWorkflowAgentJob: %v", err)
	}
	script := jobs.script(run.Spec.WorkflowSandbox.Name, openshell.WorkflowJobName(run.Namespace, run.Name))
	wantMCPURL := "AGENTORCA_MCP_URL='http://agentorca-router-run-1.default.svc.cluster.local:8080/mcp'"
	for _, want := range []string{
		wantMCPURL,
		"AGENTORCA_ROUTER_TOKEN='run-token'",
		"--mcp-config",
		"mcp__agentorca__*",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("workflow job script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, openshell.EnvBoardURL) {
		t.Errorf("non-board KB workflow job must not expose %s:\n%s", openshell.EnvBoardURL, script)
	}

	// Structured knowledgeBaseRefs must wire router MCP identically to knowledgeBases.
	jobsRef := newWorkflowJobs()
	gw.execFn = jobsRef.exec
	agent.Spec.KnowledgeBases = nil
	agent.Spec.KnowledgeBaseRefs = []agentorcav1alpha1.KnowledgeBaseRef{{Name: "docs"}}
	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatalf("ensureWorkflowAgentJob (knowledgeBaseRefs): %v", err)
	}
	scriptRef := jobsRef.script(run.Spec.WorkflowSandbox.Name, openshell.WorkflowJobName(run.Namespace, run.Name))
	if !strings.Contains(scriptRef, wantMCPURL) || !strings.Contains(scriptRef, "--mcp-config") {
		t.Errorf("knowledgeBaseRefs workflow job was not wired for router MCP:\n%s", scriptRef)
	}
}

func TestEnsureWorkflowAgentJob_WiresHarnessMCPForHindsightMemory(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec
	run, token, agent, wf := externalWorkflowAgentRun(t, gw, false)
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	agent.Spec.Runtime.Command = []string{"claude"}
	agent.Spec.Runtime.Args = []string{"-p", "implement"}
	agent.Spec.Memory = &agentorcav1alpha1.AgentMemoryConfig{
		Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{Enabled: true},
	}
	r, _ := sandboxReconciler(t, gw, run, token, wf)
	r.HindsightURL = "http://hindsight.default.svc.cluster.local:8888"

	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatalf("ensureWorkflowAgentJob: %v", err)
	}
	script := jobs.script(run.Spec.WorkflowSandbox.Name, openshell.WorkflowJobName(run.Namespace, run.Name))
	if !strings.Contains(script, openshell.EnvMCPURL+"=") || !strings.Contains(script, "--mcp-config") {
		t.Fatalf("hindsight-enabled workflow harness job was not wired for router MCP:\n%s", script)
	}

	// Skipping memory without KnowledgeBases or a board must leave the command unwrapped.
	jobs2 := newWorkflowJobs()
	gw.execFn = jobs2.exec
	run.Annotations = map[string]string{AnnotationSkipMemory: annotationTrue}
	if _, err := r.ensureWorkflowAgentJob(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatalf("ensureWorkflowAgentJob (skip-memory): %v", err)
	}
	script2 := jobs2.script(run.Spec.WorkflowSandbox.Name, openshell.WorkflowJobName(run.Namespace, run.Name))
	if strings.Contains(script2, openshell.EnvMCPURL) || strings.Contains(script2, "--mcp-config") {
		t.Fatalf("skip-memory workflow job without KB/board must not wire MCP:\n%s", script2)
	}
}
