package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

func personalTenant(name string, mutate func(*agentorcav1alpha1.TenantConfig)) *agentorcav1alpha1.TenantConfig {
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: name, Labels: map[string]string{"agentorca.io/owner": "ui"}},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			AuthMode:          "federated",
			AllowedNamespaces: []string{name},
			Federated:         &agentorcav1alpha1.FederatedAuthConfig{IssuerURL: "https://idp.example.com", ClientID: "c"},
			Members:           []agentorcav1alpha1.TenantMember{{Subject: "owner-sub", Role: "admin"}},
		},
	}
	if mutate != nil {
		mutate(tc)
	}
	return tc
}

func reconcileNamed(t *testing.T, r *TenantConfigReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: name}}); err != nil {
		t.Fatalf("Reconcile %s: %v", name, err)
	}
}

func getNamed(t *testing.T, r *TenantConfigReconciler, name string) *agentorcav1alpha1.TenantConfig {
	t.Helper()
	var tc agentorcav1alpha1.TenantConfig
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: name}, &tc); err != nil {
		t.Fatal(err)
	}
	return &tc
}

func TestExistingPersonalTenantsAreClosedButSharedOnesAreNot(t *testing.T) {
	shared := personalTenant("shared", func(tc *agentorcav1alpha1.TenantConfig) { tc.Labels = nil }) // no UI owner label
	sameShapeNoMembers := personalTenant("empty", func(tc *agentorcav1alpha1.TenantConfig) { tc.Spec.Members = nil })
	otherNS := personalTenant("multi", func(tc *agentorcav1alpha1.TenantConfig) { tc.Spec.AllowedNamespaces = []string{"multi", "extra"} })
	closed := personalTenant("closed", func(tc *agentorcav1alpha1.TenantConfig) {
		tc.Spec.Roles = &agentorcav1alpha1.TenantRoles{Admin: []string{"g"}}
	})
	open := personalTenant("open", nil)
	r, _ := newTenantReconciler(t, nil, shared, sameShapeNoMembers, otherNS, closed, open)

	for _, n := range []string{"shared", "empty", "multi", "closed", "open"} {
		reconcileNamed(t, r, n)
	}

	got := getNamed(t, r, "open")
	if got.Spec.Roles == nil {
		t.Error("personal workspace kept a nil roles block")
	}
	if f := got.Spec.Federated; f.MatchClaim != "sub" || f.MatchValue != "owner-sub" {
		t.Errorf("federated = %+v, want matchClaim sub = owner", f)
	}
	for _, n := range []string{"shared", "empty", "multi"} {
		tc := getNamed(t, r, n)
		if tc.Spec.Roles != nil || tc.Spec.Federated.MatchClaim != "" {
			t.Errorf("%s was changed: roles=%v matchClaim=%q", n, tc.Spec.Roles, tc.Spec.Federated.MatchClaim)
		}
	}
	// A workspace that already has roles keeps them.
	if c := getNamed(t, r, "closed"); len(c.Spec.Roles.Admin) != 1 {
		t.Errorf("existing roles replaced: %+v", c.Spec.Roles)
	}
}

func TestPersonalBackfillModes(t *testing.T) {
	for mode, wantChange := range map[string]bool{"": true, "apply": true, "dry-run": false, "off": false} {
		r, _ := newTenantReconciler(t, nil, personalTenant("open", nil))
		r.PersonalBackfill = mode
		reconcileNamed(t, r, "open")
		if changed := getNamed(t, r, "open").Spec.Roles != nil; changed != wantChange {
			t.Errorf("mode %q: changed = %v, want %v", mode, changed, wantChange)
		}
	}
}
