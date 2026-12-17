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

package memory

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBuildTerminalDigest_SucceededAndBounded(t *testing.T) {
	start := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
	end := start.Add(42 * time.Second)

	digest := BuildTerminalDigest(TerminalDigestInput{
		RunName:        "run-123",
		Namespace:      "agent-orca-system",
		AgentName:      "ops-investigator",
		Phase:          "Succeeded",
		TrustTier:      TrustTierTrusted,
		DeploymentName: "ops-dep",
		SpendUSD:       "0.0412",
		StartedAt:      &start,
		CompletedAt:    &end,
		Task:           "Check health of hindsight pods",
		ToolsUsed:      []string{"kubectl_get", "kubectl_logs", "kubectl_get"},
		Output:         strings.Repeat("All pods healthy. ", 100),
		MaxBytes:       512,
	})

	if len(digest) > 512 {
		t.Fatalf("digest len = %d, want <= 512", len(digest))
	}
	if !utf8.ValidString(digest) {
		t.Fatal("digest is not valid UTF-8")
	}
	for _, want := range []string{
		"# Run Terminal Digest",
		"run: run-123",
		"agent: ops-investigator",
		"phase: Succeeded",
		"trust_tier: trusted",
		"duration: 42s",
		"spend_usd: 0.0412",
		"## Task",
		"Check health of hindsight pods",
		"## Tools Used",
		"kubectl_get, kubectl_logs",
		"## Outcome",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q:\n%s", want, digest)
		}
	}
}

func TestBuildTerminalDigest_FailedIncludesDiagnostics(t *testing.T) {
	digest := BuildTerminalDigest(TerminalDigestInput{
		RunName:           "run-fail",
		Namespace:         "default",
		AgentName:         "fixer",
		Phase:             "Failed",
		TrustTier:         TrustTierUntrusted,
		Task:              "Fix broken pod",
		FailureReason:     "tool loop exceeded",
		LoopReason:        "repeated identical tool call",
		LoopTool:          "shell",
		LoopTripCount:     50,
		LastRestartReason: "OOMKilled",
		Output:            "partial output",
	})

	for _, want := range []string{
		"phase: Failed",
		"trust_tier: untrusted",
		"## Failure",
		"reason: tool loop exceeded",
		"loop_detected: repeated identical tool call (tool=shell, trips=50)",
		"last_restart_reason: OOMKilled",
		"## Outcome",
		"partial output",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q:\n%s", want, digest)
		}
	}
}

func TestExtractToolNamesFromTrace(t *testing.T) {
	events := []string{
		`{"type":"thought","content":"thinking"}`,
		`{"type":"toolCall","name":"read_file","arguments":"{}"}`,
		`{"type":"tool_call","tool":"run_command"}`,
		`{"type":"toolCall","name":"read_file"}`,
		`not-json`,
	}
	got := ExtractToolNamesFromTrace(events)
	want := []string{"read_file", "run_command"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ExtractToolNamesFromTrace = %#v, want %#v", got, want)
	}
}
