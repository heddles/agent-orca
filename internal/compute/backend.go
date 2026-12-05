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
	"time"
)

var (
	ErrBackendUnavailable = errors.New("compute: backend unavailable")
	ErrAllocationNotFound = errors.New("compute: allocation not found")
	ErrBindingRejected    = errors.New("compute: sidecar rejected session binding")
	ErrSuspendUnsupported = errors.New("compute: backend does not support suspend/resume")
)

type BackendType string

const (
	BackendTypeDeployment  BackendType = "deployment"
	BackendTypeJobPod      BackendType = "job_pod"
	BackendTypeSandboxPool BackendType = "sandbox_pool"
)

type AllocationState string

const (
	AllocationStateClaiming  AllocationState = "Claiming"
	AllocationStateUnbound   AllocationState = "Unbound"   // Warm pod claimed, awaiting Bind()
	AllocationStateReady     AllocationState = "Ready"     // Bound to run/session, serving traffic
	AllocationStateSuspended AllocationState = "Suspended" // Pod paused/evicted; durable state in PG/PVC
	AllocationStateReleased  AllocationState = "Released"
)

type BackendCapabilities struct {
	SupportsWarmPool bool
	SupportsSuspend  bool
	RequiresSandbox  bool
}

// AllocationRequest specifies the infrastructure posture needed for a run/session.
// Tenant identity MUST still be enforced via ctx.
type AllocationRequest struct {
	RunID            string
	SessionID        string
	Namespace        string
	AgentName        string
	DeploymentName   string // Used by DeploymentBackend
	SandboxClassName string // Required when TenantConfig.spec.requireSandbox == true
	WarmPoolName     string // Optional; used by SandboxPoolBackend
	IdleTimeout      time.Duration
}

// SidecarBinding is pushed over mTLS to the model-router sidecar after Allocate()
// so generic warm-pool pods never bake tenant secrets or static inputs into Pod env.
type SidecarBinding struct {
	RunID              string    `json:"runId"`
	SessionID          string    `json:"sessionId"`
	TenantID           string    `json:"tenantId"`
	Namespace          string    `json:"namespace"`
	AgentName          string    `json:"agentName"`
	ModelSelectorRef   string    `json:"modelSelectorRef,omitempty"`
	AllowedTools       []string  `json:"allowedTools,omitempty"`
	AllowedEgressHosts []string  `json:"allowedEgressHosts,omitempty"` // Resolved from TenantConfig + SandboxClass
	MaxBudgetUSD       float64   `json:"maxBudgetUSD,omitempty"`
	SessionToken       string    `json:"sessionToken,omitempty"` // Short-lived audience-scoped token for operator Internal API (:8082)
	ExpiresAt          time.Time `json:"expiresAt"`
}

// Allocation is the handle returned to the operator/dispatcher for routing traffic.
type Allocation struct {
	ID              string // e.g., "<ns>/<pod-name>" or SandboxClaim UID
	Backend         BackendType
	Namespace       string
	PodName         string
	PodIP           string
	RouterEndpoint  string // Internal cluster address of the pod's model-router sidecar
	ControlEndpoint string // Dedicated mTLS binding port on model-router (isolated from agent loopback)
	State           AllocationState
	AllocatedAt     time.Time
	BoundAt         *time.Time
}

type ComputeBackend interface {
	Type() BackendType
	Capabilities() BackendCapabilities

	// Allocate reserves or launches a native K8s Pod / Agent Sandbox for the request.
	// For SandboxPoolBackend, this claims a generic warm pod in AllocationStateUnbound.
	Allocate(ctx context.Context, req AllocationRequest) (*Allocation, error)

	// Bind pushes the tenant/session configuration to the pod's model-router sidecar
	// over the authenticated control-plane endpoint, transitioning the pod to Ready.
	// For DeploymentBackend / JobPodBackend where config is already mounted, Bind may
	// register the active run/session with the sidecar or act as a validated no-op.
	Bind(ctx context.Context, allocID string, binding SidecarBinding) error

	// Inspect returns the current Kubernetes Pod/Sandbox state and endpoints.
	Inspect(ctx context.Context, allocID string) (*Allocation, error)

	// Suspend reclaims idle compute (e.g., pausing an Agent Sandbox while keeping
	// durable checkpoints in PostgreSQL and optional RWO workspace PVCs intact).
	// Returns ErrSuspendUnsupported if Capabilities().SupportsSuspend is false.
	Suspend(ctx context.Context, allocID string) error

	// Resume restores a suspended workload and returns its updated Allocation endpoints.
	Resume(ctx context.Context, allocID string) (*Allocation, error)

	// Release terminates the workload. For sandboxed/ephemeral pods, Release MUST
	// destroy the pod and NEVER return a tainted pod to a shared warm pool.
	Release(ctx context.Context, allocID string) error
}
