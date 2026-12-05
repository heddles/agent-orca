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

package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func TestMirrorCRDRun_UpsertsDeclarativeAgentRun(t *testing.T) {
	execStore := execution.NewMemoryStore(postgresql.ScopeFrom)
	r := &AgentRunReconciler{
		ExecutionStore: execStore,
	}

	const tenantA = "tnt_01960000-0000-7000-8000-0000000000cc"
	completed := metav1.NewTime(time.Now().UTC())
	crdRun := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nightly-report-1",
			Namespace: "analytics",
			Labels: map[string]string{
				tenancy.LabelTenantID: tenantA,
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: "reporter",
			Input:    "summarize yesterday",
		},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:          agentorcav1alpha1.AgentRunPhaseSucceeded,
			Output:         "all green",
			SpendUSD:       "0.042000",
			CompletionTime: &completed,
		},
	}

	ctx := postgresql.WithPlatform(context.Background())
	r.mirrorCRDRun(ctx, crdRun)

	got, err := execStore.GetRun(postgresql.WithTenant(context.Background(), tenantA), "crd:analytics/nightly-report-1")
	if err != nil {
		t.Fatalf("GetRun after mirrorCRDRun: %v", err)
	}
	if got.Source != execution.RunSourceCRD || got.CRDName != "nightly-report-1" {
		t.Fatalf("unexpected mirrored run metadata: %+v", got)
	}
	if got.Status != execution.RunStatusSucceeded || string(got.OutputPayload) != "all green" {
		t.Fatalf("unexpected mirrored run status/output: %+v", got)
	}
	if got.CostUSD < 0.041 || got.CostUSD > 0.043 {
		t.Fatalf("unexpected cost: %v", got.CostUSD)
	}
}
