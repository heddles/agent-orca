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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/heddles/agent-orca/internal/security"
)

const (
	LabelWarmPool         = "agentorca.io/warm-pool"
	LabelWarmStatus       = "agentorca.io/warm-status"
	LabelSandboxWarmPool  = "agentorca.io/sandbox-warm-pool"
	LabelSandboxClaimedBy = "agentorca.io/sandbox-claim"
	AnnotationSuspended   = "agentorca.io/suspended-at"

	WarmStatusIdle    = "idle"
	WarmStatusClaimed = "claimed"

	DefaultRouterPort  = 8080
	DefaultControlPort = 9444
)

// Binder pushes a SidecarBinding to a pod's dedicated control-plane endpoint.
type Binder func(ctx context.Context, controlEndpoint string, binding SidecarBinding) error

// HTTPBinder returns a Binder that POSTs JSON SidecarBinding payloads to
// <controlEndpoint>/v1/bind using the provided HTTP client (configured with mTLS
// in production).
func HTTPBinder(hc *http.Client) Binder {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context, controlEndpoint string, binding SidecarBinding) error {
		payload, err := json.Marshal(binding)
		if err != nil {
			return err
		}
		url := strings.TrimRight(controlEndpoint, "/") + "/v1/bind"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrBindingRejected, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			return fmt.Errorf("%w (HTTP %d): %s", ErrBindingRejected, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil
	}
}

func parseAllocID(allocID string) (namespace, podName string, err error) {
	ns, name, ok := strings.Cut(allocID, "/")
	if !ok || ns == "" || name == "" {
		return "", "", fmt.Errorf("%w: invalid allocation ID %q", ErrAllocationNotFound, allocID)
	}
	return ns, name, nil
}

// --- DeploymentBackend ---

// DeploymentBackend allocates warm pods managed by an AgentDeployment.
type DeploymentBackend struct {
	Client client.Client
	Binder Binder
}

var _ ComputeBackend = (*DeploymentBackend)(nil)

func (b *DeploymentBackend) Type() BackendType { return BackendTypeDeployment }
func (b *DeploymentBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{SupportsWarmPool: true, SupportsSuspend: false, RequiresSandbox: false}
}

func (b *DeploymentBackend) Allocate(ctx context.Context, req AllocationRequest) (*Allocation, error) {
	if b.Client == nil || req.Namespace == "" || req.DeploymentName == "" {
		return nil, ErrBackendUnavailable
	}
	var pods corev1.PodList
	if err := b.Client.List(ctx, &pods,
		client.InNamespace(req.Namespace),
		client.MatchingLabels{
			LabelWarmPool:   req.DeploymentName,
			LabelWarmStatus: WarmStatusIdle,
		},
	); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.PodIP == "" || pod.DeletionTimestamp != nil {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels[LabelWarmStatus] = WarmStatusClaimed
		if req.RunID != "" {
			pod.Labels[security.LabelAgentRunName] = security.SafeLabelValue(req.RunID)
		}
		if err := b.Client.Patch(ctx, pod, patch); err != nil {
			continue
		}
		return &Allocation{
			ID:              pod.Namespace + "/" + pod.Name,
			Backend:         BackendTypeDeployment,
			Namespace:       pod.Namespace,
			PodName:         pod.Name,
			PodIP:           pod.Status.PodIP,
			RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
			ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
			State:           AllocationStateUnbound,
			AllocatedAt:     time.Now().UTC(),
		}, nil
	}
	return nil, ErrBackendUnavailable
}

func (b *DeploymentBackend) Bind(ctx context.Context, allocID string, binding SidecarBinding) error {
	alloc, err := b.Inspect(ctx, allocID)
	if err != nil {
		return err
	}
	if b.Binder != nil {
		return b.Binder(ctx, alloc.ControlEndpoint, binding)
	}
	return nil
}

func (b *DeploymentBackend) Inspect(ctx context.Context, allocID string) (*Allocation, error) {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return nil, err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrAllocationNotFound
		}
		return nil, err
	}
	state := AllocationStateUnbound
	if pod.Labels[LabelWarmStatus] == WarmStatusClaimed {
		state = AllocationStateReady
	}
	return &Allocation{
		ID:              allocID,
		Backend:         BackendTypeDeployment,
		Namespace:       pod.Namespace,
		PodName:         pod.Name,
		PodIP:           pod.Status.PodIP,
		RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
		ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
		State:           state,
		AllocatedAt:     pod.CreationTimestamp.Time,
	}, nil
}

func (b *DeploymentBackend) Suspend(context.Context, string) error { return ErrSuspendUnsupported }
func (b *DeploymentBackend) Resume(context.Context, string) (*Allocation, error) {
	return nil, ErrSuspendUnsupported
}

func (b *DeploymentBackend) Release(ctx context.Context, allocID string) error {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	patch := client.MergeFrom(pod.DeepCopy())
	pod.Labels[LabelWarmStatus] = WarmStatusIdle
	delete(pod.Labels, security.LabelAgentRunName)
	return b.Client.Patch(ctx, &pod, patch)
}

// --- JobPodBackend ---

// JobPodBackend wraps one-off Kubernetes Pods created for batch AgentRuns.
type JobPodBackend struct {
	Client client.Client
	Binder Binder
}

var _ ComputeBackend = (*JobPodBackend)(nil)

func (b *JobPodBackend) Type() BackendType { return BackendTypeJobPod }
func (b *JobPodBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{SupportsWarmPool: false, SupportsSuspend: false, RequiresSandbox: false}
}

func (b *JobPodBackend) Allocate(ctx context.Context, req AllocationRequest) (*Allocation, error) {
	if b.Client == nil || req.Namespace == "" || req.RunID == "" {
		return nil, ErrBackendUnavailable
	}
	var pods corev1.PodList
	if err := b.Client.List(ctx, &pods,
		client.InNamespace(req.Namespace),
		client.MatchingLabels{security.LabelAgentRunName: security.SafeLabelValue(req.RunID)},
	); err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, ErrBackendUnavailable
	}
	pod := &pods.Items[0]
	return &Allocation{
		ID:              pod.Namespace + "/" + pod.Name,
		Backend:         BackendTypeJobPod,
		Namespace:       pod.Namespace,
		PodName:         pod.Name,
		PodIP:           pod.Status.PodIP,
		RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
		ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
		State:           AllocationStateReady,
		AllocatedAt:     pod.CreationTimestamp.Time,
	}, nil
}

func (b *JobPodBackend) Bind(ctx context.Context, allocID string, binding SidecarBinding) error {
	alloc, err := b.Inspect(ctx, allocID)
	if err != nil {
		return err
	}
	if b.Binder != nil {
		return b.Binder(ctx, alloc.ControlEndpoint, binding)
	}
	return nil
}

func (b *JobPodBackend) Inspect(ctx context.Context, allocID string) (*Allocation, error) {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return nil, err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrAllocationNotFound
		}
		return nil, err
	}
	return &Allocation{
		ID:              allocID,
		Backend:         BackendTypeJobPod,
		Namespace:       pod.Namespace,
		PodName:         pod.Name,
		PodIP:           pod.Status.PodIP,
		RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
		ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
		State:           AllocationStateReady,
		AllocatedAt:     pod.CreationTimestamp.Time,
	}, nil
}

func (b *JobPodBackend) Suspend(context.Context, string) error { return ErrSuspendUnsupported }
func (b *JobPodBackend) Resume(context.Context, string) (*Allocation, error) {
	return nil, ErrSuspendUnsupported
}

func (b *JobPodBackend) Release(ctx context.Context, allocID string) error {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return b.Client.Delete(ctx, &pod)
}

// --- SandboxPoolBackend ---

// SandboxPoolBackend implements two-phase warm-pool allocation and binding for
// sandboxed workloads (Agent Sandbox / OpenShell SandboxWarmPool).
//
// Invariant: Release ALWAYS destroys the pod and NEVER returns a tainted
// sandbox pod back into the shared warm pool.
type SandboxPoolBackend struct {
	Client client.Client
	Binder Binder

	mu     sync.RWMutex
	allocs map[string]*Allocation
}

var _ ComputeBackend = (*SandboxPoolBackend)(nil)

func NewSandboxPoolBackend(c client.Client, binder Binder) *SandboxPoolBackend {
	return &SandboxPoolBackend{
		Client: c,
		Binder: binder,
		allocs: make(map[string]*Allocation),
	}
}

func (b *SandboxPoolBackend) Type() BackendType { return BackendTypeSandboxPool }
func (b *SandboxPoolBackend) Capabilities() BackendCapabilities {
	return BackendCapabilities{SupportsWarmPool: true, SupportsSuspend: true, RequiresSandbox: true}
}

func (b *SandboxPoolBackend) Allocate(ctx context.Context, req AllocationRequest) (*Allocation, error) {
	if b.Client == nil || req.Namespace == "" {
		return nil, ErrBackendUnavailable
	}
	poolName := req.WarmPoolName
	if poolName == "" {
		poolName = req.SandboxClassName
	}
	if poolName == "" {
		return nil, ErrBackendUnavailable
	}

	var pods corev1.PodList
	if err := b.Client.List(ctx, &pods,
		client.InNamespace(req.Namespace),
		client.MatchingLabels{
			LabelSandboxWarmPool: poolName,
			LabelWarmStatus:      WarmStatusIdle,
		},
	); err != nil {
		return nil, err
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.PodIP == "" || pod.DeletionTimestamp != nil {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels[LabelWarmStatus] = WarmStatusClaimed
		pod.Labels[LabelSandboxClaimedBy] = security.SafeLabelValue(req.RunID)
		// Remove warm-pool membership label immediately so this pod can NEVER
		// be re-claimed by another tenant or session.
		delete(pod.Labels, LabelSandboxWarmPool)
		if err := b.Client.Patch(ctx, pod, patch); err != nil {
			continue
		}

		alloc := &Allocation{
			ID:              pod.Namespace + "/" + pod.Name,
			Backend:         BackendTypeSandboxPool,
			Namespace:       pod.Namespace,
			PodName:         pod.Name,
			PodIP:           pod.Status.PodIP,
			RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
			ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
			State:           AllocationStateUnbound,
			AllocatedAt:     time.Now().UTC(),
		}
		b.mu.Lock()
		b.allocs[alloc.ID] = alloc
		b.mu.Unlock()
		cp := *alloc
		return &cp, nil
	}
	return nil, ErrBackendUnavailable
}

func (b *SandboxPoolBackend) Bind(ctx context.Context, allocID string, binding SidecarBinding) error {
	alloc, err := b.Inspect(ctx, allocID)
	if err != nil {
		return err
	}
	if b.Binder == nil {
		return fmt.Errorf("%w: no mTLS binder configured for SandboxPoolBackend", ErrBindingRejected)
	}
	if err := b.Binder(ctx, alloc.ControlEndpoint, binding); err != nil {
		return err
	}
	now := time.Now().UTC()
	b.mu.Lock()
	if cur, ok := b.allocs[allocID]; ok {
		cur.State = AllocationStateReady
		cur.BoundAt = &now
	}
	b.mu.Unlock()
	return nil
}

func (b *SandboxPoolBackend) Inspect(ctx context.Context, allocID string) (*Allocation, error) {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return nil, err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrAllocationNotFound
		}
		return nil, err
	}
	b.mu.RLock()
	cached := b.allocs[allocID]
	b.mu.RUnlock()

	state := AllocationStateUnbound
	var boundAt *time.Time
	if cached != nil {
		state = cached.State
		boundAt = cached.BoundAt
	}
	if pod.Annotations[AnnotationSuspended] != "" {
		state = AllocationStateSuspended
	}
	return &Allocation{
		ID:              allocID,
		Backend:         BackendTypeSandboxPool,
		Namespace:       pod.Namespace,
		PodName:         pod.Name,
		PodIP:           pod.Status.PodIP,
		RouterEndpoint:  fmt.Sprintf("http://%s:%d", pod.Status.PodIP, DefaultRouterPort),
		ControlEndpoint: fmt.Sprintf("https://%s:%d", pod.Status.PodIP, DefaultControlPort),
		State:           state,
		AllocatedAt:     pod.CreationTimestamp.Time,
		BoundAt:         boundAt,
	}, nil
}

func (b *SandboxPoolBackend) Suspend(ctx context.Context, allocID string) error {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return ErrAllocationNotFound
		}
		return err
	}
	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationSuspended] = time.Now().UTC().Format(time.RFC3339)
	if err := b.Client.Patch(ctx, &pod, patch); err != nil {
		return err
	}
	b.mu.Lock()
	if cur, ok := b.allocs[allocID]; ok {
		cur.State = AllocationStateSuspended
	}
	b.mu.Unlock()
	return nil
}

func (b *SandboxPoolBackend) Resume(ctx context.Context, allocID string) (*Allocation, error) {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return nil, err
	}
	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrAllocationNotFound
		}
		return nil, err
	}
	patch := client.MergeFrom(pod.DeepCopy())
	delete(pod.Annotations, AnnotationSuspended)
	if err := b.Client.Patch(ctx, &pod, patch); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if cur, ok := b.allocs[allocID]; ok {
		cur.State = AllocationStateReady
	}
	b.mu.Unlock()
	return b.Inspect(ctx, allocID)
}

// Release destroys the sandbox pod permanently so a tainted pod is NEVER
// returned to a shared warm pool.
func (b *SandboxPoolBackend) Release(ctx context.Context, allocID string) error {
	ns, name, err := parseAllocID(allocID)
	if err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.allocs, allocID)
	b.mu.Unlock()

	var pod corev1.Pod
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return b.Client.Delete(ctx, &pod)
}
