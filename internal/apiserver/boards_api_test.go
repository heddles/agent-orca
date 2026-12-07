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
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/connections"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/security"
)

// ---- in-memory BoardStore + boards.KeyStore ----

type memBoardStore struct {
	mu           sync.Mutex
	caKeys       []postgresql.BoardCAKeyRow
	auditKeys    []postgresql.BoardKeyRow
	agentKeys    []postgresql.BoardKeyRow
	boards       map[string]*postgresql.Board
	members      map[string][]postgresql.BoardMember
	messages     map[string][]postgresql.BoardMessage
	msgKeys      map[string]map[string][]postgresql.BoardWrappedKey // boardID -> msgID -> keys
	artifacts    map[string][]postgresql.BoardArtifact
	artifactKeys map[string]map[string][]postgresql.BoardWrappedKey // boardID -> "name@ver" -> keys
}

func newMemBoardStore() *memBoardStore {
	return &memBoardStore{
		boards:       map[string]*postgresql.Board{},
		members:      map[string][]postgresql.BoardMember{},
		messages:     map[string][]postgresql.BoardMessage{},
		msgKeys:      map[string]map[string][]postgresql.BoardWrappedKey{},
		artifacts:    map[string][]postgresql.BoardArtifact{},
		artifactKeys: map[string]map[string][]postgresql.BoardWrappedKey{},
	}
}

func (m *memBoardStore) InsertBoardCAKeyIfNone(_ context.Context, k postgresql.BoardCAKeyRow) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.caKeys {
		if existing.Active {
			return false, nil
		}
	}
	k.Active = true
	m.caKeys = append(m.caKeys, k)
	return true, nil
}

func (m *memBoardStore) GetBoardCAKey(_ context.Context, id string) (*postgresql.BoardCAKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.caKeys {
		if (id == "" && m.caKeys[i].Active) || (id != "" && m.caKeys[i].ID == id) {
			c := m.caKeys[i]
			return &c, nil
		}
	}
	return nil, postgresql.ErrBoardNotFound
}

func (m *memBoardStore) InsertTenantAuditKey(_ context.Context, k postgresql.BoardKeyRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.auditKeys {
		if m.auditKeys[i].TenantID == k.TenantID && m.auditKeys[i].Version == k.Version {
			return postgresql.ErrBoardConflict
		}
	}
	for i := range m.auditKeys {
		if m.auditKeys[i].TenantID == k.TenantID {
			m.auditKeys[i].Active = false
		}
	}
	k.Active = true
	m.auditKeys = append(m.auditKeys, k)
	return nil
}

func (m *memBoardStore) GetTenantAuditKey(_ context.Context, tenantID string, version int32) (*postgresql.BoardKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.auditKeys {
		r := m.auditKeys[i]
		if r.TenantID == tenantID && ((version == 0 && r.Active) || (version > 0 && r.Version == version)) {
			return &r, nil
		}
	}
	return nil, postgresql.ErrBoardNotFound
}

func (m *memBoardStore) InsertAgentKEMKey(_ context.Context, k postgresql.BoardKeyRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.agentKeys {
		r := m.agentKeys[i]
		if r.TenantID == k.TenantID && r.Namespace == k.Namespace && r.AgentName == k.AgentName && r.Version == k.Version {
			return postgresql.ErrBoardConflict
		}
	}
	for i := range m.agentKeys {
		r := &m.agentKeys[i]
		if r.TenantID == k.TenantID && r.Namespace == k.Namespace && r.AgentName == k.AgentName {
			r.Active = false
		}
	}
	k.Active = true
	m.agentKeys = append(m.agentKeys, k)
	return nil
}

func (m *memBoardStore) GetAgentKEMKey(_ context.Context, tenantID, namespace, agent string, version int32) (*postgresql.BoardKeyRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.agentKeys {
		r := m.agentKeys[i]
		if r.TenantID == tenantID && r.Namespace == namespace && r.AgentName == agent &&
			((version == 0 && r.Active) || (version > 0 && r.Version == version)) {
			return &r, nil
		}
	}
	return nil, postgresql.ErrBoardNotFound
}

func (m *memBoardStore) CreateBoard(_ context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.Name != "" {
		for _, ex := range m.boards {
			if ex.TenantID == b.TenantID && ex.Namespace == b.Namespace && ex.Name == b.Name {
				return nil, postgresql.ErrBoardConflict
			}
		}
	}
	now := time.Now().UTC()
	b.NextSeq = 1
	b.CreatedAt = now
	b.UpdatedAt = now
	cp := b
	m.boards[b.ID] = &cp
	for _, mem := range members {
		mem.BoardID = b.ID
		mem.TenantID = b.TenantID
		mem.JoinedAt = now
		m.members[b.ID] = append(m.members[b.ID], mem)
	}
	out := cp
	return &out, nil
}

func (m *memBoardStore) GetBoard(_ context.Context, boardID string) (*postgresql.Board, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[boardID]
	if !ok {
		return nil, postgresql.ErrBoardNotFound
	}
	cp := *b
	return &cp, nil
}

func (m *memBoardStore) ListBoardsForMember(_ context.Context, namespace, agent string, f postgresql.BoardFilter) ([]postgresql.Board, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []postgresql.Board
	for id, b := range m.boards {
		if f.Status != "" && b.Status != f.Status {
			continue
		}
		for _, mem := range m.members[id] {
			if mem.Namespace == namespace && mem.AgentName == agent {
				out = append(out, *b)
				break
			}
		}
	}
	return out, nil
}

func (m *memBoardStore) SetBoardStatus(_ context.Context, boardID, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[boardID]
	if !ok || b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardNotFound
	}
	b.Status = status
	now := time.Now().UTC()
	b.UpdatedAt = now
	if status == postgresql.BoardClosed {
		b.ClosedAt = &now
	}
	return nil
}

func (m *memBoardStore) ListBoardMembers(_ context.Context, boardID string) ([]postgresql.BoardMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]postgresql.BoardMember(nil), m.members[boardID]...), nil
}

func (m *memBoardStore) AppendBoardMessage(_ context.Context, boardID string, msg postgresql.BoardMessage, keys []postgresql.BoardWrappedKey) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[boardID]
	if !ok {
		return 0, postgresql.ErrBoardNotFound
	}
	if b.Status == postgresql.BoardClosed {
		return 0, postgresql.ErrBoardClosed
	}
	for _, ex := range m.messages[boardID] {
		if ex.MsgID == msg.MsgID {
			return 0, postgresql.ErrBoardConflict
		}
	}
	seq := b.NextSeq
	b.NextSeq++
	msg.Seq = seq
	msg.CreatedAt = time.Now().UTC()
	m.messages[boardID] = append(m.messages[boardID], msg)
	if m.msgKeys[boardID] == nil {
		m.msgKeys[boardID] = map[string][]postgresql.BoardWrappedKey{}
	}
	m.msgKeys[boardID][msg.MsgID] = append([]postgresql.BoardWrappedKey(nil), keys...)
	return seq, nil
}

func (m *memBoardStore) ListReadableMessages(_ context.Context, boardID, recipientID string, sinceSeq int64, limit int) ([]postgresql.ReadableMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []postgresql.ReadableMessage
	for _, msg := range m.messages[boardID] {
		if msg.Seq <= sinceSeq {
			continue
		}
		for _, k := range m.msgKeys[boardID][msg.MsgID] {
			if k.RecipientID == recipientID {
				out = append(out, postgresql.ReadableMessage{BoardMessage: msg, Key: k})
				break
			}
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memBoardStore) MessageKeys(_ context.Context, boardID string, msgIDs []string) (map[string][]postgresql.BoardWrappedKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]postgresql.BoardWrappedKey{}
	for _, id := range msgIDs {
		out[id] = append([]postgresql.BoardWrappedKey(nil), m.msgKeys[boardID][id]...)
	}
	return out, nil
}

func (m *memBoardStore) MaxBoardSeq(_ context.Context, boardID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[boardID]
	if !ok {
		return 0, postgresql.ErrBoardNotFound
	}
	return b.NextSeq - 1, nil
}

func (m *memBoardStore) NextArtifactVersion(_ context.Context, boardID, name string) (int32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var maxV int32
	for _, a := range m.artifacts[boardID] {
		if a.Name == name && a.Version > maxV {
			maxV = a.Version
		}
	}
	return maxV + 1, nil
}

func artKey(name string, ver int32) string { return fmt.Sprintf("%s@%d", name, ver) }

func (m *memBoardStore) PutBoardArtifact(_ context.Context, a postgresql.BoardArtifact, keys []postgresql.BoardWrappedKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[a.BoardID]
	if !ok {
		return postgresql.ErrBoardNotFound
	}
	if b.Status == postgresql.BoardClosed {
		return postgresql.ErrBoardClosed
	}
	for _, ex := range m.artifacts[a.BoardID] {
		if ex.Name == a.Name && ex.Version == a.Version {
			return postgresql.ErrBoardConflict
		}
	}
	a.CreatedAt = time.Now().UTC()
	m.artifacts[a.BoardID] = append(m.artifacts[a.BoardID], a)
	if m.artifactKeys[a.BoardID] == nil {
		m.artifactKeys[a.BoardID] = map[string][]postgresql.BoardWrappedKey{}
	}
	m.artifactKeys[a.BoardID][artKey(a.Name, a.Version)] = append([]postgresql.BoardWrappedKey(nil), keys...)
	return nil
}

func (m *memBoardStore) ListReadableArtifacts(_ context.Context, boardID, recipientID string) ([]postgresql.ArtifactMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []postgresql.ArtifactMeta
	for _, a := range m.artifacts[boardID] {
		for _, k := range m.artifactKeys[boardID][artKey(a.Name, a.Version)] {
			if k.RecipientID == recipientID {
				out = append(out, postgresql.ArtifactMeta{
					Name: a.Name, Version: a.Version, ContentType: a.ContentType, SizeBytes: a.SizeBytes,
					PlaintextSHA384: a.PlaintextSHA384, IsNarrowed: a.IsNarrowed, MsgID: a.MsgID, CreatedAt: a.CreatedAt,
				})
				break
			}
		}
	}
	return out, nil
}

func (m *memBoardStore) GetReadableArtifact(_ context.Context, boardID, name string, version int32, recipientID string) (*postgresql.ReadableArtifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *postgresql.ReadableArtifact
	for _, a := range m.artifacts[boardID] {
		if a.Name != name || (version > 0 && a.Version != version) {
			continue
		}
		for _, k := range m.artifactKeys[boardID][artKey(a.Name, a.Version)] {
			if k.RecipientID == recipientID {
				if best == nil || a.Version > best.Version {
					cp := postgresql.ReadableArtifact{BoardArtifact: a, Key: k}
					best = &cp
				}
				break
			}
		}
	}
	if best == nil {
		return nil, postgresql.ErrBoardNotFound
	}
	return best, nil
}

func (m *memBoardStore) ArtifactKeys(_ context.Context, boardID, name string, version int32) ([]postgresql.BoardWrappedKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]postgresql.BoardWrappedKey(nil), m.artifactKeys[boardID][artKey(name, version)]...), nil
}

func (m *memBoardStore) InviteBoardMember(_ context.Context, boardID string, mem postgresql.BoardMember, granterRecipientID string,
	msgKeys map[string]postgresql.BoardWrappedKey, artKeys []postgresql.ArtifactRewrap,
) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boards[boardID]
	if !ok {
		return 0, 0, postgresql.ErrBoardNotFound
	}
	if b.Status != postgresql.BoardOpen {
		return 0, 0, postgresql.ErrBoardClosed
	}
	// Validate all re-wraps before mutating (atomic semantics).
	for msgID := range msgKeys {
		var found *postgresql.BoardMessage
		for i := range m.messages[boardID] {
			if m.messages[boardID][i].MsgID == msgID {
				found = &m.messages[boardID][i]
				break
			}
		}
		if found == nil || found.IsNarrowed || !hasRecipientKey(m.msgKeys[boardID][msgID], granterRecipientID) {
			return 0, 0, fmt.Errorf("%w: message %s cannot be re-wrapped", postgresql.ErrBoardNotFound, msgID)
		}
	}
	for _, a := range artKeys {
		var found *postgresql.BoardArtifact
		for i := range m.artifacts[boardID] {
			if m.artifacts[boardID][i].Name == a.Name && m.artifacts[boardID][i].Version == a.Version {
				found = &m.artifacts[boardID][i]
				break
			}
		}
		if found == nil || found.IsNarrowed || !hasRecipientKey(m.artifactKeys[boardID][artKey(a.Name, a.Version)], granterRecipientID) {
			return 0, 0, fmt.Errorf("%w: artifact %s@%d cannot be re-wrapped", postgresql.ErrBoardNotFound, a.Name, a.Version)
		}
	}
	exists := false
	for _, ex := range m.members[boardID] {
		if ex.Namespace == mem.Namespace && ex.AgentName == mem.AgentName {
			exists = true
			break
		}
	}
	if !exists {
		mem.BoardID = boardID
		mem.TenantID = b.TenantID
		mem.JoinedAt = time.Now().UTC()
		m.members[boardID] = append(m.members[boardID], mem)
	}
	msgs, arts := 0, 0
	for msgID, k := range msgKeys {
		if !hasRecipientKey(m.msgKeys[boardID][msgID], k.RecipientID) {
			m.msgKeys[boardID][msgID] = append(m.msgKeys[boardID][msgID], k)
			msgs++
		}
	}
	for _, a := range artKeys {
		ak := artKey(a.Name, a.Version)
		if !hasRecipientKey(m.artifactKeys[boardID][ak], a.Key.RecipientID) {
			m.artifactKeys[boardID][ak] = append(m.artifactKeys[boardID][ak], a.Key)
			arts++
		}
	}
	return msgs, arts, nil
}

func hasRecipientKey(keys []postgresql.BoardWrappedKey, recipientID string) bool {
	for _, k := range keys {
		if k.RecipientID == recipientID {
			return true
		}
	}
	return false
}

// ---- test fixture ----

type fakeWakeHook struct {
	mu     sync.Mutex
	events []BoardMessageEvent
	closed []string
}

func (w *fakeWakeHook) MessagePosted(_ context.Context, ev BoardMessageEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, ev)
}

func (w *fakeWakeHook) BoardClosed(_ context.Context, tenantID, boardID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = append(w.closed, tenantID+"/"+boardID)
}

type fakeBoardExecStore struct {
	execution.ExecutionStore
	runs map[string]*execution.Run
}

func (f *fakeBoardExecStore) GetRun(_ context.Context, runID string) (*execution.Run, error) {
	r, ok := f.runs[runID]
	if !ok {
		return nil, execution.ErrNotFound
	}
	cp := *r
	return &cp, nil
}

type boardTestFixture struct {
	t        *testing.T
	srv      *Server
	handler  http.Handler
	store    *memBoardStore
	prov     *boards.Provisioner
	ca       *boardcrypto.CA
	notifier boards.Notifier
	wake     *fakeWakeHook
	execs    *fakeBoardExecStore
	tokens   map[string]string // bearer token -> k8s username
}

const (
	boardTestNS   = "team-a"
	boardTestNSB  = "team-b"
	boardAgentA   = "alpha"
	boardAgentB   = "beta"
	boardAgentC   = "gamma"
	boardAgentEve = "eve"
	boardTokA     = "tok-alpha"
	boardTokB     = "tok-beta"
	boardTokC     = "tok-gamma"
	boardTokIso   = "tok-isolated"
	boardTokEve   = "tok-eve"
	boardRunA     = "run-alpha"
	boardRunB     = "run-beta"
	boardRunC     = "run-gamma"
	boardRunIso   = "run-isolated"
	boardRunEve   = "run-eve"
)

func newBoardTestFixture(t *testing.T, notifier boards.Notifier) *boardTestFixture {
	t.Helper()
	keyMaterial := make([]byte, 32)
	if _, err := rand.Read(keyMaterial); err != nil {
		t.Fatal(err)
	}
	kr, err := connections.NewKeyring("k1", map[string][]byte{"k1": keyMaterial})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemBoardStore()
	prov, err := boards.NewProvisioner(kr, store)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := prov.EnsureCA(postgresql.WithPlatform(context.Background()))
	if err != nil {
		t.Fatal(err)
	}

	tcA := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			AllowedNamespaces: []string{boardTestNS},
			Boards:            &agentorcav1alpha1.TenantBoardsSpec{DefaultPolicy: agentorcav1alpha1.BoardPolicyTenant, MaxWakesPerBoard: 10},
		},
		Status: agentorcav1alpha1.TenantConfigStatus{TenantID: "tnt_a"},
	}
	tcB := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-b"},
		Spec:       agentorcav1alpha1.TenantConfigSpec{AllowedNamespaces: []string{boardTestNSB}},
		Status:     agentorcav1alpha1.TenantConfigStatus{TenantID: "tnt_b"},
	}
	mkAgent := func(ns, name string, spec *agentorcav1alpha1.AgentBoardsSpec) *agentorcav1alpha1.Agent {
		return &agentorcav1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       agentorcav1alpha1.AgentSpec{Boards: spec},
		}
	}
	mkRun := func(ns, name, agent string) *agentorcav1alpha1.AgentRun {
		return &agentorcav1alpha1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: agent, Input: "go"},
		}
	}

	objs := []client.Object{
		tcA, tcB,
		mkAgent(boardTestNS, boardAgentA, nil),
		mkAgent(boardTestNS, boardAgentB, nil),
		mkAgent(boardTestNS, boardAgentC, nil),
		mkAgent(boardTestNS, "isolated", &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}),
		mkAgent(boardTestNS, "strict-ok", &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{boardAgentA}}),
		mkAgent(boardTestNS, "strict-no", &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{boardAgentB}}),
		mkAgent(boardTestNSB, boardAgentEve, nil),
		mkRun(boardTestNS, boardRunA, boardAgentA),
		mkRun(boardTestNS, boardRunB, boardAgentB),
		mkRun(boardTestNS, boardRunC, boardAgentC),
		mkRun(boardTestNS, boardRunIso, "isolated"),
		mkRun(boardTestNSB, boardRunEve, boardAgentEve),
	}

	scheme := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	crdClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

	tokens := map[string]string{
		boardTokA:   "system:serviceaccount:" + boardTestNS + ":" + security.AgentSAName(boardAgentA),
		boardTokB:   "system:serviceaccount:" + boardTestNS + ":" + security.AgentSAName(boardAgentB),
		boardTokC:   "system:serviceaccount:" + boardTestNS + ":" + security.AgentSAName(boardAgentC),
		boardTokIso: "system:serviceaccount:" + boardTestNS + ":" + security.AgentSAName("isolated"),
		boardTokEve: "system:serviceaccount:" + boardTestNSB + ":" + security.AgentSAName(boardAgentEve),
	}
	k8s := k8sfake.NewClientset()
	k8s.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		tr := action.(clienttesting.CreateAction).GetObject().(*authv1.TokenReview).DeepCopy()
		if user, ok := tokens[tr.Spec.Token]; ok {
			tr.Status = authv1.TokenReviewStatus{Authenticated: true, User: authv1.UserInfo{Username: user}}
		}
		return true, tr, nil
	})

	if notifier == nil {
		notifier = boards.NewMemNotifier()
	}
	wake := &fakeWakeHook{}
	execs := &fakeBoardExecStore{runs: map[string]*execution.Run{}}
	srv := New(k8s, crdClient).WithExecutionStore(execs).WithBoards(store, prov, ca, notifier, wake)
	return &boardTestFixture{
		t: t, srv: srv, handler: srv.Handler(), store: store, prov: prov, ca: ca,
		notifier: notifier, wake: wake, execs: execs, tokens: tokens,
	}
}

func (f *boardTestFixture) do(method, path, token, runID string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if runID != "" {
		req.Header.Set(boardRunHeader, runID)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

type agentIdentity struct {
	signKey  *boardcrypto.SigningKey
	cert     *boardcrypto.BoardIdentityCert
	kemCert  *boardcrypto.BoardIdentityCert
	audit    *boardcrypto.BoardIdentityCert
	caPub    []byte
	token    string
	runID    string
	ns, name string
}

func (f *boardTestFixture) bootstrap(token, runID, name string) *agentIdentity {
	f.t.Helper()
	sk, err := boardcrypto.GenerateSigningKey()
	if err != nil {
		f.t.Fatal(err)
	}
	rec := f.do(http.MethodPost, "/identity/cert", token, runID, map[string]any{"publicKey": sk.PublicKey()})
	if rec.Code != http.StatusOK {
		f.t.Fatalf("bootstrap %s: status %d: %s", name, rec.Code, rec.Body.String())
	}
	var resp struct {
		CAKeyID     string   `json:"caKeyId"`
		CAPublicKey []byte   `json:"caPublicKey"`
		Cert        []byte   `json:"cert"`
		KEM         wireCert `json:"kem"`
		Audit       wireCert `json:"audit"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	cert, err := boardcrypto.DecodeCert(resp.Cert)
	if err != nil {
		f.t.Fatal(err)
	}
	kemCert, err := boardcrypto.DecodeCert(resp.KEM.Cert)
	if err != nil {
		f.t.Fatal(err)
	}
	auditCert, err := boardcrypto.DecodeCert(resp.Audit.Cert)
	if err != nil {
		f.t.Fatal(err)
	}
	return &agentIdentity{
		signKey: sk, cert: cert, kemCert: kemCert, audit: auditCert,
		caPub: resp.CAPublicKey, token: token, runID: runID, ns: boardTestNS, name: name,
	}
}

func toWireEnv(env *boardcrypto.Envelope) wireEnvelope {
	keys := make([]wireKey, len(env.WrappedKeys))
	for i, k := range env.WrappedKeys {
		keys[i] = wireKey{RecipientID: k.RecipientID, KEMID: k.KEMID, KeyVersion: k.KeyVersion, WrappedDEK: k.WrappedDEK}
	}
	return wireEnvelope{
		Header: env.HeaderBytes, Ciphertext: env.Ciphertext, WrappedKeys: keys,
		Signature: env.Signature, SenderCert: env.SenderCert.Encode(),
	}
}

func (f *boardTestFixture) sealMessage(sender *agentIdentity, boardID, msgID string, plaintext []byte, recipients []*boardcrypto.BoardIdentityCert, isNarrowed bool) *boardcrypto.Envelope {
	f.t.Helper()
	env, err := boardcrypto.Seal(boardcrypto.SealParams{
		Header: boardcrypto.CanonicalHeader{
			Kind:       boardcrypto.KindMessage,
			TenantID:   sender.cert.TenantID,
			BoardID:    boardID,
			MsgID:      msgID,
			SenderType: boardcrypto.SenderAgent,
			SenderID:   sender.ns + "/" + sender.name,
			SenderRun:  sender.runID,
			IsNarrowed: isNarrowed,
			Timestamp:  time.Now().UTC(),
		},
		Plaintext:  plaintext,
		Recipients: recipients,
		SenderCert: sender.cert,
		SenderKey:  sender.signKey,
		CAPub:      sender.caPub,
		Now:        time.Now().UTC(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return env
}

func (f *boardTestFixture) sealArtifact(sender *agentIdentity, boardID, name string, version int32, plaintext []byte, recipients []*boardcrypto.BoardIdentityCert) *boardcrypto.Envelope {
	f.t.Helper()
	env, err := boardcrypto.Seal(boardcrypto.SealParams{
		Header: boardcrypto.CanonicalHeader{
			Kind:            boardcrypto.KindArtifact,
			TenantID:        sender.cert.TenantID,
			BoardID:         boardID,
			SenderType:      boardcrypto.SenderAgent,
			SenderID:        sender.ns + "/" + sender.name,
			SenderRun:       sender.runID,
			ArtifactName:    name,
			ArtifactVersion: version,
			ContentType:     "text/markdown",
			SizeBytes:       int64(len(plaintext)),
			Timestamp:       time.Now().UTC(),
		},
		Plaintext:  plaintext,
		Recipients: recipients,
		SenderCert: sender.cert,
		SenderKey:  sender.signKey,
		CAPub:      sender.caPub,
		Now:        time.Now().UTC(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return env
}

// ---- tests ----

func TestBoardsAPI_DisabledReturns503(t *testing.T) {
	srv := New(k8sfake.NewClientset(), fake.NewClientBuilder().Build())
	// WithBoards with any nil dependency must leave boards disabled.
	srv.WithBoards(nil, nil, nil, nil, nil)
	h := srv.Handler()
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/identity/cert"},
		{http.MethodGet, "/identity/kem-key"},
		{http.MethodGet, "/identity/keys"},
		{http.MethodPost, "/boards"},
		{http.MethodGet, "/boards"},
		{http.MethodGet, "/boards/brd-1/messages"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: got %d, want 503", tc.method, tc.path, rec.Code)
		}
	}
}

func TestBoardsAPI_IdentityCert_KEMKey_SecurityAndExecParity(t *testing.T) {
	f := newBoardTestFixture(t, nil)

	// Missing run header -> 400.
	if rec := f.do(http.MethodPost, "/identity/cert", boardTokA, "", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing run header: got %d, want 400", rec.Code)
	}
	// Wrong SA for run -> 403.
	if rec := f.do(http.MethodPost, "/identity/cert", boardTokB, boardRunA, map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong SA: got %d, want 403", rec.Code)
	}
	// Isolated agent -> 403.
	if rec := f.do(http.MethodPost, "/identity/cert", boardTokIso, boardRunIso, map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("isolated agent: got %d, want 403", rec.Code)
	}
	// Invalid ML-DSA-87 public key -> 400.
	if rec := f.do(http.MethodPost, "/identity/cert", boardTokA, boardRunA, map[string]any{"publicKey": []byte("short")}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad pubkey: got %d, want 400", rec.Code)
	}

	// Happy path cert bootstrap.
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	if err := boardcrypto.VerifyCert(alice.caPub, alice.cert, time.Now()); err != nil {
		t.Fatalf("issued agent cert failed verification: %v", err)
	}
	if alice.cert.PrincipalType != boardcrypto.PrincipalAgent || alice.cert.RunID != boardRunA {
		t.Fatalf("unexpected cert fields: %+v", alice.cert)
	}
	if alice.audit.PrincipalType != boardcrypto.PrincipalKEMAudit || alice.audit.TenantID != "tnt_a" {
		t.Fatalf("unexpected audit cert: %+v", alice.audit)
	}

	// ExecutionStore parity: a Postgres-only run (no AgentRun CRD) resolves identically.
	f.execs.runs["exec-run-alpha-2"] = &execution.Run{
		ID: "exec-run-alpha-2", TenantID: "tnt_a", Namespace: "team-a", AgentName: boardAgentA,
		ParentRunID: boardRunA, Status: execution.RunStatusRunning,
	}
	aliceExec := f.bootstrap(boardTokA, "exec-run-alpha-2", boardAgentA)
	if aliceExec.cert.RunID != "exec-run-alpha-2" || aliceExec.cert.AgentName != boardAgentA {
		t.Fatalf("execution-store run cert mismatch: %+v", aliceExec.cert)
	}

	// Caller can fetch its OWN active KEM private key.
	rec := f.do(http.MethodGet, "/identity/kem-key", boardTokA, boardRunA, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("kem-key status %d: %s", rec.Code, rec.Body.String())
	}
	var kemResp struct {
		Version    int32  `json:"version"`
		KEMID      uint16 `json:"kemId"`
		PrivateKey []byte `json:"privateKey"`
		Cert       []byte `json:"cert"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &kemResp); err != nil {
		t.Fatal(err)
	}
	priv, err := boardcrypto.ParseKEMPrivateKey(kemResp.KEMID, kemResp.PrivateKey)
	if err != nil {
		t.Fatalf("ParseKEMPrivateKey: %v", err)
	}
	if !bytes.Equal(priv.PublicKey().Bytes(), alice.kemCert.PublicKey) {
		t.Fatal("returned KEM private key does not match alice's KEM cert")
	}

	// SECURITY INVARIANT: /identity/kem-key never returns another agent's key or the tenant audit key.
	auditPriv, _, err := f.prov.OpenTenantAuditKey(postgresql.WithTenant(context.Background(), "tnt_a"), "tnt_a", 0)
	if err != nil {
		t.Fatal(err)
	}
	auditPrivBytes, _ := auditPriv.Bytes()
	if bytes.Contains(rec.Body.Bytes(), auditPrivBytes) {
		t.Fatal("SECURITY VIOLATION: tenant audit private key appeared in :8082 response")
	}
	// Passing an extra ?agent=bob query param is ignored: still only returns alice's own key.
	rec2 := f.do(http.MethodGet, "/identity/kem-key?agent=beta&type=audit", boardTokA, boardRunA, nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status %d", rec2.Code)
	}
	var kemResp2 struct {
		Cert []byte `json:"cert"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &kemResp2)
	c2, _ := boardcrypto.DecodeCert(kemResp2.Cert)
	if c2.PrincipalType != boardcrypto.PrincipalKEMAgent || c2.AgentName != boardAgentA {
		t.Fatalf("SECURITY VIOLATION: returned cert for %s/%s (%s) instead of caller alice", c2.Namespace, c2.AgentName, c2.PrincipalType)
	}
	// No audit key route exists on :8082.
	if r404 := f.do(http.MethodGet, "/identity/audit-key", boardTokA, boardRunA, nil); r404.Code != http.StatusNotFound {
		t.Fatalf("/identity/audit-key must be 404, got %d", r404.Code)
	}
}

func TestBoardsAPI_IdentityKeys_BilateralFiltering(t *testing.T) {
	f := newBoardTestFixture(t, nil)
	rec := f.do(http.MethodGet, "/identity/keys?agents=beta,strict-ok,strict-no,isolated,team-b/eve,missing", boardTokA, boardRunA, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Agents []struct {
			Agent string `json:"agent"`
			wireCert
		} `json:"agents"`
		Audit  wireCert `json:"audit"`
		Denied []string `json:"denied"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	gotAllowed := make([]string, len(out.Agents))
	for i, a := range out.Agents {
		gotAllowed[i] = a.Agent
	}
	sort.Strings(gotAllowed)
	wantAllowed := []string{"team-a/beta", "team-a/strict-ok"}
	if !slices.Equal(gotAllowed, wantAllowed) {
		t.Fatalf("allowed peers = %v, want %v", gotAllowed, wantAllowed)
	}
	sort.Strings(out.Denied)
	wantDenied := []string{"isolated", "missing", "strict-no", "team-b/eve"}
	if !slices.Equal(out.Denied, wantDenied) {
		t.Fatalf("denied peers = %v, want %v", out.Denied, wantDenied)
	}
	if out.Audit.Version != 1 || len(out.Audit.Cert) == 0 {
		t.Fatalf("missing active audit cert in /identity/keys response: %+v", out.Audit)
	}
}

func TestBoardsAPI_CreateListGetCloseBoard(t *testing.T) {
	f := newBoardTestFixture(t, nil)

	// Disallowed initial member -> 403.
	if rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "t", "members": []string{"isolated"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("isolated initial member: got %d, want 403", rec.Code)
	}
	// Exceeding tenant maxWakesPerBoard (10) -> 400.
	if rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "t", "maxWakes": 11,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("excessive maxWakes: got %d, want 400", rec.Code)
	}
	// Standing board without name -> 400.
	if rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "t", "kind": "standing",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("standing board without name: got %d, want 400", rec.Code)
	}

	// Create board with alice + bob.
	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "debug prod", "members": []string{boardAgentB},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create board: %d %s", rec.Code, rec.Body.String())
	}
	var created wireBoard
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.ID, boardIDPrefix) || created.MaxWakes != 10 || len(created.Members) != 2 {
		t.Fatalf("unexpected created board: %+v", created)
	}

	// Bob sees it in GET /boards and GET /boards/{id}; Carol (non-member) gets empty list and 404.
	bobList := f.do(http.MethodGet, "/boards", boardTokB, boardRunB, nil)
	if bobList.Code != http.StatusOK || !strings.Contains(bobList.Body.String(), created.ID) {
		t.Fatalf("bob listBoards: %d %s", bobList.Code, bobList.Body.String())
	}
	if r := f.do(http.MethodGet, "/boards/"+created.ID, boardTokC, boardRunC, nil); r.Code != http.StatusNotFound {
		t.Fatalf("non-member getBoard must be 404, got %d", r.Code)
	}
	if r := f.do(http.MethodPost, "/boards/"+created.ID+"/close", boardTokC, boardRunC, nil); r.Code != http.StatusNotFound {
		t.Fatalf("non-member closeBoard must be 404, got %d", r.Code)
	}

	// Close board as alice -> 200 and triggers BoardCloseHook; closing again -> 409.
	if r := f.do(http.MethodPost, "/boards/"+created.ID+"/close", boardTokA, boardRunA, nil); r.Code != http.StatusOK {
		t.Fatalf("closeBoard: %d %s", r.Code, r.Body.String())
	}
	f.wake.mu.Lock()
	closedGot := append([]string(nil), f.wake.closed...)
	f.wake.mu.Unlock()
	if want := created.TenantID + "/" + created.ID; len(closedGot) != 1 || closedGot[0] != want {
		t.Fatalf("BoardCloseHook closed = %v, want [%s]", closedGot, want)
	}
	if r := f.do(http.MethodPost, "/boards/"+created.ID+"/close", boardTokA, boardRunA, nil); r.Code != http.StatusConflict {
		t.Fatalf("re-closeBoard: got %d, want 409", r.Code)
	}
}

func TestBoardsAPI_PostAndReadMessages_SecurityGates(t *testing.T) {
	f := newBoardTestFixture(t, nil)
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	bob := f.bootstrap(boardTokB, boardRunB, boardAgentB)

	// Create board with alice and bob.
	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "collab", "members": []string{boardAgentB},
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// 1. Happy path post + read + decrypt + wake hook.
	env := f.sealMessage(alice, b.ID, "m1", []byte("hello bob"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false)
	postRec := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(env)})
	if postRec.Code != http.StatusCreated {
		t.Fatalf("post message: %d %s", postRec.Code, postRec.Body.String())
	}
	if len(f.wake.events) != 1 || !f.wake.events[0].Wake || !slices.Equal(f.wake.events[0].To, []string{"team-a/beta"}) {
		t.Fatalf("unexpected wake events: %+v", f.wake.events)
	}

	// Bob fetches and decrypts m1.
	bobRead := f.do(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=0", boardTokB, boardRunB, nil)
	if bobRead.Code != http.StatusOK {
		t.Fatalf("bob read: %d %s", bobRead.Code, bobRead.Body.String())
	}
	var readResp struct {
		Messages []wireMessage `json:"messages"`
		MaxSeq   int64         `json:"maxSeq"`
	}
	if err := json.Unmarshal(bobRead.Body.Bytes(), &readResp); err != nil {
		t.Fatal(err)
	}
	if len(readResp.Messages) != 1 || readResp.MaxSeq != 1 {
		t.Fatalf("unexpected readResp: %+v", readResp)
	}
	bobPriv, _, err := f.prov.OpenAgentKEMKey(postgresql.WithTenant(context.Background(), "tnt_a"), "tnt_a", "team-a", boardAgentB, 1)
	if err != nil {
		t.Fatal(err)
	}
	gotEnv, err := readResp.Messages[0].Envelope.toEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	pt, _, err := boardcrypto.Open(gotEnv, boardcrypto.OpenParams{
		CAPub: bob.caPub, TenantID: "tnt_a", BoardID: b.ID,
		SelfID: boardcrypto.AgentRecipientID("team-a", boardAgentB, 1), SelfKey: bobPriv,
	})
	if err != nil || string(pt) != "hello bob" {
		t.Fatalf("bob Open failed: pt=%q err=%v", pt, err)
	}

	// 2. Tampered ciphertext -> 400.
	tampered := toWireEnv(env)
	tampered.Ciphertext = append([]byte(nil), tampered.Ciphertext...)
	tampered.Ciphertext[0] ^= 0xff
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": tampered}); r.Code != http.StatusBadRequest {
		t.Fatalf("tampered ciphertext: got %d, want 400", r.Code)
	}

	// 3. SenderHuman spoofing (even with a valid CA-signed HumanGateway cert!) -> 403.
	hgw, err := boards.NewHumanGateway(f.ca)
	if err != nil {
		t.Fatal(err)
	}
	hCert, err := hgw.CertFor("tnt_a")
	if err != nil {
		t.Fatal(err)
	}
	humanEnv, err := boardcrypto.Seal(boardcrypto.SealParams{
		Header: boardcrypto.CanonicalHeader{
			Kind: boardcrypto.KindMessage, TenantID: "tnt_a", BoardID: b.ID, MsgID: "m-spoof",
			SenderType: boardcrypto.SenderHuman, SenderID: "human:ceo", Timestamp: time.Now().UTC(),
		},
		Plaintext:  []byte("forged human steering"),
		Recipients: []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit},
		SenderCert: hCert, SenderKey: hgw.Key(), CAPub: alice.caPub, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(humanEnv)}); r.Code != http.StatusForbidden {
		t.Fatalf("SenderHuman spoof must be 403, got %d: %s", r.Code, r.Body.String())
	}

	// 4. Cross-agent cert spoofing (bob submits envelope signed by alice's cert) -> 403.
	envFromAlice := f.sealMessage(alice, b.ID, "m-wrong-caller", []byte("x"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokB, boardRunB, map[string]any{"envelope": toWireEnv(envFromAlice)}); r.Code != http.StatusForbidden {
		t.Fatalf("wrong caller cert must be 403, got %d: %s", r.Code, r.Body.String())
	}

	// 5. Missing audit wrap (manually drop audit wrapped key) -> 400/422.
	noAudit := toWireEnv(f.sealMessage(alice, b.ID, "m-no-audit", []byte("x"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false))
	var stripped []wireKey
	for _, k := range noAudit.WrappedKeys {
		if !strings.HasPrefix(k.RecipientID, "audit:") {
			stripped = append(stripped, k)
		}
	}
	noAudit.WrappedKeys = stripped
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": noAudit}); r.Code != http.StatusBadRequest && r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing audit wrap: got %d, want 400/422", r.Code)
	}

	// 6. Stale tenant audit version (rotate audit key to v2, then seal with v1) -> 422!
	if _, err := f.prov.RotateTenantAuditKey(postgresql.WithTenant(context.Background(), "tnt_a"), f.ca, "tnt_a", agentorcav1alpha1.BoardKEMHybrid); err != nil {
		t.Fatal(err)
	}
	staleAuditEnv := f.sealMessage(alice, b.ID, "m-stale-audit", []byte("stale"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(staleAuditEnv)}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale audit wrap must be 422, got %d: %s", r.Code, r.Body.String())
	}
}

func TestBoardsAPI_KEMRotationPreservesHistoricalReadability(t *testing.T) {
	f := newBoardTestFixture(t, nil)
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	bobV1 := f.bootstrap(boardTokB, boardRunB, boardAgentB)

	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "rotation", "members": []string{boardAgentB},
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// Post m1 while bob is on KEM v1.
	m1 := f.sealMessage(alice, b.ID, "m1", []byte("before rotation"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bobV1.kemCert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(m1)}); r.Code != http.StatusCreated {
		t.Fatalf("post m1: %d %s", r.Code, r.Body.String())
	}

	// Rotate bob's KEM key to v2 directly in store (simulating rotation).
	krKey := make([]byte, 32)
	_, _ = rand.Read(krKey)
	bobV2Priv, err := boardcrypto.GenerateKEMKey(agentorcav1alpha1.BoardKEMHybrid)
	if err != nil {
		t.Fatal(err)
	}
	// Use provisioner by inserting v2 via store with same keyring, or simply re-seal via provisioner with expired v1.
	// Easiest: rotate by marking v1 cert expired in store, then calling EnsureAgentKEMKey!
	f.store.mu.Lock()
	for i := range f.store.agentKeys {
		if f.store.agentKeys[i].AgentName == boardAgentB && f.store.agentKeys[i].Version == 1 {
			expiredCert, _ := boardcrypto.DecodeCert(f.store.agentKeys[i].CertBytes)
			expiredCert.NotAfter = time.Now().Add(time.Hour) // within 30d renewal window -> triggers rotation to v2
			reissued, _ := f.ca.Issue(*expiredCert)
			f.store.agentKeys[i].CertBytes = reissued.Encode()
		}
	}
	f.store.mu.Unlock()
	_ = bobV2Priv

	bobV2Cert, err := f.prov.EnsureAgentKEMKey(postgresql.WithTenant(context.Background(), "tnt_a"), f.ca, "tnt_a", "team-a", boardAgentB, agentorcav1alpha1.BoardKEMHybrid)
	if err != nil || bobV2Cert.KeyVersion != 2 {
		t.Fatalf("expected bob KEM v2, got cert=%+v err=%v", bobV2Cert, err)
	}

	// Post m2 wrapped to bob's v2 key.
	m2 := f.sealMessage(alice, b.ID, "m2", []byte("after rotation"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bobV2Cert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(m2)}); r.Code != http.StatusCreated {
		t.Fatalf("post m2: %d %s", r.Code, r.Body.String())
	}

	// Bob lists messages and receives BOTH m1 (v1) and m2 (v2).
	listRec := f.do(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=0", boardTokB, boardRunB, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", listRec.Code, listRec.Body.String())
	}
	var resp struct {
		Messages []wireMessage `json:"messages"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &resp)
	if len(resp.Messages) != 2 {
		t.Fatalf("bob must see both pre- and post-rotation messages, got %d", len(resp.Messages))
	}

	// Bob fetches historical v1 key and active v2 key via /identity/kem-key?version=<v> and decrypts both!
	wantPlaintexts := []string{"before rotation", "after rotation"}
	for i, wm := range resp.Messages {
		kr := f.do(http.MethodGet, fmt.Sprintf("/identity/kem-key?version=%d", wm.MyKey.KeyVersion), boardTokB, boardRunB, nil)
		if kr.Code != http.StatusOK {
			t.Fatalf("kem-key?version=%d: %d %s", wm.MyKey.KeyVersion, kr.Code, kr.Body.String())
		}
		var kResp struct {
			Version    int32  `json:"version"`
			KEMID      uint16 `json:"kemId"`
			PrivateKey []byte `json:"privateKey"`
		}
		_ = json.Unmarshal(kr.Body.Bytes(), &kResp)
		priv, err := boardcrypto.ParseKEMPrivateKey(kResp.KEMID, kResp.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		env, err := wm.Envelope.toEnvelope()
		if err != nil {
			t.Fatal(err)
		}
		pt, _, err := boardcrypto.Open(env, boardcrypto.OpenParams{
			CAPub: bobV1.caPub, TenantID: "tnt_a", BoardID: b.ID,
			SelfID: wm.MyKey.RecipientID, SelfKey: priv,
		})
		if err != nil || string(pt) != wantPlaintexts[i] {
			t.Fatalf("msg %d (v%d): pt=%q want=%q err=%v", i, wm.MyKey.KeyVersion, pt, wantPlaintexts[i], err)
		}
	}
}

func TestBoardsAPI_InviteAndShareHistoryRewrap(t *testing.T) {
	f := newBoardTestFixture(t, nil)
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	bob := f.bootstrap(boardTokB, boardRunB, boardAgentB)
	carol := f.bootstrap(boardTokC, boardRunC, boardAgentC)

	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "invite-test", "members": []string{boardAgentB},
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// Post non-narrowed m1, narrowed m2 (alice-only), and non-narrowed artifact report.md.
	m1 := f.sealMessage(alice, b.ID, "m1", []byte("shared history"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(m1)}); r.Code != http.StatusCreated {
		t.Fatalf("post m1: %d %s", r.Code, r.Body.String())
	}
	m2 := f.sealMessage(alice, b.ID, "m2", []byte("alice secret"), []*boardcrypto.BoardIdentityCert{alice.kemCert, alice.audit}, true)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(m2)}); r.Code != http.StatusCreated {
		t.Fatalf("post m2: %d %s", r.Code, r.Body.String())
	}
	a1 := f.sealArtifact(alice, b.ID, "report.md", 1, []byte("# Report"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit})
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(a1)}); r.Code != http.StatusCreated {
		t.Fatalf("post a1: %d %s", r.Code, r.Body.String())
	}

	// Alice re-wraps m1 and report.md@1 for Carol.
	alicePriv, _, err := f.prov.OpenAgentKEMKey(postgresql.WithTenant(context.Background(), "tnt_a"), "tnt_a", "team-a", boardAgentA, 1)
	if err != nil {
		t.Fatal(err)
	}
	openP := boardcrypto.OpenParams{
		CAPub: alice.caPub, TenantID: "tnt_a", BoardID: b.ID,
		SelfID: boardcrypto.AgentRecipientID("team-a", boardAgentA, 1), SelfKey: alicePriv,
	}
	rwM1, err := boardcrypto.RewrapDEK(m1, openP, carol.kemCert, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rwA1, err := boardcrypto.RewrapDEK(a1, openP, carol.kemCert, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	carolRecip := boardcrypto.AgentRecipientID("team-a", boardAgentC, carol.kemCert.KeyVersion)
	grant := &boardcrypto.RewrapGrant{
		TenantID: "tnt_a", BoardID: b.ID, TargetID: carolRecip,
		MsgIDs: []string{"m1"}, ArtifactRefs: []string{"report.md@1"},
		KeysSHA384: boardcrypto.RewrapKeysDigest([]boardcrypto.WrappedKey{rwM1, rwA1}),
		Timestamp:  time.Now().UTC(), SenderCert: alice.cert,
	}
	if err := boardcrypto.SignGrant(grant, alice.signKey); err != nil {
		t.Fatal(err)
	}
	wireGrant := &wireRewrapGrant{
		TenantID: grant.TenantID, BoardID: grant.BoardID, TargetID: grant.TargetID,
		MsgIDs: grant.MsgIDs, ArtifactRefs: grant.ArtifactRefs, KeysSHA384: grant.KeysSHA384,
		Timestamp: grant.Timestamp, SenderCert: grant.SenderCert.Encode(), Signature: grant.Signature,
	}
	msgKeys := map[string]wireKey{
		"m1": {RecipientID: rwM1.RecipientID, KEMID: rwM1.KEMID, KeyVersion: rwM1.KeyVersion, WrappedDEK: rwM1.WrappedDEK},
	}
	artKeys := []wireArtifactRewrap{{
		Name: "report.md", Version: 1,
		Key: wireKey{RecipientID: rwA1.RecipientID, KEMID: rwA1.KEMID, KeyVersion: rwA1.KeyVersion, WrappedDEK: rwA1.WrappedDEK},
	}}

	// Tampered grant digest -> rejected (400).
	badGrant := *wireGrant
	badGrant.KeysSHA384 = "deadbeef"
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/invite", boardTokA, boardRunA, map[string]any{
		"agent": boardAgentC, "shareHistory": true, "grant": &badGrant, "messageKeys": msgKeys, "artifactKeys": artKeys,
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("tampered grant must be 400, got %d: %s", r.Code, r.Body.String())
	}

	// Valid invite -> 200.
	invRec := f.do(http.MethodPost, "/boards/"+b.ID+"/invite", boardTokA, boardRunA, map[string]any{
		"agent": boardAgentC, "shareHistory": true, "grant": wireGrant, "messageKeys": msgKeys, "artifactKeys": artKeys,
	})
	if invRec.Code != http.StatusOK {
		t.Fatalf("invite failed: %d %s", invRec.Code, invRec.Body.String())
	}

	// Carol reads messages -> gets m1 (NOT narrowed m2!) and decrypts with Rewrapped key.
	carolPriv, _, err := f.prov.OpenAgentKEMKey(postgresql.WithTenant(context.Background(), "tnt_a"), "tnt_a", "team-a", boardAgentC, 1)
	if err != nil {
		t.Fatal(err)
	}
	cMsgsRec := f.do(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=0", boardTokC, boardRunC, nil)
	if cMsgsRec.Code != http.StatusOK {
		t.Fatalf("carol messages: %d %s", cMsgsRec.Code, cMsgsRec.Body.String())
	}
	var cMsgs struct {
		Messages []wireMessage `json:"messages"`
	}
	_ = json.Unmarshal(cMsgsRec.Body.Bytes(), &cMsgs)
	if len(cMsgs.Messages) != 1 || cMsgs.Messages[0].MsgID != "m1" || cMsgs.Messages[0].Rewrapped == nil {
		t.Fatalf("carol should see only re-wrapped m1, got: %+v", cMsgs.Messages)
	}
	env1, _ := cMsgs.Messages[0].Envelope.toEnvelope()
	rw := cMsgs.Messages[0].Rewrapped
	pt, _, err := boardcrypto.Open(env1, boardcrypto.OpenParams{
		CAPub: carol.caPub, TenantID: "tnt_a", BoardID: b.ID, SelfID: carolRecip, SelfKey: carolPriv,
		Rewrapped: &boardcrypto.WrappedKey{RecipientID: rw.RecipientID, KEMID: rw.KEMID, KeyVersion: rw.KeyVersion, WrappedDEK: rw.WrappedDEK},
	})
	if err != nil || string(pt) != "shared history" {
		t.Fatalf("carol Open m1: pt=%q err=%v", pt, err)
	}

	// Carol reads re-wrapped artifact report.md.
	cArtRec := f.do(http.MethodGet, "/boards/"+b.ID+"/artifacts/report.md", boardTokC, boardRunC, nil)
	if cArtRec.Code != http.StatusOK {
		t.Fatalf("carol artifact: %d %s", cArtRec.Code, cArtRec.Body.String())
	}
	var cArt wireArtifact
	_ = json.Unmarshal(cArtRec.Body.Bytes(), &cArt)
	aEnv, _ := cArt.Envelope.toEnvelope()
	aPT, _, err := boardcrypto.Open(aEnv, boardcrypto.OpenParams{
		CAPub: carol.caPub, TenantID: "tnt_a", BoardID: b.ID, SelfID: carolRecip, SelfKey: carolPriv,
		Rewrapped: &boardcrypto.WrappedKey{RecipientID: cArt.Rewrapped.RecipientID, KEMID: cArt.Rewrapped.KEMID, KeyVersion: cArt.Rewrapped.KeyVersion, WrappedDEK: cArt.Rewrapped.WrappedDEK},
	})
	if err != nil || string(aPT) != "# Report" {
		t.Fatalf("carol Open artifact: pt=%q err=%v", aPT, err)
	}
}

func TestBoardsAPI_Artifacts_VersioningAndAuditGate(t *testing.T) {
	f := newBoardTestFixture(t, nil)
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	bob := f.bootstrap(boardTokB, boardRunB, boardAgentB)

	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "artifacts", "members": []string{boardAgentB},
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// Next version starts at 1.
	nvRec := f.do(http.MethodGet, "/boards/"+b.ID+"/artifacts/spec.md/next-version", boardTokA, boardRunA, nil)
	if nvRec.Code != http.StatusOK || !strings.Contains(nvRec.Body.String(), `"nextVersion":1`) {
		t.Fatalf("next-version: %d %s", nvRec.Code, nvRec.Body.String())
	}

	// Auto-increment version (ArtifactVersion == 0) -> assigns v1 then v2.
	a1 := f.sealArtifact(alice, b.ID, "spec.md", 0, []byte("v1 content"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit})
	r1 := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(a1)})
	if r1.Code != http.StatusCreated || !strings.Contains(r1.Body.String(), `"version":1`) {
		t.Fatalf("post v1: %d %s", r1.Code, r1.Body.String())
	}
	a2 := f.sealArtifact(alice, b.ID, "spec.md", 0, []byte("v2 content"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit})
	r2 := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(a2)})
	if r2.Code != http.StatusCreated || !strings.Contains(r2.Body.String(), `"version":2`) {
		t.Fatalf("post v2: %d %s", r2.Code, r2.Body.String())
	}

	// Explicit stale version (1 when next is 3) -> 409 Conflict.
	aStale := f.sealArtifact(alice, b.ID, "spec.md", 1, []byte("conflict"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit})
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(aStale)}); r.Code != http.StatusConflict {
		t.Fatalf("stale artifact version: got %d, want 409", r.Code)
	}

	// List artifacts returns both v1 and v2; get latest returns v2; get ?version=1 returns v1.
	listRec := f.do(http.MethodGet, "/boards/"+b.ID+"/artifacts", boardTokB, boardRunB, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list artifacts: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Artifacts []wireArtifactMeta `json:"artifacts"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Artifacts) != 2 {
		t.Fatalf("expected 2 artifact versions, got %d", len(listResp.Artifacts))
	}
	latestRec := f.do(http.MethodGet, "/boards/"+b.ID+"/artifacts/spec.md", boardTokB, boardRunB, nil)
	var latest wireArtifact
	_ = json.Unmarshal(latestRec.Body.Bytes(), &latest)
	if latest.Version != 2 {
		t.Fatalf("latest version = %d, want 2", latest.Version)
	}
	v1Rec := f.do(http.MethodGet, "/boards/"+b.ID+"/artifacts/spec.md?version=1", boardTokB, boardRunB, nil)
	var gotV1 wireArtifact
	_ = json.Unmarshal(v1Rec.Body.Bytes(), &gotV1)
	if gotV1.Version != 1 {
		t.Fatalf("version=1 got %d", gotV1.Version)
	}

	// Rotate audit key -> artifact sealed with stale audit key rejected with 422.
	if _, err := f.prov.RotateTenantAuditKey(postgresql.WithTenant(context.Background(), "tnt_a"), f.ca, "tnt_a", agentorcav1alpha1.BoardKEMHybrid); err != nil {
		t.Fatal(err)
	}
	aBadAudit := f.sealArtifact(alice, b.ID, "spec.md", 3, []byte("v3"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit})
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(aBadAudit)}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale audit wrap on artifact must be 422, got %d: %s", r.Code, r.Body.String())
	}
}

func TestBoardsAPI_LongPoll_CapAndEarlyWakeup(t *testing.T) {
	// Strict 25s cap & invalid wait parsing.
	if d, err := parseBoardWait("999"); err != nil || d != 25*time.Second {
		t.Fatalf("parseBoardWait(999) = (%v, %v), want (25s, nil)", d, err)
	}
	if _, err := parseBoardWait("NaN"); err == nil {
		t.Fatal("parseBoardWait(NaN) must fail")
	}
	if _, err := parseBoardWait("-5"); err == nil {
		t.Fatal("parseBoardWait(-5) must fail")
	}

	// End-to-end Redis pub/sub early wakeup via miniredis.
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	f := newBoardTestFixture(t, boards.NewRedisNotifier(rdb))
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	bob := f.bootstrap(boardTokB, boardRunB, boardAgentB)

	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "longpoll", "members": []string{boardAgentB},
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// Start long-poll with wait=60 (capped to 25s) and post after 80ms; must wake early.
	start := time.Now()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.do(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=0&wait=60", boardTokB, boardRunB, nil)
	}()

	time.Sleep(80 * time.Millisecond)
	env := f.sealMessage(alice, b.ID, "m-wake", []byte("ping"), []*boardcrypto.BoardIdentityCert{alice.kemCert, bob.kemCert, alice.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokA, boardRunA, map[string]any{"envelope": toWireEnv(env)}); r.Code != http.StatusCreated {
		t.Fatalf("post wake msg: %d %s", r.Code, r.Body.String())
	}

	select {
	case lpRec := <-done:
		if lpRec.Code != http.StatusOK {
			t.Fatalf("long-poll status %d: %s", lpRec.Code, lpRec.Body.String())
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("long-poll did not wake early via Redis pub/sub (took %v)", elapsed)
		}
		var out struct {
			Messages []wireMessage `json:"messages"`
		}
		_ = json.Unmarshal(lpRec.Body.Bytes(), &out)
		if len(out.Messages) != 1 || out.Messages[0].MsgID != "m-wake" {
			t.Fatalf("unexpected long-poll result: %+v", out.Messages)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll timed out")
	}

	// Clean context cancellation returns immediately.
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=1&wait=25", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer tok-bob")
	req.Header.Set(boardRunHeader, boardRunB)
	cancelDone := make(chan struct{})
	go func() {
		f.handler.ServeHTTP(httptest.NewRecorder(), req)
		close(cancelDone)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-cancelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not unblock on context cancellation")
	}
}

type failingNotifier struct{}

func (failingNotifier) Publish(context.Context, string, boards.Event) error {
	return fmt.Errorf("redis unavailable")
}

func (failingNotifier) Subscribe(context.Context, string, string) (<-chan boards.Event, func(), error) {
	return nil, nil, fmt.Errorf("redis unavailable")
}

func TestBoardsAPI_ReadOnly_CrossTenant_AndNotifierFallback(t *testing.T) {
	f := newBoardTestFixture(t, failingNotifier{})
	alice := f.bootstrap(boardTokA, boardRunA, boardAgentA)
	carol := f.bootstrap(boardTokC, boardRunC, boardAgentC)

	rec := f.do(http.MethodPost, "/boards", boardTokA, boardRunA, map[string]any{
		"topic": "rbac-test",
	})
	var b wireBoard
	_ = json.Unmarshal(rec.Body.Bytes(), &b)

	// Invite Carol as read_only (no history).
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/invite", boardTokA, boardRunA, map[string]any{
		"agent": boardAgentC, "role": boardRoleReadOnly,
	}); r.Code != http.StatusOK {
		t.Fatalf("invite read_only: %d %s", r.Code, r.Body.String())
	}

	// Read-only member can GET board and messages (even when notifier.Subscribe fails -> short wait returns 200).
	if r := f.do(http.MethodGet, "/boards/"+b.ID, boardTokC, boardRunC, nil); r.Code != http.StatusOK {
		t.Fatalf("read_only getBoard: %d", r.Code)
	}
	if r := f.do(http.MethodGet, "/boards/"+b.ID+"/messages?after_seq=0&wait=0.05", boardTokC, boardRunC, nil); r.Code != http.StatusOK {
		t.Fatalf("long-poll fallback with failing notifier: %d %s", r.Code, r.Body.String())
	}

	// Read-only member cannot post messages, invite, post artifacts, or close.
	carolMsg := f.sealMessage(carol, b.ID, "m-ro", []byte("nope"), []*boardcrypto.BoardIdentityCert{alice.kemCert, carol.kemCert, carol.audit}, false)
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/messages", boardTokC, boardRunC, map[string]any{"envelope": toWireEnv(carolMsg)}); r.Code != http.StatusForbidden {
		t.Fatalf("read_only post message: got %d, want 403", r.Code)
	}
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/invite", boardTokC, boardRunC, map[string]any{"agent": boardAgentB}); r.Code != http.StatusForbidden {
		t.Fatalf("read_only invite: got %d, want 403", r.Code)
	}
	carolArt := f.sealArtifact(carol, b.ID, "x.txt", 1, []byte("nope"), []*boardcrypto.BoardIdentityCert{alice.kemCert, carol.kemCert, carol.audit})
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/artifacts", boardTokC, boardRunC, map[string]any{"envelope": toWireEnv(carolArt)}); r.Code != http.StatusForbidden {
		t.Fatalf("read_only post artifact: got %d, want 403", r.Code)
	}
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/close", boardTokC, boardRunC, nil); r.Code != http.StatusForbidden {
		t.Fatalf("read_only close: got %d, want 403", r.Code)
	}

	// Cross-tenant caller (eve in team-b / tnt_b) gets 404 on team-a board.
	if r := f.do(http.MethodGet, "/boards/"+b.ID, boardTokEve, boardRunEve, nil); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant getBoard must be 404, got %d", r.Code)
	}
	if r := f.do(http.MethodPost, "/boards/"+b.ID+"/close", boardTokEve, boardRunEve, nil); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant closeBoard must be 404, got %d", r.Code)
	}
}
