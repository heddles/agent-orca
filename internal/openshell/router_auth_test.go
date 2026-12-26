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

package openshell

import (
	"strings"
	"testing"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

const testRouterHost = "agentorca-router-run-1.team-a.svc.cluster.local"

func routerAgent(harness string, command ...string) *agentorcav1alpha1.Agent {
	a := &agentorcav1alpha1.Agent{}
	a.Spec.Runtime.OCIRef = "img"
	a.Spec.Runtime.Sandbox = &agentorcav1alpha1.SandboxSpec{}
	a.Spec.Runtime.Harness = harness
	a.Spec.Runtime.Command = command
	return a
}

func TestRouterProfileUsesStablePlaceholders(t *testing.T) {
	p := RouterProfile("team-a")
	if len(p.Credentials) != 2 {
		t.Fatalf("credentials: %+v", p.Credentials)
	}
	for _, c := range p.Credentials {
		if !c.StablePlaceholder || !c.Secret || c.AuthStyle != routerAuthStyle || !strings.EqualFold(c.HeaderName, "authorization") {
			t.Errorf("credential %s must be a secret, stable-placeholder bearer: %+v", c.Name, c)
		}
	}
	if len(p.Endpoints) != 0 {
		t.Fatal("the profile must be endpointless: only the policy binding scopes the credential")
	}
}

func TestBuildSpec_BindsRouterEndpointToProvider(t *testing.T) {
	prov := RouterProviderName("team-a", "run-1")
	spec := BuildSpec(SpecInput{Agent: routerAgent(""), RouterHost: testRouterHost, RouterProvider: prov, Providers: []string{prov}})
	rule := spec.Policy.NetworkPolicies["agentorca-router"]
	if len(rule.Endpoints) != 1 || rule.Endpoints[0].CredentialBinding == nil || rule.Endpoints[0].CredentialBinding.Provider != prov {
		t.Fatalf("router endpoint must be bound to %s: %+v", prov, rule.Endpoints)
	}
	// Without a provider nothing is bound (previous behaviour).
	plain := BuildSpec(SpecInput{Agent: routerAgent(""), RouterHost: testRouterHost})
	if plain.Policy.NetworkPolicies["agentorca-router"].Endpoints[0].CredentialBinding != nil {
		t.Fatal("no provider, no binding")
	}
}

func TestRouterProviderHoldsTokenOnlyInProviderSpec(t *testing.T) {
	prov := RouterProvider("team-a", "run-1", "jwt-value", map[string]string{"k": "v"})
	if prov.Spec.Credentials[RouterTokenEnvVar] != "jwt-value" || prov.Spec.Credentials[OpenAIAPIKeyEnvVar] != "jwt-value" {
		t.Fatalf("provider credentials: %+v", prov.Spec.Credentials)
	}
	spec := BuildSpec(SpecInput{Agent: routerAgent(""), RouterHost: testRouterHost, RouterProvider: prov.Name, Providers: []string{prov.Name}})
	for _, e := range spec.Environment {
		if strings.Contains(e, "jwt-value") {
			t.Fatalf("token leaked into the sandbox environment: %s", e)
		}
	}
}

func TestBuildSpec_DeniesBoardSurfacesWhenIsolated(t *testing.T) {
	spec := BuildSpec(SpecInput{Agent: routerAgent(""), RouterHost: testRouterHost, BoardsDenied: true})
	paths := make([]string, 0, 3)
	for _, ep := range spec.Policy.NetworkPolicies["agentorca-router"].Endpoints {
		for _, d := range ep.DenyRules {
			paths = append(paths, d.Path)
		}
	}
	for _, want := range []string{"/mcp", "/v1/boards", "/v1/boards/**"} {
		found := false
		for _, p := range paths {
			found = found || p == want
		}
		if !found {
			t.Errorf("isolated agent must have a deny rule for %s, got %v", want, paths)
		}
	}
	open := BuildSpec(SpecInput{Agent: routerAgent(""), RouterHost: testRouterHost})
	for _, ep := range open.Policy.NetworkPolicies["agentorca-router"].Endpoints {
		if len(ep.DenyRules) != 0 {
			t.Fatalf("boards are open by default: %+v", ep.DenyRules)
		}
	}
	// ApplyBoardPolicy is idempotent.
	ApplyBoardPolicy(spec.Policy, testRouterHost, true)
	if n := len(spec.Policy.NetworkPolicies["agentorca-router"].Endpoints[0].DenyRules); n != 3 {
		t.Fatalf("deny rules duplicated: %d", n)
	}
}

func TestBuildSpec_WiresHarnessCommandOnlyWhenAsked(t *testing.T) {
	agent := routerAgent(HarnessClaudeCode, "claude", "-p", "go")
	plain := BuildSpec(SpecInput{Agent: agent, RouterHost: testRouterHost})
	if plain.Command[0] != "claude" {
		t.Fatalf("not asked, not wrapped: %v", plain.Command)
	}
	wired := BuildSpec(SpecInput{Agent: agent, RouterHost: testRouterHost, WireBoards: true})
	if wired.Command[0] != "/bin/sh" || wired.Command[len(wired.Command)-1] != "go" {
		t.Fatalf("wired command: %v", wired.Command)
	}
	denied := BuildSpec(SpecInput{Agent: agent, RouterHost: testRouterHost, WireBoards: true, BoardsDenied: true})
	if denied.Command[0] != "claude" {
		t.Fatalf("an isolated agent's command must stay untouched: %v", denied.Command)
	}
	mcpOnly := BuildSpec(SpecInput{Agent: agent, RouterHost: testRouterHost, BoardsDenied: true, MCPAllowed: true})
	if mcpOnly.Command[0] != "/bin/sh" || mcpOnly.Command[len(mcpOnly.Command)-1] != "go" {
		t.Fatalf("MCPAllowed harness must be wired even when boards are denied: %v", mcpOnly.Command)
	}
	denyPaths := make([]string, 0, 2)
	for _, ep := range mcpOnly.Policy.NetworkPolicies["agentorca-router"].Endpoints {
		for _, d := range ep.DenyRules {
			denyPaths = append(denyPaths, d.Path)
		}
	}
	for _, p := range denyPaths {
		if p == "/mcp" {
			t.Fatalf("MCPAllowed must not deny /mcp, got deny rules %v", denyPaths)
		}
	}
	if len(denyPaths) != 2 {
		t.Fatalf("MCPAllowed with BoardsDenied must deny only /v1/boards and /v1/boards/**, got %v", denyPaths)
	}
}
