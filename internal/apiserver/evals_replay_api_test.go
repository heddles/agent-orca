package apiserver

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func TestEvalDatasetReplayIntoWorkflow(t *testing.T) {
	f := newExpFixture(t)
	d := f.dataset("alerts")

	idStr := strconv.FormatInt(d.ID, 10)
	for _, input := range []string{`"{\"alert\":\"cron\"}"`, `"{\"alert\":\"powershell\"}"`, `"{\"alert\":\"backup\"}"`} {
		rec := f.do(f.builder(), http.MethodPost, "/api/evals/datasets/"+idStr+"/cases", `{"input":`+input+`}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("add case = %d %s", rec.Code, rec.Body)
		}
	}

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

	// Queue a durable replay experiment with batchSize=50 on an ungraded dataset.
	rec := f.do(runner, http.MethodPost, path, `{"workflowTemplate":"soc-triage","batchSize":50,"budgetUsd":10,"decisionOutcomes":{"close":"benign"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("replay = %d %s", rec.Code, rec.Body)
	}
	resp := evalDecode[datasetReplayResponse](t, rec)
	if resp.ExperimentID == 0 || resp.BatchSize != 50 || resp.TotalCases != 3 || resp.WorkflowTemplate != "soc-triage" {
		t.Fatalf("unexpected replay response: %+v", resp)
	}
	if len(resp.Experiment.Arms) != 1 || resp.Experiment.Arms[0].Kind != postgresql.EvalArmKindWorkflow || resp.Experiment.Arms[0].InputParam != "alert_json" ||
		resp.Experiment.Arms[0].DecisionOutcomes["close"] != "benign" {
		t.Fatalf("experiment arms = %+v", resp.Experiment.Arms)
	}
	// A bad mapping is refused before anything is queued.
	if rec := f.do(runner, http.MethodPost, path, `{"workflowTemplate":"soc-triage","decisionOutcomes":{"close":""}}`); rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty outcome = %d %s, want a refusal", rec.Code, rec.Body)
	}

	// Verify it appears in GET /api/evals/experiments?datasetId=...
	listRec := f.do(idFor(tenancy.RoleViewer, isoA), http.MethodGet, "/api/evals/experiments?datasetId="+idStr, "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("list experiments = %d %s", listRec.Code, listRec.Body)
	}
	list := evalDecode[struct {
		Experiments []experimentView `json:"experiments"`
	}](t, listRec)
	if len(list.Experiments) != 1 || list.Experiments[0].ID != resp.ExperimentID {
		t.Fatalf("listed experiments = %+v", list.Experiments)
	}

	// Batch size over max -> 400.
	if rec := f.do(runner, http.MethodPost, path, `{"workflowTemplate":"soc-triage","batchSize":999}`); rec.Code != http.StatusBadRequest {
		t.Errorf("over batchSize = %d, want 400", rec.Code)
	}
}
