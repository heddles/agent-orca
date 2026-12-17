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

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"
	"github.com/NVIDIA/OpenShell/sdk/go/openshell/v1/types"
)

// Operator-refreshed router bearer authentication for OpenShell sandboxes.
//
// Security invariant: Kubernetes ServiceAccount JWTs (and private keys) MUST
// NEVER enter a sandbox's environment or filesystem. Instead, the operator
// stores a short-lived (15m) bound SA token (audience agentorca/model-router)
// in a per-owner OpenShell provider and refreshes it before expiry. The
// workload only ever sees an opaque, stable OpenShell placeholder in
// AGENTORCA_ROUTER_TOKEN and OPENAI_API_KEY; the OpenShell supervisor resolves
// that placeholder to the latest token strictly on requests targeting the
// run's own model-router Service (routerHost:8080/8082).

const (
	// RouterTokenEnvVar holds the OpenShell placeholder for model-router
	// bearer auth (used by board MCP/REST clients and harness MCP configs).
	RouterTokenEnvVar = "AGENTORCA_ROUTER_TOKEN"
	// OpenAIAPIKeyEnvVar holds the OpenShell placeholder for OpenAI-compatible
	// SDKs calling the model-router's /v1 endpoints.
	OpenAIAPIKeyEnvVar = "OPENAI_API_KEY"
	// routerAuthSource is the credential source key for profiles and providers.
	routerAuthSource = "model-router"
	// routerAuthStyle is the credential style of both router credentials.
	routerAuthStyle = "bearer"
)

// RouterProfileID is the namespace-scoped OpenShell provider profile ID for
// model-router bearer authentication.
func RouterProfileID(namespace string) string {
	return ProfileID(namespace, routerAuthSource)
}

// RouterProviderName is the per-owner OpenShell provider instance holding the
// refreshed model-router bearer token.
func RouterProviderName(namespace, owner string) string {
	return ProviderName(namespace, owner, routerAuthSource)
}

// RouterProfile returns the endpointless OpenShell provider profile declaring
// the router bearer token env vars. Both credentials set StablePlaceholder=true
// so long-lived processes (>15m) keep sending the same env-var handle while the
// operator refreshes the underlying JWT via EnsureProvider.
func RouterProfile(namespace string) *osv1.ProviderProfile {
	return &osv1.ProviderProfile{
		ID:          RouterProfileID(namespace),
		DisplayName: "agent-orca model-router " + namespace,
		Description: "Operator-refreshed bearer credential for the run's model-router sidecar",
		Category:    types.ProfileCategoryOther,
		Annotations: map[string]string{
			"agentorca.io/namespace": namespace,
			"agentorca.io/source":    routerAuthSource,
		},
		Credentials: []osv1.ProfileCredential{
			{
				Name:              strings.ToLower(RouterTokenEnvVar),
				Description:       "Bearer credential for model-router :8080 (boards MCP/REST and LLM proxy)",
				EnvVars:           []string{RouterTokenEnvVar},
				Required:          true,
				Secret:            true,
				StablePlaceholder: true,
				AuthStyle:         routerAuthStyle,
				HeaderName:        "authorization",
			},
			{
				Name:              strings.ToLower(OpenAIAPIKeyEnvVar),
				Description:       "Bearer credential for OpenAI-compatible SDKs calling model-router :8080",
				EnvVars:           []string{OpenAIAPIKeyEnvVar},
				Required:          true,
				Secret:            true,
				StablePlaceholder: true,
				AuthStyle:         routerAuthStyle,
				HeaderName:        "authorization",
			},
		},
	}
}

// RouterProvider builds the OpenShell provider holding the current bound
// ServiceAccount token for the model-router. Calling Gateway.EnsureProvider
// with a newly minted token updates the running sandbox seamlessly.
func RouterProvider(namespace, owner, token string, labels map[string]string) *osv1.Provider {
	return &osv1.Provider{
		Name:   RouterProviderName(namespace, owner),
		Type:   RouterProfileID(namespace),
		Labels: labels,
		Spec: osv1.ProviderSpec{
			Credentials: map[string]string{
				RouterTokenEnvVar:  token,
				OpenAIAPIKeyEnvVar: token,
			},
		},
	}
}

// ApplyRouterAuth binds the operator-refreshed model-router credential provider
// to the agentorca-router network policy endpoint targeting routerHost.
// Without a matching endpoint or provider name it is a no-op.
func ApplyRouterAuth(policy *osv1.SandboxPolicy, routerHost, provider string) {
	if policy == nil || routerHost == "" || provider == "" {
		return
	}
	rule, ok := policy.NetworkPolicies["agentorca-router"]
	if !ok {
		return
	}
	for i := range rule.Endpoints {
		if strings.EqualFold(rule.Endpoints[i].Host, routerHost) {
			rule.Endpoints[i].CredentialBinding = &types.NetworkCredentialBinding{
				Provider: provider,
			}
		}
	}
	policy.NetworkPolicies["agentorca-router"] = rule
}

// ApplyBoardPolicy enforces board sandbox policy at the OpenShell supervisor
// L7 proxy layer. When disableBoards is true (e.g. BoardPolicyIsolated or an
// agent outside TenantConfig scope), it attaches L7 deny rules on the
// agentorca-router endpoint blocking /mcp, /v1/boards, and /v1/boards/** while
// keeping LLM proxy routes (/v1/chat/completions, /v1/models, /v1/state/*) open.
func ApplyBoardPolicy(policy *osv1.SandboxPolicy, routerHost string, disableBoards bool) {
	ApplyBoardPolicyWithMCP(policy, routerHost, disableBoards, false)
}

// ApplyBoardPolicyWithMCP enforces board sandbox policy while optionally
// leaving /mcp open for sandboxed harnesses that use model-router RAG
// (KnowledgeBases) or Hindsight memory tools without Agent Boards.
func ApplyBoardPolicyWithMCP(policy *osv1.SandboxPolicy, routerHost string, disableBoards, allowMCP bool) {
	if policy == nil || !disableBoards || routerHost == "" {
		return
	}
	rule, ok := policy.NetworkPolicies["agentorca-router"]
	if !ok {
		return
	}
	denyPaths := []string{"/v1/boards", "/v1/boards/**"}
	if !allowMCP {
		denyPaths = append([]string{"/mcp"}, denyPaths...)
	}
	for i := range rule.Endpoints {
		if !strings.EqualFold(rule.Endpoints[i].Host, routerHost) {
			continue
		}
		for _, p := range denyPaths {
			if !hasDenyPath(rule.Endpoints[i].DenyRules, p) {
				rule.Endpoints[i].DenyRules = append(rule.Endpoints[i].DenyRules, types.L7DenyRule{
					Method: "*",
					Path:   p,
				})
			}
		}
	}
	policy.NetworkPolicies["agentorca-router"] = rule
}

func hasDenyPath(rules []types.L7DenyRule, path string) bool {
	for _, r := range rules {
		if r.Path == path && (r.Method == "*" || r.Method == "") {
			return true
		}
	}
	return false
}
