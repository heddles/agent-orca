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

package compute

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
)

func TestSandboxPoolBackend_AllocateBindSuspendResumeReleaseDestroysPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	warmPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-warm-0",
			Namespace: "ns-a",
			Labels: map[string]string{
				LabelSandboxWarmPool: "restricted-dev",
				LabelWarmStatus:      WarmStatusIdle,
			},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.15"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(warmPod).Build()

	var boundPayload SidecarBinding
	backend := NewSandboxPoolBackend(c, func(_ context.Context, endpoint string, b SidecarBinding) error {
		if endpoint != "https://10.0.0.15:9444" {
			t.Fatalf("unexpected control endpoint: %q", endpoint)
		}
		boundPayload = b
		return nil
	})

	ctx := context.Background()
	alloc, err := backend.Allocate(ctx, AllocationRequest{
		RunID:            "run-1",
		SessionID:        "sess-1",
		Namespace:        "ns-a",
		AgentName:        "coder",
		SandboxClassName: "restricted-dev",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if alloc.State != AllocationStateUnbound {
		t.Fatalf("expected Unbound after Allocate, got %q", alloc.State)
	}

	// Bind pushes tenant/session config over mTLS control endpoint.
	if err := backend.Bind(ctx, alloc.ID, SidecarBinding{
		RunID:              "run-1",
		SessionID:          "sess-1",
		TenantID:           "tnt_01960000-0000-7000-8000-000000000001",
		Namespace:          "ns-a",
		AgentName:          "coder",
		AllowedEgressHosts: []string{"api.github.com:443"},
		MaxBudgetUSD:       2.50,
		ExpiresAt:          time.Now().Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if boundPayload.RunID != "run-1" {
		t.Fatalf("binder did not receive expected payload: %+v", boundPayload)
	}

	inspected, err := backend.Inspect(ctx, alloc.ID)
	if err != nil || inspected.State != AllocationStateReady {
		t.Fatalf("Inspect after Bind = (%+v, %v), want Ready", inspected, err)
	}

	// Suspend -> Resume.
	if err := backend.Suspend(ctx, alloc.ID); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	inspected, _ = backend.Inspect(ctx, alloc.ID)
	if inspected.State != AllocationStateSuspended {
		t.Fatalf("Inspect after Suspend = %q, want Suspended", inspected.State)
	}
	resumed, err := backend.Resume(ctx, alloc.ID)
	if err != nil || resumed.State != AllocationStateReady {
		t.Fatalf("Resume = (%+v, %v), want Ready", resumed, err)
	}

	// Strict teardown rule: Release MUST destroy the pod and NEVER return it to the warm pool.
	if err := backend.Release(ctx, alloc.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	var gone corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: "ns-a", Name: "sandbox-warm-0"}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("released sandbox pod must be deleted, got err=%v", err)
	}
}

func TestIdleReclaimer_TerminatesIdlePodAndNextTurnResumesFromPostgresCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-warm-1",
			Namespace: "ns-a",
			Labels:    map[string]string{LabelSandboxWarmPool: "pool-a", LabelWarmStatus: WarmStatusIdle},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.21"},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-warm-2",
			Namespace: "ns-a",
			Labels:    map[string]string{LabelSandboxWarmPool: "pool-a", LabelWarmStatus: WarmStatusIdle},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.22"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod1, pod2).Build()
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)
	const tenantA = "tnt_01960000-0000-7000-8000-000000000055"
	ctxA := postgresql.WithTenant(context.Background(), tenantA)

	_, _ = execStore.EnsureSession(ctxA, "sess-reclaim", "ns-a", "coder", "")
	_, err := execStore.SaveCheckpoint(ctxA, execution.Checkpoint{
		RunID:        "run-turn-1",
		SessionID:    "sess-reclaim",
		MessagesZstd: []byte("turn-1-history"),
	})
	if err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	backend := NewSandboxPoolBackend(c, func(context.Context, string, SidecarBinding) error { return nil })
	alloc1, err := backend.Allocate(ctxA, AllocationRequest{RunID: "run-turn-1", SessionID: "sess-reclaim", Namespace: "ns-a", WarmPoolName: "pool-a"})
	if err != nil {
		t.Fatalf("Allocate pod1: %v", err)
	}

	reclaimer := NewIdleReclaimer()
	fakeNow := time.Now().UTC()
	reclaimer.now = func() time.Time { return fakeNow }
	reclaimer.Track("sess-reclaim", alloc1.ID, backend, 5*time.Minute)

	// Advance clock past idle timeout -> reclaims pod1 (Suspends it).
	fakeNow = fakeNow.Add(6 * time.Minute)
	if n := reclaimer.ReapOnce(ctxA); n != 1 {
		t.Fatalf("ReapOnce = %d, want 1", n)
	}

	// Terminate pod1 completely, then allocate & bind pod2 on next turn and reload checkpoint from Postgres.
	if err := backend.Release(ctxA, alloc1.ID); err != nil {
		t.Fatalf("Release pod1: %v", err)
	}
	alloc2, err := backend.Allocate(ctxA, AllocationRequest{RunID: "run-turn-2", SessionID: "sess-reclaim", Namespace: "ns-a", WarmPoolName: "pool-a"})
	if err != nil || alloc2.PodName == alloc1.PodName {
		t.Fatalf("Allocate pod2 = (%+v, %v), want fresh pod", alloc2, err)
	}
	if err := backend.Bind(ctxA, alloc2.ID, SidecarBinding{RunID: "run-turn-2", SessionID: "sess-reclaim", Namespace: "ns-a", AgentName: "coder"}); err != nil {
		t.Fatalf("Bind pod2: %v", err)
	}
	cp, err := execStore.LoadLatestCheckpoint(ctxA, "sess-reclaim")
	if err != nil || string(cp.MessagesZstd) != "turn-1-history" {
		t.Fatalf("LoadLatestCheckpoint on fresh pod = (%+v, %v)", cp, err)
	}
}

func TestDeploymentAndJobPodBackends_SuspendUnsupported(t *testing.T) {
	dep := &DeploymentBackend{}
	if err := dep.Suspend(context.Background(), "ns/p"); !errors.Is(err, ErrSuspendUnsupported) {
		t.Fatalf("DeploymentBackend.Suspend = %v, want ErrSuspendUnsupported", err)
	}
	job := &JobPodBackend{}
	if err := job.Suspend(context.Background(), "ns/p"); !errors.Is(err, ErrSuspendUnsupported) {
		t.Fatalf("JobPodBackend.Suspend = %v, want ErrSuspendUnsupported", err)
	}
}

type stubReleaseBackend struct {
	released []string
}

func (b *stubReleaseBackend) Type() BackendType                 { return BackendTypeSandboxPool }
func (b *stubReleaseBackend) Capabilities() BackendCapabilities { return BackendCapabilities{} }
func (b *stubReleaseBackend) Allocate(context.Context, AllocationRequest) (*Allocation, error) {
	return nil, ErrBackendUnavailable
}
func (b *stubReleaseBackend) Bind(context.Context, string, SidecarBinding) error {
	return ErrBackendUnavailable
}
func (b *stubReleaseBackend) Inspect(context.Context, string) (*Allocation, error) {
	return nil, ErrBackendUnavailable
}
func (b *stubReleaseBackend) Suspend(context.Context, string) error { return ErrSuspendUnsupported }
func (b *stubReleaseBackend) Resume(context.Context, string) (*Allocation, error) {
	return nil, ErrSuspendUnsupported
}
func (b *stubReleaseBackend) Release(_ context.Context, allocID string) error {
	b.released = append(b.released, allocID)
	return nil
}

func TestIdleReclaimer_UntrackReclaimAndReclaimMatching(t *testing.T) {
	backend := &stubReleaseBackend{}
	r := NewIdleReclaimer()
	now := time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC)
	r.SetClock(func() time.Time { return now })

	r.Track("board-sandbox:b1/ns/a1", "alloc-1", backend, 5*time.Minute)
	r.Track("board-sandbox:b1/ns/a2", "alloc-2", backend, 5*time.Minute)
	r.Track("board-sandbox:b2/ns/a1", "alloc-3", backend, 5*time.Minute)

	// Untrack prevents ReapOnce from releasing an active allocation.
	r.Untrack("board-sandbox:b2/ns/a1")
	if r.ActiveCount() != 2 {
		t.Fatalf("ActiveCount after Untrack = %d, want 2", r.ActiveCount())
	}

	// ReclaimMatching tears down every entry for board b1 immediately.
	n := r.ReclaimMatching(context.Background(), func(sid string) bool {
		return len(sid) >= len("board-sandbox:b1/") && sid[:len("board-sandbox:b1/")] == "board-sandbox:b1/"
	})
	if n != 2 || r.ActiveCount() != 0 || len(backend.released) != 2 {
		t.Fatalf("ReclaimMatching = (%d, active=%d, released=%v), want (2, 0, 2)", n, r.ActiveCount(), backend.released)
	}

	// Reclaim single tracked entry.
	r.Track("board-sandbox:b3/ns/a1", "alloc-4", backend, 5*time.Minute)
	if err := r.Reclaim(context.Background(), "board-sandbox:b3/ns/a1"); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if r.ActiveCount() != 0 || len(backend.released) != 3 || backend.released[2] != "alloc-4" {
		t.Fatalf("Reclaim state = (active=%d, released=%v)", r.ActiveCount(), backend.released)
	}
}
