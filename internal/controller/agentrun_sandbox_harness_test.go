package controller

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	osv1 "github.com/NVIDIA/OpenShell/sdk/go/openshell/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/state"
)

func TestRecordHarnessEvents(t *testing.T) {
	raw, err := os.ReadFile("../openshell/testdata/claude-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")

	gw := newStubGateway()
	run, token := gitRun()
	agent := gitAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	r, cl := sandboxReconciler(t, gw, run, token)
	nop, _ := state.NewStoreFromConfig(state.Config{})
	store := &traceRecorder{Store: nop, events: map[string][]string{}}
	r.StateStore = store
	sb := &osv1.Sandbox{Name: "sb-1"}
	key := "tokens:default:run-1"

	// Half way through the run: the first three lines are out.
	gw.logs = strings.Join(lines[:3], "")
	r.recordHarnessEvents(context.Background(), run, agent, sb)
	if n := len(store.events[key]); n != 3 { // init, tool_use, rate_limit
		t.Fatalf("trace events = %d, want 3: %v", n, store.events[key])
	}
	got := fetchSandboxRun(t, cl, run)
	if got.Status.HarnessLinesSeen != 3 {
		t.Fatalf("watermark = %d, want 3", got.Status.HarnessLinesSeen)
	}

	// The run ends: only the new lines are recorded, none twice.
	gw.logs = string(raw)
	r.recordHarnessEvents(context.Background(), got, agent, sb)
	events := store.events[key]
	if len(events) != 6 {
		t.Fatalf("trace events = %d, want 6", len(events))
	}
	var use, last map[string]any
	_ = json.Unmarshal([]byte(events[1]), &use)
	_ = json.Unmarshal([]byte(events[5]), &last)
	if use["type"] != "harness" || use["kind"] != "tool_use" || use["tool"] != "Bash" {
		t.Errorf("tool_use event = %v", use)
	}
	if last["kind"] != "result" || last["turns"] != float64(2) {
		t.Errorf("result event = %v", last)
	}
	if got := fetchSandboxRun(t, cl, run); got.Status.HarnessLinesSeen != 6 {
		t.Errorf("watermark = %d, want 6", got.Status.HarnessLinesSeen)
	}
}

func TestRecordHarnessEvents_NoHarness(t *testing.T) {
	gw := newStubGateway()
	run, token := gitRun()
	r, _ := sandboxReconciler(t, gw, run, token)
	nop, _ := state.NewStoreFromConfig(state.Config{})
	store := &traceRecorder{Store: nop, events: map[string][]string{}}
	r.StateStore = store
	gw.logs = `{"type":"result","num_turns":1}` + "\n"

	r.recordHarnessEvents(context.Background(), run, gitAgent(), &osv1.Sandbox{Name: "sb-1"})
	if len(store.events) != 0 {
		t.Fatalf("an agent without a harness got trace events: %v", store.events)
	}
}

// Two reconciles can run back to back with the same cached run, before the status
// patch of the first is visible. The second must not record the first's lines again.
func TestRecordHarnessEvents_StaleWatermark(t *testing.T) {
	raw, err := os.ReadFile("../openshell/testdata/claude-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	gw := newStubGateway()
	run, token := gitRun()
	agent := gitAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	r, _ := sandboxReconciler(t, gw, run, token)
	nop, _ := state.NewStoreFromConfig(state.Config{})
	store := &traceRecorder{Store: nop, events: map[string][]string{}}
	r.StateStore = store
	gw.logs = strings.SplitAfter(string(raw), "\n")[0] // just the init line
	sb := &osv1.Sandbox{Name: "sb-1"}

	stale := run.DeepCopy() // what the cache still holds: HarnessLinesSeen == 0
	r.recordHarnessEvents(context.Background(), run, agent, sb)
	r.recordHarnessEvents(context.Background(), stale, agent, sb)

	if n := len(store.events["tokens:default:run-1"]); n != 1 {
		t.Fatalf("trace events = %d, want 1: the init line was recorded twice", n)
	}
}

func TestRecordHarnessEvents_ReportsModel(t *testing.T) {
	raw, _ := os.ReadFile("../openshell/testdata/claude-stream.jsonl")
	gw := newStubGateway()
	run, token := gitRun()
	agent := gitAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode
	r, cl := sandboxReconciler(t, gw, run, token)
	nop, _ := state.NewStoreFromConfig(state.Config{})
	r.StateStore = &traceRecorder{Store: nop, events: map[string][]string{}}
	gw.logs = string(raw)

	r.recordHarnessEvents(context.Background(), run, agent, &osv1.Sandbox{Name: "sb-1"})

	got := fetchSandboxRun(t, cl, run)
	n := len(got.Status.RoutingDecisions)
	if n != 1 || got.Status.RoutingDecisions[0].Model != "claude-sonnet-5-5" || got.Status.RoutingDecisions[0].Provider != "claude-code" {
		t.Fatalf("routing decisions = %+v, want the CLI's model once", got.Status.RoutingDecisions)
	}
}

func TestCheckSandboxProgress_HarnessOutputIsTheResult(t *testing.T) {
	raw, _ := os.ReadFile("../openshell/testdata/claude-stream.jsonl")
	gw := newStubGateway()
	gw.logs = string(raw)
	run := sandboxedRun(t, gw)
	sb := gw.sandboxes[run.Status.SandboxName]
	sb.Status.Phase = osv1.SandboxCompleted
	exit := int32(0)
	sb.Status.ExitCode = &exit
	r, cl := sandboxReconciler(t, gw, run)
	agent := sandboxedAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessClaudeCode

	if _, err := r.checkProgress(context.Background(), run, agent); err != nil {
		t.Fatalf("checkProgress: %v", err)
	}

	got := fetchSandboxRun(t, cl, run)
	if got.Status.Phase != agentorcav1alpha1.AgentRunPhaseSucceeded {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
	if !strings.HasPrefix(got.Status.Output, "Done. The command printed") || strings.Contains(got.Status.Output, `"type"`) {
		t.Fatalf("output = %q, want the CLI's answer, not its stream", got.Status.Output)
	}
}

const supervisorNoise = "2026-12-01T21:37:47.765Z WARN openshell_sandbox::process: runtime cgroup pids.max is unlimited; configure the compute driver or container runtime to enforce a PID limit\n" +
	"2026-12-01T21:37:48.010Z WARN openshell_sandbox::network_broker: sandbox network notification denied (tid=91, syscall=49): Permission denied (os error 13)\n"

func TestRecordHarnessEvents_Agy(t *testing.T) {
	raw, err := os.ReadFile("../openshell/testdata/agy-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	gw := newStubGateway()
	run, token := gitRun()
	agent := gitAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessAgy
	r, cl := sandboxReconciler(t, gw, run, token)
	nop, _ := state.NewStoreFromConfig(state.Config{})
	store := &traceRecorder{Store: nop, events: map[string][]string{}}
	r.StateStore = store
	// The supervisor's lines come first, as in a real sandbox log.
	gw.logs = supervisorNoise + string(raw)

	r.recordHarnessEvents(context.Background(), run, agent, &osv1.Sandbox{Name: "sb-1"})

	events := store.events["tokens:default:run-1"]
	if len(events) != 5 { // init, tool_use, tool_result, message, result
		t.Fatalf("trace events = %d, want 5: %v", len(events), events)
	}
	if !strings.Contains(events[1], `"tool":"read_file"`) || !strings.Contains(events[4], `"kind":"result"`) {
		t.Errorf("events = %v", events)
	}
	got := fetchSandboxRun(t, cl, run)
	if got.Status.HarnessLinesSeen != 14 { // 2 supervisor lines + 12 agy lines
		t.Fatalf("watermark = %d, want 14", got.Status.HarnessLinesSeen)
	}
	// agy reports no model, so there is no routing decision to record.
	if n := len(got.Status.RoutingDecisions); n != 0 {
		t.Errorf("routing decisions = %+v, want none", got.Status.RoutingDecisions)
	}
}

func TestCheckSandboxProgress_AgyOutputIsOnlyTheAnswer(t *testing.T) {
	gw := newStubGateway()
	gw.logs = supervisorNoise +
		`{"conversation_id":"4659e1bf","status":"SUCCESS","response":"pong\n","duration_seconds":2.9,"num_turns":1,"usage":{"input_tokens":9365,"output_tokens":24,"cache_read_tokens":0}}` + "\n"
	run := sandboxedRun(t, gw)
	sb := gw.sandboxes[run.Status.SandboxName]
	sb.Status.Phase = osv1.SandboxCompleted
	exit := int32(0)
	sb.Status.ExitCode = &exit
	r, cl := sandboxReconciler(t, gw, run)
	agent := sandboxedAgent()
	agent.Spec.Runtime.Harness = openshell.HarnessAgy

	if _, err := r.checkProgress(context.Background(), run, agent); err != nil {
		t.Fatalf("checkProgress: %v", err)
	}

	got := fetchSandboxRun(t, cl, run)
	if got.Status.Phase != agentorcav1alpha1.AgentRunPhaseSucceeded {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
	if got.Status.Output != "pong" {
		t.Fatalf("output = %q, want exactly the answer", got.Status.Output)
	}
}

func TestCheckSandboxProgress_NoHarnessDropsSupervisorLines(t *testing.T) {
	gw := newStubGateway()
	gw.logs = supervisorNoise + "the agent's own output\n"
	run := sandboxedRun(t, gw)
	sb := gw.sandboxes[run.Status.SandboxName]
	sb.Status.Phase = osv1.SandboxCompleted
	exit := int32(0)
	sb.Status.ExitCode = &exit
	r, cl := sandboxReconciler(t, gw, run)

	if _, err := r.checkProgress(context.Background(), run, sandboxedAgent()); err != nil {
		t.Fatalf("checkProgress: %v", err)
	}

	got := fetchSandboxRun(t, cl, run)
	if strings.Contains(got.Status.Output, "openshell_sandbox") || !strings.Contains(got.Status.Output, "the agent's own output") {
		t.Fatalf("output = %q, want the agent's output without the supervisor's lines", got.Status.Output)
	}
}
