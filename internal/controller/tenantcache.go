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
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

// defaultTenantCacheRetry is how long the first load waits between attempts.
const defaultTenantCacheRetry = 2 * time.Second

// TenantRefresher is implemented by ExternalAuth to refresh the tenant cache.
type TenantRefresher interface {
	RefreshTenants(ctx context.Context) error
}

// TenantCacheReconciler keeps the API servers' tenant cache (ExternalAuth)
// current on every replica. The API servers answer on every replica, so the
// cache they authenticate against cannot be filled by a leader-only
// controller: a standby would answer 401 to every tenant. This controller and
// its first load therefore run without leader election. It only reads.
type TenantCacheReconciler struct {
	Refresher TenantRefresher
	// RetryInterval is the wait between attempts of the first load; zero is 2s.
	RetryInterval time.Duration
}

// Reconcile reloads the whole tenant cache. RefreshTenants lists every
// TenantConfig from the informer cache and swaps the maps at once, so one
// event per object in a burst is cheap and the order does not matter.
func (r *TenantCacheReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, r.Refresher.RefreshTenants(ctx)
}

// SetupWithManager registers the controller and the first load, both outside
// leader election.
func (r *TenantCacheReconciler) SetupWithManager(mgr ctrl.Manager) error {
	needLeader := false
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&agentorcav1alpha1.TenantConfig{}).
		Named("tenantcache").
		WithOptions(controller.Options{NeedLeaderElection: &needLeader}).
		Complete(r); err != nil {
		return err
	}
	return mgr.Add(&tenantCacheLoad{refresher: r.Refresher, retry: r.RetryInterval})
}

// tenantCacheLoad loads the tenant cache once the manager's caches have
// synced. The controller alone would never load it when there are no
// TenantConfigs, and the readiness check waits for this first load.
type tenantCacheLoad struct {
	refresher TenantRefresher
	retry     time.Duration
}

// NeedLeaderElection makes every replica run the load.
func (l *tenantCacheLoad) NeedLeaderElection() bool { return false }

// Start retries until the first load succeeds or the manager stops.
func (l *tenantCacheLoad) Start(ctx context.Context) error {
	retry := l.retry
	if retry <= 0 {
		retry = defaultTenantCacheRetry
	}
	log := logf.FromContext(ctx).WithName("tenantcache")
	for {
		err := l.refresher.RefreshTenants(ctx)
		if err == nil {
			return nil
		}
		log.Info("Loading the tenant cache failed, retrying", "err", err.Error(), "in", retry.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
}
