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

// Package boards holds Agent Boards logic that does not touch the network:
// the bilateral access policy and sealed key provisioning (plans/agent-boards.md
// §4.2, §6.4).
package boards

import (
	"fmt"
	"slices"
	"strings"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// Peer is one agent as the policy sees it. Boards is the Agent's spec.boards
// (nil when unset, the zero-YAML default).
type Peer struct {
	Namespace string
	Name      string
	Boards    *agentorcav1alpha1.AgentBoardsSpec
}

// ID returns "<ns>/<name>".
func (p Peer) ID() string { return p.Namespace + "/" + p.Name }

// TenantScope is the tenant-level input: the TenantConfig allow lists and the
// board default policy. The caller resolves both agents to the same tenant
// before asking; the policy only checks the scope lists.
type TenantScope struct {
	AllowedNamespaces []string
	AllowedAgents     []string
	// DefaultPolicy is TenantConfig.spec.boards.defaultPolicy; empty means "tenant".
	DefaultPolicy agentorcav1alpha1.BoardPolicy
}

// TenantScopeFromConfig builds a TenantScope from a TenantConfig.
func TenantScopeFromConfig(tc *agentorcav1alpha1.TenantConfig) TenantScope {
	ts := TenantScope{AllowedNamespaces: tc.Spec.AllowedNamespaces, AllowedAgents: tc.Spec.AllowedAgents}
	if tc.Spec.Boards != nil {
		ts.DefaultPolicy = tc.Spec.Boards.DefaultPolicy
	}
	return ts
}

// Decision is a policy verdict with a human-readable reason for denials.
type Decision struct {
	Allowed bool
	Reason  string
}

func allow() Decision                  { return Decision{Allowed: true} }
func deny(f string, a ...any) Decision { return Decision{Reason: fmt.Sprintf(f, a...)} }

// EffectivePolicy resolves an agent's policy: its own spec.boards.policy, else
// the tenant default, else "tenant". An unrecognised value fails closed as
// isolated (the CRD enum makes this unreachable for admitted objects).
func EffectivePolicy(p Peer, def agentorcav1alpha1.BoardPolicy) agentorcav1alpha1.BoardPolicy {
	pol := def
	if p.Boards != nil && p.Boards.Policy != "" {
		pol = p.Boards.Policy
	}
	switch pol {
	case "":
		return agentorcav1alpha1.BoardPolicyTenant
	case agentorcav1alpha1.BoardPolicyTenant, agentorcav1alpha1.BoardPolicyRestricted, agentorcav1alpha1.BoardPolicyIsolated:
		return pol
	}
	return agentorcav1alpha1.BoardPolicyIsolated
}

// peerListed reports whether ref (an AllowPeers entry: "<name>" in owner's
// namespace, or "<ns>/<name>") names peer.
func peerListed(owner Peer, ref string, peer Peer) bool {
	ns, name := owner.Namespace, ref
	if before, after, ok := strings.Cut(ref, "/"); ok {
		ns, name = before, after
	}
	return ns == peer.Namespace && name == peer.Name
}

// allows is the directional rule allows(from -> to) from §6.4 step 4.
func allows(from, to Peer, def agentorcav1alpha1.BoardPolicy) bool {
	switch EffectivePolicy(from, def) {
	case agentorcav1alpha1.BoardPolicyTenant:
		return true
	case agentorcav1alpha1.BoardPolicyRestricted:
		if from.Boards == nil {
			return false
		}
		for _, ref := range from.Boards.AllowPeers {
			if peerListed(from, ref, to) {
				return true
			}
		}
	}
	return false
}

func inScope(ts TenantScope, p Peer) bool {
	if len(ts.AllowedNamespaces) == 0 {
		return false // a tenant with no namespaces owns no agents
	}
	if slices.Contains(ts.AllowedNamespaces, p.Namespace) {
		return tenancy.AgentAllowed(ts.AllowedAgents, p.Name)
	}
	return false
}

// CanCommunicate implements §6.4 steps 1-4: tenant scope, neither isolated, and
// mutual consent. It says nothing about board membership or wakes. An agent may
// always share a board with itself unless isolated.
func CanCommunicate(ts TenantScope, a, b Peer) Decision {
	for _, p := range []Peer{a, b} {
		if !inScope(ts, p) {
			return deny("%s is outside the tenant's allowedNamespaces/allowedAgents", p.ID())
		}
		if EffectivePolicy(p, ts.DefaultPolicy) == agentorcav1alpha1.BoardPolicyIsolated {
			return deny("%s has board policy isolated", p.ID())
		}
	}
	if a.ID() == b.ID() {
		return allow()
	}
	if !allows(a, b, ts.DefaultPolicy) {
		return deny("%s does not allow %s", a.ID(), b.ID())
	}
	if !allows(b, a, ts.DefaultPolicy) {
		return deny("%s does not allow %s", b.ID(), a.ID())
	}
	return allow()
}

// CanWake reports whether a message from sender may wake target: they must be
// able to communicate, target must not be the sender (§6.4 step 5), and target
// must not have set allowWake: false.
func CanWake(ts TenantScope, sender, target Peer) Decision {
	if sender.ID() == target.ID() {
		return deny("an agent is never woken by its own message")
	}
	if d := CanCommunicate(ts, sender, target); !d.Allowed {
		return d
	}
	if target.Boards != nil && target.Boards.AllowWake != nil && !*target.Boards.AllowWake {
		return deny("%s has allowWake: false", target.ID())
	}
	return allow()
}

// FilterPeers returns the subset of candidates that may communicate with caller
// (used by /identity/keys to hide isolated or unauthorized peers).
func FilterPeers(ts TenantScope, caller Peer, candidates []Peer) []Peer {
	var out []Peer
	for _, c := range candidates {
		if CanCommunicate(ts, caller, c).Allowed {
			out = append(out, c)
		}
	}
	return out
}
