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
	"regexp"
	"strings"
)

// ParseHarnessStream reads the events a coding-agent CLI harness printed, by
// harness name. It is ParseClaudeStream or ParseAgyStream. For a name it does
// not know it returns no events and leaves skip unchanged.
func ParseHarnessStream(harness, logs string, skip int) (events []HarnessEvent, consumed int) {
	switch harness {
	case HarnessClaudeCode:
		return ParseClaudeStream(logs, skip)
	case HarnessAgy:
		return ParseAgyStream(logs, skip)
	case HarnessCodex:
		return ParseCodexStream(logs, skip)
	}
	return nil, skip
}

// HarnessAnswer returns what a harness CLI's final result says: the answer, or
// the error when isError is set. ok is false for an unknown harness or while
// the output has no result yet.
func HarnessAnswer(harness, logs string) (text string, isError, ok bool) {
	switch harness {
	case HarnessClaudeCode:
		return ClaudeResult(logs)
	case HarnessAgy:
		return AgyResult(logs)
	case HarnessCodex:
		return CodexResult(logs)
	}
	return "", false, false
}

// supervisorLogLine matches a line the OpenShell sandbox supervisor wrote to the
// workload's log, for example
//
//	2026-12-01T21:37:47.765Z WARN openshell_sandbox::process: runtime cgroup pids.max is unlimited
//
// The supervisor shares the main process's log stream, so these lines arrive
// mixed in with what the agent printed.
var supervisorLogLine = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z\s+(TRACE|DEBUG|INFO|WARN|ERROR)\s+openshell_sandbox(::[A-Za-z0-9_:]+)?:`)

// StripSupervisorLog removes the sandbox supervisor's own log lines from a
// run's output, leaving what the agent printed. A run's output is what
// automations read, so it must not carry the supervisor's warnings. Lines that
// are not supervisor lines are kept exactly, including a final newline.
func StripSupervisorLog(out string) string {
	if !strings.Contains(out, "openshell_sandbox") {
		return out
	}
	lines := strings.SplitAfter(out, "\n")
	var b strings.Builder
	b.Grow(len(out))
	for _, l := range lines {
		if supervisorLogLine.MatchString(strings.TrimRight(l, "\r\n")) {
			continue
		}
		b.WriteString(l)
	}
	return b.String()
}
