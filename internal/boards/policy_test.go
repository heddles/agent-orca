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
	"fmt"
	"testing"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

const (
	tenantPol     = agentorcav1alpha1.BoardPolicyTenant
	restrictedPol = agentorcav1alpha1.BoardPolicyRestricted
	isolatedPol   = agentorcav1alpha1.BoardPolicyIsolated
)

func peer(ns, name string, pol agentorcav1alpha1.BoardPolicy, allow ...string) Peer {
	p := Peer{Namespace: ns, Name: name}
	if pol != "" || len(allow) > 0 {
		p.Boards = &agentorcav1alpha1.AgentBoardsSpec{Policy: pol, AllowPeers: allow}
	}
	return p
}

var scope = TenantScope{AllowedNamespaces: []string{"team-a", "team-b"}}

func TestEffectivePolicy(t *testing.T) {
	cases := []struct {
		name string
		p    Peer
		def  agentorcav1alpha1.BoardPolicy
		want agentorcav1alpha1.BoardPolicy
	}{
		{"nothing set", peer("a", "x", ""), "", tenantPol},
		{"tenant default restricted", peer("a", "x", ""), restrictedPol, restrictedPol},
		{"agent overrides tenant default", peer("a", "x", isolatedPol), restrictedPol, isolatedPol},
		{"agent opts back to tenant", peer("a", "x", tenantPol), restrictedPol, tenantPol},
		{"unknown value fails closed", peer("a", "x", "bogus"), "", isolatedPol},
		{"unknown tenant default fails closed", peer("a", "x", ""), "bogus", isolatedPol},
	}
	for _, c := range cases {
		if got := EffectivePolicy(c.p, c.def); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// TestCanCommunicateTruthTable walks every combination of {tenant, restricted
// listing the other, restricted not listing the other, isolated} for both sides.
func TestCanCommunicateTruthTable(t *testing.T) {
	type side struct {
		label string
		mk    func(self, other string) Peer
	}
	sides := []side{
		{"tenant", func(self, _ string) Peer { return peer("team-a", self, tenantPol) }},
		{"unset", func(self, _ string) Peer { return peer("team-a", self, "") }},
		{"restricted+listed", func(self, other string) Peer { return peer("team-a", self, restrictedPol, other) }},
		{"restricted+unlisted", func(self, _ string) Peer { return peer("team-a", self, restrictedPol, "someone-else") }},
		{"restricted+empty", func(self, _ string) Peer { return peer("team-a", self, restrictedPol) }},
		{"isolated", func(self, _ string) Peer { return peer("team-a", self, isolatedPol, "a", "b") }},
	}
	open := func(l string) bool { return l == "tenant" || l == "unset" || l == "restricted+listed" }
	for _, sa := range sides {
		for _, sb := range sides {
			want := open(sa.label) && open(sb.label)
			t.Run(fmt.Sprintf("%s<->%s", sa.label, sb.label), func(t *testing.T) {
				a, b := sa.mk("a", "b"), sb.mk("b", "a")
				if got := CanCommunicate(scope, a, b); got.Allowed != want {
					t.Fatalf("A->B got %+v want %v", got, want)
				}
				if got := CanCommunicate(scope, b, a); got.Allowed != want {
					t.Fatalf("symmetry broken: B->A got %+v want %v", got, want)
				}
			})
		}
	}
}

func TestTenantDefaultRestrictedIsZeroTrust(t *testing.T) {
	zt := TenantScope{AllowedNamespaces: []string{"team-a"}, DefaultPolicy: restrictedPol}
	a, b := peer("team-a", "a", ""), peer("team-a", "b", "")
	if CanCommunicate(zt, a, b).Allowed {
		t.Fatal("zero-trust tenant: unconfigured agents must not talk")
	}
	a.Boards = &agentorcav1alpha1.AgentBoardsSpec{AllowPeers: []string{"b"}}
	if CanCommunicate(zt, a, b).Allowed {
		t.Fatal("one-sided allowPeers is not enough")
	}
	b.Boards = &agentorcav1alpha1.AgentBoardsSpec{AllowPeers: []string{"a"}}
	if !CanCommunicate(zt, a, b).Allowed {
		t.Fatal("bilateral allowPeers under restricted default must allow")
	}
}

func TestAllowPeersNamespaceForms(t *testing.T) {
	a := peer("team-a", "a", restrictedPol, "team-b/b")
	bSame := peer("team-a", "b", tenantPol)
	bOther := peer("team-b", "b", tenantPol)
	if CanCommunicate(scope, a, bSame).Allowed {
		t.Error("bare/qualified mismatch: team-b/b must not match team-a/b")
	}
	if !CanCommunicate(scope, a, bOther).Allowed {
		t.Error("qualified ns/name must match")
	}
	a2 := peer("team-a", "a", restrictedPol, "b")
	if !CanCommunicate(scope, a2, bSame).Allowed || CanCommunicate(scope, a2, bOther).Allowed {
		t.Error("bare name means same namespace only")
	}
}

func TestTenantScopeLists(t *testing.T) {
	a, b := peer("team-a", "a", ""), peer("team-b", "b", "")
	if !CanCommunicate(scope, a, b).Allowed {
		t.Fatal("two allowed namespaces must communicate")
	}
	if CanCommunicate(scope, a, peer("other", "z", "")).Allowed {
		t.Fatal("namespace outside the tenant must be denied")
	}
	if CanCommunicate(TenantScope{}, a, b).Allowed {
		t.Fatal("empty tenant scope must deny everything")
	}
	lim := TenantScope{AllowedNamespaces: []string{"team-a", "team-b"}, AllowedAgents: []string{"a"}}
	if d := CanCommunicate(lim, a, b); d.Allowed || d.Reason == "" {
		t.Fatalf("agent outside allowedAgents must be denied with a reason: %+v", d)
	}
}

func TestCanWake(t *testing.T) {
	f := false
	tr := true
	a := peer("team-a", "a", "")
	b := peer("team-a", "b", "")
	if !CanWake(scope, a, b).Allowed {
		t.Fatal("default agents wake each other")
	}
	if CanWake(scope, a, a).Allowed {
		t.Fatal("self wake must be skipped")
	}
	b.Boards = &agentorcav1alpha1.AgentBoardsSpec{AllowWake: &f}
	if d := CanWake(scope, a, b); d.Allowed || d.Reason == "" {
		t.Fatalf("allowWake=false must block wake: %+v", d)
	}
	if !CanCommunicate(scope, a, b).Allowed {
		t.Fatal("allowWake=false must not block communication")
	}
	b.Boards.AllowWake = &tr
	if !CanWake(scope, a, b).Allowed {
		t.Fatal("allowWake=true wakes")
	}
	b.Boards = &agentorcav1alpha1.AgentBoardsSpec{Policy: isolatedPol}
	if CanWake(scope, a, b).Allowed {
		t.Fatal("isolated must never be woken")
	}
	// allowWake is the target's setting only: the sender's own allowWake=false is irrelevant.
	a.Boards = &agentorcav1alpha1.AgentBoardsSpec{AllowWake: &f}
	b.Boards = nil
	if !CanWake(scope, a, b).Allowed {
		t.Fatal("sender allowWake=false must not stop it waking others")
	}
}

func TestSelfCommunicateUnlessIsolated(t *testing.T) {
	if !CanCommunicate(scope, peer("team-a", "a", restrictedPol), peer("team-a", "a", restrictedPol)).Allowed {
		t.Error("restricted agent may sit on its own board")
	}
	if CanCommunicate(scope, peer("team-a", "a", isolatedPol), peer("team-a", "a", isolatedPol)).Allowed {
		t.Error("isolated agent may not")
	}
}

func TestFilterPeers(t *testing.T) {
	caller := peer("team-a", "me", restrictedPol, "ok", "team-b/ok2", "iso")
	cands := []Peer{
		peer("team-a", "ok", ""), peer("team-b", "ok2", ""), peer("team-a", "iso", isolatedPol),
		peer("team-a", "stranger", ""), peer("team-a", "ok", restrictedPol),
	}
	got := FilterPeers(scope, caller, cands)
	if len(got) != 2 || got[0].Name != "ok" || got[1].Name != "ok2" {
		t.Fatalf("got %+v", got)
	}
}
