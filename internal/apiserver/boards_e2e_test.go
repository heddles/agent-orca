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
	"bufio"
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	ostypes "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1/types"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/connections"
	"github.com/heddles/agent-orca/internal/controller"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/router"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	e2eBoardNS         = "team-boards"
	e2eAgentClaude     = "claude-coder"
	e2eAgentAgy        = "agy-reviewer"
	e2eAgentGamma      = "gamma-observer"
	e2eAgentOutside    = "outsider"
	e2eAgentIso        = "isolated-vault"
	e2eAgentRestA      = "restricted-a"
	e2eAgentRestB      = "restricted-b"
	e2eTestTenantID    = "tnt_01960000-0000-7000-8000-00000000e2e1"
	e2eRawJWT          = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJwb2QtcmF3LWp3dCJ9.c2lnbmF0dXJl"
	e2eContentTypeText = "text/plain"
)

var e2eJWTRe = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)

// ---- in-memory store extending uiMemBoardStore with budget-cap ReserveWake + DB tamper helpers ----

type e2eBoardStore struct {
	*uiMemBoardStore
}

func newE2EBoardStore() *e2eBoardStore {
	return &e2eBoardStore{uiMemBoardStore: newUIMemBoardStore()}
}

func (s *e2eBoardStore) ReserveWake(_ context.Context, r postgresql.WakeRequest) (*postgresql.BoardWake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[r.BoardID]
	if !ok {
		return nil, postgresql.ErrBoardNotFound
	}
	var mem *postgresql.BoardMember
	for i := range s.members[r.BoardID] {
		if s.members[r.BoardID][i].Namespace == r.Namespace && s.members[r.BoardID][i].AgentName == r.AgentName {
			mem = &s.members[r.BoardID][i]
			break
		}
	}
	now := time.Now().UTC()
	status, reason := postgresql.WakePending, ""
	switch {
	case mem == nil:
		status, reason = postgresql.WakeBlocked, "not a board member"
	case b.Status != postgresql.BoardOpen:
		status, reason = postgresql.WakeBlocked, "board is "+b.Status
	case b.WakeCount >= b.MaxWakes:
		status, reason = postgresql.WakeBlocked, "maxWakesPerBoard reached"
	case b.BudgetMaxUSD > 0 && b.SpentUSD >= b.BudgetMaxUSD:
		status, reason = postgresql.WakeBlocked, "board budget exhausted"
	case mem.ActiveWakeRunID != "":
		status, reason = postgresql.WakeCoalesced, "wake already in flight"
	}
	w := postgresql.BoardWake{
		ID: r.WakeID, TenantID: b.TenantID, BoardID: r.BoardID, Namespace: r.Namespace,
		AgentName: r.AgentName, TriggerMsgID: r.TriggerMsgID, Status: status, Reason: reason, CreatedAt: now,
	}
	if status == postgresql.WakePending {
		b.WakeCount++
		mem.ActiveWakeRunID = "wake:" + r.WakeID
	} else {
		w.CompletedAt = &now
	}
	s.wakes[r.BoardID] = append([]postgresql.BoardWake{w}, s.wakes[r.BoardID]...)
	cp := w
	return &cp, nil
}

func (s *e2eBoardStore) rawMessage(boardID string, seq int64) (postgresql.BoardMessage, []postgresql.BoardWrappedKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range s.messages[boardID] {
		if msg.Seq == seq {
			keys := append([]postgresql.BoardWrappedKey(nil), s.msgKeys[boardID][msg.MsgID]...)
			return msg, keys, true
		}
	}
	return postgresql.BoardMessage{}, nil, false
}

func (s *e2eBoardStore) tamperMessageCiphertext(boardID string, seq int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.messages[boardID] {
		if s.messages[boardID][i].Seq == seq && len(s.messages[boardID][i].Ciphertext) > 0 {
			ct := append([]byte(nil), s.messages[boardID][i].Ciphertext...)
			ct[0] ^= 0xff
			s.messages[boardID][i].Ciphertext = ct
			return true
		}
	}
	return false
}

func (s *e2eBoardStore) tamperMessageSignature(boardID string, seq int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.messages[boardID] {
		if s.messages[boardID][i].Seq == seq && len(s.messages[boardID][i].Signature) > 0 {
			sig := append([]byte(nil), s.messages[boardID][i].Signature...)
			sig[len(sig)-1] ^= 0xff
			s.messages[boardID][i].Signature = sig
			return true
		}
	}
	return false
}

// ---- in-memory OpenShell Gateway for persistent board sandbox & token refresh E2E ----

type e2eExecRecord struct {
	Sandbox string
	Command []string
	Env     map[string]string
}

type e2eGateway struct {
	mu           sync.Mutex
	sandboxes    map[string]*osv1.Sandbox
	specs        map[string]*osv1.SandboxSpec
	labels       map[string]map[string]string
	profiles     map[string]*osv1.ProviderProfile
	providers    map[string]*osv1.Provider
	deletedSBs   []string
	deletedProvs []map[string]string
	execs        []e2eExecRecord
	pollOutput   string
	pollExit     *int32 // nil -> running; non-nil -> exited with code
}

func newE2EGateway() *e2eGateway {
	return &e2eGateway{
		sandboxes: map[string]*osv1.Sandbox{},
		specs:     map[string]*osv1.SandboxSpec{},
		labels:    map[string]map[string]string{},
		profiles:  map[string]*osv1.ProviderProfile{},
		providers: map[string]*osv1.Provider{},
	}
}

var _ openshell.Gateway = (*e2eGateway)(nil)

func (g *e2eGateway) Create(_ context.Context, name string, spec *osv1.SandboxSpec, labels map[string]string) (*osv1.Sandbox, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sb, ok := g.sandboxes[name]; ok {
		return sb, nil
	}
	sb := &osv1.Sandbox{
		Name:   name,
		Status: osv1.SandboxStatus{Phase: osv1.SandboxReady},
	}
	g.sandboxes[name] = sb
	g.specs[name] = spec
	cp := make(map[string]string, len(labels))
	maps.Copy(cp, labels)
	g.labels[name] = cp
	return sb, nil
}

func (g *e2eGateway) Get(_ context.Context, name string) (*osv1.Sandbox, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sb, ok := g.sandboxes[name]
	if !ok {
		return nil, &ostypes.StatusError{Code: ostypes.ErrorNotFound, Message: "sandbox not found: " + name}
	}
	return sb, nil
}

func (g *e2eGateway) Delete(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.sandboxes, name)
	delete(g.specs, name)
	g.deletedSBs = append(g.deletedSBs, name)
	return nil
}

func (g *e2eGateway) MainProcessLogs(context.Context, *osv1.Sandbox) (string, error) { return "", nil }
func (g *e2eGateway) SandboxNamespace() string                                       { return "openshell" }

func (g *e2eGateway) EnsureProfile(_ context.Context, profile *osv1.ProviderProfile) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.profiles[profile.ID] = profile
	return nil
}

func (g *e2eGateway) EnsureProvider(_ context.Context, provider *osv1.Provider) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	cp := *provider
	cp.Spec.Credentials = make(map[string]string, len(provider.Spec.Credentials))
	maps.Copy(cp.Spec.Credentials, provider.Spec.Credentials)
	g.providers[provider.Name] = &cp
	return nil
}

func (g *e2eGateway) DeleteProviders(_ context.Context, labels map[string]string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedProvs = append(g.deletedProvs, labels)
	for name, p := range g.providers {
		match := true
		for k, v := range labels {
			if p.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			delete(g.providers, name)
		}
	}
	return nil
}

func (g *e2eGateway) PendingDrafts(context.Context, string) ([]osv1.PolicyChunk, error) {
	return nil, nil
}
func (g *e2eGateway) ApproveDraft(context.Context, string, string, string) error { return nil }
func (g *e2eGateway) RejectDraft(context.Context, string, string, string) error  { return nil }
func (g *e2eGateway) Decisions(context.Context, string, time.Time) ([]openshell.Decision, error) {
	return nil, nil
}

func (g *e2eGateway) Exec(_ context.Context, sandbox string, command []string, opts openshell.ExecOptions) (*openshell.ExecResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	envCopy := make(map[string]string, len(opts.Env))
	maps.Copy(envCopy, opts.Env)
	g.execs = append(g.execs, e2eExecRecord{
		Sandbox: sandbox,
		Command: append([]string(nil), command...),
		Env:     envCopy,
	})
	joined := strings.Join(command, " ")
	// Handle openshell.PollJob probe scripts cleanly.
	if strings.Contains(joined, "state=running") || strings.Contains(joined, "state=exited") {
		var out strings.Builder
		if g.pollExit != nil {
			fmt.Fprintf(&out, "state=exited\ncode=%d\n---OUTPUT---\n%s", *g.pollExit, g.pollOutput)
		} else {
			fmt.Fprintf(&out, "state=running\n---OUTPUT---\n%s", g.pollOutput)
		}
		return &openshell.ExecResult{ExitCode: 0, Stdout: []byte(out.String())}, nil
	}
	return &openshell.ExecResult{ExitCode: 0}, nil
}

// ---- full in-process E2E rig ----

type boardsE2ERig struct {
	t         *testing.T
	ns        string
	tenantID  string
	store     *e2eBoardStore
	prov      *boards.Provisioner
	ca        *boardcrypto.CA
	gw        *boards.HumanGateway
	notifier  *boards.MemNotifier
	reclaimer *compute.IdleReclaimer
	sandboxGW *e2eGateway
	wake      *boards.WakeDispatcher
	crd       client.Client
	k8s       *k8sfake.Clientset
	audit     *fakeAudit
	internal  *Server
	intSrv    *httptest.Server
	ui        *UIServer
	uiSrv     *httptest.Server
	scheme    *runtime.Scheme

	mu        sync.Mutex
	saTokens  map[string]string // bearer token -> "system:serviceaccount:<ns>:<sa>"
	viewerID  *TenantIdentity
	runnerID  *TenantIdentity
	llmSrvURL string
}

func newBoardsE2ERig(t *testing.T, kemName string, extraObjs ...client.Object) *boardsE2ERig {
	t.Helper()
	store := newE2EBoardStore()
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	kr, err := connections.NewKeyring("k1", map[string][]byte{"k1": kek})
	if err != nil {
		t.Fatal(err)
	}
	prov, err := boards.NewProvisioner(kr, store)
	if err != nil {
		t.Fatal(err)
	}
	pctx := postgresql.WithPlatform(context.Background())
	ca, err := prov.EnsureCA(pctx)
	if err != nil {
		t.Fatal(err)
	}
	humanGW, err := boards.NewHumanGateway(ca)
	if err != nil {
		t.Fatal(err)
	}
	notifier := boards.NewMemNotifier()
	sandboxGW := newE2EGateway()
	reclaimer := compute.NewIdleReclaimer()

	scheme := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	if kemName == "" {
		kemName = agentorcav1alpha1.BoardKEMHybrid
	}
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "e2e-tenant",
			Labels: map[string]string{tenancy.LabelTenantID: e2eTestTenantID},
		},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			TenantID:          e2eTestTenantID,
			AllowedNamespaces: []string{e2eBoardNS},
			Boards: &agentorcav1alpha1.TenantBoardsSpec{
				DefaultPolicy:    agentorcav1alpha1.BoardPolicyTenant,
				KEM:              kemName,
				MaxWakesPerBoard: 20,
				IdleSandboxTTL:   &metav1.Duration{Duration: 15 * time.Minute},
			},
		},
	}

	mkSandboxAgent := func(name, harness string, cmd []string, bspec *agentorcav1alpha1.AgentBoardsSpec) *agentorcav1alpha1.Agent {
		return &agentorcav1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: e2eBoardNS,
				Labels:    map[string]string{tenancy.LabelTenantID: e2eTestTenantID},
			},
			Spec: agentorcav1alpha1.AgentSpec{
				ModelSelectorRef: "default-selector",
				NetworkIsolation: &agentorcav1alpha1.NetworkIsolationSpec{SplitPod: true},
				Runtime: agentorcav1alpha1.AgentRuntime{
					OCIRef:    "ghcr.io/heddles/agent-orca/sandbox:latest",
					Framework: "openai-compatible",
					InputMode: "env",
					Harness:   harness,
					Command:   cmd,
					Sandbox:   &agentorcav1alpha1.SandboxSpec{Provider: agentorcav1alpha1.SandboxProviderOpenShell},
				},
				Boards: bspec,
			},
		}
	}

	claudeAgent := mkSandboxAgent(e2eAgentClaude, openshell.HarnessClaudeCode, []string{"claude", "-p", "collaborate", "--output-format", "stream-json"}, nil)
	agyAgent := mkSandboxAgent(e2eAgentAgy, openshell.HarnessAgy, []string{"agy", "-p", "review", "--output-format", "stream-json"}, nil)
	gammaAgent := mkSandboxAgent(e2eAgentGamma, openshell.HarnessClaudeCode, []string{"claude", "-p", "observe"}, nil)
	outsiderAgent := mkSandboxAgent(e2eAgentOutside, openshell.HarnessClaudeCode, []string{"claude", "-p", "outside"}, nil)
	isoAgent := mkSandboxAgent(e2eAgentIso, openshell.HarnessClaudeCode, []string{"claude", "-p", "secret"}, &agentorcav1alpha1.AgentBoardsSpec{
		Policy: agentorcav1alpha1.BoardPolicyIsolated,
	})
	restA := mkSandboxAgent(e2eAgentRestA, openshell.HarnessClaudeCode, []string{"claude", "-p", "rest-a"}, &agentorcav1alpha1.AgentBoardsSpec{
		Policy:     agentorcav1alpha1.BoardPolicyRestricted,
		AllowPeers: []string{e2eAgentClaude},
	})
	restB := mkSandboxAgent(e2eAgentRestB, openshell.HarnessClaudeCode, []string{"claude", "-p", "rest-b"}, &agentorcav1alpha1.AgentBoardsSpec{
		Policy:     agentorcav1alpha1.BoardPolicyRestricted,
		AllowPeers: []string{e2eAgentRestA},
	})

	objs := make([]client.Object, 0, 8+len(extraObjs))
	objs = append(objs, tc, claudeAgent, agyAgent, gammaAgent, outsiderAgent, isoAgent, restA, restB)
	objs = append(objs, extraObjs...)
	crd := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentorcav1alpha1.AgentRun{}).
		WithObjects(objs...).
		Build()

	wake := &boards.WakeDispatcher{
		Store:         store,
		Client:        crd,
		Sandboxes:     sandboxGW,
		IdleReclaimer: reclaimer,
		Async:         false,
	}

	rig := &boardsE2ERig{
		t:         t,
		ns:        e2eBoardNS,
		tenantID:  e2eTestTenantID,
		store:     store,
		prov:      prov,
		ca:        ca,
		gw:        humanGW,
		notifier:  notifier,
		reclaimer: reclaimer,
		sandboxGW: sandboxGW,
		wake:      wake,
		crd:       crd,
		scheme:    scheme,
		saTokens:  map[string]string{},
		viewerID: &TenantIdentity{
			TenantID: e2eTestTenantID, TenantName: "e2e-tenant", Namespaces: []string{e2eBoardNS},
			Roles: tenancy.RoleViewer.Expand(), UserID: "auditor@example.com",
		},
		runnerID: &TenantIdentity{
			TenantID: e2eTestTenantID, TenantName: "e2e-tenant", Namespaces: []string{e2eBoardNS},
			Roles: tenancy.RoleRunner.Expand(), UserID: "lead@example.com",
		},
	}

	k8s := k8sfake.NewClientset()
	k8s.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		tr := action.(clienttesting.CreateAction).GetObject().(*authv1.TokenReview)
		rig.mu.Lock()
		user, ok := rig.saTokens[tr.Spec.Token]
		rig.mu.Unlock()
		if ok {
			tr.Status = authv1.TokenReviewStatus{
				Authenticated: true,
				User:          authv1.UserInfo{Username: user},
			}
		} else {
			tr.Status = authv1.TokenReviewStatus{Authenticated: false}
		}
		return true, tr, nil
	})
	rig.k8s = k8s

	// Internal API server (:8082)
	internal := New(k8s, crd)
	internal.WithBoards(store, prov, ca, notifier, wake)
	intMux := http.NewServeMux()
	intMux.HandleFunc("/identity/", internal.handleIdentity)
	intMux.HandleFunc("/boards", internal.handleBoards)
	intMux.HandleFunc("/boards/", internal.handleBoards)
	intSrv := httptest.NewServer(intMux)
	t.Cleanup(intSrv.Close)
	rig.internal = internal
	rig.intSrv = intSrv

	// UI API server (:8083)
	audit := &fakeAudit{}
	ui := &UIServer{
		crdClient:  crd,
		boardStore: store,
		audit:      audit,
	}
	ui.WithBoards(&BoardsRuntime{
		Provisioner:  prov,
		CA:           ca,
		HumanGateway: humanGW,
		Notifier:     notifier,
		Wake:         wake,
	})
	uiMux := http.NewServeMux()
	ui.registerBoardRoutes(uiMux)
	// Inject caller identity from X-Test-Role header ("viewer" or "runner") for HTTP tests.
	uiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := r.Header.Get("X-Test-Role")
		if role == "" {
			role = r.URL.Query().Get("role")
		}
		switch role {
		case "viewer":
			r = r.WithContext(contextWithTenant(r.Context(), rig.viewerID))
		case "runner":
			r = r.WithContext(contextWithTenant(r.Context(), rig.runnerID))
		}
		uiMux.ServeHTTP(w, r)
	})
	uiSrv := httptest.NewServer(uiHandler)
	t.Cleanup(uiSrv.Close)
	rig.audit = audit
	rig.ui = ui
	rig.uiSrv = uiSrv

	return rig
}

func (rig *boardsE2ERig) newRouterForAgent(agentName, runName string) (*router.Router, string) {
	rig.t.Helper()
	ctx := context.Background()
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runName,
			Namespace: rig.ns,
			Labels:    map[string]string{tenancy.LabelTenantID: rig.tenantID},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: agentName,
			Input:    "collaborate on board",
		},
	}
	if err := rig.crd.Create(ctx, run); err != nil {
		rig.t.Fatalf("creating AgentRun %s: %v", runName, err)
	}
	tok := fmt.Sprintf("sa-tok-%s-%s", agentName, runName)
	saUser := fmt.Sprintf("system:serviceaccount:%s:%s", rig.ns, security.AgentSAName(agentName))
	rig.mu.Lock()
	rig.saTokens[tok] = saUser
	rig.mu.Unlock()

	tokFile := filepath.Join(rig.t.TempDir(), "sa-token")
	if err := os.WriteFile(tokFile, []byte(tok), 0o600); err != nil {
		rig.t.Fatal(err)
	}
	llmKeyFile := filepath.Join(rig.t.TempDir(), "llm-api-key")
	if err := os.WriteFile(llmKeyFile, []byte("test-llm-key"), 0o600); err != nil {
		rig.t.Fatal(err)
	}

	baseURL := rig.llmSrvURL
	if baseURL == "" {
		baseURL = "http://127.0.0.1:1"
	}
	cfg := &router.Config{
		RunName:      runName,
		RunNamespace: rig.ns,
		// As in a real pod: /mcp and /v1/boards require this agent's bearer.
		AgentSAName:       security.AgentSAName(agentName),
		OperatorAPIURL:    rig.intSrv.URL,
		SATokenFile:       tokFile,
		LLMRequestTimeout: 30 * time.Second,
		ToolDefinitions:   router.BoardToolDefinitions(),
		Providers: []router.ProviderConfig{{
			Name:            "stub-llm",
			LiteLLMModel:    "openai/gpt-test",
			BaseURL:         baseURL,
			APIKeyFile:      llmKeyFile,
			APIKey:          "test-llm-key",
			ContextWindow:   200000,
			MaxOutputTokens: 4096,
		}},
		Safeguards: router.RouterSafeguards{
			ToolExecutionTimeoutSec: 30,
			MaxBoardCallsPerRun:     200,
		},
	}
	r, err := router.New(cfg, nil, nil, nil)
	if err != nil {
		rig.t.Fatalf("router.New(%s): %v", agentName, err)
	}
	rig.t.Cleanup(r.Cancel)
	r.SetBoardClient(router.NewBoardClient(rig.intSrv.URL, tokFile, runName))
	e2eRouterBearers.Store(r, tok)
	return r, tok
}

// e2eRouterBearers holds the token each test router's agent would present.
var e2eRouterBearers sync.Map

func withAgentBearer(r *router.Router, req *http.Request) *http.Request {
	if tok, ok := e2eRouterBearers.Load(r); ok {
		req.Header.Set("Authorization", "Bearer "+tok.(string))
	}
	return req
}

func mcpToolCall(t *testing.T, r *router.Router, tool string, args map[string]any) (map[string]any, bool, string) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.HandleMCP(rec, withAgentBearer(r, req))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp %s HTTP %d: %s", tool, rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("decode MCP %s response: %v (%s)", tool, err, rec.Body.String())
	}
	if rpc.Error != nil {
		return nil, true, rpc.Error.Message
	}
	if len(rpc.Result.Content) == 0 {
		return nil, rpc.Result.IsError, ""
	}
	text := rpc.Result.Content[0].Text
	if rpc.Result.IsError {
		return nil, true, text
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode MCP %s content JSON: %v (%s)", tool, err, text)
	}
	return out, false, text
}

func mustMCPToolCall(t *testing.T, r *router.Router, tool string, args map[string]any) map[string]any {
	t.Helper()
	out, isErr, raw := mcpToolCall(t, r, tool, args)
	if isErr {
		t.Fatalf("MCP tool %s failed: %s", tool, raw)
	}
	return out
}

func (rig *boardsE2ERig) uiRequest(method, path, role string, body any) *http.Response {
	rig.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, rig.uiSrv.URL+path, rdr)
	if err != nil {
		rig.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if role != "" {
		req.Header.Set("X-Test-Role", role)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		rig.t.Fatal(err)
	}
	return resp
}

func (rig *boardsE2ERig) internalRequest(method, path, saTok, runName string, body any) *http.Response {
	rig.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, rig.intSrv.URL+path, rdr)
	if err != nil {
		rig.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+saTok)
	req.Header.Set(boardRunHeader, runName)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		rig.t.Fatal(err)
	}
	return resp
}

// ---- (a) Cross-sandbox claude-code <-> agy collaboration + persistent sandbox wake & resume ----

func newStubBoardBuiltinLLMServer(t *testing.T, boardIDForLLM *atomic.Value) *httptest.Server {
	t.Helper()
	var llmTurn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if llmTurn.Add(1) == 1 {
			bid, _ := boardIDForLLM.Load().(string)
			args, _ := json.Marshal(map[string]any{"board_id": bid})
			chunk1, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "gpt-test",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{
							{"index": 0, "id": "tc-1", "type": "function", "function": map[string]any{"name": "_board_list", "arguments": `{}`}},
							{"index": 1, "id": "tc-2", "type": "function", "function": map[string]any{"name": "_artifact_list", "arguments": string(args)}},
						},
					},
				}},
			})
			chunk2, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "gpt-test",
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
			return
		}
		var reqBody struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		var toolSummary strings.Builder
		for _, m := range reqBody.Messages {
			if m.Role == "tool" {
				toolSummary.WriteString(m.Content)
				toolSummary.WriteByte('\n')
			}
		}
		chunk1, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-2", "object": "chat.completion.chunk", "model": "gpt-test",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"role": "assistant", "content": "builtin-ok:" + toolSummary.String()},
			}},
		})
		chunk2, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-2", "object": "chat.completion.chunk", "model": "gpt-test",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func assertHarnessWiringForTest(t *testing.T, ns, sbName, harness, bin, resumeFlag, resumeVal string, checkCfg func(home string)) {
	t.Helper()
	home := t.TempDir()
	cliPath := filepath.Join(t.TempDir(), bin)
	if err := os.WriteFile(cliPath, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapped := openshell.WireHarnessCommand(harness, []string{cliPath, "-p", "task", "--output-format", "stream-json"})
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		openshell.EnvMCPURL + "=http://agentorca-router-" + sbName + "." + ns + ".svc.cluster.local:8080/mcp",
		openshell.RouterTokenEnvVar + "=test-stable-router-handle",
		openshell.EnvResumeSession + "=" + resumeVal,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("WireHarnessCommand(%s) failed: %v\n%s", harness, err, out)
	}
	if !strings.Contains(string(out), resumeFlag+"\n"+resumeVal) {
		t.Fatalf("%s args missing %s %s:\n%s", harness, resumeFlag, resumeVal, out)
	}
	checkCfg(home)
}

func assertAgentBReadsRepliesAndSurfaces(t *testing.T, ns, boardID, art2Content string, art2 map[string]any, routerA, routerB *router.Router, tokA string) {
	t.Helper()
	readB := mustMCPToolCall(t, routerB, "board_read", map[string]any{"board_id": boardID})
	msgsB, _ := readB["messages"].([]any)
	if len(msgsB) != 1 {
		t.Fatalf("Agent B read %d messages, want 1", len(msgsB))
	}
	m0 := msgsB[0].(map[string]any)
	if m0["verified"] != true || m0["senderType"] != boardcrypto.SenderAgent ||
		m0["senderId"] != ns+"/"+e2eAgentClaude ||
		m0["body"] != "Please review patch.diff v2 and report any issues." {
		t.Fatalf("unexpected verified message for Agent B: %+v", m0)
	}
	gotArt := mustMCPToolCall(t, routerB, "artifact_get", map[string]any{
		"board_id": boardID, "name": "patch.diff", "version": 2,
	})
	if gotArt["verified"] != true || gotArt["content"] != art2Content || gotArt["plaintextSha384"] != art2["plaintextSha384"] {
		t.Fatalf("Agent B artifact_get mismatch: %+v", gotArt)
	}
	_ = mustMCPToolCall(t, routerB, "board_post", map[string]any{
		"board_id": boardID, "body": "LGTM on v2! Ready to merge.", "to": []string{e2eAgentClaude}, "wake": false,
	})

	restRec := httptest.NewRecorder()
	routerA.HandleBoards(restRec, withAgentBearer(routerA, httptest.NewRequest(http.MethodGet, "/v1/boards/"+boardID+"/messages?after_seq=1", nil)))
	if restRec.Code != http.StatusOK || !strings.Contains(restRec.Body.String(), "LGTM on v2! Ready to merge.") || strings.Contains(restRec.Body.String(), tokA) {
		t.Fatalf("REST /v1/boards/%s/messages unexpected: %d %s", boardID, restRec.Code, restRec.Body.String())
	}
	chatReqBody, _ := json.Marshal(map[string]any{
		"model":    "gpt-test",
		"messages": []map[string]any{{"role": "user", "content": "list boards and artifacts"}},
	})
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatReqBody))
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	routerA.HandleChatCompletions(chatRec, chatReq)
	if chatRec.Code != http.StatusOK || !strings.Contains(chatRec.Body.String(), boardID) || !strings.Contains(chatRec.Body.String(), "patch.diff") {
		t.Fatalf("built-in _board_*/_artifact_* dispatch failed: %d %s", chatRec.Code, chatRec.Body.String())
	}
}

func assertWake2ResumesHarnessSession(t *testing.T, rig *boardsE2ERig, boardID, wantSB string, wake1Run agentorcav1alpha1.AgentRun, routerA *router.Router) {
	t.Helper()
	sessID := openshell.HarnessSessionID(openshell.HarnessAgy, `{"event":"result","result":{"conversation_id":"agy-conv-99","status":"SUCCESS","response":"LGTM"}}`)
	if sessID != "agy-conv-99" {
		t.Fatalf("HarnessSessionID(agy) = %q, want agy-conv-99", sessID)
	}
	if err := rig.wake.OnRunCompleted(context.Background(), boards.RunCompletion{
		TenantID: rig.tenantID, BoardID: boardID, WakeID: wake1Run.Labels[boards.LabelBoardWake],
		Namespace: rig.ns, AgentName: e2eAgentAgy, RunID: wake1Run.Name,
		Succeeded: true, SpendDeltaUSD: 0.12, HarnessSessionID: sessID, SandboxName: wantSB,
	}); err != nil {
		t.Fatalf("OnRunCompleted wake 1: %v", err)
	}
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{
		"board_id": boardID, "body": "One more check before tag.", "to": []string{e2eAgentAgy}, "wake": true,
	})
	var runs2 agentorcav1alpha1.AgentRunList
	if err := rig.crd.List(context.Background(), &runs2, client.InNamespace(rig.ns), client.MatchingLabels{boards.LabelBoardID: boardID}); err != nil {
		t.Fatal(err)
	}
	var wake2Run *agentorcav1alpha1.AgentRun
	for i := range runs2.Items {
		if runs2.Items[i].Name != wake1Run.Name {
			wake2Run = &runs2.Items[i]
			break
		}
	}
	if wake2Run == nil || wake2Run.Spec.Board == nil ||
		wake2Run.Spec.Board.SandboxName != wantSB ||
		wake2Run.Spec.Board.ResumeSessionID != "agy-conv-99" ||
		wake2Run.Spec.PriorRunRef != wake1Run.Name {
		t.Fatalf("wake 2 continuity mismatch: run=%+v want session=agy-conv-99 prior=%q", wake2Run, wake1Run.Name)
	}
}

func TestBoardsE2E_CrossSandboxClaudeCodeAndAgyCollaboration(t *testing.T) {
	var boardIDForLLM atomic.Value
	llmSrv := newStubBoardBuiltinLLMServer(t, &boardIDForLLM)

	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMHybrid)
	rig.llmSrvURL = llmSrv.URL

	routerA, tokA := rig.newRouterForAgent(e2eAgentClaude, "run-claude-1")
	routerB, _ := rig.newRouterForAgent(e2eAgentAgy, "run-agy-1")

	// 1. Agent A (claude-code) creates a board via POST /mcp with Agent B (agy).
	created := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Cross-sandbox PR review", "members": []string{e2eAgentAgy},
	})
	boardID, _ := created["id"].(string)
	if boardID == "" {
		t.Fatalf("board_create missing id: %+v", created)
	}
	boardIDForLLM.Store(boardID)

	// 2. Agent A puts versioned artifact v1 and v2 via POST /mcp (artifact_put).
	art1 := mustMCPToolCall(t, routerA, "artifact_put", map[string]any{
		"board_id": boardID, "name": "patch.diff",
		"content": "--- a/main.go\n+++ b/main.go\n+fmt.Println(\"v1\")\n", "content_type": "text/x-diff",
	})
	art2Content := "--- a/main.go\n+++ b/main.go\n+fmt.Println(\"v2\")\n"
	art2 := mustMCPToolCall(t, routerA, "artifact_put", map[string]any{
		"board_id": boardID, "name": "patch.diff", "content": art2Content, "content_type": "text/x-diff",
	})
	if int(art1["version"].(float64)) != 1 || int(art2["version"].(float64)) != 2 {
		t.Fatalf("unexpected artifact versions: v1=%v v2=%v", art1["version"], art2["version"])
	}

	// 3. Agent A posts a message pinning artifact v2 and addressing Agent B (agy) -> triggers wake 1.
	post1 := mustMCPToolCall(t, routerA, "board_post", map[string]any{
		"board_id": boardID,
		"body":     "Please review patch.diff v2 and report any issues.",
		"to":       []string{e2eAgentAgy},
		"artifacts": []map[string]any{{
			"name": "patch.diff", "version": 2, "content_type": "text/x-diff",
			"sha384": art2["plaintextSha384"], "size_bytes": art2["sizeBytes"],
		}},
		"wake": true,
	})
	msg1ID, _ := post1["msgId"].(string)
	if msg1ID == "" {
		t.Fatalf("board_post missing msgId: %+v", post1)
	}

	// Verify WakeDispatcher scheduled Path B persistent sandbox wake 1 for Agent B (agy).
	wantSB := openshell.BoardSandboxName(rig.ns, boardID, e2eAgentAgy)
	var runs agentorcav1alpha1.AgentRunList
	if err := rig.crd.List(context.Background(), &runs, client.InNamespace(rig.ns), client.MatchingLabels{
		boards.LabelBoardID: boardID,
	}); err != nil || len(runs.Items) != 1 {
		t.Fatalf("expected 1 wake AgentRun for agy, got %d err=%v", len(runs.Items), err)
	}
	wake1Run := runs.Items[0]
	if wake1Run.Spec.AgentRef != e2eAgentAgy || wake1Run.Spec.Board == nil ||
		wake1Run.Spec.Board.BoardID != boardID || wake1Run.Spec.Board.TriggerMsgID != msg1ID ||
		wake1Run.Spec.Board.SandboxName != wantSB || wake1Run.Spec.Board.ResumeSessionID != "" {
		t.Fatalf("unexpected wake 1 AgentRun spec: %+v", wake1Run.Spec)
	}

	// Verify WireHarnessCommand for both claude-code and agy (default ~/.gemini/config/mcp_config.json + resume).
	assertHarnessWiringForTest(t, rig.ns, wantSB, openshell.HarnessClaudeCode, "claude", "--resume", "claude-sess-7", func(string) {
		raw, err := os.ReadFile("/tmp/.agentorca-mcp.json")
		if err != nil || !strings.Contains(string(raw), `"agentorca"`) {
			t.Fatalf("claude MCP config missing/invalid: %v %s", err, raw)
		}
		_ = os.Remove("/tmp/.agentorca-mcp.json")
	})
	assertHarnessWiringForTest(t, rig.ns, wantSB, openshell.HarnessAgy, "agy", "--conversation", "agy-conv-42", func(home string) {
		raw, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
		if err != nil || !strings.Contains(string(raw), `"agentorca"`) || !strings.Contains(string(raw), wantSB) {
			t.Fatalf("agy default MCP config missing/invalid: %v %s", err, raw)
		}
	})

	// 4. Agent B reads/verifies message & artifact, replies; also verify REST + built-in _board_*/_artifact_* surfaces.
	assertAgentBReadsRepliesAndSurfaces(t, rig.ns, boardID, art2Content, art2, routerA, routerB, tokA)

	// 5. Complete wake 1 with HarnessSessionID and verify wake 2 resumes it with PriorRunRef.
	assertWake2ResumesHarnessSession(t, rig, boardID, wantSB, wake1Run, routerA)
}

// ---- (b) Cryptographic negative tests & bilateral policy enforcement ----

func TestBoardsE2E_CryptographicNegativeAndSecurity(t *testing.T) {
	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMHybrid)
	routerA, tokA := rig.newRouterForAgent(e2eAgentClaude, "run-sec-a")
	routerB, _ := rig.newRouterForAgent(e2eAgentAgy, "run-sec-b")
	routerC, _ := rig.newRouterForAgent(e2eAgentGamma, "run-sec-c")
	routerOut, tokOut := rig.newRouterForAgent(e2eAgentOutside, "run-sec-out")

	boardID := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Security negative board", "members": []string{e2eAgentAgy, e2eAgentGamma},
	})["id"].(string)
	otherBoardID := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Other board", "members": []string{e2eAgentAgy},
	})["id"].(string)

	t.Run("non_member_and_narrowed_peer_zero_deks", func(t *testing.T) {
		assertNonMemberAndNarrowedPeer(t, rig, boardID, routerA, routerC, routerOut, tokOut)
	})
	t.Run("tampering_audit_wrap_and_key_isolation", func(t *testing.T) {
		assertTamperingAuditWrapAndKeyIsolation(t, rig, boardID, otherBoardID, routerA, routerB, tokA)
	})
	t.Run("invite_history_sharing", func(t *testing.T) {
		assertInviteHistorySharing(t, rig, routerA)
	})
	t.Run("bilateral_policy_isolated_and_restricted", func(t *testing.T) {
		assertBilateralPolicyEnforcement(t, rig, boardID, routerA)
	})
}

func assertNonMemberAndNarrowedPeer(t *testing.T, rig *boardsE2ERig, boardID string, routerA, routerC, routerOut *router.Router, tokOut string) {
	t.Helper()
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{
		"board_id": boardID, "body": "secret-for-B-only", "to": []string{e2eAgentAgy}, "wake": false,
	})
	if _, isErr, _ := mcpToolCall(t, routerOut, "board_read", map[string]any{"board_id": boardID}); !isErr {
		t.Fatal("non-member must not read board")
	}
	respOut := rig.internalRequest(http.MethodGet, "/boards/"+boardID+"/messages", tokOut, "run-sec-out", nil)
	_ = respOut.Body.Close()
	if respOut.StatusCode != http.StatusNotFound {
		t.Fatalf("non-member :8082 status = %d, want 404", respOut.StatusCode)
	}
	readC := mustMCPToolCall(t, routerC, "board_read", map[string]any{"board_id": boardID})
	if msgsC := readC["messages"].([]any); len(msgsC) != 0 {
		t.Fatalf("narrowed-out member C got %d messages, want 0", len(msgsC))
	}
	rawMsg1, rawKeys1, ok := rig.store.rawMessage(boardID, 1)
	if !ok {
		t.Fatal("raw seq 1 message missing in store")
	}
	gammaBase := "agent:" + rig.ns + "/" + e2eAgentGamma
	for _, k := range rawKeys1 {
		if k.RecipientID == gammaBase {
			t.Fatal("narrowed-out peer C must have zero wrapped DEKs in storage")
		}
	}
	tctx := postgresql.WithTenant(context.Background(), rig.tenantID)
	if _, err := rig.prov.EnsureAgentKEMKey(tctx, rig.ca, rig.tenantID, rig.ns, e2eAgentGamma, agentorcav1alpha1.BoardKEMHybrid); err != nil {
		t.Fatal(err)
	}
	gammaPriv, gammaCert, err := rig.prov.OpenAgentKEMKey(tctx, rig.tenantID, rig.ns, e2eAgentGamma, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawEnv, err := buildSignedEnvelope(rawMsg1.CanonicalHeader, rawMsg1.Ciphertext, rawMsg1.Signature, rawMsg1.SenderCert, rawKeys1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := boardcrypto.Open(rawEnv, boardcrypto.OpenParams{
		CAPub: rig.ca.PublicKey(), TenantID: rig.tenantID, BoardID: boardID,
		SelfID: boardcrypto.AgentRecipientID(rig.ns, e2eAgentGamma, gammaCert.KeyVersion), SelfKey: gammaPriv,
	}); err == nil {
		t.Fatal("narrowed-out peer C must fail direct boardcrypto.Open against raw ciphertext")
	}
}

func (rig *boardsE2ERig) sealAgentAEnvelope(t *testing.T, kind, targetBoardID, body string, auditCertOverride *boardcrypto.BoardIdentityCert) wireEnvelope {
	t.Helper()
	tctx := postgresql.WithTenant(context.Background(), rig.tenantID)
	sk, err := boardcrypto.GenerateSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	senderCert, err := boards.IssueAgentCert(rig.ca, now, time.Hour, rig.tenantID, rig.ns, e2eAgentClaude, "run-sec-a", sk.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	aCert, err := rig.prov.EnsureAgentKEMKey(tctx, rig.ca, rig.tenantID, rig.ns, e2eAgentClaude, agentorcav1alpha1.BoardKEMHybrid)
	if err != nil {
		t.Fatal(err)
	}
	bCert, err := rig.prov.EnsureAgentKEMKey(tctx, rig.ca, rig.tenantID, rig.ns, e2eAgentAgy, agentorcav1alpha1.BoardKEMHybrid)
	if err != nil {
		t.Fatal(err)
	}
	ac := auditCertOverride
	if ac == nil {
		ac, err = rig.prov.EnsureTenantAuditKey(tctx, rig.ca, rig.tenantID, agentorcav1alpha1.BoardKEMHybrid)
		if err != nil {
			t.Fatal(err)
		}
	}
	hdr := boardcrypto.CanonicalHeader{
		Version: 1, Kind: kind, TenantID: rig.tenantID, BoardID: targetBoardID,
		SenderType: boardcrypto.SenderAgent, SenderID: rig.ns + "/" + e2eAgentClaude,
		SenderRun: "run-sec-a", SenderSeq: 1, Timestamp: now, IsNarrowed: true,
	}
	recips := []*boardcrypto.BoardIdentityCert{aCert, bCert, ac}
	if kind == boardcrypto.KindMessage {
		hdr.MsgID = "msg-custom-" + fmt.Sprint(time.Now().UnixNano())
	} else {
		hdr.ArtifactName = "bad.txt"
		hdr.ArtifactVersion = 1
		hdr.ContentType = e2eContentTypeText
		recips = []*boardcrypto.BoardIdentityCert{aCert, ac}
	}
	env, err := boardcrypto.Seal(boardcrypto.SealParams{
		Header: hdr, Plaintext: []byte(body), Recipients: recips,
		SenderKey: sk, SenderCert: senderCert, CAPub: rig.ca.PublicKey(), Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return toWireEnv(env)
}

func stripWireAuditWrap(w wireEnvelope) wireEnvelope {
	kept := make([]wireKey, 0, len(w.WrappedKeys))
	for _, k := range w.WrappedKeys {
		if !strings.HasPrefix(k.RecipientID, "audit:") {
			kept = append(kept, k)
		}
	}
	w.WrappedKeys = kept
	return w
}

func assertTamperingAuditWrapAndKeyIsolation(t *testing.T, rig *boardsE2ERig, boardID, otherBoardID string, routerA, routerB *router.Router, tokA string) {
	t.Helper()
	tctx := postgresql.WithTenant(context.Background(), rig.tenantID)

	// Tampered signature, tampered ciphertext, swapped board_id -> rejected on write (400).
	envBadSig := rig.sealAgentAEnvelope(t, boardcrypto.KindMessage, boardID, "bad sig", nil)
	envBadSig.Signature = append([]byte(nil), envBadSig.Signature...)
	envBadSig.Signature[0] ^= 0xff
	envBadCT := rig.sealAgentAEnvelope(t, boardcrypto.KindMessage, boardID, "bad ct", nil)
	envBadCT.Ciphertext = append([]byte(nil), envBadCT.Ciphertext...)
	envBadCT.Ciphertext[0] ^= 0xff
	envSwapped := rig.sealAgentAEnvelope(t, boardcrypto.KindMessage, otherBoardID, "swapped board", nil)
	envSwapped.Header = append([]byte(nil), envSwapped.Header...)
	for _, tc := range []struct {
		name string
		env  wireEnvelope
	}{
		{"tampered signature", envBadSig},
		{"tampered ciphertext", envBadCT},
		{"swapped board_id", envSwapped},
	} {
		resp := rig.internalRequest(http.MethodPost, "/boards/"+boardID+"/messages", tokA, "run-sec-a", map[string]any{"envelope": tc.env})
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", tc.name, resp.StatusCode)
		}
	}

	// Missing & stale Tenant Audit wrap rejected on both messages and artifacts.
	auditV1Cert, err := rig.prov.EnsureTenantAuditKey(tctx, rig.ca, rig.tenantID, agentorcav1alpha1.BoardKEMHybrid)
	if err != nil {
		t.Fatal(err)
	}
	auditV2Cert, err := rig.prov.RotateTenantAuditKey(tctx, rig.ca, rig.tenantID, agentorcav1alpha1.BoardKEMHybrid)
	if err != nil || auditV2Cert.KeyVersion != auditV1Cert.KeyVersion+1 {
		t.Fatalf("rotate audit key failed: v=%v err=%v", auditV2Cert, err)
	}
	for _, tc := range []struct {
		name   string
		path   string
		env    wireEnvelope
		strict bool
	}{
		{"missing audit on message", "/boards/" + boardID + "/messages", stripWireAuditWrap(rig.sealAgentAEnvelope(t, boardcrypto.KindMessage, boardID, "no audit", auditV2Cert)), false},
		{"stale v1 audit on message", "/boards/" + boardID + "/messages", rig.sealAgentAEnvelope(t, boardcrypto.KindMessage, boardID, "stale", auditV1Cert), true},
		{"missing audit on artifact", "/boards/" + boardID + "/artifacts", stripWireAuditWrap(rig.sealAgentAEnvelope(t, boardcrypto.KindArtifact, boardID, "no audit", auditV2Cert)), false},
		{"stale v1 audit on artifact", "/boards/" + boardID + "/artifacts", rig.sealAgentAEnvelope(t, boardcrypto.KindArtifact, boardID, "stale", auditV1Cert), true},
	} {
		resp := rig.internalRequest(http.MethodPost, tc.path, tokA, "run-sec-a", map[string]any{"envelope": tc.env})
		_ = resp.Body.Close()
		if tc.strict && resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("%s status = %d, want 422", tc.name, resp.StatusCode)
		}
		if !tc.strict && resp.StatusCode != http.StatusUnprocessableEntity && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400/422", tc.name, resp.StatusCode)
		}
	}

	// Tenant Audit private key isolation on :8082.
	auditPrivV2, _, err := rig.prov.OpenTenantAuditKey(tctx, rig.tenantID, auditV2Cert.KeyVersion)
	if err != nil {
		t.Fatal(err)
	}
	auditPrivBytes, err := auditPrivV2.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(auditPrivBytes)
	auditPrivB64 := base64.StdEncoding.EncodeToString(auditPrivBytes)
	epSK, _ := boardcrypto.GenerateSigningKey()
	for _, ep := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/identity/cert", map[string]any{"publicKey": epSK.PublicKey()}},
		{http.MethodGet, "/identity/keys?agents=" + e2eAgentAgy, nil},
		{http.MethodGet, "/identity/kem-key", nil},
	} {
		r := rig.internalRequest(ep.method, ep.path, tokA, "run-sec-a", ep.body)
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK || bytes.Contains(b, auditPrivBytes) || strings.Contains(string(b), auditPrivB64) {
			t.Fatalf(":8082 %s status=%d or leaked Tenant Audit private key", ep.path, r.StatusCode)
		}
	}
	rAuditRoute := rig.internalRequest(http.MethodGet, "/identity/audit-key", tokA, "run-sec-a", nil)
	_ = rAuditRoute.Body.Close()
	if rAuditRoute.StatusCode != http.StatusNotFound {
		t.Fatalf(":8082 /identity/audit-key status = %d, want 404", rAuditRoute.StatusCode)
	}

	// Post-storage DB tampering rejected by BOTH router.BoardClient and :8083 UI API.
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": "post-rotation-v2-message", "wake": false})
	if !rig.store.tamperMessageCiphertext(boardID, 1) || !rig.store.tamperMessageSignature(boardID, 2) {
		t.Fatal("failed to tamper stored messages")
	}
	if _, isErr, _ := mcpToolCall(t, routerB, "board_read", map[string]any{"board_id": boardID}); !isErr {
		t.Fatal("router.BoardClient must reject post-storage tampered ciphertext/signature")
	}
	uiResp := rig.uiRequest(http.MethodGet, "/api/boards/"+rig.ns+"/"+boardID, "viewer", nil)
	defer func() { _ = uiResp.Body.Close() }()
	var detail uiBoardDetail
	if err := json.NewDecoder(uiResp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("UI returned %d messages, want 2", len(detail.Messages))
	}
	for _, m := range detail.Messages {
		if m.Verified || m.Body != "" || m.VerifyError == "" {
			t.Fatalf("tampered seq %d must have verified=false, empty body, non-empty verifyError: %+v", m.Seq, m)
		}
	}
}

func assertInviteHistorySharing(t *testing.T, rig *boardsE2ERig, routerA *router.Router) {
	t.Helper()
	invBoardID := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Invite history sharing", "members": []string{e2eAgentAgy},
	})["id"].(string)
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": invBoardID, "body": "h1-broadcast", "wake": false})
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": invBoardID, "body": "h2-narrowed-secret", "to": []string{e2eAgentClaude}, "wake": false})
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": invBoardID, "body": "h3-broadcast", "wake": false})
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": invBoardID, "body": "h4-broadcast", "wake": false})

	for _, name := range []string{"peer-none", "peer-from", "peer-all"} {
		if err := rig.crd.Create(context.Background(), &agentorcav1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: rig.ns, Labels: map[string]string{tenancy.LabelTenantID: rig.tenantID}},
			Spec:       agentorcav1alpha1.AgentSpec{Runtime: agentorcav1alpha1.AgentRuntime{OCIRef: "img"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	rNone, _ := rig.newRouterForAgent("peer-none", "run-peer-none")
	rFrom, _ := rig.newRouterForAgent("peer-from", "run-peer-from")
	rAll, _ := rig.newRouterForAgent("peer-all", "run-peer-all")

	_ = mustMCPToolCall(t, routerA, "board_invite", map[string]any{"board_id": invBoardID, "agent": "peer-none", "share_history": "none"})
	_ = mustMCPToolCall(t, routerA, "board_invite", map[string]any{"board_id": invBoardID, "agent": "peer-from", "share_history": "from_seq", "from_seq": 3})
	_ = mustMCPToolCall(t, routerA, "board_invite", map[string]any{"board_id": invBoardID, "agent": "peer-all", "share_history": "all"})

	readBodies := func(r *router.Router) []string {
		res := mustMCPToolCall(t, r, "board_read", map[string]any{"board_id": invBoardID})
		rawMsgs := res["messages"].([]any)
		bodies := make([]string, 0, len(rawMsgs))
		for _, raw := range rawMsgs {
			m := raw.(map[string]any)
			if m["verified"] != true {
				t.Fatalf("re-wrapped message failed ML-DSA-87 verification: %+v", m)
			}
			bodies = append(bodies, m["body"].(string))
		}
		return bodies
	}
	if got := readBodies(rNone); len(got) != 0 {
		t.Fatalf("share_history=none got %v, want []", got)
	}
	if got := strings.Join(readBodies(rFrom), ","); got != "h3-broadcast,h4-broadcast" {
		t.Fatalf("share_history=from_seq(3) got %q, want h3-broadcast,h4-broadcast", got)
	}
	if got := strings.Join(readBodies(rAll), ","); got != "h1-broadcast,h3-broadcast,h4-broadcast" {
		t.Fatalf("share_history=all got %q, want h1-broadcast,h3-broadcast,h4-broadcast (never narrowed h2)", got)
	}
}

func assertBilateralPolicyEnforcement(t *testing.T, rig *boardsE2ERig, boardID string, routerA *router.Router) {
	t.Helper()
	epSK, _ := boardcrypto.GenerateSigningKey()
	routerIso, tokIso := rig.newRouterForAgent(e2eAgentIso, "run-sec-iso")
	isoRec := httptest.NewRecorder()
	routerIso.HandleBoards(isoRec, withAgentBearer(routerIso, httptest.NewRequest(http.MethodGet, "/v1/boards", nil)))
	if isoRec.Code != http.StatusForbidden {
		t.Fatalf("isolated agent at its own router = %d, want 403", isoRec.Code)
	}
	// Another agent's token is refused even though it is a valid token.
	borrowed := httptest.NewRequest(http.MethodGet, "/v1/boards", nil)
	borrowed.Header.Set("Authorization", "Bearer "+tokIso)
	borrowedRec := httptest.NewRecorder()
	routerA.HandleBoards(borrowedRec, borrowed)
	if borrowedRec.Code != http.StatusForbidden {
		t.Fatalf("isolated agent's token at another router = %d, want 403", borrowedRec.Code)
	}
	isoResp := rig.internalRequest(http.MethodPost, "/identity/cert", tokIso, "run-sec-iso", map[string]any{"publicKey": epSK.PublicKey()})
	_ = isoResp.Body.Close()
	if isoResp.StatusCode != http.StatusForbidden {
		t.Fatalf("isolated agent /identity/cert = %d, want 403", isoResp.StatusCode)
	}
	if _, isErr, _ := mcpToolCall(t, routerA, "board_invite", map[string]any{"board_id": boardID, "agent": e2eAgentIso}); !isErr {
		t.Fatal("inviting isolated agent must fail")
	}
	var isoAgentObj agentorcav1alpha1.Agent
	if err := rig.crd.Get(context.Background(), client.ObjectKey{Namespace: rig.ns, Name: e2eAgentIso}, &isoAgentObj); err != nil {
		t.Fatal(err)
	}
	isoSpec := openshell.BuildSpec(openshell.SpecInput{
		Agent: &isoAgentObj, RouterHost: "router.team-boards.svc.cluster.local",
		BoardsDenied: true, WireBoards: false,
	})
	deniedPaths := make([]string, 0, 3)
	for _, ep := range isoSpec.Policy.NetworkPolicies["agentorca-router"].Endpoints {
		for _, d := range ep.DenyRules {
			deniedPaths = append(deniedPaths, d.Path)
		}
	}
	if strings.Join(deniedPaths, ",") != "/mcp,/v1/boards,/v1/boards/**" {
		t.Fatalf("isolated L7 DenyRules = %v, want [/mcp /v1/boards /v1/boards/**]", deniedPaths)
	}

	routerRestA, _ := rig.newRouterForAgent(e2eAgentRestA, "run-sec-ra")
	routerRestB, _ := rig.newRouterForAgent(e2eAgentRestB, "run-sec-rb")
	if _, isErr, _ := mcpToolCall(t, routerRestB, "board_create", map[string]any{
		"topic": "Unilateral restricted should fail", "members": []string{e2eAgentRestA},
	}); !isErr {
		t.Fatal("unilateral restricted peer (restB -> restA without mutual allowPeers) must be rejected")
	}
	if biBoard := mustMCPToolCall(t, routerRestA, "board_create", map[string]any{
		"topic": "Bilateral restricted allowed", "members": []string{e2eAgentClaude},
	}); biBoard["id"] == "" {
		t.Fatal("bilateral restricted board_create should succeed")
	}
	scope := boards.TenantScope{
		AllowedNamespaces: []string{rig.ns},
		DefaultPolicy:     agentorcav1alpha1.BoardPolicyTenant,
	}
	pRestA := boards.Peer{Namespace: rig.ns, Name: e2eAgentRestA, Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{e2eAgentClaude}}}
	pRestB := boards.Peer{Namespace: rig.ns, Name: e2eAgentRestB, Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted, AllowPeers: []string{e2eAgentRestA}}}
	pIso := boards.Peer{Namespace: rig.ns, Name: e2eAgentIso, Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}}
	if boards.CanWake(scope, pRestB, pRestA).Allowed || boards.CanWake(scope, pRestA, pIso).Allowed {
		t.Fatal("CanWake must reject unilateral restricted and isolated targets")
	}
}

// ---- (c) >15-minute sandbox token refresh & zero raw JWT leak ----

func assertNoJWTLeakInValues(t *testing.T, label string, values []string, forbidden ...string) {
	t.Helper()
	for _, v := range values {
		if e2eJWTRe.MatchString(v) {
			t.Fatalf("SECURITY VIOLATION: JWT-shaped value leaked in %s: %q", label, v)
		}
		for _, f := range forbidden {
			if f != "" && strings.Contains(v, f) {
				t.Fatalf("SECURITY VIOLATION: raw token leaked in %s", label)
			}
		}
	}
}

func assertNoJWTLeakInSandboxAndJobs(t *testing.T, sbSpec *osv1.SandboxSpec, execs []e2eExecRecord, forbidden ...string) {
	t.Helper()
	specStrings := make([]string, 0, 2*len(sbSpec.Environment)+len(sbSpec.Command))
	for k, v := range sbSpec.Environment {
		specStrings = append(specStrings, k, v)
	}
	specStrings = append(specStrings, sbSpec.Command...)
	assertNoJWTLeakInValues(t, "sandbox spec", specStrings, forbidden...)
	if len(execs) == 0 {
		t.Fatal("expected StartCommandJob exec call on persistent board sandbox")
	}
	for _, ex := range execs {
		jobStrings := make([]string, 0, 2*len(ex.Env)+len(ex.Command))
		for k, v := range ex.Env {
			jobStrings = append(jobStrings, k, v)
		}
		jobStrings = append(jobStrings, ex.Command...)
		assertNoJWTLeakInValues(t, "detached job script/env", jobStrings, forbidden...)
	}
}

func markNamespacePodsReady(t *testing.T, crd client.Client, ns string) {
	t.Helper()
	var pods corev1.PodList
	if err := crd.List(context.Background(), &pods, client.InNamespace(ns)); err != nil || len(pods.Items) == 0 {
		t.Fatalf("expected router pod in %s, got %d err=%v", ns, len(pods.Items), err)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := crd.Status().Update(context.Background(), p); err != nil {
			if err := crd.Update(context.Background(), p); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBoardsE2E_SandboxTokenRefreshAndZeroRawJWTLeak(t *testing.T) {
	ctx := context.Background()
	modelProvider := &agentorcav1alpha1.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{
			Name: "openai-main", Namespace: e2eBoardNS,
			Labels: map[string]string{tenancy.LabelTenantID: e2eTestTenantID},
		},
		Spec: agentorcav1alpha1.ModelProviderSpec{
			LiteLLMModel:   "openai/gpt-4o",
			CredentialsRef: agentorcav1alpha1.SecretKeyRef{Name: "provider-key", Key: "api-key"},
		},
	}
	providerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "provider-key", Namespace: e2eBoardNS,
			Labels: map[string]string{tenancy.LabelTenantID: e2eTestTenantID},
		},
		Data: map[string][]byte{"api-key": []byte("sk-test")},
	}
	selector := &agentorcav1alpha1.ModelSelector{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default-selector", Namespace: e2eBoardNS,
			Labels: map[string]string{tenancy.LabelTenantID: e2eTestTenantID},
		},
		Spec: agentorcav1alpha1.ModelSelectorSpec{
			Strategy:  "rule-based",
			Providers: []agentorcav1alpha1.ProviderWeight{{Name: "openai-main", Weight: 100}},
		},
	}
	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMHybrid, modelProvider, providerSecret, selector)

	var mintCount, routerMintCount atomic.Int32
	rig.k8s.PrependReactor("create", "serviceaccounts", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ca, ok := action.(clienttesting.CreateAction)
		if !ok || ca.GetSubresource() != "token" {
			return false, nil, nil
		}
		tr := ca.GetObject().(*authv1.TokenRequest).DeepCopy()
		n := mintCount.Add(1)
		if tr.Spec.ExpirationSeconds != nil && *tr.Spec.ExpirationSeconds == 3600 {
			routerMintCount.Add(1)
		}
		tr.Status.Token = fmt.Sprintf("eyJhbGciOiJSUzI1NiJ9.eyJtaW50Ijog%dX0.sig%d", n, n)
		tr.Status.ExpirationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
		return true, tr, nil
	})

	routerA, _ := rig.newRouterForAgent(e2eAgentClaude, "run-tok-a")
	boardID := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Token refresh E2E", "members": []string{e2eAgentAgy},
	})["id"].(string)
	sbName := openshell.BoardSandboxName(rig.ns, boardID, e2eAgentAgy)

	wakeRun := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: "bw-agy-refresh-1", Namespace: rig.ns,
			Labels: map[string]string{tenancy.LabelTenantID: rig.tenantID, boards.LabelBoardID: boardID},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: e2eAgentAgy, Input: "long running task",
			Board: &agentorcav1alpha1.AgentRunBoardRef{BoardID: boardID, TriggerMsgID: "msg-1", SandboxName: sbName},
		},
	}
	if err := rig.crd.Create(ctx, wakeRun); err != nil {
		t.Fatal(err)
	}
	if err := rig.crd.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("agentorca-token-%s", wakeRun.Name), Namespace: rig.ns},
		Data:       map[string][]byte{"OPENAI_API_KEY": []byte(e2eRawJWT), "STRAY_JWT": []byte(e2eRawJWT), "OPENAI_BASE_URL": []byte("http://router:8080/v1")},
	}); err != nil {
		t.Fatal(err)
	}

	reconciler := &controller.AgentRunReconciler{
		Client: rig.crd, Scheme: rig.scheme, K8s: rig.k8s,
		Sandboxes: rig.sandboxGW, BoardMembers: rig.wake, BoardHooks: rig.wake, ClusterDomain: "cluster.local",
	}
	reqKey := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rig.ns, Name: wakeRun.Name}}
	for i := 1; i <= 3; i++ {
		if _, err := reconciler.Reconcile(ctx, reqKey); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	markNamespacePodsReady(t, rig.crd, rig.ns)
	if _, err := reconciler.Reconcile(ctx, reqKey); err != nil {
		t.Fatalf("reconcile 4 (launch board sandbox job): %v", err)
	}

	provName := openshell.RouterProviderName(rig.ns, "board-"+sbName)
	rig.sandboxGW.mu.Lock()
	prov1 := rig.sandboxGW.providers[provName]
	sbSpec := rig.sandboxGW.specs[sbName]
	execs1 := append([]e2eExecRecord(nil), rig.sandboxGW.execs...)
	rig.sandboxGW.mu.Unlock()
	if prov1 == nil || routerMintCount.Load() != 1 {
		t.Fatalf("expected 1 minted 1h router token in provider %s, got prov=%v routerMints=%d", provName, prov1, routerMintCount.Load())
	}
	tok1 := prov1.Spec.Credentials[openshell.RouterTokenEnvVar]
	if tok1 == "" || prov1.Spec.Credentials[openshell.OpenAIAPIKeyEnvVar] != tok1 {
		t.Fatalf("provider credentials missing router token: %+v", prov1.Spec.Credentials)
	}
	assertNoJWTLeakInSandboxAndJobs(t, sbSpec, execs1, e2eRawJWT, tok1)

	// Reconcile at 20m remaining (>15m threshold) -> no refresh; then 10m remaining (<15m) -> refreshes provider!
	setExpiryAndReconcile := func(remaining time.Duration) agentorcav1alpha1.AgentRun {
		var cur agentorcav1alpha1.AgentRun
		if err := rig.crd.Get(ctx, reqKey.NamespacedName, &cur); err != nil {
			t.Fatal(err)
		}
		exp := metav1.NewTime(time.Now().Add(remaining))
		cur.Status.SandboxRouterTokenExpiry = &exp
		if err := rig.crd.Status().Update(ctx, &cur); err != nil {
			t.Fatal(err)
		}
		if _, err := reconciler.Reconcile(ctx, reqKey); err != nil {
			t.Fatalf("reconcile (%v left): %v", remaining, err)
		}
		if err := rig.crd.Get(ctx, reqKey.NamespacedName, &cur); err != nil {
			t.Fatal(err)
		}
		return cur
	}

	_ = setExpiryAndReconcile(20 * time.Minute)
	if routerMintCount.Load() != 1 {
		t.Fatalf("token refreshed prematurely at 20m left: routerMints=%d", routerMintCount.Load())
	}
	refreshed := setExpiryAndReconcile(10 * time.Minute)
	if routerMintCount.Load() != 2 {
		t.Fatalf("expected token refresh when <15m left, routerMints=%d", routerMintCount.Load())
	}
	rig.sandboxGW.mu.Lock()
	tok2 := rig.sandboxGW.providers[provName].Spec.Credentials[openshell.RouterTokenEnvVar]
	rig.sandboxGW.mu.Unlock()
	if tok2 == "" || tok2 == tok1 || refreshed.Status.SandboxRouterTokenExpiry == nil ||
		time.Until(refreshed.Status.SandboxRouterTokenExpiry.Time) < 50*time.Minute {
		t.Fatalf("refresh did not rotate provider token/expiry: tok1=%q tok2=%q exp=%v", tok1, tok2, refreshed.Status.SandboxRouterTokenExpiry)
	}
}

// ---- (d) Wake coalescing, maxWakesPerBoard, budget cap, pause/resume, and close cleanup ----

func TestBoardsE2E_WakeCoalescingCapsPauseResumeAndCloseCleanup(t *testing.T) {
	ctx := context.Background()
	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMHybrid)
	routerA, _ := rig.newRouterForAgent(e2eAgentClaude, "run-wake-a")

	// Create board with max_wakes=2 and budget_max_usd=1.00.
	created := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic":          "Wake caps & lifecycle",
		"members":        []string{e2eAgentAgy},
		"max_wakes":      2,
		"budget_max_usd": 1.00,
	})
	boardID := created["id"].(string)
	sbName := openshell.BoardSandboxName(rig.ns, boardID, e2eAgentAgy)

	// 1. Concurrent/back-to-back messages while wake 1 is in flight -> second coalesces!
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": "m1", "to": []string{e2eAgentAgy}, "wake": true})
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": "m2", "to": []string{e2eAgentAgy}, "wake": true})

	wakes, err := rig.store.ListBoardWakes(ctx, boardID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(wakes) != 2 {
		t.Fatalf("expected 2 wake records (running + coalesced), got %d: %+v", len(wakes), wakes)
	}
	if wakes[0].Status != postgresql.WakeCoalesced || wakes[1].Status != postgresql.WakeRunning {
		t.Fatalf("expected newest=coalesced, oldest=running; got %+v", wakes)
	}
	wake1 := wakes[1]

	// Complete wake 1 with persistent sandbox + spend 0.40 -> enters IdleReclaimer tracking.
	_, _ = rig.sandboxGW.Create(ctx, sbName, &osv1.SandboxSpec{}, openshell.BoardSandboxLabels(boardID, rig.ns, e2eAgentAgy))
	_ = rig.sandboxGW.EnsureProvider(ctx, openshell.RouterProvider(rig.ns, "board-"+sbName, "tok-ref", openshell.BoardSandboxLabels(boardID, rig.ns, e2eAgentAgy)))
	boardSvc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: openshell.BoardRouterServiceName(sbName), Namespace: rig.ns}}
	if err := rig.crd.Create(ctx, boardSvc); err != nil {
		t.Fatal(err)
	}
	if err := rig.wake.OnRunCompleted(ctx, boards.RunCompletion{
		TenantID: rig.tenantID, BoardID: boardID, WakeID: wake1.ID,
		Namespace: rig.ns, AgentName: e2eAgentAgy, RunID: wake1.RunID,
		Succeeded: true, SpendDeltaUSD: 0.40, SandboxName: sbName,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Pause suppresses wakes; Resume re-enables wakes.
	pauseResp := rig.uiRequest(http.MethodPost, "/api/boards/"+rig.ns+"/"+boardID+"/pause", "runner", map[string]any{})
	_ = pauseResp.Body.Close()
	if pauseResp.StatusCode != http.StatusOK {
		t.Fatalf("pause status = %d, want 200", pauseResp.StatusCode)
	}
	// Dispatch while paused -> blocked, wakeCount stays 1.
	outcomes, err := rig.wake.Dispatch(ctx, boards.MessageEvent{
		TenantID: rig.tenantID, BoardID: boardID, MsgID: "m-paused",
		Sender: rig.ns + "/" + e2eAgentClaude, To: []string{rig.ns + "/" + e2eAgentAgy}, Wake: true,
	})
	if err != nil || len(outcomes) != 1 || outcomes[0].Status != postgresql.WakeBlocked {
		t.Fatalf("paused dispatch outcomes = %+v err=%v, want blocked", outcomes, err)
	}
	resumeResp := rig.uiRequest(http.MethodPost, "/api/boards/"+rig.ns+"/"+boardID+"/resume", "runner", map[string]any{"wakeUnread": false})
	_ = resumeResp.Body.Close()
	if resumeResp.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d, want 200", resumeResp.StatusCode)
	}

	// 3. Wake 2 runs, then maxWakesPerBoard (2) blocks wake 3.
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": "m3-resumed", "to": []string{e2eAgentAgy}, "wake": true})
	wakes, _ = rig.store.ListBoardWakes(ctx, boardID, 20)
	if wakes[0].Status != postgresql.WakeRunning {
		t.Fatalf("wake 2 after resume status = %q, want running", wakes[0].Status)
	}
	wake2 := wakes[0]
	if err := rig.wake.OnRunCompleted(ctx, boards.RunCompletion{
		TenantID: rig.tenantID, BoardID: boardID, WakeID: wake2.ID,
		Namespace: rig.ns, AgentName: e2eAgentAgy, RunID: wake2.RunID,
		Succeeded: true, SpendDeltaUSD: 0.20, SandboxName: sbName,
	}); err != nil {
		t.Fatal(err)
	}
	// Exceeding maxWakesPerBoard=2 blocks wake 3.
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": "m4-over-cap", "to": []string{e2eAgentAgy}, "wake": true})
	wakes, _ = rig.store.ListBoardWakes(ctx, boardID, 20)
	if wakes[0].Status != postgresql.WakeBlocked || !strings.Contains(wakes[0].Reason, "maxWakesPerBoard") {
		t.Fatalf("wake 3 should be blocked by maxWakesPerBoard: %+v", wakes[0])
	}

	// 4. Budget cap blocks wake when spent_usd >= budget_max_usd.
	budgetBoard := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic":          "Budget cap board",
		"members":        []string{e2eAgentAgy},
		"max_wakes":      10,
		"budget_max_usd": 0.50,
	})
	budgetBoardID := budgetBoard["id"].(string)
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": budgetBoardID, "body": "b1", "to": []string{e2eAgentAgy}, "wake": true})
	bwakes, _ := rig.store.ListBoardWakes(ctx, budgetBoardID, 10)
	if err := rig.wake.OnRunCompleted(ctx, boards.RunCompletion{
		TenantID: rig.tenantID, BoardID: budgetBoardID, WakeID: bwakes[0].ID,
		Namespace: rig.ns, AgentName: e2eAgentAgy, RunID: bwakes[0].RunID,
		Succeeded: true, SpendDeltaUSD: 0.55,
	}); err != nil {
		t.Fatal(err)
	}
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": budgetBoardID, "body": "b2-over-budget", "to": []string{e2eAgentAgy}, "wake": true})
	bwakes, _ = rig.store.ListBoardWakes(ctx, budgetBoardID, 10)
	if bwakes[0].Status != postgresql.WakeBlocked || !strings.Contains(bwakes[0].Reason, "budget") {
		t.Fatalf("over-budget wake should be blocked: %+v", bwakes[0])
	}

	// 5. Close cancels in-flight wakes and triggers IdleReclaimer / BoardSandboxBackend.Release cleanup!
	closeBoard := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic":   "Close cleanup board",
		"members": []string{e2eAgentAgy},
	})
	closeBoardID := closeBoard["id"].(string)
	closeSB := openshell.BoardSandboxName(rig.ns, closeBoardID, e2eAgentAgy)
	_, _ = rig.sandboxGW.Create(ctx, closeSB, &osv1.SandboxSpec{}, openshell.BoardSandboxLabels(closeBoardID, rig.ns, e2eAgentAgy))
	_ = rig.sandboxGW.EnsureProvider(ctx, openshell.RouterProvider(rig.ns, "board-"+closeSB, "tok-close", openshell.BoardSandboxLabels(closeBoardID, rig.ns, e2eAgentAgy)))
	closeSvc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: openshell.BoardRouterServiceName(closeSB), Namespace: rig.ns}}
	if err := rig.crd.Create(ctx, closeSvc); err != nil {
		t.Fatal(err)
	}
	// Start an in-flight wake on closeBoardID.
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": closeBoardID, "body": "in-flight", "to": []string{e2eAgentAgy}, "wake": true})
	// Also track boardID's idle sandbox (tracked above) and close both boards.
	_ = mustMCPToolCall(t, routerA, "board_close", map[string]any{"board_id": closeBoardID})
	_ = mustMCPToolCall(t, routerA, "board_close", map[string]any{"board_id": boardID})

	// Verify closeBoardID's in-flight wake was cancelled/failed.
	cwakes, _ := rig.store.ListBoardWakes(ctx, closeBoardID, 10)
	if len(cwakes) == 0 || cwakes[0].Status != postgresql.WakeFailed {
		t.Fatalf("in-flight wake should be failed/cancelled on board_close: %+v", cwakes)
	}
	// Verify persistent sandboxes, gateway providers, and board router Services were deleted by Release!
	for _, sname := range []string{sbName, closeSB} {
		if _, err := rig.sandboxGW.Get(ctx, sname); err == nil {
			t.Fatalf("sandbox %s should have been deleted on board_close", sname)
		}
		var svcCheck corev1.Service
		if err := rig.crd.Get(ctx, client.ObjectKey{Namespace: rig.ns, Name: openshell.BoardRouterServiceName(sname)}, &svcCheck); err == nil {
			t.Fatalf("board router Service for %s should have been deleted on board_close", sname)
		}
	}
	rig.sandboxGW.mu.Lock()
	remainingProvs := len(rig.sandboxGW.providers)
	rig.sandboxGW.mu.Unlock()
	if remainingProvs != 0 {
		t.Fatalf("expected 0 remaining gateway providers after board_close, got %d", remainingProvs)
	}
}

// ---- (e) Always-on human audit & human steering provenance ----

func assertViewerSSEAuditStream(t *testing.T, rig *boardsE2ERig, boardID, narrowedSecret string, routerA *router.Router) {
	t.Helper()
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, rig.uiSrv.URL+"/api/boards/"+rig.ns+"/"+boardID+"/stream?role=viewer", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE stream status = %d, want 200", sseResp.StatusCode)
	}

	sseMsgs := make(chan uiBoardMessage, 4)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m uiBoardMessage
				if json.Unmarshal([]byte(data), &m) == nil {
					sseMsgs <- m
				}
			}
		}
	}()

	select {
	case m := <-sseMsgs:
		if !m.Verified || !m.IsNarrowed || m.Body != narrowedSecret {
			t.Fatalf("SSE catch-up narrowed audit message mismatch: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE catch-up message")
	}

	const liveText = "live-update-via-mcp"
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{"board_id": boardID, "body": liveText, "wake": false})
	select {
	case m := <-sseMsgs:
		if !m.Verified || m.Body != liveText {
			t.Fatalf("SSE live message mismatch: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live SSE message")
	}
}

func TestBoardsE2E_AlwaysOnHumanAuditAndSteeringProvenance(t *testing.T) {
	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMHybrid)
	routerA, _ := rig.newRouterForAgent(e2eAgentClaude, "run-hum-a")
	routerB, _ := rig.newRouterForAgent(e2eAgentAgy, "run-hum-b")

	boardID := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic": "Human audit & steering", "members": []string{e2eAgentAgy, e2eAgentGamma},
	})["id"].(string)

	const narrowedSecret = "narrowed-agent-to-agent-plan-42"
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{
		"board_id": boardID, "body": narrowedSecret, "to": []string{e2eAgentAgy}, "wake": false,
	})

	// 1. :8083 RoleViewer audit-decrypts all messages (including narrowed) and receives live SSE updates.
	assertViewerSSEAuditStream(t, rig, boardID, narrowedSecret, routerA)

	viewerPost := rig.uiRequest(http.MethodPost, "/api/boards/"+rig.ns+"/"+boardID+"/messages", "viewer", map[string]any{"body": "viewer cannot steer"})
	_ = viewerPost.Body.Close()
	if viewerPost.StatusCode != http.StatusForbidden {
		t.Fatalf("RoleViewer POST message status = %d, want 403", viewerPost.StatusCode)
	}

	// 2. :8083 RoleRunner posts human steering signed by HumanGateway, wakes Agent B, and logs metadata-only AuditBoardPost.
	const steeringPlaintext = "HUMAN_STEERING_CONFIDENTIAL_DIRECTIVE_98765"
	steerResp := rig.uiRequest(http.MethodPost, "/api/boards/"+rig.ns+"/"+boardID+"/messages", "runner", map[string]any{
		"body": steeringPlaintext, "to": []string{e2eAgentAgy}, "wake": true,
	})
	defer func() { _ = steerResp.Body.Close() }()
	if steerResp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(steerResp.Body)
		t.Fatalf("RoleRunner human steering status = %d: %s", steerResp.StatusCode, string(b))
	}

	readB := mustMCPToolCall(t, routerB, "board_read", map[string]any{"board_id": boardID, "after_seq": 2})
	msgsB := readB["messages"].([]any)
	if len(msgsB) != 1 {
		t.Fatalf("Agent B expected 1 human steering message, got %d", len(msgsB))
	}
	hm := msgsB[0].(map[string]any)
	if hm["verified"] != true || hm["senderType"] != boardcrypto.SenderHuman ||
		hm["senderId"] != rig.runnerID.UserID || hm["body"] != steeringPlaintext {
		t.Fatalf("Agent B human steering provenance mismatch: %+v", hm)
	}

	wakes, err := rig.store.ListBoardWakes(context.Background(), boardID, 10)
	if err != nil || len(wakes) != 1 || wakes[0].AgentName != e2eAgentAgy || wakes[0].Status != postgresql.WakeRunning {
		t.Fatalf("expected running wake on %s from human steering, got %+v err=%v", e2eAgentAgy, wakes, err)
	}

	var foundAudit bool
	for _, ev := range rig.audit.events {
		rawEv, _ := json.Marshal(ev)
		if strings.Contains(string(rawEv), steeringPlaintext) {
			t.Fatalf("SECURITY VIOLATION: human steering plaintext leaked into audit_events: %s", string(rawEv))
		}
		if ev.Action == postgresql.AuditBoardPost && ev.Name == boardID {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected AuditBoardPost event for board %s, got %+v", boardID, rig.audit.events)
	}
}

// ---- (f) Pure CNSA 2.0 mlkem1024 mode ----

func TestBoardsE2E_PureCNSA20MLKEM1024(t *testing.T) {
	rig := newBoardsE2ERig(t, agentorcav1alpha1.BoardKEMPure)
	routerA, _ := rig.newRouterForAgent(e2eAgentClaude, "run-cnsa-a")
	routerB, _ := rig.newRouterForAgent(e2eAgentAgy, "run-cnsa-b")

	created := mustMCPToolCall(t, routerA, "board_create", map[string]any{
		"topic":   "Pure CNSA 2.0 ML-KEM-1024 board",
		"members": []string{e2eAgentAgy},
	})
	boardID := created["id"].(string)

	const artBody = "pure-mlkem1024-artifact-payload"
	artPut := mustMCPToolCall(t, routerA, "artifact_put", map[string]any{
		"board_id":     boardID,
		"name":         "cnsa.txt",
		"content":      artBody,
		"content_type": e2eContentTypeText,
	})
	const msgBody = "pure-mlkem1024-message-payload"
	_ = mustMCPToolCall(t, routerA, "board_post", map[string]any{
		"board_id": boardID,
		"body":     msgBody,
		"wake":     false,
	})

	// Verify stored wrapped keys actually used pure hpke.MLKEM1024() (NOT hybrid MLKEM1024P384).
	wantKEMID := hpke.MLKEM1024().ID()
	_, rawKeys, ok := rig.store.rawMessage(boardID, 1)
	if !ok || len(rawKeys) < 3 {
		t.Fatalf("expected >=3 wrapped keys (A, B, audit), got ok=%v len=%d", ok, len(rawKeys))
	}
	for _, k := range rawKeys {
		if k.KEMID != wantKEMID {
			t.Fatalf("wrapped key %s KEMID = 0x%04x, want pure MLKEM1024 0x%04x", k.RecipientID, k.KEMID, wantKEMID)
		}
	}

	// Agent B decrypts and verifies both message and artifact.
	readB := mustMCPToolCall(t, routerB, "board_read", map[string]any{"board_id": boardID})
	msgsB := readB["messages"].([]any)
	if len(msgsB) != 1 || msgsB[0].(map[string]any)["verified"] != true || msgsB[0].(map[string]any)["body"] != msgBody {
		t.Fatalf("Agent B pure mlkem1024 message read mismatch: %+v", msgsB)
	}
	artGet := mustMCPToolCall(t, routerB, "artifact_get", map[string]any{"board_id": boardID, "name": "cnsa.txt"})
	if artGet["verified"] != true || artGet["content"] != artBody || artGet["plaintextSha384"] != artPut["plaintextSha384"] {
		t.Fatalf("Agent B pure mlkem1024 artifact read mismatch: %+v", artGet)
	}

	// :8083 RoleViewer audit-decrypts message and artifact under pure mlkem1024.
	uiResp := rig.uiRequest(http.MethodGet, "/api/boards/"+rig.ns+"/"+boardID, "viewer", nil)
	defer func() { _ = uiResp.Body.Close() }()
	var detail uiBoardDetail
	if err := json.NewDecoder(uiResp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 1 || !detail.Messages[0].Verified || detail.Messages[0].Body != msgBody {
		t.Fatalf("UI pure mlkem1024 audit-decrypt mismatch: %+v", detail.Messages)
	}
	artUIResp := rig.uiRequest(http.MethodGet, "/api/boards/"+rig.ns+"/"+boardID+"/artifacts/cnsa.txt", "viewer", nil)
	defer func() { _ = artUIResp.Body.Close() }()
	var uiArt uiDecryptedArtifact
	if err := json.NewDecoder(artUIResp.Body).Decode(&uiArt); err != nil {
		t.Fatal(err)
	}
	if !uiArt.Verified || uiArt.Content != artBody {
		t.Fatalf("UI pure mlkem1024 artifact audit-decrypt mismatch: %+v", uiArt)
	}

	// :8083 RoleRunner human steering under pure mlkem1024 is verified by Agent B.
	steerResp := rig.uiRequest(http.MethodPost, "/api/boards/"+rig.ns+"/"+boardID+"/messages", "runner", map[string]any{
		"body": "pure-mlkem1024-human-steering",
		"wake": false,
	})
	_ = steerResp.Body.Close()
	if steerResp.StatusCode != http.StatusCreated {
		t.Fatalf("pure mlkem1024 human steering status = %d, want 201", steerResp.StatusCode)
	}
	readB2 := mustMCPToolCall(t, routerB, "board_read", map[string]any{"board_id": boardID, "after_seq": 1})
	msgsB2 := readB2["messages"].([]any)
	if len(msgsB2) != 1 || msgsB2[0].(map[string]any)["verified"] != true ||
		msgsB2[0].(map[string]any)["senderType"] != boardcrypto.SenderHuman ||
		msgsB2[0].(map[string]any)["body"] != "pure-mlkem1024-human-steering" {
		t.Fatalf("Agent B pure mlkem1024 human steering read mismatch: %+v", msgsB2)
	}
}
