package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/mcp"
	"github.com/heddles/agent-orca/internal/router"
)

// applyMCPServerSettings copies what the router needs from the named MCPServer.
// A missing server is not an error. Any other failure is: going on without the
// side-effect rules would let calls run that should wait for an approver.
func applyMCPServerSettings(
	ctx context.Context, c client.Client, namespace, serverName string, cfg *router.MCPServerConfig,
) error {
	var server agentorcav1alpha1.MCPServer
	if err := c.Get(ctx, client.ObjectKey{Name: serverName, Namespace: namespace}, &server); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting MCPServer %q: %w", serverName, err)
	}
	cfg.AllowApps = server.Spec.AllowApps
	cfg.IncludePatterns = server.Spec.IncludePatterns
	cfg.ExcludePatterns = server.Spec.ExcludePatterns
	for _, rule := range server.Spec.ToolSideEffects {
		cfg.ToolSideEffects = append(cfg.ToolSideEffects,
			mcp.SideEffectRule{Match: rule.Match, SideEffect: string(rule.SideEffect)})
	}
	return nil
}
