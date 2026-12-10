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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/postgresql"
)

type fakeWorkflowBoardStore struct {
	boards  map[string]*postgresql.Board
	members map[string][]postgresql.BoardMember
	closed  []string
}

func newFakeWorkflowBoardStore() *fakeWorkflowBoardStore {
	return &fakeWorkflowBoardStore{
		boards:  map[string]*postgresql.Board{},
		members: map[string][]postgresql.BoardMember{},
	}
}

func (s *fakeWorkflowBoardStore) CreateBoard(_ context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error) {
	if _, exists := s.boards[b.ID]; exists {
		return nil, postgresql.ErrBoardConflict
	}
	cp := b
	if cp.Status == "" {
		cp.Status = postgresql.BoardOpen
	}
	s.boards[b.ID] = &cp
	s.members[b.ID] = append([]postgresql.BoardMember(nil), members...)
	return &cp, nil
}

func (s *fakeWorkflowBoardStore) ListBoards(_ context.Context, f postgresql.BoardFilter) ([]postgresql.Board, error) {
	var out []postgresql.Board
	for _, b := range s.boards {
		if f.Namespace != "" && b.Namespace != f.Namespace {
			continue
		}
		if f.WorkflowName != "" && b.WorkflowName != f.WorkflowName {
			continue
		}
		out = append(out, *b)
	}
	return out, nil
}

func (s *fakeWorkflowBoardStore) AddBoardMember(_ context.Context, boardID string, m postgresql.BoardMember) error {
	b, ok := s.boards[boardID]
	if !ok {
		return postgresql.ErrBoardNotFound
	}
	if b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardClosed
	}
	for _, cur := range s.members[boardID] {
		if cur.Namespace == m.Namespace && cur.AgentName == m.AgentName {
			return nil
		}
	}
	s.members[boardID] = append(s.members[boardID], m)
	return nil
}

func (s *fakeWorkflowBoardStore) ListBoardMembers(_ context.Context, boardID string) ([]postgresql.BoardMember, error) {
	return append([]postgresql.BoardMember(nil), s.members[boardID]...), nil
}

func (s *fakeWorkflowBoardStore) SetBoardStatus(_ context.Context, boardID, status string) error {
	b, ok := s.boards[boardID]
	if !ok || b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardNotFound
	}
	b.Status = status
	return nil
}

func (s *fakeWorkflowBoardStore) BoardClosed(_ context.Context, _, boardID string) {
	s.closed = append(s.closed, boardID)
}

func wfBoardScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	if err := agentorcav1alpha1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

func TestAgentWorkflow_AutoBoardLifecycleAndBilateralPolicy(t *testing.T) {
	sc := wfBoardScheme(t)
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          "tnt_01960000-0000-7000-8000-000000000077",
			AllowedNamespaces: []string{"default"},
		},
	}
	coder := &agentorcav1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "coder", Namespace: "default"}}
	reviewer := &agentorcav1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: "default"}}
	isolated := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-bot", Namespace: "default"},
		Spec:       agentorcav1alpha1.AgentSpec{Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}},
	}
	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-flow", Namespace: "default", UID: types.UID("uid-wf-1")},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Description: "Code and review PR",
			BudgetCap:   &agentorcav1alpha1.WorkflowBudgetCap{Total: "2.50"},
			Steps: []agentorcav1alpha1.WorkflowStep{
				{Name: "code", AgentRef: "coder", Input: "implement"},
				{Name: "audit", AgentRef: "secret-bot", Input: "isolated check"},
				{Name: "review", AgentRef: "reviewer", Input: "review", DependsOn: []string{"code"}},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(tc, coder, reviewer, isolated, wf).WithStatusSubresource(wf).Build()
	store := newFakeWorkflowBoardStore()
	r := &AgentWorkflowReconciler{Client: cl, Scheme: sc, Boards: store}

	// First reconcile creates the workflow board with [coder, reviewer] (excluding isolated secret-bot)
	// and launches the two independent root steps.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wf)}); err != nil {
		t.Fatalf("Reconcile 1: %v", err)
	}
	if len(store.boards) != 1 {
		t.Fatalf("expected 1 workflow board, got %d", len(store.boards))
	}
	var wfBoard *postgresql.Board
	for _, b := range store.boards {
		wfBoard = b
	}
	if wfBoard.Kind != "workflow" || wfBoard.WorkflowName != "pr-flow" || wfBoard.CreatedByType != "workflow" || wfBoard.BudgetMaxUSD != 2.50 {
		t.Fatalf("unexpected workflow board: %+v", wfBoard)
	}
	memberNames := make([]string, 0, len(store.members[wfBoard.ID]))
	for _, m := range store.members[wfBoard.ID] {
		memberNames = append(memberNames, m.AgentName)
	}
	slices.Sort(memberNames)
	if !slices.Equal(memberNames, []string{"coder", "reviewer"}) {
		t.Fatalf("workflow board members = %v, want [coder reviewer] (secret-bot excluded)", memberNames)
	}

	// Step AgentRuns: coder gets Spec.Board{BoardID}, isolated secret-bot gets nil Spec.Board.
	var codeRun, auditRun agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pr-flow-code"}, &codeRun); err != nil {
		t.Fatalf("getting code AgentRun: %v", err)
	}
	if codeRun.Spec.Board == nil || codeRun.Spec.Board.BoardID != wfBoard.ID || codeRun.Labels[boards.LabelBoardID] != wfBoard.ID {
		t.Fatalf("codeRun board binding = (%+v, label=%q), want %s", codeRun.Spec.Board, codeRun.Labels[boards.LabelBoardID], wfBoard.ID)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pr-flow-audit"}, &auditRun); err != nil {
		t.Fatalf("getting audit AgentRun: %v", err)
	}
	if auditRun.Spec.Board != nil {
		t.Fatalf("isolated agent step must not attach workflow board, got %+v", auditRun.Spec.Board)
	}

	// Mark workflow terminal and reconcile -> board is closed and BoardClosed cleanup fires.
	var latest agentorcav1alpha1.AgentWorkflow
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(wf), &latest); err != nil {
		t.Fatal(err)
	}
	latest.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
	if err := cl.Status().Update(context.Background(), &latest); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wf)}); err != nil {
		t.Fatalf("terminal Reconcile: %v", err)
	}
	if store.boards[wfBoard.ID].Status != postgresql.BoardClosed {
		t.Fatalf("workflow board status = %s, want closed", store.boards[wfBoard.ID].Status)
	}
	if !slices.Equal(store.closed, []string{wfBoard.ID}) {
		t.Fatalf("BoardClosed calls = %v, want [%s]", store.closed, wfBoard.ID)
	}
}

func TestAgentWorkflow_UnilateralRestrictedAgentsGetNoBoard(t *testing.T) {
	sc := wfBoardScheme(t)
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          "tnt_01960000-0000-7000-8000-000000000078",
			AllowedNamespaces: []string{"default"},
		},
	}
	a := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{"b"}},
		},
	}
	b := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted},
		},
	}
	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "restricted-wf", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Steps: []agentorcav1alpha1.WorkflowStep{
				{Name: "s1", AgentRef: "a", Input: "go"},
				{Name: "s2", AgentRef: "b", Input: "go"},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(tc, a, b, wf).WithStatusSubresource(wf).Build()
	store := newFakeWorkflowBoardStore()
	r := &AgentWorkflowReconciler{Client: cl, Scheme: sc, Boards: store}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wf)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(store.boards) != 0 {
		t.Fatalf("unilateral restricted peers must not auto-create a board, got %d", len(store.boards))
	}
}
