package openshell

import (
	"os"
	"strings"
	"testing"
)

// The supervisor lines and the `agy -p --output-format json` envelope from a real run.
const agySupervisorNoise = "2026-12-01T21:37:47.765Z WARN openshell_sandbox::process: runtime cgroup pids.max is unlimited; configure the compute driver or container runtime to enforce a PID limit\n" +
	"2026-12-01T21:37:48.010Z WARN openshell_sandbox::network_broker: sandbox network notification denied (tid=91, syscall=49): Permission denied (os error 13)\n" +
	"2026-12-01T21:37:48.010Z WARN openshell_sandbox::network_broker: sandbox network notification denied (tid=91, syscall=41): Protocol not supported (os error 93)\n"

const agyEnvelope = `{"conversation_id":"4659e1bf-b417-4329-ab08-b6c478d9f6c8","status":"SUCCESS","response":"pong\n","duration_seconds":2.947822645,"num_turns":1,"usage":{"input_tokens":9365,"output_tokens":24,"thinking_tokens":22,"cache_read_tokens":0,"total_tokens":9389}}` + "\n"

func readAgyStream(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/agy-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestParseAgyStream_RealRun(t *testing.T) {
	events, consumed := ParseAgyStream(readAgyStream(t), 0)
	if consumed != 12 {
		t.Fatalf("consumed %d lines, want 12", consumed)
	}
	kinds := make([]string, 0, len(events))
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	// user_input and the empty first agent_response say nothing; the five text
	// deltas become one message.
	want := "init tool_use tool_result message result"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("kinds = %q, want %q", got, want)
	}
	init, use, res, msg, last := events[0], events[1], events[2], events[3], events[4]
	if !strings.Contains(init.Text, "cwd /tmp/w") || !strings.Contains(init.Text, "request-review") {
		t.Errorf("init = %+v", init)
	}
	if use.Tool != "read_file" || use.ToolUseID != "step-2" || !strings.Contains(use.Input, `"Path":"/tmp/w/notes.txt"`) {
		t.Errorf("tool_use = %+v", use)
	}
	if res.ToolUseID != use.ToolUseID || res.Text != "1 lines, 20 bytes" || res.IsError {
		t.Errorf("tool_result = %+v, want it to answer %s", res, use.ToolUseID)
	}
	if !strings.HasSuffix(msg.Text, "contains the single line `sample-file-content`.") {
		t.Errorf("message = %q", msg.Text)
	}
	if last.IsError || last.Turns != 1 || !strings.HasSuffix(last.Text, "`sample-file-content`.") ||
		last.Usage == nil || last.Usage.InputTokens != 11588 || last.Usage.OutputTokens != 198 || last.Usage.CacheReadTokens != 7306 {
		t.Errorf("result = %+v", last)
	}
	if last.DurationMS != 7135 {
		t.Errorf("duration = %d ms", last.DurationMS)
	}
}

func TestParseAgyStream_ResumesMidMessage(t *testing.T) {
	raw := readAgyStream(t)
	lines := strings.SplitAfter(raw, "\n")
	// Stop between two text deltas: the message is not complete yet.
	first := strings.Join(lines[:9], "")
	ev1, n1 := ParseAgyStream(first, 0)
	ev2, n2 := ParseAgyStream(raw, n1)
	if n1 != 9 || n2 != 12 {
		t.Fatalf("n1=%d n2=%d", n1, n2)
	}
	for _, e := range ev1 {
		if e.Kind == HarnessMessage {
			t.Fatalf("a message was emitted before its step finished: %+v", e)
		}
	}
	all, _ := ParseAgyStream(raw, 0)
	if len(ev1)+len(ev2) != len(all) {
		t.Fatalf("events %d+%d, want %d", len(ev1), len(ev2), len(all))
	}
	var got string
	for _, e := range ev2 {
		if e.Kind == HarnessMessage {
			got = e.Text
		}
	}
	// The text before the resume point is still in the message.
	if !strings.HasPrefix(got, "[notes.txt](file:///tmp/w/notes.txt) contains the single line") {
		t.Errorf("resumed message = %q", got)
	}
}

func TestParseAgyStream_PartialLastLine(t *testing.T) {
	lines := strings.SplitAfter(readAgyStream(t), "\n")
	partial := lines[0] + lines[1][:40] // second line cut mid-write
	_, n := ParseAgyStream(partial, 0)
	if n != 1 {
		t.Fatalf("consumed %d, want 1: the half-written line must wait", n)
	}
}

func TestParseAgyStream_SupervisorLinesAreIgnored(t *testing.T) {
	logs := agySupervisorNoise + readAgyStream(t)
	events, consumed := ParseAgyStream(logs, 0)
	if consumed != 15 {
		t.Fatalf("consumed %d, want 15 (3 supervisor lines are consumed and ignored)", consumed)
	}
	if len(events) != 5 {
		t.Fatalf("events = %d, want 5", len(events))
	}
}

func TestAgyResult_JSONEnvelopeWithSupervisorNoise(t *testing.T) {
	logs := agySupervisorNoise + agyEnvelope
	text, isErr, ok := AgyResult(logs)
	if !ok || isErr || text != "pong" {
		t.Fatalf("AgyResult = %q, %v, %v; want %q, false, true", text, isErr, ok, "pong")
	}
	events, _ := ParseAgyStream(logs, 0)
	if len(events) != 1 || events[0].Kind != HarnessResult || events[0].Usage == nil || events[0].Usage.InputTokens != 9365 {
		t.Fatalf("events = %+v", events)
	}
}

func TestAgyResult_StreamAndError(t *testing.T) {
	text, isErr, ok := AgyResult(agySupervisorNoise + readAgyStream(t))
	if !ok || isErr || text != "[notes.txt](file:///tmp/w/notes.txt) contains the single line `sample-file-content`." {
		t.Fatalf("stream result = %q, %v, %v", text, isErr, ok)
	}
	failed := `{"conversation_id":"","status":"ERROR","response":"","error":"authentication failed or timed out","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"finished_reason":"error"}` + "\n"
	text, isErr, ok = AgyResult(agySupervisorNoise + failed)
	if !ok || !isErr || text != "authentication failed or timed out" {
		t.Fatalf("error result = %q, %v, %v", text, isErr, ok)
	}
	if _, _, ok := AgyResult(agySupervisorNoise); ok {
		t.Fatal("no result yet must report ok=false")
	}
	if _, _, ok := AgyResult(`{"event":"init","init":{"cwd":"/x"}}` + "\n"); ok {
		t.Fatal("an init line is not a result")
	}
}

func TestParseAgyStream_FailedTool(t *testing.T) {
	logs := `{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"ls"},"output":"x"}}}` + "\n" +
		`{"event":"step_update","step_update":{"step_index":5,"state":"CANCELED","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"rm x"}}}}` + "\n"
	events, _ := ParseAgyStream(logs, 0)
	// A call whose first line is already DONE still gets its tool_use.
	if len(events) != 4 || events[0].Kind != HarnessToolUse || events[1].Kind != HarnessToolRes || events[1].IsError {
		t.Fatalf("events = %+v", events)
	}
	if events[3].Kind != HarnessToolRes || !events[3].IsError {
		t.Errorf("a canceled tool must be an error: %+v", events[3])
	}
}

func TestStripSupervisorLog(t *testing.T) {
	got := StripSupervisorLog(agySupervisorNoise + agyEnvelope)
	if got != agyEnvelope {
		t.Fatalf("got %q, want only the agent's output", got)
	}
	// Output with no supervisor lines is returned as it was, newline or not.
	for _, in := range []string{"", "hello", "hello\n", "line one\nline two\n", "2026-12-01 WARN something else\n"} {
		if got := StripSupervisorLog(in); got != in {
			t.Errorf("StripSupervisorLog(%q) = %q, want it unchanged", in, got)
		}
	}
	// Only lines that start with the supervisor's format go; a mention in the
	// middle of the agent's own text stays.
	in := "agent said: 2026-12-01T21:37:47.765Z WARN openshell_sandbox::process: x\n"
	if got := StripSupervisorLog(in); got != in {
		t.Errorf("a quoted supervisor line was removed: %q", got)
	}
	// The last line without a newline, CRLF endings, and other levels.
	in = "2026-12-01T21:37:47Z INFO openshell_sandbox: started\r\nanswer\r\n2026-12-01T21:37:48.5Z ERROR openshell_sandbox::x::y: bad"
	if got := StripSupervisorLog(in); got != "answer\r\n" {
		t.Errorf("got %q", got)
	}
}

func TestHarnessDispatch(t *testing.T) {
	if _, n := ParseHarnessStream("nope", "{}\n", 7); n != 7 {
		t.Errorf("unknown harness consumed %d, want skip unchanged", n)
	}
	if _, _, ok := HarnessAnswer("nope", agyEnvelope); ok {
		t.Error("unknown harness must not report a result")
	}
	if text, _, ok := HarnessAnswer(HarnessAgy, agySupervisorNoise+agyEnvelope); !ok || text != "pong" {
		t.Errorf("agy answer = %q, %v", text, ok)
	}
	raw, _ := os.ReadFile("testdata/claude-stream.jsonl")
	if _, _, ok := HarnessAnswer(HarnessClaudeCode, string(raw)); !ok {
		t.Error("claude-code answer missing")
	}
	if ev, n := ParseHarnessStream(HarnessClaudeCode, string(raw), 0); n != 6 || len(ev) != 6 {
		t.Errorf("claude-code via dispatcher: %d events, %d consumed", len(ev), n)
	}
}
