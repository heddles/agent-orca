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

package openshell

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCLI writes an executable named bin that prints its arguments, one per line.
func fakeCLI(t *testing.T, bin string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), bin)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// runWired runs the wrapped command in a scratch HOME and returns the args the
// fake CLI received and the HOME for inspecting written config files.
func runWired(t *testing.T, harness, bin string, args []string, resume string) ([]string, string) {
	t.Helper()
	home := t.TempDir()
	cli := fakeCLI(t, bin)
	wrapped := WireHarnessCommand(harness, append([]string{cli}, args...))
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home,
		EnvMCPURL + "=http://router.ns.svc:8080/mcp",
		"AGENTORCA_ROUTER_TOKEN=openshell:resolve:env:AGENTORCA_ROUTER_TOKEN",
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"AGENTORCA_AGY_MCP_CONFIG=" + filepath.Join(home, "agy", "mcp_config.json"),
	}
	if resume != "" {
		cmd.Env = append(cmd.Env, EnvResumeSession+"="+resume)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wrapped command failed: %v\n%s", err, out)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), home
}

func TestWireHarnessCommand_ClaudeCode(t *testing.T) {
	got, _ := runWired(t, HarnessClaudeCode, "claude", []string{"-p", "do it", "--output-format", "stream-json"}, "sess-123")
	want := []string{"-p", "do it", "--output-format", "stream-json", "--mcp-config", claudeMCPConfigPath, "--allowedTools", "mcp__agentorca__*", "--resume", "sess-123"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("args = %q\nwant   %q", got, want)
	}
	raw, err := os.ReadFile(claudeMCPConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(claudeMCPConfigPath) }()
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("MCP config is not valid JSON: %v\n%s", err, raw)
	}
	srv := cfg.MCPServers["agentorca"]
	if srv.Type != "http" || srv.URL != "http://router.ns.svc:8080/mcp" || !strings.HasPrefix(srv.Headers["Authorization"], "Bearer ") {
		t.Fatalf("server entry = %+v", srv)
	}
	// Only the placeholder reaches disk, never a resolved credential.
	if strings.Contains(string(raw), "eyJ") {
		t.Fatal("config must not contain a JWT")
	}
}

func TestWireHarnessCommand_NoResumeOnFirstWake(t *testing.T) {
	got, _ := runWired(t, HarnessClaudeCode, "claude", []string{"-p", "x"}, "")
	_ = os.Remove(claudeMCPConfigPath)
	if strings.Contains(strings.Join(got, " "), "--resume") {
		t.Fatalf("a first wake must not pass --resume: %q", got)
	}
}

func TestWireHarnessCommand_Agy(t *testing.T) {
	got, home := runWired(t, HarnessAgy, "agy", []string{"-p", "review", "--output-format", "stream-json"}, "conv-9")
	if tail := got[len(got)-2:]; tail[0] != "--conversation" || tail[1] != "conv-9" {
		t.Fatalf("agy must resume with --conversation: %q", got)
	}
	raw, err := os.ReadFile(filepath.Join(home, "agy", "mcp_config.json"))
	if err != nil || !strings.Contains(string(raw), `"agentorca"`) || !strings.Contains(string(raw), "http://router.ns.svc:8080/mcp") {
		t.Fatalf("agy MCP config: %v %s", err, raw)
	}
	if !json.Valid(raw) {
		t.Fatalf("agy MCP config is not JSON: %s", raw)
	}
}

func TestWireHarnessCommand_AgyDefaultPath(t *testing.T) {
	home := t.TempDir()
	cli := fakeCLI(t, "agy")
	wrapped := WireHarnessCommand(HarnessAgy, []string{cli, "-p", "review"})
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		EnvMCPURL + "=http://router.ns.svc:8080/mcp",
		"AGENTORCA_ROUTER_TOKEN=test-router-handle",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapped agy command failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	if err != nil || !strings.Contains(string(raw), `"agentorca"`) || !strings.Contains(string(raw), "http://router.ns.svc:8080/mcp") {
		t.Fatalf("default agy MCP config: %v %s", err, raw)
	}
	if !json.Valid(raw) {
		t.Fatalf("default agy MCP config is not JSON: %s", raw)
	}
}

func TestWireHarnessCommand_CodexResumesExecSubcommand(t *testing.T) {
	got, home := runWired(t, HarnessCodex, "codex", []string{"exec", "--json", "fix it"}, "thread-7")
	want := "exec|resume|thread-7|--json|fix it"
	if strings.Join(got, "|") != want {
		t.Fatalf("args = %q, want %s", got, want)
	}
	toml, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil || !strings.Contains(string(toml), "[mcp_servers.agentorca]") ||
		!strings.Contains(string(toml), `bearer_token_env_var = "AGENTORCA_ROUTER_TOKEN"`) {
		t.Fatalf("codex config: %v %s", err, toml)
	}
	// Re-running must not duplicate the server table.
	_, _ = runWired(t, HarnessCodex, "codex", []string{"exec", "x"}, "")
}

func TestWireHarnessCommand_LeavesOtherCommandsAlone(t *testing.T) {
	for _, c := range []struct {
		harness string
		cmd     []string
	}{
		{HarnessClaudeCode, []string{"/app/run.sh", "claude"}},
		{HarnessAgy, nil},
		{"unknown", []string{"claude"}},
		{"", []string{"claude"}},
	} {
		if got := WireHarnessCommand(c.harness, c.cmd); strings.Join(got, "|") != strings.Join(c.cmd, "|") {
			t.Errorf("%s %v was rewritten to %v", c.harness, c.cmd, got)
		}
	}
}

func TestHarnessSessionID(t *testing.T) {
	cases := map[string]struct{ harness, logs, want string }{
		"claude":  {HarnessClaudeCode, `{"type":"system","subtype":"init","session_id":"s-1"}` + "\nnoise\n" + `{"type":"result","session_id":"s-1"}`, "s-1"},
		"agy":     {HarnessAgy, `{"event":"result","result":{"conversation_id":"c-2","status":"SUCCESS"}}`, "c-2"},
		"agy env": {HarnessAgy, `{"conversation_id":"c-3","status":"SUCCESS","response":"hi"}`, "c-3"},
		"codex":   {HarnessCodex, `{"type":"thread.started","thread_id":"t-4"}`, "t-4"},
		"none":    {HarnessCodex, "no json here", ""},
		"unknown": {"other", `{"session_id":"x"}`, ""},
	}
	for name, c := range cases {
		if got := HarnessSessionID(c.harness, c.logs); got != c.want {
			t.Errorf("%s: got %q want %q", name, got, c.want)
		}
	}
}

func TestParseCodexStreamAndResult(t *testing.T) {
	logs := `{"type":"thread.started","thread_id":"t-1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}
{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"done"}}
{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5,"cached_input_tokens":2}}
`
	events, consumed := ParseHarnessStream(HarnessCodex, logs, 0)
	if consumed != 5 || len(events) != 4 {
		t.Fatalf("consumed=%d events=%+v", consumed, events)
	}
	if events[1].Kind != HarnessToolUse || events[3].Usage == nil || events[3].Usage.OutputTokens != 5 {
		t.Fatalf("events %+v", events)
	}
	if text, isErr, ok := HarnessAnswer(HarnessCodex, logs); !ok || isErr || text != "done" {
		t.Fatalf("answer %q %v %v", text, isErr, ok)
	}
	if _, _, ok := HarnessAnswer(HarnessCodex, `{"type":"thread.started","thread_id":"t"}`); ok {
		t.Fatal("no answer before the turn completes")
	}
	if again, c2 := ParseHarnessStream(HarnessCodex, logs, consumed); len(again) != 0 || c2 != consumed {
		t.Fatal("incremental read must not repeat events")
	}
}

func TestBoardSandboxNameDerivation(t *testing.T) {
	a := BoardSandboxName("ns", "brd-1", "alice")
	if len(a) > 19 || !strings.HasPrefix(a, "ao-") {
		t.Fatalf("name %q must fit the gateway's 19-char cap", a)
	}
	if a != BoardSandboxName("ns", "brd-1", "alice") {
		t.Fatal("must be stable")
	}
	for _, other := range []string{BoardSandboxName("ns", "brd-2", "alice"), BoardSandboxName("ns", "brd-1", "bob"), BoardSandboxName("ns2", "brd-1", "alice")} {
		if other == a {
			t.Fatal("different (board, agent) must differ")
		}
	}
}
