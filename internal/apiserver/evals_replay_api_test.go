package apiserver

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func TestEvalDatasetReplayIntoWorkflow(t *testing.T) {
	f := newExpFixture(t)
	d := f.dataset("alerts")

	idStr := strconv.FormatInt(d.ID, 10)
	// Add 3 cases (2 tagged "benign", 1 tagged "malicious").
	add := func(input, tag string) {
		rec := f.do(f.builder(), http.MethodPost, "/api/evals/datasets/"+idStr+"/cases",
			`{"input":`+input+`,"tags":["`+tag+`"]}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("add case = %d %s", rec.Code, rec.Body)
		}
	}
	add(`"{\"alert\":\"cron\"}"`, "benign")
	add(`"{\"alert\":\"powershell\"}"`, "malicious")
	add(`"{\"alert\":\"backup\"}"`, "benign")

	tpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "soc-triage",
			Namespace: "shared",
			Labels:    map[string]string{tenancy.LabelTenantID: isoA},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode:       agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{{Name: "alert_json", Type: "string", Required: true}},
			Steps:      []agentorcav1alpha1.WorkflowStep{{Name: "screen"}},
		},
	}
	if err := f.s.crdClient.Create(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}

	runner := idFor(tenancy.RoleRunner, isoA)
	path := "/api/evals/datasets/" + idStr + "/replay"

	// Viewer cannot replay.
	if rec := f.do(idFor(tenancy.RoleViewer, isoA), http.MethodPost, path, `{"workflowTemplate":"soc-triage"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer replay = %d, want 403", rec.Code)
	}

	// Filter by tag="benign", auto-select single param alert_json.
	rec := f.do(runner, http.MethodPost, path, `{"workflowTemplate":"soc-triage","tag":"benign","limit":10}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("replay = %d %s", rec.Code, rec.Body)
	}
	resp := evalDecode[datasetReplayResponse](t, rec)
	if resp.Started != 2 || len(resp.Runs) != 2 || resp.WorkflowTemplate != "soc-triage" {
		t.Fatalf("unexpected replay response: %+v", resp)
	}

	var list agentorcav1alpha1.AgentWorkflowList
	if err := f.s.crdClient.List(context.Background(), &list, client.InNamespace("shared"),
		client.MatchingLabels{"agentorca.io/source": "dataset-replay"}); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("created workflows = %d, want 2", len(list.Items))
	}
	for _, wf := range list.Items {
		if wf.Spec.FromTemplate == nil || wf.Spec.FromTemplate.Name != "soc-triage" {
			t.Errorf("fromTemplate = %+v", wf.Spec.FromTemplate)
		}
		if wf.Labels["agentorca.io/dataset"] != idStr || !strings.Contains(wf.Spec.FromTemplate.Parameters["alert_json"], "alert") {
			t.Errorf("labels=%v params=%v", wf.Labels, wf.Spec.FromTemplate.Parameters)
		}
	}

	// Limit over max -> 400.
	if rec := f.do(runner, http.MethodPost, path, `{"workflowTemplate":"soc-triage","limit":999}`); rec.Code != http.StatusBadRequest {
		t.Errorf("over limit = %d, want 400", rec.Code)
	}
}
