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

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func newTestSchemeForExec(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme corev1: %v", err)
	}
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme v1alpha1: %v", err)
	}
	return scheme
}

func TestPhase1_100ChatTurnsCreateZeroAgentRunCRDs(t *testing.T) {
	scheme := newTestSchemeForExec(t)
	deploy := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "chat-bot",
			Namespace: "default",
		},
		Spec: agentorcav1alpha1.AgentDeploymentSpec{
			AgentRef: "assistant",
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).Build()
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)

	ui := NewUIServer(nil, fakeClient, false, nil, false, nil, nil, nil).WithExecutionStore(execStore)
	handler := ui.Handler()

	const sessionID = "sess-100-turns"
	var lastRunID string
	for i := 0; i < 100; i++ {
		body := fmt.Sprintf(`{"input":"turn %d","sessionId":%q}`, i, sessionID)
		req := httptest.NewRequest(http.MethodPost, "/api/deployments/default/chat-bot/execute", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("turn %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		var resp struct {
			RunName   string `json:"runName"`
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("turn %d decode: %v", i, err)
		}
		if resp.RunName == "" || resp.SessionID != sessionID {
			t.Fatalf("turn %d unexpected response: %+v", i, resp)
		}
		lastRunID = resp.RunName
	}

	// Acceptance criterion: 100 consecutive chat turns create 0 AgentRun CRDs in etcd.
	var crdRuns agentorcav1alpha1.AgentRunList
	if err := fakeClient.List(context.Background(), &crdRuns); err != nil {
		t.Fatalf("listing AgentRuns: %v", err)
	}
	if len(crdRuns.Items) != 0 {
		t.Fatalf("expected 0 AgentRun CRDs in etcd, got %d", len(crdRuns.Items))
	}

	// All 100 runs are recorded in ExecutionStore under the session.
	pctx := postgresql.WithPlatform(context.Background())
	list, err := execStore.ListRuns(pctx, execution.RunFilter{
		Namespace:      "default",
		DeploymentName: "chat-bot",
		SessionID:      sessionID,
		Limit:          200,
	})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(list.Items) != 100 {
		t.Fatalf("expected 100 execution runs, got %d", len(list.Items))
	}
	sess, err := execStore.GetSession(pctx, sessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.ActiveRunID != lastRunID {
		t.Fatalf("session ActiveRunID = %q, want %q", sess.ActiveRunID, lastRunID)
	}
}

func TestPhase1_DeploymentStreamAndInternalAPICallbacks(t *testing.T) {
	scheme := newTestSchemeForExec(t)
	deploy := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "chat-bot",
			Namespace: "default",
		},
		Spec: agentorcav1alpha1.AgentDeploymentSpec{
			AgentRef: "assistant",
		},
	}
	warmPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "chat-bot-warm-0",
			Namespace: "default",
			Labels: map[string]string{
				labelWarmPool:   "chat-bot",
				labelWarmStatus: warmStatusClaimed,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy, warmPod).Build()
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)

	ui := NewUIServer(nil, fakeClient, false, nil, false, nil, nil, nil).WithExecutionStore(execStore)
	internalSrv := New(nil, fakeClient).WithExecutionStore(execStore)

	// 1. Start a chat turn via UI API (creates Postgres run, 0 CRDs).
	req := httptest.NewRequest(http.MethodPost, "/api/deployments/default/chat-bot/execute",
		strings.NewReader(`{"input":"hello","sessionId":"sess-stream-1"}`))
	rec := httptest.NewRecorder()
	ui.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("execute status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var execResp struct {
		RunName string `json:"runName"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &execResp)
	runID := execResp.RunName

	// Mark the warm pod as claimed by this run to verify release on completion.
	patch := client.MergeFrom(warmPod.DeepCopy())
	warmPod.Labels["agentorca.io/run"] = runID
	if err := fakeClient.Patch(context.Background(), warmPod, patch); err != nil {
		t.Fatalf("patching warm pod: %v", err)
	}

	// 2. Simulate model-router calling Internal API /done (fallback to ExecutionStore).
	doneReq := httptest.NewRequest(http.MethodPost, "/agentrun/default/"+runID+"/done",
		bytes.NewReader([]byte(`{"output":"hello from postgres run"}`)))
	doneRec := httptest.NewRecorder()
	internalSrv.doneAgentRun(doneRec, doneReq, "default", runID)
	if doneRec.Code != http.StatusNoContent {
		t.Fatalf("doneAgentRun status = %d, body = %s", doneRec.Code, doneRec.Body.String())
	}

	// Verify warm pod was released back to idle.
	var updatedPod corev1.Pod
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "chat-bot-warm-0"}, &updatedPod); err != nil {
		t.Fatalf("getting warm pod: %v", err)
	}
	if updatedPod.Labels[labelWarmStatus] != warmStatusIdle {
		t.Fatalf("warm pod status = %q, want %q", updatedPod.Labels[labelWarmStatus], warmStatusIdle)
	}
	if _, stillSet := updatedPod.Labels["agentorca.io/run"]; stillSet {
		t.Fatalf("expected agentorca.io/run label to be removed on release")
	}

	// 3. Simulate model-router/caller calling Internal API GET /agentrun/{ns}/{runID}.
	getReq := httptest.NewRequest(http.MethodGet, "/agentrun/default/"+runID, nil)
	getRec := httptest.NewRecorder()
	internalSrv.getAgentRun(getRec, getReq, "default", runID)
	if getRec.Code != http.StatusOK {
		t.Fatalf("getAgentRun status = %d, body = %s", getRec.Code, getRec.Body.String())
	}
	var fetched agentorcav1alpha1.AgentRun
	if err := json.Unmarshal(getRec.Body.Bytes(), &fetched); err != nil {
		t.Fatalf("decode getAgentRun: %v", err)
	}
	if fetched.Status.Phase != agentorcav1alpha1.AgentRunPhaseSucceeded || fetched.Status.Output != "hello from postgres run" {
		t.Fatalf("unexpected fetched run: phase=%q output=%q", fetched.Status.Phase, fetched.Status.Output)
	}

	// 4. Stream via GET /api/deployments/default/chat-bot/stream?sessionId=sess-stream-1
	streamReq := httptest.NewRequest(http.MethodGet, "/api/deployments/default/chat-bot/stream?sessionId=sess-stream-1", nil)
	streamRec := httptest.NewRecorder()
	ui.Handler().ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("deployment stream status = %d, body = %s", streamRec.Code, streamRec.Body.String())
	}
	sseBody := streamRec.Body.String()
	if strings.Contains(sseBody, "placeholder") {
		t.Fatalf("deployment stream still returned placeholder: %s", sseBody)
	}
	if !strings.Contains(sseBody, `"type":"finalOutput"`) || !strings.Contains(sseBody, "hello from postgres run") {
		t.Fatalf("expected finalOutput SSE event, got: %s", sseBody)
	}
}

func TestPhase1_TenantScopedChatIsolation(t *testing.T) {
	scheme := newTestSchemeForExec(t)
	const tenantA = "tnt_01960000-0000-7000-8000-0000000000a1"
	const tenantB = "tnt_01960000-0000-7000-8000-0000000000b2"
	deploy := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "chat-bot",
			Namespace: "ns-a",
			Labels:    map[string]string{tenancy.LabelTenantID: tenantA},
		},
		Spec: agentorcav1alpha1.AgentDeploymentSpec{AgentRef: "assistant"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).Build()
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)
	ui := NewUIServer(nil, fakeClient, false, nil, false, nil, nil, nil).WithExecutionStore(execStore)

	ctxA := contextWithTenant(context.Background(), &TenantIdentity{
		TenantID:   tenantA,
		Namespace:  "ns-a",
		Namespaces: []string{"ns-a"},
		Roles:      []string{string(tenancy.RoleRunner)},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/deployments/ns-a/chat-bot/execute",
		strings.NewReader(`{"input":"secret","sessionId":"sess-a"}`)).WithContext(ctxA)
	rec := httptest.NewRecorder()
	ui.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tenant A execute status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		RunName string `json:"runName"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)

	// Tenant B cannot read Tenant A's run from ExecutionStore.
	if _, err := execStore.GetRun(postgresql.WithTenant(context.Background(), tenantB), resp.RunName); err != execution.ErrNotFound {
		t.Fatalf("tenant B GetRun err = %v, want ErrNotFound", err)
	}
}
