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

package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

func TestMapAgentRunPhaseToACPStatus_HandedOff(t *testing.T) {
	if got := mapAgentRunPhaseToACPStatus(agentorcav1alpha1.AgentRunPhaseHandedOff); got != ACPRunCompleted {
		t.Fatalf("mapAgentRunPhaseToACPStatus(HandedOff) = %q, want %q", got, ACPRunCompleted)
	}
}

func TestGetACPRun_HandedOffReturnsCompletedAndSuccessor(t *testing.T) {
	const (
		ns            = "tenant-acme"
		originRunName = "run-origin"
		targetAgent   = "billing-specialist"
		successorName = "run-origin-handoff-1"
	)
	created := metav1.NewTime(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	finished := metav1.NewTime(time.Date(2026, 12, 31, 10, 1, 0, 0, time.UTC))

	tests := []struct {
		name              string
		objects           []client.Object
		wantSuccessorID   string
		wantHandoffTarget string
	}{
		{
			name: "resolves successor via handoff-from label",
			objects: []client.Object{
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:              originRunName,
						Namespace:         ns,
						CreationTimestamp: created,
						Labels: map[string]string{
							"agentorca.io/tenant":     "acme",
							"agentorca.io/session-id": "sess-handoff-1",
						},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "triage-bot"},
					Status: agentorcav1alpha1.AgentRunStatus{
						Phase:          agentorcav1alpha1.AgentRunPhaseHandedOff,
						HandoffTarget:  targetAgent,
						CompletionTime: &finished,
						ChildRunRefs:   []string{"run-delegated-child", successorName},
					},
				},
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "run-delegated-child",
						Namespace: ns,
						Labels:    map[string]string{"agentorca.io/tenant": "acme"},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "helper-bot", ParentRunRef: originRunName},
				},
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      successorName,
						Namespace: ns,
						Labels: map[string]string{
							"agentorca.io/tenant":       "acme",
							"agentorca.io/handoff-from": originRunName,
						},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: targetAgent, ParentRunRef: originRunName},
				},
			},
			wantSuccessorID:   successorName,
			wantHandoffTarget: targetAgent,
		},
		{
			name: "falls back to ChildRunRefs matching HandoffTarget when label is missing",
			objects: []client.Object{
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:              originRunName,
						Namespace:         ns,
						CreationTimestamp: created,
						Labels:            map[string]string{"agentorca.io/tenant": "acme"},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "triage-bot"},
					Status: agentorcav1alpha1.AgentRunStatus{
						Phase:          agentorcav1alpha1.AgentRunPhaseHandedOff,
						HandoffTarget:  targetAgent,
						CompletionTime: &finished,
						ChildRunRefs:   []string{successorName},
					},
				},
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      successorName,
						Namespace: ns,
						Labels:    map[string]string{"agentorca.io/tenant": "acme"},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: targetAgent, ParentRunRef: originRunName},
				},
			},
			wantSuccessorID:   successorName,
			wantHandoffTarget: targetAgent,
		},
		{
			name: "returns completed even if successor object is absent",
			objects: []client.Object{
				&agentorcav1alpha1.AgentRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:              originRunName,
						Namespace:         ns,
						CreationTimestamp: created,
						Labels:            map[string]string{"agentorca.io/tenant": "acme"},
					},
					Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "triage-bot"},
					Status: agentorcav1alpha1.AgentRunStatus{
						Phase:          agentorcav1alpha1.AgentRunPhaseHandedOff,
						HandoffTarget:  targetAgent,
						CompletionTime: &finished,
					},
				},
			},
			wantSuccessorID:   "",
			wantHandoffTarget: targetAgent,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newACPServer(t, tc.objects...)
			h := s.withTenant(testTenant())

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/runs/"+originRunName, nil)
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /runs/%s status = %d, want 200: %s", originRunName, rec.Code, rec.Body.String())
			}
			var resp ACPRun
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decoding response: %v", err)
			}
			if resp.Status != ACPRunCompleted {
				t.Errorf("status = %q, want %q", resp.Status, ACPRunCompleted)
			}
			if resp.HandoffTarget != tc.wantHandoffTarget {
				t.Errorf("handoff_target = %q, want %q", resp.HandoffTarget, tc.wantHandoffTarget)
			}
			if resp.SuccessorRunID != tc.wantSuccessorID {
				t.Errorf("successor_run_id = %q, want %q", resp.SuccessorRunID, tc.wantSuccessorID)
			}
			if resp.FinishedAt != finished.Format(time.RFC3339) {
				t.Errorf("finished_at = %q, want %q", resp.FinishedAt, finished.Format(time.RFC3339))
			}
		})
	}
}

func TestListRunEvents_HandedOffIncludesSuccessorAndCompleted(t *testing.T) {
	const (
		ns            = "tenant-acme"
		originRunName = "run-origin-events"
		targetAgent   = "specialist-bot"
		successorName = "run-origin-events-handoff-1"
	)
	created := metav1.NewTime(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	finished := metav1.NewTime(time.Date(2026, 12, 31, 12, 2, 0, 0, time.UTC))

	origin := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              originRunName,
			Namespace:         ns,
			CreationTimestamp: created,
			Labels:            map[string]string{"agentorca.io/tenant": "acme"},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: "triage-bot"},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:          agentorcav1alpha1.AgentRunPhaseHandedOff,
			HandoffTarget:  targetAgent,
			CompletionTime: &finished,
		},
	}
	successor := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      successorName,
			Namespace: ns,
			Labels: map[string]string{
				"agentorca.io/tenant":       "acme",
				"agentorca.io/handoff-from": originRunName,
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{AgentRef: targetAgent, ParentRunRef: originRunName},
	}

	s := newACPServer(t, origin, successor)
	h := s.withTenant(testTenant())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/runs/"+originRunName+"/events", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /runs/%s/events status = %d, want 200: %s", originRunName, rec.Code, rec.Body.String())
	}

	var body struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding events: %v", err)
	}

	var sawHandoffGeneric, sawCompleted bool
	for _, ev := range body.Events {
		switch ev["type"] {
		case "generic":
			gen, _ := ev["generic"].(map[string]any)
			if gen["event"] == "handoff" && gen["handoff_target"] == targetAgent && gen["successor_run_id"] == successorName {
				sawHandoffGeneric = true
			}
		case acpEventRunCompleted:
			runObj, _ := ev["run"].(map[string]any)
			if runObj["status"] == string(ACPRunCompleted) &&
				runObj["handoff_target"] == targetAgent &&
				runObj["successor_run_id"] == successorName &&
				runObj["finished_at"] == finished.Format(time.RFC3339) {
				sawCompleted = true
			}
		}
	}
	if !sawHandoffGeneric {
		t.Errorf("expected generic handoff event with target=%q successor=%q; events=%v", targetAgent, successorName, body.Events)
	}
	if !sawCompleted {
		t.Errorf("expected run.completed event with handoff metadata; events=%v", body.Events)
	}
}
