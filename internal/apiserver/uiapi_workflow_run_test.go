package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
)

// socTriage is the workflow template the tests start runs from.
const socTriage = "soc-triage"

func TestListWorkflowsModeAndEvalFiltering(t *testing.T) {
	tpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: socTriage, Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode: agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{
				{Name: "alert_json", Type: "string", Required: true},
			},
			Steps: []agentorcav1alpha1.WorkflowStep{{Name: "screen", Type: agentorcav1alpha1.WorkflowStepTypeDecision}},
		},
	}
	run := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "soc-triage-1", Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{Name: socTriage},
			Steps:        []agentorcav1alpha1.WorkflowStep{{Name: "screen", Type: agentorcav1alpha1.WorkflowStepTypeDecision}},
		},
		Status: agentorcav1alpha1.AgentWorkflowStatus{
			Phase:    agentorcav1alpha1.AgentWorkflowPhaseSucceeded,
			Template: &agentorcav1alpha1.WorkflowTemplateRevision{Name: socTriage, Generation: 2},
		},
	}
	evalRun := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "eval-1-0-1",
			Namespace: "default",
			Labels:    map[string]string{"agentorca.io/eval": "true"},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Steps: []agentorcav1alpha1.WorkflowStep{{Name: "screen"}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(listCRDTestScheme(t)).WithObjects(tpl, run, evalRun).Build()
	s := &UIServer{crdClient: c}

	get := func(url string) []map[string]any {
		rec := httptest.NewRecorder()
		s.handleListWorkflows(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", url, rec.Code, rec.Body.String())
		}
		var out []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
		return out
	}

	// Default omits eval workflows.
	all := get("/api/workflows?namespace=default")
	if len(all) != 2 {
		t.Fatalf("default list len = %d, want 2: %v", len(all), all)
	}

	// includeEval=true includes eval workflows.
	withEval := get("/api/workflows?namespace=default&includeEval=true")
	if len(withEval) != 3 {
		t.Fatalf("includeEval list len = %d, want 3", len(withEval))
	}

	// mode=template returns only templates with parameters.
	templates := get("/api/workflows?namespace=default&mode=template")
	if len(templates) != 1 || templates[0]["name"] != socTriage || templates[0]["mode"] != "template" {
		t.Fatalf("mode=template = %v", templates)
	}

	// mode=workflow returns only runnable instances.
	runs := get("/api/workflows?namespace=default&mode=workflow")
	if len(runs) != 1 || runs[0]["name"] != "soc-triage-1" || runs[0]["fromTemplate"] != socTriage {
		t.Fatalf("mode=workflow = %v", runs)
	}
}

func TestRunWorkflowTemplateCreatesInstanceAndValidatesParams(t *testing.T) {
	defPriority := "medium"
	tpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: socTriage, Namespace: "default"},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			Mode: agentorcav1alpha1.WorkflowModeTemplate,
			Parameters: []agentorcav1alpha1.WorkflowParameter{
				{Name: "alert_json", Type: "string", Required: true},
				{Name: "priority", Type: "string", Default: &defPriority, Enum: []string{"low", "medium", "high"}},
				{Name: "retries", Type: "integer"},
			},
			Steps: []agentorcav1alpha1.WorkflowStep{{Name: "screen"}},
		},
	}
	nonTpl := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "plain-wf", Namespace: "default"},
		Spec:       agentorcav1alpha1.AgentWorkflowSpec{Steps: []agentorcav1alpha1.WorkflowStep{{Name: "s"}}},
	}
	c := fake.NewClientBuilder().WithScheme(listCRDTestScheme(t)).WithObjects(tpl, nonTpl).Build()
	s := &UIServer{crdClient: c}

	post := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleGetWorkflow(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}

	// Missing required param -> 400.
	if rec := post("/api/workflows/default/soc-triage/run", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing required param = %d, want 400", rec.Code)
	}
	// Bad enum -> 400.
	if rec := post("/api/workflows/default/soc-triage/run", `{"parameters":{"alert_json":"{}","priority":"urgent"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad enum = %d, want 400", rec.Code)
	}
	// Bad integer -> 400.
	if rec := post("/api/workflows/default/soc-triage/run", `{"parameters":{"alert_json":"{}","retries":"abc"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad integer = %d, want 400", rec.Code)
	}
	// Unknown param -> 400.
	if rec := post("/api/workflows/default/soc-triage/run", `{"parameters":{"alert_json":"{}","extra":"1"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown param = %d, want 400", rec.Code)
	}
	// Non-template -> 400.
	if rec := post("/api/workflows/default/plain-wf/run", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("non-template = %d, want 400", rec.Code)
	}
	// Valid run -> 201 and creates instance with fromTemplate.
	rec := post("/api/workflows/default/soc-triage/run", `{"parameters":{"alert_json":"{\"id\":1}","priority":"high","retries":"2"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid run = %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["template"] != socTriage || !strings.HasPrefix(resp["name"], "soc-triage-") {
		t.Fatalf("unexpected response: %v", resp)
	}
	var created agentorcav1alpha1.AgentWorkflow
	if err := c.Get(context.Background(), client.ObjectKey{Name: resp["name"], Namespace: "default"}, &created); err != nil {
		t.Fatalf("created workflow not found: %v", err)
	}
	if created.Spec.FromTemplate == nil || created.Spec.FromTemplate.Name != socTriage {
		t.Fatalf("fromTemplate = %+v", created.Spec.FromTemplate)
	}
	if created.Spec.FromTemplate.Parameters["alert_json"] != `{"id":1}` || created.Spec.FromTemplate.Parameters["priority"] != "high" {
		t.Fatalf("parameters = %+v", created.Spec.FromTemplate.Parameters)
	}
}
