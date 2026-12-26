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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/memory"
	"github.com/heddles/agent-orca/internal/runoutput"
	"github.com/heddles/agent-orca/internal/state"
	"github.com/heddles/agent-orca/internal/tenancy"
)

type capturedHindsightRetain struct {
	Path       string
	AuthHeader string
	Items      []struct {
		Content    string            `json:"content"`
		Context    string            `json:"context"`
		DocumentID string            `json:"document_id"`
		Metadata   map[string]string `json:"metadata"`
		Tags       []string          `json:"tags"`
	} `json:"items"`
}

func startStubHindsightServer(t *testing.T, failRetain bool) (*httptest.Server, *sync.Mutex, *[]string, *[]capturedHindsightRetain) {
	t.Helper()
	var mu sync.Mutex
	var bankPaths []string
	var retains []capturedHindsightRetain

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/banks/"):
			mu.Lock()
			bankPaths = append(bankPaths, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"bank_id":"ok","name":"ok","disposition":{"skepticism":3,"literalism":3,"empathy":3},"mission":""}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/memories"):
			if failRetain {
				http.Error(w, `{"detail":"hindsight unavailable"}`, http.StatusInternalServerError)
				return
			}
			var capReq capturedHindsightRetain
			if err := json.NewDecoder(r.Body).Decode(&capReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			capReq.Path = r.URL.Path
			capReq.AuthHeader = r.Header.Get("Authorization")
			mu.Lock()
			retains = append(retains, capReq)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true,"bank_id":"ok","items_count":1,"async":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &mu, &bankPaths, &retains
}

type hindsightTestStore struct {
	testStore
	traces map[string][]state.TraceEntry
}

func (s hindsightTestStore) ReadTraceEvents(_ context.Context, key string) ([]state.TraceEntry, error) {
	return s.traces[key], nil
}

func TestTerminalMemoryDigest_SucceededRunAndIdempotent(t *testing.T) {
	srv, mu, bankPaths, retains := startStubHindsightServer(t, false)
	scheme := warmReuseScheme(t)

	agent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "researcher", Namespace: "team-a"},
		Spec: agentorcav1alpha1.AgentSpec{
			Memory: &agentorcav1alpha1.AgentMemoryConfig{
				Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{
					Enabled: true,
				},
			},
		},
	}

	started := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	completed := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-42",
			Namespace: "team-a",
			Labels: map[string]string{
				tenancy.LabelTenantID:     "tnt-1",
				"agentorca.io/deployment": "researcher-dep",
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: "researcher",
			Input:    "Summarize cluster alerts",
		},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:          agentorcav1alpha1.AgentRunPhaseSucceeded,
			StartTime:      &started,
			CompletionTime: &completed,
			SpendUSD:       "0.0250",
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(agent, run).Build()

	st := hindsightTestStore{
		testStore: testStore{kv: map[string][]byte{
			runoutput.Scope + "/team-a/run-42": []byte("Cluster has 0 firing alerts."),
		}},
		traces: map[string][]state.TraceEntry{
			"tokens:team-a:run-42": {
				{ID: 1, Event: json.RawMessage(`{"type":"toolCall","name":"kubectl_get"}`)},
			},
		},
	}

	rec := &AgentRunReconciler{
		Client:          cl,
		Scheme:          scheme,
		StateStore:      st,
		HindsightURL:    srv.URL,
		HindsightAPIKey: "op-secret",
		Recorder:        record.NewFakeRecorder(8),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "run-42", Namespace: "team-a"}}
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first Reconcile err = %v", err)
	}
	// Second reconcile must be a no-op because MemoryRetained is already set.
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second Reconcile err = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*bankPaths) != 1 {
		t.Fatalf("bank ensures = %d, want 1", len(*bankPaths))
	}
	if len(*retains) != 1 {
		t.Fatalf("retains = %d, want 1 (idempotent)", len(*retains))
	}
	got := (*retains)[0]
	if !strings.Contains(got.Path, "/tnt-1--team-a--researcher/memories") {
		t.Fatalf("retain path = %q, want tenant-scoped bank", got.Path)
	}
	if got.AuthHeader != "Bearer op-secret" {
		t.Fatalf("Authorization = %q, want Bearer op-secret", got.AuthHeader)
	}
	if len(got.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(got.Items))
	}
	item := got.Items[0]
	if item.DocumentID != "run:run-42:terminal" {
		t.Fatalf("document_id = %q, want run:run-42:terminal", item.DocumentID)
	}
	for _, want := range []string{
		"run: run-42",
		"phase: Succeeded",
		"trust_tier: trusted",
		"Summarize cluster alerts",
		"kubectl_get",
		"Cluster has 0 firing alerts.",
	} {
		if !strings.Contains(item.Content, want) {
			t.Errorf("terminal digest missing %q:\n%s", want, item.Content)
		}
	}
	if item.Metadata["boundary"] != memory.BoundaryTerminal ||
		item.Metadata["phase"] != string(agentorcav1alpha1.AgentRunPhaseSucceeded) ||
		item.Metadata["trust_tier"] != memory.TrustTierTrusted ||
		item.Metadata["tenant_id"] != "tnt-1" {
		t.Fatalf("unexpected provenance metadata: %#v", item.Metadata)
	}

	var updated agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), req.NamespacedName, &updated); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, conditionMemoryRetained)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonMemoryRetained {
		t.Fatalf("MemoryRetained condition = %+v, want True/%s", cond, reasonMemoryRetained)
	}
}

func TestTerminalMemoryDigest_FailedRunIncludesDiagnostics(t *testing.T) {
	srv, mu, _, retains := startStubHindsightServer(t, false)
	scheme := warmReuseScheme(t)

	agent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "fixer", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Memory: &agentorcav1alpha1.AgentMemoryConfig{
				Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{Enabled: true},
			},
		},
	}
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-fail-1",
			Namespace: "default",
			Labels:    map[string]string{"agentorca.io/inbound-channel": "slack-ext"},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "fixer", Input: "Investigate crash"},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:         agentorcav1alpha1.AgentRunPhaseFailed,
			FailureReason: "safeguard tripped",
			LoopDetected:  &agentorcav1alpha1.LoopDetectedInfo{Reason: "repeated tool call", ToolName: "shell", TripCount: 15},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(agent, run).Build()

	rec := &AgentRunReconciler{
		Client:       cl,
		Scheme:       scheme,
		HindsightURL: srv.URL,
	}
	rec.ensureTerminalMemoryDigest(context.Background(), run)

	mu.Lock()
	defer mu.Unlock()
	if len(*retains) != 1 {
		t.Fatalf("retains = %d, want 1", len(*retains))
	}
	if !strings.Contains((*retains)[0].Path, "/banks/default--fixer--untrusted/memories") {
		t.Fatalf("untrusted retain Path = %q, want /banks/default--fixer--untrusted/memories", (*retains)[0].Path)
	}
	item := (*retains)[0].Items[0]
	if item.Metadata["trust_tier"] != memory.TrustTierUntrusted {
		t.Fatalf("trust_tier = %q, want untrusted", item.Metadata["trust_tier"])
	}
	for _, want := range []string{"phase: Failed", "reason: safeguard tripped", "loop_detected: repeated tool call (tool=shell, trips=15)"} {
		if !strings.Contains(item.Content, want) {
			t.Errorf("failed digest missing %q:\n%s", want, item.Content)
		}
	}
}

func TestTerminalMemoryDigest_OptInAndSkipGuards(t *testing.T) {
	srv, mu, _, retains := startStubHindsightServer(t, false)
	scheme := warmReuseScheme(t)

	optOutAgent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"},
	}
	optInAgent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "mem", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Memory: &agentorcav1alpha1.AgentMemoryConfig{
				Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{Enabled: true},
			},
		},
	}

	runs := []*agentorcav1alpha1.AgentRun{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "no-hindsight", Namespace: "default"},
			Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: "plain", Input: "hi"},
			Status:     agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseSucceeded},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "skip-annotated",
				Namespace:   "default",
				Annotations: map[string]string{AnnotationSkipMemory: annotationTrue},
			},
			Spec:   agentorcav1alpha1.AgentRunSpec{AgentRef: "mem", Input: "hi"},
			Status: agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseSucceeded},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "handed-off", Namespace: "default"},
			Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: "mem", Input: "hi"},
			Status:     agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseHandedOff},
		},
	}

	objs := make([]client.Object, 0, 2+len(runs))
	objs = append(objs, optOutAgent, optInAgent)
	for _, r := range runs {
		objs = append(objs, r)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(objs...).Build()

	rec := &AgentRunReconciler{
		Client:       cl,
		Scheme:       scheme,
		HindsightURL: srv.URL,
	}
	for _, run := range runs {
		rec.ensureTerminalMemoryDigest(context.Background(), run)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*retains) != 0 {
		t.Fatalf("expected 0 retains for opted-out/skipped/handed-off runs, got %d", len(*retains))
	}
}

func TestTerminalMemoryDigest_FailureIsAdvisoryAndRecorded(t *testing.T) {
	srv, _, _, _ := startStubHindsightServer(t, true)
	scheme := warmReuseScheme(t)

	agent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "mem", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Memory: &agentorcav1alpha1.AgentMemoryConfig{
				Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{Enabled: true},
			},
		},
	}
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-err", Namespace: "default"},
		Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: "mem", Input: "task"},
		Status:     agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseSucceeded},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(agent, run).Build()

	recorder := record.NewFakeRecorder(8)
	rec := &AgentRunReconciler{
		Client:       cl,
		Scheme:       scheme,
		HindsightURL: srv.URL,
		Recorder:     recorder,
	}

	beforeErrs := testutil.ToFloat64(operatorHindsightErrors.WithLabelValues(memory.OpRetain, memory.BoundaryTerminal, memory.OutcomeError))

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "run-err", Namespace: "default"}}
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("advisory hindsight failure must not fail reconcile: %v", err)
	}

	afterErrs := testutil.ToFloat64(operatorHindsightErrors.WithLabelValues(memory.OpRetain, memory.BoundaryTerminal, memory.OutcomeError))
	if afterErrs != beforeErrs+1 {
		t.Fatalf("operatorHindsightErrors delta = %v, want 1", afterErrs-beforeErrs)
	}

	var updated agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), req.NamespacedName, &updated); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, conditionMemoryRetained)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonMemoryRetainFailed {
		t.Fatalf("MemoryRetained condition = %+v, want False/%s", cond, reasonMemoryRetainFailed)
	}

	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "HindsightDigestFailed") {
			t.Fatalf("unexpected event: %s", ev)
		}
	default:
		t.Fatal("expected HindsightDigestFailed warning event")
	}
}

func TestRunTrustTier(t *testing.T) {
	tests := []struct {
		name string
		run  *agentorcav1alpha1.AgentRun
		want string
	}{
		{
			name: "explicit annotation wins",
			run: &agentorcav1alpha1.AgentRun{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{AnnotationTrustTier: "untrusted"},
					Labels:      map[string]string{"agentorca.io/workflow": "wf"},
				},
			},
			want: memory.TrustTierUntrusted,
		},
		{
			name: "inbound channel is untrusted",
			run: &agentorcav1alpha1.AgentRun{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"agentorca.io/inbound-channel": "email"}},
			},
			want: memory.TrustTierUntrusted,
		},
		{
			name: "board run is trusted",
			run: &agentorcav1alpha1.AgentRun{
				Spec: agentorcav1alpha1.AgentRunSpec{Board: &agentorcav1alpha1.AgentRunBoardRef{BoardID: "brd-1"}},
			},
			want: memory.TrustTierTrusted,
		},
		{
			name: "plain one-shot defaults to standard",
			run:  &agentorcav1alpha1.AgentRun{},
			want: memory.TrustTierStandard,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runTrustTier(tt.run); got != tt.want {
				t.Fatalf("runTrustTier() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunRepo(t *testing.T) {
	singleRepoAgent := &agentorcav1alpha1.Agent{
		Spec: agentorcav1alpha1.AgentSpec{
			Runtime: agentorcav1alpha1.AgentRuntime{
				Sandbox: &agentorcav1alpha1.SandboxSpec{
					GitHub: &agentorcav1alpha1.SandboxGitHub{
						Repositories: []string{"heddles/agent-orca"},
					},
				},
			},
		},
	}
	multiRepoAgent := &agentorcav1alpha1.Agent{
		Spec: agentorcav1alpha1.AgentSpec{
			Runtime: agentorcav1alpha1.AgentRuntime{
				Sandbox: &agentorcav1alpha1.SandboxSpec{
					GitHub: &agentorcav1alpha1.SandboxGitHub{
						Repositories: []string{"heddles/agent-orca", "heddles/homelab"},
					},
				},
			},
		},
	}

	if got := runRepo(&agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationRepo: "org/explicit"}},
	}, singleRepoAgent); got != "org/explicit" {
		t.Fatalf("annotation override = %q, want org/explicit", got)
	}
	if got := runRepo(&agentorcav1alpha1.AgentRun{}, singleRepoAgent); got != "heddles/agent-orca" {
		t.Fatalf("single repo fallback = %q, want heddles/agent-orca", got)
	}
	if got := runRepo(&agentorcav1alpha1.AgentRun{}, multiRepoAgent); got != "" {
		t.Fatalf("multi repo fallback = %q, want empty", got)
	}
}

type kvOutboxTestStore struct {
	state.Store
	mu   sync.Mutex
	data map[string]map[string][]byte
}

func newKVOutboxTestStore(t *testing.T) *kvOutboxTestStore {
	t.Helper()
	nop, err := state.NewStoreFromConfig(state.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return &kvOutboxTestStore{Store: nop, data: map[string]map[string][]byte{}}
}

func (s *kvOutboxTestStore) SaveKV(_ context.Context, scope, key string, value []byte, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data[scope] == nil {
		s.data[scope] = map[string][]byte{}
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	s.data[scope][key] = cp
	return nil
}

func (s *kvOutboxTestStore) LoadKV(_ context.Context, scope, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.data[scope][key]
	if v == nil {
		return nil, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, nil
}

func (s *kvOutboxTestStore) DeleteKV(_ context.Context, scope, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data[scope], key)
	return nil
}

func (s *kvOutboxTestStore) ListKV(_ context.Context, scope string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.data[scope]))
	for k := range s.data[scope] {
		keys = append(keys, k)
	}
	return keys, nil
}

func TestTerminalMemoryDigest_OutboxQueuesOnFailure(t *testing.T) {
	srv, _, _, _ := startStubHindsightServer(t, true)
	scheme := warmReuseScheme(t)
	kvStore := newKVOutboxTestStore(t)

	agent := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Memory: &agentorcav1alpha1.AgentMemoryConfig{
				Hindsight: &agentorcav1alpha1.HindsightMemoryConfig{Enabled: true},
			},
		},
	}
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-queue-1", Namespace: "default"},
		Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: "ops", Input: "check cluster"},
		Status:     agentorcav1alpha1.AgentRunStatus{Phase: agentorcav1alpha1.AgentRunPhaseSucceeded, Output: "all green"},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(agent, run).Build()

	rec := &AgentRunReconciler{
		Client:       cl,
		Scheme:       scheme,
		StateStore:   kvStore,
		HindsightURL: srv.URL,
	}
	rec.ensureTerminalMemoryDigest(context.Background(), run)

	var updated agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(run), &updated); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, conditionMemoryRetained)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonMemoryQueued {
		t.Fatalf("MemoryRetained condition = %+v, want False/%s", cond, reasonMemoryQueued)
	}
	keys, _ := kvStore.ListKV(context.Background(), memory.OutboxScope)
	if len(keys) != 1 {
		t.Fatalf("expected 1 outbox entry queued, got %d", len(keys))
	}
}
