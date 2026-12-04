package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
)

type countingRefresher struct {
	calls atomic.Int32
	// failFirst makes the first n calls fail.
	failFirst int32
}

func (r *countingRefresher) RefreshTenants(context.Context) error {
	if r.calls.Add(1) <= r.failFirst {
		return errors.New("cache not started")
	}
	return nil
}

func TestTenantCacheLoadRunsWithoutLeaderElection(t *testing.T) {
	if (&tenantCacheLoad{}).NeedLeaderElection() {
		t.Fatal("the first tenant cache load must run on every replica")
	}
}

func TestTenantCacheLoadRetriesUntilLoaded(t *testing.T) {
	r := &countingRefresher{failFirst: 2}
	l := &tenantCacheLoad{refresher: r, retry: time.Millisecond}
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.calls.Load(); got != 3 {
		t.Fatalf("RefreshTenants calls = %d, want 3", got)
	}
}

func TestTenantCacheLoadStopsWithTheManager(t *testing.T) {
	r := &countingRefresher{failFirst: 1 << 30}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&tenantCacheLoad{refresher: r, retry: time.Hour}).Start(ctx) }()
	for r.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v on shutdown, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
}

func TestTenantCacheReconcileReturnsRefreshError(t *testing.T) {
	r := &TenantCacheReconciler{Refresher: &countingRefresher{failFirst: 1}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err == nil {
		t.Fatal("a failed refresh must be retried")
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
}
