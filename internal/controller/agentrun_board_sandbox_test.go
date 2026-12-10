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
	"slices"
	"strings"
	"testing"
	"time"

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgotesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const testSessionID = "sess-9"

const boardTestJWT = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.signature"

type fakeMembers map[string]bool

func (f fakeMembers) IsActiveMember(_ context.Context, boardID, ns, agent string) (bool, error) {
	return f[boardID+"/"+ns+"/"+agent], nil
}

func tenantFor(def agentorcav1alpha1.BoardPolicy) *agentorcav1alpha1.TenantConfig {
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec:       agentorcav1alpha1.TenantConfigSpec{TenantID: "tnt_01960000-0000-7000-8000-000000000011", AllowedNamespaces: []string{"default"}},
	}
	if def != "" {
		tc.Spec.Boards = &agentorcav1alpha1.TenantBoardsSpec{DefaultPolicy: def}
	}
	return tc
}

func boardRun() (*agentorcav1alpha1.AgentRun, *corev1.Secret) {
	run, token := gitRun()
	// A pod-style token Secret carries the raw ServiceAccount JWT.
	token.Data = map[string][]byte{"OPENAI_API_KEY": []byte(boardTestJWT), "STRAY": []byte(boardTestJWT), "OPENAI_BASE_URL": []byte("http://router/v1")}
	return run, token
}

func tokenRequests(r *AgentRunReconciler) []clientgotesting.CreateAction {
	var out []clientgotesting.CreateAction
	for _, a := range r.K8s.(interface {
		Actions() []clientgotesting.Action
	}).Actions() {
		if c, ok := a.(clientgotesting.CreateAction); ok && c.GetSubresource() == "token" {
			out = append(out, c)
		}
	}
	return out
}

func TestEnsureSandbox_RouterBearerLivesOnlyInRefreshedProvider(t *testing.T) {
	gw := newStubGateway()
	run, token := boardRun()
	r, cl := sandboxReconciler(t, gw, run, token, tenantFor(""))

	sb, err := r.ensureSandbox(context.Background(), run, sandboxedAgent(), "tok", "http://router:8080")
	if err != nil {
		t.Fatalf("ensureSandbox: %v", err)
	}
	spec := gw.specs[sb.Name]

	// A bound, 1h, router-audience token was minted for the agent's own SA.
	reqs := tokenRequests(r)
	if len(reqs) != 1 {
		t.Fatalf("token requests = %d", len(reqs))
	}
	tr := reqs[0].GetObject().(*authv1.TokenRequest)
	if len(tr.Spec.Audiences) != 1 || tr.Spec.Audiences[0] != security.ModelRouterTokenAudience || *tr.Spec.ExpirationSeconds != 3600 {
		t.Fatalf("token request spec = %+v, want one router-audience token of 3600s", tr.Spec)
	}
	if reqs[0].GetResource().Resource != "serviceaccounts" {
		t.Fatalf("token minted via %v", reqs[0].GetResource())
	}
	// The value lives only in the provider, under both placeholders' names.
	prov := gw.providers[openshell.RouterProviderName("default", "run-1")]
	if prov == nil || !strings.HasPrefix(prov.Spec.Credentials[openshell.RouterTokenEnvVar], "eyJhbGciOiJSUzI1NiJ9.minted") ||
		prov.Spec.Credentials[openshell.OpenAIAPIKeyEnvVar] != prov.Spec.Credentials[openshell.RouterTokenEnvVar] {
		t.Fatalf("router provider = %+v", prov)
	}
	if gw.profiles[prov.Type] == nil {
		t.Fatal("the router profile must be registered")
	}
	// The endpoint is bound to it and the sandbox attaches it.
	ep := spec.Policy.NetworkPolicies["agentorca-router"].Endpoints[0]
	if ep.CredentialBinding == nil || ep.CredentialBinding.Provider != prov.Name {
		t.Fatalf("router endpoint binding = %+v", ep.CredentialBinding)
	}
	if !slices.Contains(spec.Providers, prov.Name) {
		t.Fatalf("providers = %v", spec.Providers)
	}
	// No JWT, SA token or private key reaches the sandbox spec in any form.
	assertNoSecretsInSpec(t, spec, prov.Spec.Credentials[openshell.RouterTokenEnvVar])
	if _, ok := spec.Environment["OPENAI_API_KEY"]; ok {
		t.Fatal("OPENAI_API_KEY must be a provider placeholder, not an env value")
	}
	if _, ok := spec.Environment["STRAY"]; ok {
		t.Fatal("any JWT-shaped env value must be dropped")
	}
	if got := fetchSandboxRun(t, cl, run).Status.SandboxRouterTokenExpiry; got == nil || time.Until(got.Time) < 50*time.Minute {
		t.Fatalf("expiry = %v", got)
	}
}

// assertNoSecretsInSpec fails if the spec carries a JWT, a PEM block, the
// token itself, or anything named like a private key.
func assertNoSecretsInSpec(t *testing.T, spec *osv1.SandboxSpec, tokenValue string) {
	t.Helper()
	all := make([]string, 0, 2*len(spec.Environment)+len(spec.Command))
	for k, v := range spec.Environment {
		all = append(all, k, v)
	}
	all = append(all, spec.Command...)
	for _, v := range all {
		low := strings.ToLower(v)
		if strings.Contains(v, boardTestJWT) || (tokenValue != "" && strings.Contains(v, tokenValue)) ||
			jwtShape.MatchString(v) || strings.Contains(v, "BEGIN PRIVATE KEY") || strings.Contains(low, "private_key") ||
			strings.Contains(low, "privatekey") || strings.Contains(low, "kem_key") || strings.Contains(low, "serviceaccount/token") {
			t.Errorf("sandbox spec carries secret-looking material: %q", v)
		}
	}
}

func TestRefreshSandboxRouterToken_SurvivesBeyondFifteenMinutes(t *testing.T) {
	gw := newStubGateway()
	run, token := boardRun()
	r, cl := sandboxReconciler(t, gw, run, token, tenantFor(""))
	agent := sandboxedAgent()
	if _, err := r.ensureSandbox(context.Background(), run, agent, "tok", "http://router:8080"); err != nil {
		t.Fatal(err)
	}
	name := openshell.RouterProviderName("default", "run-1")
	first := gw.providers[name].Spec.Credentials[openshell.RouterTokenEnvVar]

	// 40 minutes in: 20 minutes left, outside the refresh window. No new mint.
	run = fetchSandboxRun(t, cl, run)
	soon := metav1.NewTime(time.Now().Add(20 * time.Minute))
	run.Status.SandboxRouterTokenExpiry = &soon
	r.refreshSandboxRouterToken(context.Background(), run, agent)
	if len(tokenRequests(r)) != 1 || gw.providers[name].Spec.Credentials[openshell.RouterTokenEnvVar] != first {
		t.Fatal("a token with 20m left must not be replaced yet")
	}

	// 50 minutes in: 10 minutes left. The provider gets a fresh token and the
	// expiry moves out, with no sandbox restart and no env change.
	nearly := metav1.NewTime(time.Now().Add(10 * time.Minute))
	run.Status.SandboxRouterTokenExpiry = &nearly
	r.refreshSandboxRouterToken(context.Background(), run, agent)
	second := gw.providers[name].Spec.Credentials[openshell.RouterTokenEnvVar]
	if len(tokenRequests(r)) != 2 || second == first || second == "" {
		t.Fatalf("expected a refreshed token, got %q (first %q), %d requests", second, first, len(tokenRequests(r)))
	}
	if got := fetchSandboxRun(t, cl, run).Status.SandboxRouterTokenExpiry; got == nil || time.Until(got.Time) < 50*time.Minute {
		t.Fatalf("expiry after refresh = %v", got)
	}

	// An expired-looking status with no provider (a run that never had one) is left alone.
	bare := &agentorcav1alpha1.AgentRun{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"}}
	r.refreshSandboxRouterToken(context.Background(), bare, agent)
	if len(tokenRequests(r)) != 2 {
		t.Fatal("no expiry recorded means nothing to refresh")
	}
}

func TestAuthorizeBoardSandbox(t *testing.T) {
	isolated := sandboxedAgent()
	isolated.Spec.Boards = &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}
	restricted := sandboxedAgent()
	restricted.Spec.Boards = &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyRestricted}
	good := openshell.BoardSandboxName("default", "brd-1", "coder")
	bound := func(sandbox string) *agentorcav1alpha1.AgentRunBoardRef {
		return &agentorcav1alpha1.AgentRunBoardRef{BoardID: "brd-1", SandboxName: sandbox}
	}
	type want struct{ enabled, denied, err bool }
	cases := []struct {
		name    string
		agent   *agentorcav1alpha1.Agent
		tenant  *agentorcav1alpha1.TenantConfig
		board   *agentorcav1alpha1.AgentRunBoardRef
		members BoardMembership
		want    want
	}{
		{"default-open, zero YAML", sandboxedAgent(), tenantFor(""), nil, nil, want{enabled: true}},
		{"no tenant claims the namespace", sandboxedAgent(), nil, nil, nil, want{}},
		{"isolated agent is denied at the proxy", isolated, tenantFor(""), nil, nil, want{denied: true}},
		{"tenant zero-trust default still lets a restricted agent have its own boards", restricted, tenantFor(agentorcav1alpha1.BoardPolicyRestricted), nil, nil, want{enabled: true}},
		{"board run, derived sandbox, member", sandboxedAgent(), tenantFor(""), bound(good), fakeMembers{"brd-1/default/coder": true}, want{enabled: true}},
		{"board run naming another board's sandbox", sandboxedAgent(), tenantFor(""), bound("ao-0123456789abcdef"), fakeMembers{"brd-1/default/coder": true}, want{enabled: true, err: true}},
		{"board run, agent not a member", sandboxedAgent(), tenantFor(""), bound(good), fakeMembers{}, want{enabled: true, err: true}},
		{"board run, no membership authorizer", sandboxedAgent(), tenantFor(""), bound(good), nil, want{enabled: true, err: true}},
		{"board run for an isolated agent", isolated, tenantFor(""), bound(good), fakeMembers{"brd-1/default/coder": true}, want{denied: true, err: true}},
		{"board run outside any tenant", sandboxedAgent(), nil, bound(good), fakeMembers{"brd-1/default/coder": true}, want{err: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run, token := boardRun()
			run.Spec.Board = c.board
			objs := []client.Object{run, token}
			if c.tenant != nil {
				objs = append(objs, c.tenant)
			}
			r, _ := sandboxReconciler(t, newStubGateway(), objs...)
			r.BoardMembers = c.members
			dec, err := r.authorizeBoardSandbox(context.Background(), run, c.agent)
			if (err != nil) != c.want.err || dec.Enabled != c.want.enabled || dec.Denied != c.want.denied {
				t.Fatalf("got %+v err=%v, want %+v", dec, err, c.want)
			}
		})
	}
}

func TestEnsureSandbox_WiresHarnessAndBoardEnv(t *testing.T) {
	gw := newStubGateway()
	run, token := boardRun()
	run.Spec.Board = &agentorcav1alpha1.AgentRunBoardRef{
		BoardID: "brd-1", TriggerMsgID: "m-7", ResumeSessionID: "sess-42", SandboxName: openshell.BoardSandboxName("default", "brd-1", "coder"),
	}
	r, _ := sandboxReconciler(t, gw, run, token, tenantFor(""))
	r.BoardMembers = fakeMembers{"brd-1/default/coder": true}
	agent := sandboxedAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	agent.Spec.Runtime.Command = []string{"claude", "-p", "review", "--output-format", "stream-json"}

	sb, err := r.ensureSandbox(context.Background(), run, agent, "tok", "http://router:8080")
	if err != nil {
		t.Fatal(err)
	}
	spec := gw.specs[sb.Name]
	env := spec.Environment
	host := "agentorca-router-run-1.default.svc.cluster.local"
	for k, want := range map[string]string{
		openshell.EnvMCPURL: "http://" + host + ":8080/mcp", openshell.EnvBoardURL: "http://" + host + ":8080/v1/boards",
		openshell.EnvBoardID: "brd-1", openshell.EnvBoardTriggerID: "m-7", openshell.EnvResumeSession: "sess-42",
	} {
		if env[k] != want {
			t.Errorf("env[%s] = %q, want %q", k, env[k], want)
		}
	}
	if spec.Command[0] != "/bin/sh" || spec.Command[len(spec.Command)-1] != "stream-json" || !strings.Contains(spec.Command[2], "--resume") {
		t.Fatalf("harness command not wired: %v", spec.Command)
	}
	assertNoSecretsInSpec(t, spec, "")
}

func TestEnsureSandbox_IsolatedAgentGetsNoBoardAccess(t *testing.T) {
	gw := newStubGateway()
	run, token := boardRun()
	r, _ := sandboxReconciler(t, gw, run, token, tenantFor(""))
	agent := sandboxedAgent()
	agent.Spec.Boards = &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated}
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	agent.Spec.Runtime.Command = []string{"claude", "-p", "x"}

	sb, err := r.ensureSandbox(context.Background(), run, agent, "tok", "http://router:8080")
	if err != nil {
		t.Fatal(err)
	}
	spec := gw.specs[sb.Name]
	if _, ok := spec.Environment[openshell.EnvMCPURL]; ok {
		t.Fatal("an isolated agent gets no MCP endpoint")
	}
	if spec.Command[0] != "claude" {
		t.Fatalf("command must stay untouched: %v", spec.Command)
	}
	denied := make([]string, 0, 3)
	for _, ep := range spec.Policy.NetworkPolicies["agentorca-router"].Endpoints {
		for _, d := range ep.DenyRules {
			denied = append(denied, d.Path)
		}
	}
	if fmt.Sprint(denied) != "[/mcp /v1/boards /v1/boards/**]" {
		t.Fatalf("proxy deny rules = %v", denied)
	}
	// It still authenticates to its router for LLM calls.
	if gw.providers[openshell.RouterProviderName("default", "run-1")] == nil {
		t.Fatal("the router provider is still needed for chat completions")
	}
}

func TestRecordHarnessSession(t *testing.T) {
	gw := newStubGateway()
	run, token := boardRun()
	r, cl := sandboxReconciler(t, gw, run, token)
	logs := `{"type":"system","subtype":"init","session_id":"` + testSessionID + `"}` + "\n" + `{"type":"result","result":"ok","session_id":"` + testSessionID + `"}` + "\n"
	r.recordHarnessSession(context.Background(), run, openshell.HarnessClaudeCode, logs)
	if got := fetchSandboxRun(t, cl, run).Status.HarnessSessionID; got != testSessionID {
		t.Fatalf("HarnessSessionID = %q", got)
	}
	r.recordHarnessSession(context.Background(), run, openshell.HarnessClaudeCode, "no session here")
	if got := fetchSandboxRun(t, cl, run).Status.HarnessSessionID; got != testSessionID {
		t.Fatalf("a later read without an id must not clear it: %q", got)
	}
}

type fakeBoardLifecycle struct {
	started   []string
	completed []boards.RunCompletion
}

func (f *fakeBoardLifecycle) OnRunCompleted(_ context.Context, ev boards.RunCompletion) error {
	f.completed = append(f.completed, ev)
	return nil
}

func (f *fakeBoardLifecycle) OnSandboxWakeStarted(boardID, ns, agent string) {
	f.started = append(f.started, boardID+"/"+ns+"/"+agent)
}

func TestPersistentBoardSandbox_ReuseResumeAndRecreateAfterReclaim(t *testing.T) {
	gw := newStubGateway()
	jobs := newWorkflowJobs()
	gw.execFn = jobs.exec

	sbName := openshell.BoardSandboxName("default", "brd-persist", "coder")
	run1, token1 := boardRun()
	run1.Name = "wake-run-1"
	run1.Labels = map[string]string{
		tenancy.LabelTenantID: "tnt_01960000-0000-7000-8000-000000000011",
		boards.LabelBoardID:   "brd-persist",
		boards.LabelBoardWake: "wk-1",
	}
	run1.Spec.Board = &agentorcav1alpha1.AgentRunBoardRef{
		BoardID: "brd-persist", TriggerMsgID: "m-1", SandboxName: sbName,
	}
	run1.Status.Phase = agentorcav1alpha1.AgentRunPhaseRunning
	token1.Name = "tok-1"

	run2, token2 := boardRun()
	run2.Name = "wake-run-2"
	run2.Labels = map[string]string{
		tenancy.LabelTenantID: "tnt_01960000-0000-7000-8000-000000000011",
		boards.LabelBoardID:   "brd-persist",
		boards.LabelBoardWake: "wk-2",
	}
	run2.Spec.PriorRunRef = "wake-run-1"
	run2.Spec.Board = &agentorcav1alpha1.AgentRunBoardRef{
		BoardID: "brd-persist", TriggerMsgID: "m-2", SandboxName: sbName, ResumeSessionID: "sess-persisted-1",
	}
	token2.Name = "tok-2"

	run3, token3 := boardRun()
	run3.Name = "wake-run-3"
	run3.Spec.Board = &agentorcav1alpha1.AgentRunBoardRef{
		BoardID: "brd-persist", TriggerMsgID: "m-3", SandboxName: sbName, ResumeSessionID: "sess-persisted-1",
	}
	token3.Name = "tok-3"

	r, cl := sandboxReconciler(t, gw, run1, token1, run2, token2, run3, token3, tenantFor(""))
	hooks := &fakeBoardLifecycle{}
	r.BoardMembers = fakeMembers{"brd-persist/default/coder": true}
	r.BoardHooks = hooks

	agent := sandboxedAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	agent.Spec.Runtime.Command = []string{"claude", "-p", "check board", "--output-format", "stream-json"}

	// 1. Wake 1: first call creates idle sandbox (Provisioning -> ready=false).
	if err := r.ensureBoardRouterService(context.Background(), run1); err != nil {
		t.Fatalf("ensureBoardRouterService: %v", err)
	}
	sb, ready, err := r.ensureBoardSandboxJob(context.Background(), run1, agent, "tok-1", "http://"+r.boardSandboxRouterHost(run1)+":8080")
	if err != nil || ready || sb.Name != sbName {
		t.Fatalf("first call = (sb=%v, ready=%v, err=%v), want provisioning %s", sb, ready, err, sbName)
	}
	assertNoSecretsInSpec(t, gw.specs[sbName], "")

	// Transition sandbox to Ready -> second call starts detached wake job via StartCommandJob.
	gw.sandboxes[sbName].Status.Phase = osv1.SandboxReady
	sb, ready, err = r.ensureBoardSandboxJob(context.Background(), run1, agent, "tok-1", "http://"+r.boardSandboxRouterHost(run1)+":8080")
	if err != nil || !ready {
		t.Fatalf("ready call = (sb=%v, ready=%v, err=%v), want ready=true", sb, ready, err)
	}
	id1 := openshell.WorkflowJobName("default", "wake-run-1")
	script1 := jobs.script(sbName, id1)
	if !strings.Contains(script1, "AGENTORC_BOARD_ID='brd-persist'") || strings.Contains(script1, boardTestJWT) {
		t.Fatalf("wake 1 job script invalid:\n%s", script1)
	}

	// Poll wake 1 to completion and verify HarnessSessionID extraction from job output.
	run1.Status.SandboxName = sbName
	streamOut := `{"type":"system","subtype":"init","session_id":"sess-persisted-1"}` + "\n" +
		`{"type":"result","subtype":"success","result":"replied on board","session_id":"sess-persisted-1"}` + "\n"
	jobs.complete(sbName, id1, 0, streamOut)
	if _, err := r.checkBoardSandboxProgress(context.Background(), run1, agent); err != nil {
		t.Fatalf("checkBoardSandboxProgress: %v", err)
	}
	got1 := fetchSandboxRun(t, cl, run1)
	if got1.Status.Phase != agentorcav1alpha1.AgentRunPhaseSucceeded || got1.Status.HarnessSessionID != "sess-persisted-1" {
		t.Fatalf("run1 after job exit = phase:%s session:%q", got1.Status.Phase, got1.Status.HarnessSessionID)
	}

	// deleteRunSandbox & deleteRunProviders must preserve the persistent board sandbox!
	r.deleteRunSandbox(context.Background(), got1)
	r.deleteRunProviders(context.Background(), got1)
	if _, alive := gw.sandboxes[sbName]; !alive {
		t.Fatal("persistent board sandbox must stay alive across wakes")
	}

	// 2. Wake 2 reuses existing alive sandbox directly (ready=true on first call) and passes ResumeSessionID.
	if err := r.ensureBoardRouterService(context.Background(), run2); err != nil {
		t.Fatalf("ensureBoardRouterService wake 2: %v", err)
	}
	var svc corev1.Service
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: openshell.BoardRouterServiceName(sbName)}, &svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Selector[security.LabelAgentRunName] != "wake-run-2" {
		t.Fatalf("board router service selector = %v, want wake-run-2", svc.Spec.Selector)
	}
	_, ready, err = r.ensureBoardSandboxJob(context.Background(), run2, agent, "tok-2", "http://"+r.boardSandboxRouterHost(run2)+":8080")
	if err != nil || !ready {
		t.Fatalf("wake 2 reuse = (ready=%v, err=%v), want ready=true", ready, err)
	}
	id2 := openshell.WorkflowJobName("default", "wake-run-2")
	script2 := jobs.script(sbName, id2)
	if !strings.Contains(script2, "AGENTORC_RESUME_SESSION='sess-persisted-1'") || !strings.Contains(script2, "--resume") {
		t.Fatalf("wake 2 job script lacks resume session:\n%s", script2)
	}

	// 3. Simulate IdleReclaimer deleting the sandbox -> Wake 3 transparently recreates it.
	_ = gw.Delete(context.Background(), sbName)
	sb3, ready, err := r.ensureBoardSandboxJob(context.Background(), run3, agent, "tok-3", "http://"+r.boardSandboxRouterHost(run3)+":8080")
	if err != nil || ready || sb3 == nil || sb3.Name != sbName {
		t.Fatalf("wake 3 after reclaim = (sb=%v, ready=%v, err=%v), want transparent recreate", sb3, ready, err)
	}
	if _, recreated := gw.sandboxes[sbName]; !recreated {
		t.Fatal("wake 3 must recreate reclaimed sandbox")
	}
}

func TestEnsureBoardWakeFinalized_IncrementalSpendWithoutDoubleCount(t *testing.T) {
	gw := newStubGateway()
	sbName := openshell.BoardSandboxName("default", "brd-spend", "coder")

	run1 := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wake-1", Namespace: "default",
			Labels: map[string]string{
				tenancy.LabelTenantID: "tnt_01960000-0000-7000-8000-000000000011",
				boards.LabelBoardID:   "brd-spend",
				boards.LabelBoardWake: "wk-1",
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: "coder",
			Board:    &agentorcav1alpha1.AgentRunBoardRef{BoardID: "brd-spend", SandboxName: sbName},
		},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:            agentorcav1alpha1.AgentRunPhaseSucceeded,
			SpendUSD:         "0.100000",
			HarnessSessionID: "sess-1",
			SandboxName:      sbName,
		},
	}
	run2 := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wake-2", Namespace: "default",
			Labels: map[string]string{
				tenancy.LabelTenantID: "tnt_01960000-0000-7000-8000-000000000011",
				boards.LabelBoardID:   "brd-spend",
				boards.LabelBoardWake: "wk-2",
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef:    "coder",
			PriorRunRef: "wake-1",
			Board:       &agentorcav1alpha1.AgentRunBoardRef{BoardID: "brd-spend", SandboxName: sbName},
		},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:            agentorcav1alpha1.AgentRunPhaseSucceeded,
			SpendUSD:         "0.160000", // cumulative (0.10 prior + 0.06 new)
			HarnessSessionID: "sess-1",
			SandboxName:      sbName,
		},
	}

	r, cl := sandboxReconciler(t, gw, run1, run2)
	hooks := &fakeBoardLifecycle{}
	r.BoardHooks = hooks

	// Finalize wake 1 twice -> callback fires exactly once with $0.10.
	if err := r.ensureBoardWakeFinalized(context.Background(), run1); err != nil {
		t.Fatalf("finalize run1: %v", err)
	}
	run1Latest := fetchSandboxRun(t, cl, run1)
	if err := r.ensureBoardWakeFinalized(context.Background(), run1Latest); err != nil {
		t.Fatalf("re-finalize run1: %v", err)
	}
	if len(hooks.completed) != 1 {
		t.Fatalf("finalize must be idempotent, got %d callbacks", len(hooks.completed))
	}
	if hooks.completed[0].SpendDeltaUSD < 0.099 || hooks.completed[0].SpendDeltaUSD > 0.101 {
		t.Fatalf("wake 1 SpendDeltaUSD = %v, want 0.10", hooks.completed[0].SpendDeltaUSD)
	}

	// Finalize wake 2 (PriorRunRef=wake-1) -> callback gets only the $0.06 delta, not $0.16!
	if err := r.ensureBoardWakeFinalized(context.Background(), run2); err != nil {
		t.Fatalf("finalize run2: %v", err)
	}
	if len(hooks.completed) != 2 {
		t.Fatalf("expected 2 completion callbacks, got %d", len(hooks.completed))
	}
	if hooks.completed[1].SpendDeltaUSD < 0.059 || hooks.completed[1].SpendDeltaUSD > 0.061 {
		t.Fatalf("wake 2 SpendDeltaUSD = %v, want 0.06 (no O(N^2) double-count)", hooks.completed[1].SpendDeltaUSD)
	}
}
