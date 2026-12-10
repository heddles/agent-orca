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
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/security"
)

const (
	// routerTokenTTL is the lifetime of each router bearer the operator stores
	// in a run's provider. The sandbox never holds it: the supervisor resolves
	// the placeholder to the provider's current value on requests to the router.
	routerTokenTTL = time.Hour
	// routerTokenRefreshBefore is how long before expiry the operator replaces it.
	routerTokenRefreshBefore = 15 * time.Minute
)

// jwtShape matches a compact JWT, which must never be a sandbox env value.
var jwtShape = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*$`)

// BoardMembership answers whether an agent currently belongs to a board. The
// wake dispatcher's store implements it; a nil value makes every board-bound
// run fail authorization (closed), since nothing can vouch for the binding.
type BoardMembership interface {
	IsActiveMember(ctx context.Context, boardID, namespace, agentName string) (bool, error)
}

// boardSandboxDecision is the outcome of authorizeBoardSandbox.
type boardSandboxDecision struct {
	// Enabled: the agent may use boards, so the sandbox gets board endpoints
	// and (for harnesses) MCP wiring.
	Enabled bool
	// Denied: the agent's effective policy is isolated, so the board surfaces
	// are blocked at the sandbox proxy as well.
	Denied bool
	Reason string
}

// authorizeBoardSandbox decides what board access a run's sandbox gets, from
// the Agent's spec.boards, the tenant's defaultPolicy and (for a board-woken
// run) the board binding. Like authorizeWorkflowSandbox it stops an arbitrary
// AgentRun from using a sandbox it merely names: a run bound to a board must
// name exactly the sandbox derived from (board, agent) and the agent must be an
// active member. Boards are default-open within a tenant: an Agent with no
// spec.boards is enabled whenever its namespace belongs to a tenant.
func (r *AgentRunReconciler) authorizeBoardSandbox(ctx context.Context, run *agentorcav1alpha1.AgentRun, agent *agentorcav1alpha1.Agent) (boardSandboxDecision, error) {
	scope, found, err := r.boardTenantScope(ctx, run.Namespace)
	if err != nil {
		return boardSandboxDecision{}, err
	}
	peer := boards.Peer{Namespace: run.Namespace, Name: agent.Name, Boards: agent.Spec.Boards}
	dec := boardSandboxDecision{}
	switch {
	case boards.EffectivePolicy(peer, scope.DefaultPolicy) == agentorcav1alpha1.BoardPolicyIsolated:
		dec.Denied, dec.Reason = true, "board policy is isolated"
	case !found:
		dec.Reason = "the namespace belongs to no tenant"
	default:
		if d := boards.CanCommunicate(scope, peer, peer); d.Allowed {
			dec.Enabled = true
		} else {
			dec.Reason = d.Reason
		}
	}

	ref := run.Spec.Board
	if ref == nil {
		return dec, nil
	}
	if !dec.Enabled {
		return dec, fmt.Errorf("AgentRun %s is bound to board %s but the agent may not use boards: %s", run.Name, ref.BoardID, dec.Reason)
	}
	if ref.SandboxName != "" && ref.SandboxName != openshell.BoardSandboxName(run.Namespace, ref.BoardID, agent.Name) {
		return dec, fmt.Errorf("AgentRun %s names sandbox %s, which is not board %s's sandbox for agent %s", run.Name, ref.SandboxName, ref.BoardID, agent.Name)
	}
	if r.BoardMembers == nil {
		return dec, errors.New("no board membership authorizer is configured; a board-bound run cannot be authorized")
	}
	member, err := r.BoardMembers.IsActiveMember(ctx, ref.BoardID, run.Namespace, agent.Name)
	if err != nil {
		return dec, fmt.Errorf("checking board membership: %w", err)
	}
	if !member {
		return dec, fmt.Errorf("agent %s is not an active member of board %s", agent.Name, ref.BoardID)
	}
	return dec, nil
}

// boardTenantScope builds the policy's tenant input for a namespace. When
// several tenants share it, the strictest default wins and the allow lists are
// those of the first claimant; the operator API makes the final, per-caller
// resolution. found is false when no tenant claims the namespace.
func (r *AgentRunReconciler) boardTenantScope(ctx context.Context, namespace string) (boards.TenantScope, bool, error) {
	var tcs agentorcav1alpha1.TenantConfigList
	if err := r.List(ctx, &tcs); err != nil {
		return boards.TenantScope{}, false, fmt.Errorf("listing TenantConfigs: %w", err)
	}
	var scope boards.TenantScope
	found := false
	for i := range tcs.Items {
		tc := &tcs.Items[i]
		if !tc.DeletionTimestamp.IsZero() || !slices.Contains(tc.Spec.AllowedNamespaces, namespace) {
			continue
		}
		s := boards.TenantScopeFromConfig(tc)
		if !found {
			scope, found = s, true
			continue
		}
		if s.DefaultPolicy == agentorcav1alpha1.BoardPolicyRestricted {
			scope.DefaultPolicy = s.DefaultPolicy
		}
	}
	return scope, found, nil
}

// sandboxRouterAccess is what ensureSandboxRouterAccess tells BuildSpec.
type sandboxRouterAccess struct {
	// Provider holds the run's refreshed router bearer ("" when none).
	Provider string
	Denied   bool
	Wire     bool
}

// ensureSandboxRouterAccess gives the sandbox authenticated, token-free access
// to its router and to Agent Boards:
//   - the router bearer is stored in a per-run OpenShell provider, bound to the
//     router endpoint and refreshed by the operator, so a sandbox outlives the
//     15-minute token without ever seeing a ServiceAccount JWT;
//   - any raw JWT in env (the pod-style OPENAI_API_KEY) is removed; the
//     provider's stable placeholder of the same name replaces it;
//   - the board endpoints and, for a board-woken run, its ids are added to env.
//
// Private keys never come near this path: they live in the operator and the
// run's router, and no env var or file here can carry one.
func (r *AgentRunReconciler) ensureSandboxRouterAccess(
	ctx context.Context,
	run *agentorcav1alpha1.AgentRun,
	agent *agentorcav1alpha1.Agent,
	env map[string]string,
) (sandboxRouterAccess, error) {
	dec, err := r.authorizeBoardSandbox(ctx, run, agent)
	if err != nil {
		return sandboxRouterAccess{}, err
	}
	access := sandboxRouterAccess{Denied: dec.Denied}
	if r.K8s != nil {
		if err := r.storeRouterToken(ctx, run, agent); err != nil {
			return sandboxRouterAccess{}, err
		}
		access.Provider = openshell.RouterProviderName(run.Namespace, sandboxProviderOwner(run))
	}
	for k, v := range env {
		if jwtShape.MatchString(v) {
			delete(env, k)
		}
	}
	if access.Provider != "" {
		// The provider supplies these names as placeholders.
		delete(env, openshell.OpenAIAPIKeyEnvVar)
		delete(env, openshell.RouterTokenEnvVar)
	}
	if dec.Enabled && access.Provider != "" {
		maps.Copy(env, openshell.BoardEnv(r.sandboxRouterHost(run)))
		access.Wire = true
		if ref := run.Spec.Board; ref != nil {
			env[openshell.EnvBoardID] = ref.BoardID
			if ref.TriggerMsgID != "" {
				env[openshell.EnvBoardTriggerID] = ref.TriggerMsgID
			}
			if ref.ResumeSessionID != "" {
				env[openshell.EnvResumeSession] = ref.ResumeSessionID
			}
		}
	}
	return access, nil
}

// storeRouterToken mints a bound ServiceAccount token for the run's router,
// writes it to the run's provider (creating or updating it) and records its
// expiry. Updating the provider reaches a running sandbox: the supervisor
// resolves the placeholder to the provider's current value per request.
func (r *AgentRunReconciler) storeRouterToken(ctx context.Context, run *agentorcav1alpha1.AgentRun, agent *agentorcav1alpha1.Agent) error {
	ttl := int64(routerTokenTTL / time.Second)
	tr, err := r.K8s.CoreV1().ServiceAccounts(run.Namespace).CreateToken(ctx, security.AgentSAName(agent.Name), &authv1.TokenRequest{
		Spec: authv1.TokenRequestSpec{Audiences: []string{security.ModelRouterTokenAudience}, ExpirationSeconds: &ttl},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("minting the router token for run %s: %w", run.Name, err)
	}
	if tr.Status.Token == "" {
		return fmt.Errorf("minting the router token for run %s: the API returned no token", run.Name)
	}
	if err := r.Sandboxes.EnsureProfile(ctx, openshell.RouterProfile(run.Namespace)); err != nil {
		return err
	}
	owner := sandboxProviderOwner(run)
	if err := r.Sandboxes.EnsureProvider(ctx, openshell.RouterProvider(run.Namespace, owner, tr.Status.Token, sandboxRunLabels(run))); err != nil {
		return err
	}
	expiry := tr.Status.ExpirationTimestamp
	if expiry.IsZero() {
		expiry = metav1.NewTime(time.Now().Add(routerTokenTTL))
	}
	patch := client.MergeFrom(run.DeepCopy())
	run.Status.SandboxRouterTokenExpiry = &expiry
	if err := r.Status().Patch(ctx, run, patch); err != nil {
		return fmt.Errorf("recording the router token expiry: %w", err)
	}
	return nil
}

// refreshSandboxRouterToken replaces the run's router bearer when it is close
// to expiry. A failure is logged and retried on the next poll: the current
// token stays valid until its expiry.
func (r *AgentRunReconciler) refreshSandboxRouterToken(ctx context.Context, run *agentorcav1alpha1.AgentRun, agent *agentorcav1alpha1.Agent) {
	exp := run.Status.SandboxRouterTokenExpiry
	if r.K8s == nil || exp == nil || time.Until(exp.Time) > routerTokenRefreshBefore {
		return
	}
	if err := r.storeRouterToken(ctx, run, agent); err != nil {
		log.FromContext(ctx).Error(err, "refreshing the sandbox's router token")
	}
}
