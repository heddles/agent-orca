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

package router

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/heddles/agent-orca/internal/mcp"
)

func overrideMCPToolInitWait(t *testing.T, d time.Duration) {
	t.Helper()
	orig := mcpToolInitWait
	mcpToolInitWait = d
	t.Cleanup(func() { mcpToolInitWait = orig })
}

func TestCallMCPTool_AwaitsInFlightInit(t *testing.T) {
	overrideMCPToolInitWait(t, time.Second)

	r := &Router{
		mcpInitStarted: true,
		mcpInitDone:    make(chan struct{}),
	}

	go func() {
		time.Sleep(25 * time.Millisecond)
		r.mu.Lock()
		r.mcpClient = &mcp.Client{}
		r.mu.Unlock()
		r.markMCPInitDone()
	}()

	res, _ := r.callMCPTool(context.Background(), ToolDefinition{
		Name:       "list_pods",
		BackendRef: "k8s-builder",
	}, "{}")
	if strings.Contains(res, "still initializing") || strings.Contains(res, "not initialized") {
		t.Fatalf("callMCPTool did not wait for in-flight InitMCPServers: got %s", res)
	}
	if !strings.Contains(res, "not found in any MCP server") {
		t.Fatalf("expected post-init lookup error from empty client, got %s", res)
	}
}

func TestCallMCPTool_TimedOutInitReturnsActionableError(t *testing.T) {
	overrideMCPToolInitWait(t, 40*time.Millisecond)

	r := &Router{
		mcpInitStarted: true,
		mcpInitDone:    make(chan struct{}),
	}

	start := time.Now()
	res, _ := r.callMCPTool(context.Background(), ToolDefinition{
		Name:       "list_pods",
		BackendRef: "k8s-builder",
	}, "{}")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("callMCPTool waited too long: %v", elapsed)
	}
	for _, want := range []string{"k8s-builder", "initializing or unreachable", "NetworkPolicy"} {
		if !strings.Contains(res, want) {
			t.Errorf("callMCPTool error = %s, want substring %q", res, want)
		}
	}
}

func TestCallMCPTool_NeverInitializedReturnsImmediatelyWithServerName(t *testing.T) {
	overrideMCPToolInitWait(t, 5*time.Second)

	r := &Router{}
	start := time.Now()
	res, _ := r.callMCPTool(context.Background(), ToolDefinition{
		Name:       "list_pods",
		BackendRef: "k8s-builder",
	}, "{}")
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("callMCPTool without InitMCPServers blocked for %v", elapsed)
	}
	if !strings.Contains(res, "k8s-builder") || !strings.Contains(res, "not initialized") {
		t.Fatalf("callMCPTool error = %s, want server name and not initialized", res)
	}
}
