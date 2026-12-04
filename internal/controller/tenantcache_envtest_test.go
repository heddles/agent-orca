package controller

import (
	"context"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/apiserver"
)

// TestTenantCacheOnStandbyEnvtest runs the manager as a standby: another
// replica holds the leader lease for the whole test. The API servers answer on
// a standby too, so its tenant cache must still load, mark the replica ready,
// and follow TenantConfig changes.
func TestTenantCacheOnStandbyEnvtest(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../../config/crd/bases"},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: ownershipEnvtestAssets(t),
	}
	cfg, err := env.Start()
	must(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	must(t, clientgoscheme.AddToScheme(scheme))
	must(t, agentorcav1alpha1.AddToScheme(scheme))
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const ns, leaseName = "agent-orca-system", "tenantcache-test"
	must(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	// The leader is another replica, with a lease that outlives the test.
	holder, duration, now := "other-replica", int32(3600), metav1.NewMicroTime(time.Now())
	must(t, admin.Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: leaseName, Namespace: ns},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: &holder, LeaseDurationSeconds: &duration, AcquireTime: &now, RenewTime: &now,
		},
	}))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          true,
		LeaderElectionID:        leaseName,
		LeaderElectionNamespace: ns,
	})
	must(t, err)
	t.Setenv("POD_NAMESPACE", ns)
	auth, err := apiserver.NewExternalAuth(kubernetes.NewForConfigOrDie(cfg), mgr.GetClient())
	must(t, err)
	if auth.TenantsLoaded(nil) == nil {
		t.Fatal("ready before the tenant cache was loaded")
	}
	must(t, (&TenantCacheReconciler{Refresher: auth, RetryInterval: 100 * time.Millisecond}).SetupWithManager(mgr))
	go func() { _ = mgr.Start(ctx) }()

	// No TenantConfig exists yet: the first load alone must make the replica ready.
	waitFor(t, "ready with no tenants", func() bool { return auth.TenantsLoaded(nil) == nil })
	select {
	case <-mgr.Elected():
		t.Fatal("the test replica became leader; the scenario needs a standby")
	default:
	}

	const issuer = "https://issuer.example"
	tc := &agentorcav1alpha1.TenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: ns},
		Spec: agentorcav1alpha1.TenantConfigSpec{
			AuthMode: "federated", AllowedNamespaces: []string{"team-a"},
			Federated: &agentorcav1alpha1.FederatedAuthConfig{
				IssuerURL: issuer, ClientID: "orca", MatchClaim: "sub", MatchValue: "alice",
			},
		},
	}
	must(t, admin.Create(ctx, tc))
	resolves := func(sub string) bool {
		_, err := auth.ResolveFederatedTenant(issuer, map[string]any{"sub": sub})
		return err == nil
	}
	waitFor(t, "a new tenant", func() bool { return resolves("alice") })

	// An update reaches the standby's cache.
	must(t, admin.Get(ctx, client.ObjectKeyFromObject(tc), tc))
	tc.Spec.Federated.MatchValue = "bob"
	must(t, admin.Update(ctx, tc))
	waitFor(t, "an updated tenant", func() bool { return resolves("bob") && !resolves("alice") })

	// So does a deletion.
	must(t, admin.Delete(ctx, tc))
	waitFor(t, "a deleted tenant", func() bool { return !resolves("bob") })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
