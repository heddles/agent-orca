package controller

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/router"
)

func TestBoardToolDefinitions_OnlyForAgentsThatMayUseBoards(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	tenant := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: "ops"},
		Spec:       agentorcav1alpha1.TenantConfigSpec{AllowedNamespaces: []string{"team-a"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tenant).Build()

	agent := func(ns string, spec agentorcav1alpha1.AgentSpec) *agentorcav1alpha1.Agent {
		return &agentorcav1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns}, Spec: spec}
	}
	isolated := agentorcav1alpha1.AgentSpec{
		Boards: &agentorcav1alpha1.AgentBoardsSpec{Policy: agentorcav1alpha1.BoardPolicyIsolated},
	}
	harness := agentorcav1alpha1.AgentSpec{Runtime: agentorcav1alpha1.AgentRuntime{Harness: "claude-code"}}

	for name, tc := range map[string]struct {
		agent *agentorcav1alpha1.Agent
		want  int
	}{
		"default policy":       {agent("team-a", agentorcav1alpha1.AgentSpec{}), len(router.BoardToolDefinitions())},
		"isolated":             {agent("team-a", isolated), 0},
		"outside any tenant":   {agent("elsewhere", agentorcav1alpha1.AgentSpec{}), 0},
		"CLI harness uses MCP": {agent("team-a", harness), 0},
	} {
		got, err := boardToolDefinitions(context.Background(), c, tc.agent)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != tc.want {
			t.Errorf("%s: %d board tools, want %d", name, len(got), tc.want)
		}
	}
}

type allMembers struct{}

func (allMembers) IsActiveMember(context.Context, string, string, string) (bool, error) {
	return true, nil
}

// The tools must reach the config the router is actually started with.
func TestRouterConfigs_CarryBoardTools(t *testing.T) {
	objs, agent := switchyardFixture()
	tenant := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: testDefaultNS},
		Spec:       agentorcav1alpha1.TenantConfigSpec{AllowedNamespaces: []string{testDefaultNS}},
	}
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "test-run", Namespace: testDefaultNS},
		Spec:       agentorcav1alpha1.AgentRunSpec{AgentRef: agent.Name, Input: "ping"},
	}
	deploy := &agentorcav1alpha1.AgentDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "test-deploy", Namespace: testDefaultNS},
		Spec:       agentorcav1alpha1.AgentDeploymentSpec{AgentRef: agent.Name},
	}
	c := resolverClient(t, append(objs, tenant, run, deploy)...)
	hasBoardPost := func(cfg *router.Config) bool {
		return slices.ContainsFunc(cfg.ToolDefinitions, func(d router.ToolDefinition) bool { return d.Name == "_board_post" })
	}

	for _, enabled := range []bool{true, false} {
		runs := &AgentRunReconciler{Client: c, Scheme: c.Scheme()}
		if enabled {
			runs.BoardMembers = allMembers{}
		}
		runCfg, _, _, err := runs.buildRouterConfig(context.Background(), run, agent, "sa", nil)
		if err != nil {
			t.Fatal(err)
		}
		deploys := &AgentDeploymentReconciler{Client: c, Scheme: c.Scheme(), BoardsEnabled: enabled}
		deployCfg, err := deploys.buildDeploymentRouterConfig(context.Background(), deploy, agent, "sa", nil)
		if err != nil {
			t.Fatal(err)
		}
		if hasBoardPost(runCfg) != enabled || hasBoardPost(deployCfg) != enabled {
			t.Errorf("boards enabled=%v: run has tools=%v, deployment has tools=%v", enabled, hasBoardPost(runCfg), hasBoardPost(deployCfg))
		}
	}
}
