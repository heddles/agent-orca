package tenancy

import (
	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

const (
	// PersonalOwnerLabel marks a TenantConfig created through the UI.
	PersonalOwnerLabel = "agentorca.io/owner"
	// PersonalOwnerUI is the value of PersonalOwnerLabel for UI-created tenants.
	PersonalOwnerUI = "ui"
)

// IsPersonal reports whether tc is a personal workspace created through an
// invite. It is decided by structure, never by name: the TenantConfig lives in
// the namespace of its own name, that is its only allowed namespace, and it
// carries the UI owner label. Shared tenants (created by an administrator or
// from Git) carry no such label.
func IsPersonal(tc *agentorcav1alpha1.TenantConfig) bool {
	return tc.Namespace == tc.Name &&
		len(tc.Spec.AllowedNamespaces) == 1 && tc.Spec.AllowedNamespaces[0] == tc.Name &&
		tc.Labels[PersonalOwnerLabel] == PersonalOwnerUI
}
