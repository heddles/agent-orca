package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/heddles/agent-orca/internal/mcp"
)

// A discovered MCP tool keeps the class the operator gave it, so the approval
// gate sees it.
func TestDiscoveredMCPToolsCarrySideEffects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var msg struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(req.Body).Decode(&msg)
		if msg.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		if strings.HasSuffix(msg.Method, "/list") {
			result["tools"] = []map[string]any{
				{"name": "pods_get"}, {"name": "pods_delete"}, {"name": "pods_exec"}, {"name": "other"},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
	}))
	defer srv.Close()

	rules := []mcp.SideEffectRule{
		{Match: "pods_get", SideEffect: toolSideEffectRead},
		{Match: "pods_exec", SideEffect: toolSideEffectActuate},
		{Match: "pods_*", SideEffect: toolSideEffectWrite},
	}
	for name, tc := range map[string]struct {
		fallback string
		want     map[string]string
	}{
		"rules only": {want: map[string]string{
			"pods_get": "read", "pods_delete": "write", "pods_exec": "actuate", "other": "",
		}},
		"tool class is the default": {fallback: toolSideEffectActuate, want: map[string]string{
			"pods_get": "read", "pods_delete": "write", "pods_exec": "actuate", "other": "actuate",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := &Router{cfg: &Config{
				// The CR placeholder that discovery replaces.
				ToolDefinitions: []ToolDefinition{{Name: "k8s", BackendType: backendTypeMCP, SideEffect: tc.fallback}},
				MCPServers: []MCPServerConfig{{
					Name: "k8s", Transport: "http", URL: srv.URL,
					SideEffect: tc.fallback, ToolSideEffects: rules,
				}},
			}}
			r.InitMCPServers()

			got := map[string]string{}
			for _, td := range r.cfg.ToolDefinitions {
				got[td.Name] = td.SideEffect
			}
			for tool, want := range tc.want {
				if class, ok := got[tool]; !ok || class != want {
					t.Errorf("%s: class %q (discovered %v), want %q", tool, class, ok, want)
				}
			}
		})
	}
}
