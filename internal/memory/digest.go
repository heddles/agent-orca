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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// maxDigestTaskBytes prevents an oversized task prompt from crowding out
	// the run outcome and failure diagnostics in a terminal digest.
	maxDigestTaskBytes = 2048
	// maxDigestTools bounds the deduplicated list of tools recorded in a digest.
	maxDigestTools = 32
)

// TerminalDigestInput carries the deterministic, LLM-free fields serialized
// into a Run Terminal Digest when an AgentRun finishes (Succeeded or Failed).
type TerminalDigestInput struct {
	RunName           string
	Namespace         string
	AgentName         string
	Phase             string
	TrustTier         string
	DeploymentName    string
	WorkflowName      string
	SessionID         string
	ParentRunRef      string
	Task              string
	Output            string
	FailureReason     string
	LoopReason        string
	LoopTool          string
	LoopTripCount     int
	LastRestartReason string
	SpendUSD          string
	StartedAt         *time.Time
	CompletedAt       *time.Time
	ToolsUsed         []string
	MaxBytes          int
}

// BuildTerminalDigest builds a bounded, deterministic, LLM-free summary of a
// finished AgentRun suitable for Hindsight retention. It works identically for
// both LLM-loop runs and sandboxed harness runs.
func BuildTerminalDigest(in TerminalDigestInput) string {
	maxBytes := in.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxContentBytes
	}

	var b strings.Builder
	b.WriteString("# Run Terminal Digest\n")
	writeField(&b, "run", in.RunName)
	writeField(&b, "namespace", in.Namespace)
	writeField(&b, "agent", in.AgentName)
	writeField(&b, "phase", in.Phase)
	writeField(&b, "trust_tier", in.TrustTier)
	writeField(&b, "workflow", in.WorkflowName)
	writeField(&b, "deployment", in.DeploymentName)
	writeField(&b, "session", in.SessionID)
	writeField(&b, "parent_run", in.ParentRunRef)
	if in.StartedAt != nil && in.CompletedAt != nil && !in.CompletedAt.Before(*in.StartedAt) {
		writeField(&b, "duration", in.CompletedAt.Sub(*in.StartedAt).Round(time.Second).String())
	}
	writeField(&b, "spend_usd", in.SpendUSD)

	if task := strings.TrimSpace(in.Task); task != "" {
		taskCap := min(maxDigestTaskBytes, max(maxBytes/4, 256))
		b.WriteString("\n## Task\n")
		b.WriteString(TruncateUTF8(task, taskCap))
		b.WriteByte('\n')
	}

	if in.FailureReason != "" || in.LoopReason != "" || in.LastRestartReason != "" {
		b.WriteString("\n## Failure\n")
		writeField(&b, "reason", strings.TrimSpace(in.FailureReason))
		if in.LoopReason != "" {
			loopLine := strings.TrimSpace(in.LoopReason)
			if in.LoopTool != "" {
				loopLine = fmt.Sprintf("%s (tool=%s, trips=%d)", loopLine, in.LoopTool, in.LoopTripCount)
			} else if in.LoopTripCount > 0 {
				loopLine = fmt.Sprintf("%s (trips=%d)", loopLine, in.LoopTripCount)
			}
			writeField(&b, "loop_detected", loopLine)
		}
		writeField(&b, "last_restart_reason", strings.TrimSpace(in.LastRestartReason))
	}

	if tools := normalizeToolNames(in.ToolsUsed); len(tools) > 0 {
		b.WriteString("\n## Tools Used\n")
		b.WriteString(strings.Join(tools, ", "))
		b.WriteByte('\n')
	}

	if out := strings.TrimSpace(in.Output); out != "" {
		const outcomeHeader = "\n## Outcome\n"
		remaining := maxBytes - b.Len() - len(outcomeHeader) - 1
		if remaining > 0 {
			b.WriteString(outcomeHeader)
			b.WriteString(TruncateUTF8(out, remaining))
			b.WriteByte('\n')
		}
	}

	return TruncateUTF8(b.String(), maxBytes)
}

func writeField(b *strings.Builder, key, val string) {
	if val == "" {
		return
	}
	b.WriteString(key)
	b.WriteString(": ")
	b.WriteString(val)
	b.WriteByte('\n')
}

func normalizeToolNames(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, min(len(raw), maxDigestTools))
	for _, name := range raw {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	if len(out) > maxDigestTools {
		out = out[:maxDigestTools]
	}
	return out
}

// ExtractToolNamesFromTrace extracts a deduplicated, sorted list of tool names
// invoked during a run from raw JSON trace event payloads.
func ExtractToolNamesFromTrace(rawEvents []string) []string {
	if len(rawEvents) == 0 {
		return nil
	}
	var names []string
	var ev struct {
		Type string `json:"type"`
		Name string `json:"name"`
		Tool string `json:"tool"`
	}
	for _, raw := range rawEvents {
		ev.Type, ev.Name, ev.Tool = "", "", ""
		if json.Unmarshal([]byte(raw), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "toolCall", "tool_call":
			if ev.Name != "" {
				names = append(names, ev.Name)
			} else if ev.Tool != "" {
				names = append(names, ev.Tool)
			}
		}
	}
	return normalizeToolNames(names)
}
