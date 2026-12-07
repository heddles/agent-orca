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
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/openshell"
)

const boardSandboxTrackPrefix = "board-sandbox:"

// BoardSandboxTrackKey returns the IdleReclaimer key for one (board, agent)
// persistent OpenShell sandbox.
func BoardSandboxTrackKey(boardID, namespace, agentName string) string {
	return boardSandboxTrackPrefix + boardID + "/" + namespace + "/" + agentName
}

// BoardSandboxTrackPrefixForBoard returns the key prefix shared by every
// persistent sandbox belonging to boardID (used by IdleReclaimer.ReclaimMatching
// on board_close).
func BoardSandboxTrackPrefixForBoard(boardID string) string {
	return boardSandboxTrackPrefix + boardID + "/"
}

// BoardSandboxAllocID encodes the coordinates BoardSandboxBackend.Release needs
// to tear down a persistent board sandbox, its providers and its router Service.
func BoardSandboxAllocID(namespace, boardID, agentName, sandboxName string) string {
	return namespace + "|" + boardID + "|" + agentName + "|" + sandboxName
}

// ParseBoardSandboxAllocID decodes an allocation ID produced by BoardSandboxAllocID.
func ParseBoardSandboxAllocID(allocID string) (namespace, boardID, agentName, sandboxName string, ok bool) {
	parts := strings.Split(allocID, "|")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

// BoardSandboxBackend adapts an OpenShell Gateway to compute.ComputeBackend so
// compute.IdleReclaimer can reclaim idle per-(board, agent) sandboxes after
// IdleSandboxTTLSec and on board_close.
type BoardSandboxBackend struct {
	Gateway openshell.Gateway
	Client  client.Client
}

var _ compute.ComputeBackend = (*BoardSandboxBackend)(nil)

func (b *BoardSandboxBackend) Type() compute.BackendType { return compute.BackendTypeSandboxPool }

func (b *BoardSandboxBackend) Capabilities() compute.BackendCapabilities {
	return compute.BackendCapabilities{
		SupportsWarmPool: false,
		SupportsSuspend:  false,
		RequiresSandbox:  true,
	}
}

func (b *BoardSandboxBackend) Allocate(context.Context, compute.AllocationRequest) (*compute.Allocation, error) {
	return nil, compute.ErrBackendUnavailable
}

func (b *BoardSandboxBackend) Bind(context.Context, string, compute.SidecarBinding) error {
	return compute.ErrBackendUnavailable
}

func (b *BoardSandboxBackend) Inspect(context.Context, string) (*compute.Allocation, error) {
	return nil, compute.ErrBackendUnavailable
}

func (b *BoardSandboxBackend) Suspend(context.Context, string) error {
	return compute.ErrSuspendUnsupported
}

func (b *BoardSandboxBackend) Resume(context.Context, string) (*compute.Allocation, error) {
	return nil, compute.ErrSuspendUnsupported
}

// Release deletes the OpenShell sandbox, revokes its gateway credential
// providers, and deletes the stable board router Service. A missing sandbox or
// Service is not an error, making reclamation idempotent across retries and
// operator restarts.
func (b *BoardSandboxBackend) Release(ctx context.Context, allocID string) error {
	ns, boardID, agentName, sandboxName, ok := ParseBoardSandboxAllocID(allocID)
	if !ok {
		return fmt.Errorf("%w: invalid board sandbox allocation %q", compute.ErrAllocationNotFound, allocID)
	}
	if b.Gateway != nil {
		if err := b.Gateway.Delete(ctx, sandboxName); err != nil {
			return fmt.Errorf("deleting idle board sandbox %s: %w", sandboxName, err)
		}
		if err := b.Gateway.DeleteProviders(ctx, openshell.BoardSandboxLabels(boardID, ns, agentName)); err != nil {
			return fmt.Errorf("deleting board sandbox providers for %s: %w", sandboxName, err)
		}
	}
	if b.Client != nil {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name:      openshell.BoardRouterServiceName(sandboxName),
			Namespace: ns,
		}}
		if err := b.Client.Delete(ctx, svc); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting board router service %s/%s: %w", ns, svc.Name, err)
		}
	}
	return nil
}
