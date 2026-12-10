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

package boards

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/router"
)

const testTenantWake = "tnt_01960000-0000-7000-8000-000000000099"

// memWakeStore is an in-memory WakeStore implementing the exact atomic
// ReserveWake / AttachWakeRun / CompleteWake / AddBoardSpend / UpdateMemberState
// semantics of internal/postgresql/boards.go.
type memWakeStore struct {
	mu      sync.Mutex
	boards  map[string]*postgresql.Board
	members map[string]map[string]*postgresql.BoardMember // boardID -> "ns/agent" -> member
	wakes   map[string]*postgresql.BoardWake              // wakeID -> wake
	order   []string
	msgs    map[string]postgresql.MissedWake // msgID -> message, for MissedWake
}

func newMemWakeStore() *memWakeStore {
	return &memWakeStore{
		boards:  map[string]*postgresql.Board{},
		members: map[string]map[string]*postgresql.BoardMember{},
		wakes:   map[string]*postgresql.BoardWake{},
	}
}

func (s *memWakeStore) CreateBoard(_ context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.boards[b.ID]; exists {
		return nil, postgresql.ErrBoardConflict
	}
	if b.Status == "" {
		b.Status = postgresql.BoardOpen
	}
	if b.MaxWakes == 0 {
		b.MaxWakes = 20
	}
	if b.IdleSandboxTTLSec == 0 {
		b.IdleSandboxTTLSec = 900
	}
	cp := b
	s.boards[b.ID] = &cp
	s.members[b.ID] = map[string]*postgresql.BoardMember{}
	for _, m := range members {
		mc := m
		mc.BoardID = b.ID
		mc.TenantID = b.TenantID
		if mc.Role == "" {
			mc.Role = "read_write"
		}
		s.members[b.ID][m.Namespace+"/"+m.AgentName] = &mc
	}
	out := cp
	return &out, nil
}

func (s *memWakeStore) GetBoard(_ context.Context, boardID string) (*postgresql.Board, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[boardID]
	if !ok {
		return nil, postgresql.ErrBoardNotFound
	}
	cp := *b
	return &cp, nil
}

func (s *memWakeStore) ListBoards(_ context.Context, f postgresql.BoardFilter) ([]postgresql.Board, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []postgresql.Board
	for _, b := range s.boards {
		if f.Namespace != "" && b.Namespace != f.Namespace {
			continue
		}
		if f.WorkflowName != "" && b.WorkflowName != f.WorkflowName {
			continue
		}
		if f.Status != "" && b.Status != f.Status {
			continue
		}
		out = append(out, *b)
	}
	return out, nil
}

func (s *memWakeStore) AddBoardMember(_ context.Context, boardID string, m postgresql.BoardMember) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[boardID]
	if !ok {
		return postgresql.ErrBoardNotFound
	}
	if b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardClosed
	}
	key := m.Namespace + "/" + m.AgentName
	if _, exists := s.members[boardID][key]; !exists {
		mc := m
		mc.BoardID = boardID
		mc.TenantID = b.TenantID
		if mc.Role == "" {
			mc.Role = "read_write"
		}
		s.members[boardID][key] = &mc
	}
	return nil
}

func (s *memWakeStore) ListBoardMembers(_ context.Context, boardID string) ([]postgresql.BoardMember, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ms := s.members[boardID]
	out := make([]postgresql.BoardMember, 0, len(ms))
	for _, m := range ms {
		out = append(out, *m)
	}
	return out, nil
}

func (s *memWakeStore) SetBoardStatus(_ context.Context, boardID, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[boardID]
	if !ok || b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardNotFound
	}
	b.Status = status
	if status == postgresql.BoardClosed {
		now := time.Now().UTC()
		b.ClosedAt = &now
	}
	return nil
}

func (s *memWakeStore) UpdateMemberState(_ context.Context, boardID, namespace, agent, sandboxName, lastRunID, harnessSession string, lastReadSeq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[boardID][namespace+"/"+agent]
	if !ok {
		return postgresql.ErrNotBoardMember
	}
	if sandboxName != "" {
		m.SandboxName = sandboxName
	}
	if lastRunID != "" {
		m.LastRunID = lastRunID
	}
	if harnessSession != "" {
		m.LastHarnessSessionID = harnessSession
	}
	if lastReadSeq > m.LastReadSeq {
		m.LastReadSeq = lastReadSeq
	}
	return nil
}

func (s *memWakeStore) AddBoardSpend(_ context.Context, boardID string, deltaUSD float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[boardID]
	if !ok {
		return postgresql.ErrBoardNotFound
	}
	b.SpentUSD += deltaUSD
	return nil
}

func (s *memWakeStore) ReserveWake(_ context.Context, r postgresql.WakeRequest) (*postgresql.BoardWake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[r.BoardID]
	if !ok {
		return nil, postgresql.ErrBoardNotFound
	}
	m, isMember := s.members[r.BoardID][r.Namespace+"/"+r.AgentName]
	status, reason := postgresql.WakePending, ""
	switch {
	case !isMember:
		status, reason = postgresql.WakeBlocked, "not a board member"
	case b.Status != postgresql.BoardOpen:
		status, reason = postgresql.WakeBlocked, "board is "+b.Status
	case b.WakeCount >= b.MaxWakes:
		status, reason = postgresql.WakeBlocked, "maxWakesPerBoard reached"
	case b.BudgetMaxUSD > 0 && b.SpentUSD >= b.BudgetMaxUSD:
		status, reason = postgresql.WakeBlocked, "board budget exhausted"
	case m.ActiveWakeRunID != "":
		status, reason = postgresql.WakeCoalesced, "wake already in flight"
	}
	if status == postgresql.WakePending {
		b.WakeCount++
		m.ActiveWakeRunID = "wake:" + r.WakeID
	}
	w := &postgresql.BoardWake{
		ID:           r.WakeID,
		TenantID:     b.TenantID,
		BoardID:      r.BoardID,
		Namespace:    r.Namespace,
		AgentName:    r.AgentName,
		TriggerMsgID: r.TriggerMsgID,
		Status:       status,
		Reason:       reason,
		CreatedAt:    time.Now().UTC(),
	}
	if status != postgresql.WakePending {
		now := time.Now().UTC()
		w.CompletedAt = &now
	}
	s.wakes[r.WakeID] = w
	s.order = append(s.order, r.WakeID)
	cp := *w
	return &cp, nil
}

func (s *memWakeStore) AttachWakeRun(_ context.Context, wakeID, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.wakes[wakeID]
	if !ok || w.Status != postgresql.WakePending {
		return postgresql.ErrBoardNotFound
	}
	w.RunID = runID
	w.Status = postgresql.WakeRunning
	if m := s.members[w.BoardID][w.Namespace+"/"+w.AgentName]; m != nil {
		m.ActiveWakeRunID = runID
		m.LastRunID = runID
	}
	return nil
}

func (s *memWakeStore) CompleteWake(_ context.Context, wakeID, status, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.wakes[wakeID]
	if !ok || (w.Status != postgresql.WakePending && w.Status != postgresql.WakeRunning) {
		return postgresql.ErrBoardNotFound
	}
	w.Status = status
	w.Reason = reason
	now := time.Now().UTC()
	w.CompletedAt = &now
	if m := s.members[w.BoardID][w.Namespace+"/"+w.AgentName]; m != nil {
		m.ActiveWakeRunID = ""
	}
	return nil
}

func (s *memWakeStore) ListBoardWakes(_ context.Context, boardID string, _ int) ([]postgresql.BoardWake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []postgresql.BoardWake
	for i := len(s.order) - 1; i >= 0; i-- {
		w := s.wakes[s.order[i]]
		if w.BoardID == boardID {
			out = append(out, *w)
		}
	}
	return out, nil
}

// fakeBoardGateway records sandbox & provider deletions for BoardSandboxBackend tests.
type fakeBoardGateway struct {
	mu               sync.Mutex
	deletedSandboxes []string
	deletedProviders []map[string]string
}

func (g *fakeBoardGateway) Create(context.Context, string, *osv1.SandboxSpec, map[string]string) (*osv1.Sandbox, error) {
	return nil, nil
}
func (g *fakeBoardGateway) Get(context.Context, string) (*osv1.Sandbox, error) { return nil, nil }
func (g *fakeBoardGateway) Delete(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedSandboxes = append(g.deletedSandboxes, name)
	return nil
}
func (g *fakeBoardGateway) MainProcessLogs(context.Context, *osv1.Sandbox) (string, error) {
	return "", nil
}
func (g *fakeBoardGateway) SandboxNamespace() string                                   { return "openshell" }
func (g *fakeBoardGateway) EnsureProfile(context.Context, *osv1.ProviderProfile) error { return nil }
func (g *fakeBoardGateway) EnsureProvider(context.Context, *osv1.Provider) error       { return nil }
func (g *fakeBoardGateway) DeleteProviders(_ context.Context, labels map[string]string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedProviders = append(g.deletedProviders, maps.Clone(labels))
	return nil
}
func (g *fakeBoardGateway) PendingDrafts(context.Context, string) ([]osv1.PolicyChunk, error) {
	return nil, nil
}
func (g *fakeBoardGateway) ApproveDraft(context.Context, string, string, string) error { return nil }
func (g *fakeBoardGateway) RejectDraft(context.Context, string, string, string) error  { return nil }
func (g *fakeBoardGateway) Decisions(context.Context, string, time.Time) ([]openshell.Decision, error) {
	return nil, nil
}
func (g *fakeBoardGateway) Exec(context.Context, string, []string, openshell.ExecOptions) (*openshell.ExecResult, error) {
	return nil, nil
}

func wakeTestScheme(t *testing.T) *runtime.Scheme {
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

func makeWakeTenant() *agentorcav1alpha1.TenantConfig {
	return &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          testTenantWake,
			AllowedNamespaces: []string{"default"},
		},
	}
}

func makeWakeAgent(name string, boardsSpec *agentorcav1alpha1.AgentBoardsSpec, sandboxed bool) *agentorcav1alpha1.Agent {
	a := &agentorcav1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: agentorcav1alpha1.AgentSpec{
			Boards: boardsSpec,
			Runtime: agentorcav1alpha1.AgentRuntime{
				OCIRef: "ghcr.io/acme/agent:1",
			},
		},
	}
	if sandboxed {
		a.Spec.NetworkIsolation = &agentorcav1alpha1.NetworkIsolationSpec{SplitPod: true}
		a.Spec.Runtime.Sandbox = &agentorcav1alpha1.SandboxSpec{Provider: agentorcav1alpha1.SandboxProviderOpenShell}
		a.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	}
	return a
}

func listAgentRuns(t *testing.T, cl client.Client) []agentorcav1alpha1.AgentRun {
	t.Helper()
	var list agentorcav1alpha1.AgentRunList
	if err := cl.List(context.Background(), &list, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestWakeDispatcher_CoalescingMaxWakesAndBudget(t *testing.T) {
	store := newMemWakeStore()
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)
	_, err := store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-1", TenantID: testTenantWake, Namespace: "default", Topic: "triage",
		Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice",
		MaxWakes: 2, BudgetMaxUSD: 1.00, IdleSandboxTTLSec: 600,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "alice"},
		{Namespace: "default", AgentName: "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cl := fake.NewClientBuilder().WithScheme(wakeTestScheme(t)).WithObjects(
		makeWakeTenant(),
		makeWakeAgent("alice", nil, false),
		makeWakeAgent("bob", nil, false),
	).Build()

	seq := 0
	disp := &WakeDispatcher{
		Store:  store,
		Client: cl,
		NewWakeID: func() string {
			seq++
			return fmt.Sprintf("wk-%d", seq)
		},
	}

	// 1. First message wakes bob.
	out1, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-1", Seq: 1, MsgID: "m1",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out1) != 1 || out1[0].Status != postgresql.WakeRunning {
		t.Fatalf("first wake = (%+v, %v), want running", out1, err)
	}
	if runs := listAgentRuns(t, cl); len(runs) != 1 {
		t.Fatalf("runs after first wake = %d, want 1", len(runs))
	}

	// 2. Second message while first wake is still active coalesces (no duplicate run).
	out2, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-1", Seq: 2, MsgID: "m2",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out2) != 1 || out2[0].Status != postgresql.WakeCoalesced {
		t.Fatalf("second wake = (%+v, %v), want coalesced", out2, err)
	}
	if runs := listAgentRuns(t, cl); len(runs) != 1 {
		t.Fatalf("coalesced wake must not spawn a duplicate AgentRun, got %d", len(runs))
	}

	// 3. Complete wake 1 with $0.40 spend; wake 2 succeeds.
	if err := disp.OnRunCompleted(context.Background(), RunCompletion{
		TenantID: testTenantWake, BoardID: "brd-1", WakeID: out1[0].WakeID,
		Namespace: "default", AgentName: "bob", RunID: out1[0].RunID,
		Succeeded: true, SpendDeltaUSD: 0.40,
	}); err != nil {
		t.Fatal(err)
	}
	out3, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-1", Seq: 3, MsgID: "m3",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out3) != 1 || out3[0].Status != postgresql.WakeRunning {
		t.Fatalf("third wake after completion = (%+v, %v), want running", out3, err)
	}
	if err := disp.OnRunCompleted(context.Background(), RunCompletion{
		TenantID: testTenantWake, BoardID: "brd-1", WakeID: out3[0].WakeID,
		Namespace: "default", AgentName: "bob", RunID: out3[0].RunID,
		Succeeded: true, SpendDeltaUSD: 0.30,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. MaxWakes=2 is now reached -> blocked.
	out4, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-1", Seq: 4, MsgID: "m4",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out4) != 1 || out4[0].Status != postgresql.WakeBlocked || !strings.Contains(out4[0].Reason, "maxWakes") {
		t.Fatalf("wake past ceiling = (%+v, %v), want blocked (maxWakes)", out4, err)
	}

	// 5. Budget cap enforcement on a second board.
	_, _ = store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-budget", TenantID: testTenantWake, Namespace: "default", Topic: "budget",
		Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice",
		MaxWakes: 10, BudgetMaxUSD: 0.50,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "alice"},
		{Namespace: "default", AgentName: "bob"},
	})
	_ = store.AddBoardSpend(ctx, "brd-budget", 0.50)
	outB, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-budget", Seq: 1, MsgID: "mb1",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(outB) != 1 || outB[0].Status != postgresql.WakeBlocked || !strings.Contains(outB[0].Reason, "budget") {
		t.Fatalf("wake past budget = (%+v, %v), want blocked (budget)", outB, err)
	}
}

func TestWakeDispatcher_PolicySelfWakePausedClosedAndWakeFalse(t *testing.T) {
	store := newMemWakeStore()
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)
	_, _ = store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-pol", TenantID: testTenantWake, Namespace: "default", Topic: "policy",
		Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice", MaxWakes: 20,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "alice"},
		{Namespace: "default", AgentName: "no-wake"},
		{Namespace: "default", AgentName: "iso"},
		{Namespace: "default", AgentName: "restricted"},
		{Namespace: "default", AgentName: "bob"},
	})

	allowFalse := false
	cl := fake.NewClientBuilder().WithScheme(wakeTestScheme(t)).WithObjects(
		makeWakeTenant(),
		makeWakeAgent("alice", nil, false),
		makeWakeAgent("bob", nil, false),
		makeWakeAgent("no-wake", &agentorcav1alpha1.AgentBoardsSpec{AllowWake: &allowFalse}, false),
		makeWakeAgent("iso", &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}, false),
		makeWakeAgent("restricted", &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{"bob"}}, false),
	).Build()

	disp := &WakeDispatcher{Store: store, Client: cl}

	// Wake: false -> no wakes at all.
	out, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-pol", Seq: 1, MsgID: "m1",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: false,
	})
	if err != nil || len(out) != 0 || len(listAgentRuns(t, cl)) != 0 {
		t.Fatalf("wake=false must dispatch nothing: out=%+v err=%v", out, err)
	}

	// Self-wake, allowWake:false, isolated, unilateral restricted -> all blocked, zero runs.
	out, err = disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-pol", Seq: 2, MsgID: "m2",
		Sender: "default/alice",
		To:     []string{"default/alice", "default/no-wake", "default/iso", "default/restricted"},
		Wake:   true,
	})
	if err != nil || len(out) != 4 {
		t.Fatalf("policy checks = (%+v, %v), want 4 blocked", out, err)
	}
	for _, o := range out {
		if o.Status != postgresql.WakeBlocked {
			t.Errorf("target %s status = %s, want blocked", o.Target, o.Status)
		}
	}
	if len(listAgentRuns(t, cl)) != 0 {
		t.Fatalf("rejected policy targets must spawn 0 runs")
	}

	// Paused board suppresses wakes.
	_ = store.SetBoardStatus(ctx, "brd-pol", postgresql.BoardPaused)
	out, err = disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-pol", Seq: 3, MsgID: "m3",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out) != 1 || out[0].Status != postgresql.WakeBlocked || !strings.Contains(out[0].Reason, "paused") {
		t.Fatalf("paused board wake = (%+v, %v), want blocked (paused)", out, err)
	}

	// Closed board suppresses wakes.
	_ = store.SetBoardStatus(ctx, "brd-pol", postgresql.BoardClosed)
	out, err = disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-pol", Seq: 4, MsgID: "m4",
		Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
	})
	if err != nil || len(out) != 1 || out[0].Status != postgresql.WakeBlocked || !strings.Contains(out[0].Reason, "closed") {
		t.Fatalf("closed board wake = (%+v, %v), want blocked (closed)", out, err)
	}
	if len(listAgentRuns(t, cl)) != 0 {
		t.Fatalf("paused/closed board must spawn 0 runs")
	}

	// Human steering message wakes non-isolated wakeable peer on open board.
	_, _ = store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-human", TenantID: testTenantWake, Namespace: "default", Topic: "human",
		Kind: "task", CreatedByType: "human", CreatedByID: "human:ops", MaxWakes: 5,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "bob"},
		{Namespace: "default", AgentName: "no-wake"},
	})
	outH, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-human", Seq: 1, MsgID: "mh1",
		Sender: "human:ops", SenderType: boardcrypto.SenderHuman,
		To: []string{"default/bob", "default/no-wake"}, Wake: true,
	})
	if err != nil || len(outH) != 2 || outH[0].Status != postgresql.WakeRunning || outH[1].Status != postgresql.WakeBlocked {
		t.Fatalf("human wake = (%+v, %v), want bob running & no-wake blocked", outH, err)
	}
}

func newSandboxWakeFixture(t *testing.T) (*memWakeStore, client.Client, *fakeBoardGateway, *compute.IdleReclaimer, *time.Time, *WakeDispatcher, string) {
	t.Helper()
	store := newMemWakeStore()
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)
	_, _ = store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-sb", TenantID: testTenantWake, Namespace: "default", Topic: "code-review",
		Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice",
		MaxWakes: 10, IdleSandboxTTLSec: 120,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "alice"},
		{Namespace: "default", AgentName: "coder"},
	})

	sbName := openshell.BoardSandboxName("default", "brd-sb", "coder")
	routerSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      openshell.BoardRouterServiceName(sbName),
			Namespace: "default",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(wakeTestScheme(t)).WithObjects(
		makeWakeTenant(),
		makeWakeAgent("alice", nil, false),
		makeWakeAgent("coder", nil, true),
		routerSvc,
	).Build()

	gw := &fakeBoardGateway{}
	now := time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC)
	reclaimer := compute.NewIdleReclaimer()
	reclaimer.SetClock(func() time.Time { return now })

	seq := 0
	disp := &WakeDispatcher{
		Store:         store,
		Client:        cl,
		Sandboxes:     gw,
		IdleReclaimer: reclaimer,
		NewWakeID: func() string {
			seq++
			return fmt.Sprintf("wk-%d", seq)
		},
	}
	return store, cl, gw, reclaimer, &now, disp, sbName
}

func TestWakeDispatcher_ResumeSessionContinuityAndIdleReclaim(t *testing.T) {
	_, cl, gw, reclaimer, now, disp, sbName := newSandboxWakeFixture(t)
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)

	// BoardMembership authorization check.
	if ok, err := disp.IsActiveMember(context.Background(), "brd-sb", "default", "coder"); err != nil || !ok {
		t.Fatalf("IsActiveMember(coder) = (%v, %v), want true", ok, err)
	}
	if ok, err := disp.IsActiveMember(context.Background(), "brd-sb", "default", "stranger"); err != nil || ok {
		t.Fatalf("IsActiveMember(stranger) = (%v, %v), want false", ok, err)
	}

	// Wake 1 -> sandbox path with deterministic BoardSandboxName and empty ResumeSessionID.
	out1, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-sb", Seq: 1, MsgID: "m1",
		Sender: "default/alice", To: []string{"default/coder"}, Wake: true,
	})
	if err != nil || len(out1) != 1 || out1[0].Path != WakePathSandbox {
		t.Fatalf("wake 1 = (%+v, %v), want sandbox path", out1, err)
	}
	var run1 agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: out1[0].RunID}, &run1); err != nil {
		t.Fatal(err)
	}
	if run1.Spec.Board == nil || run1.Spec.Board.SandboxName != sbName || run1.Spec.Board.ResumeSessionID != "" || run1.Spec.Board.TriggerMsgID != "m1" {
		t.Fatalf("run1.Spec.Board = %+v, want sandbox=%s resume='' trigger=m1", run1.Spec.Board, sbName)
	}

	// Complete wake 1 with HarnessSessionID -> tracked in IdleReclaimer.
	if err := disp.OnRunCompleted(context.Background(), RunCompletion{
		TenantID: testTenantWake, BoardID: "brd-sb", WakeID: out1[0].WakeID,
		Namespace: "default", AgentName: "coder", RunID: out1[0].RunID,
		Succeeded: true, SpendDeltaUSD: 0.12, HarnessSessionID: "claude-sess-77",
		SandboxName: sbName, LastReadSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if reclaimer.ActiveCount() != 1 {
		t.Fatalf("reclaimer.ActiveCount() = %d, want 1", reclaimer.ActiveCount())
	}

	// Advance clock by 60s (< 120s TTL): not reclaimed yet.
	*now = now.Add(60 * time.Second)
	if n := reclaimer.ReapOnce(context.Background()); n != 0 {
		t.Fatalf("reaped early: %d", n)
	}

	// Wake 2 carries ResumeSessionID="claude-sess-77" and PriorRunRef=run1, and untracks sandbox while active.
	out2, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-sb", Seq: 2, MsgID: "m2",
		Sender: "default/alice", To: []string{"default/coder"}, Wake: true,
	})
	if err != nil || len(out2) != 1 || out2[0].Status != postgresql.WakeRunning {
		t.Fatalf("wake 2 = (%+v, %v)", out2, err)
	}
	if reclaimer.ActiveCount() != 0 {
		t.Fatalf("active wake must untrack sandbox from IdleReclaimer, got %d", reclaimer.ActiveCount())
	}
	var run2 agentorcav1alpha1.AgentRun
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: out2[0].RunID}, &run2); err != nil {
		t.Fatal(err)
	}
	if run2.Spec.Board.ResumeSessionID != "claude-sess-77" || run2.Spec.PriorRunRef != out1[0].RunID {
		t.Fatalf("run2 continuity lost: board=%+v prior=%q", run2.Spec.Board, run2.Spec.PriorRunRef)
	}

	// Complete wake 2, then advance past 120s TTL -> IdleReclaimer tears down sandbox, providers, and router Service.
	if err := disp.OnRunCompleted(context.Background(), RunCompletion{
		TenantID: testTenantWake, BoardID: "brd-sb", WakeID: out2[0].WakeID,
		Namespace: "default", AgentName: "coder", RunID: out2[0].RunID,
		Succeeded: true, HarnessSessionID: "claude-sess-77", SandboxName: sbName,
	}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(125 * time.Second)
	if n := reclaimer.ReapOnce(context.Background()); n != 1 {
		t.Fatalf("expected 1 reclaimed sandbox after TTL, got %d", n)
	}
	if !slices.Contains(gw.deletedSandboxes, sbName) || len(gw.deletedProviders) != 1 {
		t.Fatalf("sandbox/providers not deleted: sandboxes=%v providers=%v", gw.deletedSandboxes, gw.deletedProviders)
	}
	var gone corev1.Service
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: openshell.BoardRouterServiceName(sbName)}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("board router service must be deleted on reclaim, got err=%v", err)
	}
}

func TestWakeDispatcher_BoardCloseCancelsWakesAndCleansUntrackedSandboxes(t *testing.T) {
	store, _, gw, _, _, disp, sbName := newSandboxWakeFixture(t)
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)

	out, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-sb", Seq: 1, MsgID: "m1",
		Sender: "default/alice", To: []string{"default/coder"}, Wake: true,
	})
	if err != nil || len(out) != 1 || out[0].Status != postgresql.WakeRunning {
		t.Fatalf("wake = (%+v, %v)", out, err)
	}
	if err := store.SetBoardStatus(ctx, "brd-sb", postgresql.BoardClosed); err != nil {
		t.Fatal(err)
	}
	disp.BoardClosed(ctx, testTenantWake, "brd-sb")

	wakes, _ := store.ListBoardWakes(ctx, "brd-sb", 10)
	if wakes[0].Status != postgresql.WakeFailed || wakes[0].Reason != "board closed" {
		t.Fatalf("in-flight wake not failed on board close: %+v", wakes[0])
	}
	if !slices.Contains(gw.deletedSandboxes, sbName) {
		t.Fatalf("expected board_close to clean up member sandbox even when untracked, deletes=%v", gw.deletedSandboxes)
	}
	// Closed board rejects IsActiveMember.
	if ok, err := disp.IsActiveMember(context.Background(), "brd-sb", "default", "coder"); err != nil || ok {
		t.Fatalf("IsActiveMember on closed board = (%v, %v), want false", ok, err)
	}
}

func TestWakeDispatcher_WarmPodPathAAndCompletion(t *testing.T) {
	store := newMemWakeStore()
	ctx := postgresql.WithTenant(context.Background(), testTenantWake)
	_, _ = store.CreateBoard(ctx, postgresql.Board{
		ID: "brd-warm", TenantID: testTenantWake, Namespace: "default", Topic: "warm-chat",
		Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice", MaxWakes: 5,
	}, []postgresql.BoardMember{
		{Namespace: "default", AgentName: "alice"},
		{Namespace: "default", AgentName: "responder"},
	})

	var claimed router.WarmRunInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/claim-run" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&claimed)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	responder := makeWakeAgent("responder", nil, false)
	responder.Spec.Runtime.InputMode = "http"
	dep := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "responder-dep", Namespace: "default"},
		Spec:       agentorcav1alpha1.AgentDeploymentSpec{AgentRef: "responder", WarmPoolSize: 1},
	}
	warmPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "responder-warm-0",
			Namespace: "default",
			Labels: map[string]string{
				labelWarmPool:   "responder-dep",
				labelWarmStatus: warmStatusIdle,
			},
		},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.42",
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "model-router", Ready: true},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(wakeTestScheme(t)).WithObjects(
		makeWakeTenant(),
		makeWakeAgent("alice", nil, false),
		responder,
		dep,
		warmPod,
	).Build()

	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)
	// Rewrite 10.0.0.42:9090 -> httptest server host.
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Host = u.Host
			return http.DefaultTransport.RoundTrip(clone)
		}),
	}

	disp := &WakeDispatcher{
		Store:      store,
		Client:     cl,
		ExecStore:  execStore,
		HTTPClient: hc,
	}

	out, err := disp.Dispatch(ctx, MessageEvent{
		TenantID: testTenantWake, BoardID: "brd-warm", Seq: 1, MsgID: "mw1",
		Sender: "default/alice", To: []string{"default/responder"}, Wake: true,
	})
	if err != nil || len(out) != 1 || out[0].Path != WakePathWarmPod || out[0].Status != postgresql.WakeRunning {
		t.Fatalf("warm pod wake = (%+v, %v), want warm_pod running", out, err)
	}
	if claimed.RunName != out[0].RunID || !strings.Contains(claimed.Input, "brd-warm") {
		t.Fatalf("warm pod claim payload = %+v", claimed)
	}
	if len(listAgentRuns(t, cl)) != 0 {
		t.Fatal("Path A warm-pod claim must not create an AgentRun CRD")
	}

	// Execution run completion frees wake slot and accounts spend.
	disp.OnExecutionRunTerminal(context.Background(), out[0].RunID, true, "", 0.08)
	b, _ := store.GetBoard(ctx, "brd-warm")
	if b.SpentUSD < 0.079 || b.SpentUSD > 0.081 {
		t.Fatalf("board.SpentUSD = %v, want 0.08", b.SpentUSD)
	}
	wakes, _ := store.ListBoardWakes(ctx, "brd-warm", 5)
	if len(wakes) != 1 || wakes[0].Status != postgresql.WakeSucceeded {
		t.Fatalf("wake after OnExecutionRunTerminal = %+v, want succeeded", wakes)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s *memWakeStore) MissedWake(_ context.Context, wakeID string) (*postgresql.MissedWake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	done, ok := s.wakes[wakeID]
	if !ok {
		return nil, nil
	}
	member, ok := s.members[done.BoardID][done.Namespace+"/"+done.AgentName]
	if !ok {
		return nil, nil
	}
	var latest *postgresql.MissedWake
	for _, w := range s.wakes {
		if w.BoardID != done.BoardID || w.Namespace != done.Namespace || w.AgentName != done.AgentName || w.Status != postgresql.WakeCoalesced {
			continue
		}
		m, known := s.msgs[w.TriggerMsgID]
		if known && m.Seq > member.LastReadSeq && (latest == nil || m.Seq > latest.Seq) {
			latest = &m
		}
	}
	return latest, nil
}

// A message that arrives while its target is still finishing an earlier wake is
// coalesced into it. If the target never read it, it must be woken again.
func TestWakeDispatcher_RedeliversAMessageTheRunNeverRead(t *testing.T) {
	for name, tc := range map[string]struct {
		lastReadSeq int64
		wantRuns    int
	}{
		"unread when the run ends": {lastReadSeq: 1, wantRuns: 2},
		"read before the run ends": {lastReadSeq: 2, wantRuns: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := newMemWakeStore()
			store.msgs = map[string]postgresql.MissedWake{
				"m2": {Seq: 2, MsgID: "m2", SenderType: "agent", SenderID: "default/alice"},
			}
			ctx := postgresql.WithTenant(context.Background(), testTenantWake)
			if _, err := store.CreateBoard(ctx, postgresql.Board{
				ID: "brd-1", TenantID: testTenantWake, Namespace: "default", Topic: "triage",
				Kind: "task", CreatedByType: "agent", CreatedByID: "default/alice",
			}, []postgresql.BoardMember{
				{Namespace: "default", AgentName: "alice"},
				{Namespace: "default", AgentName: "bob"},
			}); err != nil {
				t.Fatal(err)
			}
			cl := fake.NewClientBuilder().WithScheme(wakeTestScheme(t)).WithObjects(
				makeWakeTenant(), makeWakeAgent("alice", nil, false), makeWakeAgent("bob", nil, false),
			).Build()
			disp := &WakeDispatcher{Store: store, Client: cl}
			post := func(seq int64, msgID string) WakeOutcome {
				out, err := disp.Dispatch(ctx, MessageEvent{
					TenantID: testTenantWake, BoardID: "brd-1", Seq: seq, MsgID: msgID,
					Sender: "default/alice", To: []string{"default/bob"}, Wake: true,
				})
				if err != nil || len(out) != 1 {
					t.Fatalf("dispatch %s = (%+v, %v)", msgID, out, err)
				}
				return out[0]
			}
			first := post(1, "m1")
			if second := post(2, "m2"); second.Status != postgresql.WakeCoalesced {
				t.Fatalf("second wake = %+v, want coalesced", second)
			}
			done := RunCompletion{
				TenantID: testTenantWake, BoardID: "brd-1", WakeID: first.WakeID,
				Namespace: "default", AgentName: "bob", RunID: first.RunID,
				Succeeded: true, LastReadSeq: tc.lastReadSeq,
			}
			// The reconciler may report a completion more than once.
			for range 2 {
				if err := disp.OnRunCompleted(context.Background(), done); err != nil {
					t.Fatal(err)
				}
			}
			if runs := listAgentRuns(t, cl); len(runs) != tc.wantRuns {
				t.Fatalf("runs = %d, want %d", len(runs), tc.wantRuns)
			}
		})
	}
}
