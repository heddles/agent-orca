package apiserver

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

func TestTenantsLoadedWaitsForFirstRefresh(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := agentorcav1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	a := &ExternalAuth{crdClient: ctrlfake.NewClientBuilder().WithScheme(scheme).Build()}
	if a.TenantsLoaded(nil) == nil {
		t.Fatal("ready before any refresh")
	}
	// An empty tenant list is a successful load.
	if err := a.RefreshTenants(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.TenantsLoaded(nil); err != nil {
		t.Fatalf("not ready after a successful refresh: %v", err)
	}
}

func TestTenantsLoadedStaysNotReadyWhenRefreshFails(t *testing.T) {
	// No TenantConfig type in the scheme: List fails, as it does before the cache starts.
	a := &ExternalAuth{crdClient: ctrlfake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()}
	if err := a.RefreshTenants(context.Background()); err == nil {
		t.Fatal("expected the refresh to fail")
	}
	if a.TenantsLoaded(nil) == nil {
		t.Fatal("ready after a failed refresh")
	}
}
