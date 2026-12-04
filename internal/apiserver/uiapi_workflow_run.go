package apiserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	defaultWorkflowParamMaxLength = 8192
	// workflowRunSegment ends the path that starts a run from a template.
	workflowRunSegment = "run"
)

// parseWorkflowRunPath reads /api/workflows/{namespace}/{name}/run.
func parseWorkflowRunPath(path string) (ns, name string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/api/workflows/"), "/")
	if len(parts) != 3 || parts[2] != workflowRunSegment || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

type runWorkflowTemplateRequest struct {
	Parameters map[string]string `json:"parameters,omitempty"`
}

// handleRunWorkflowTemplate instantiates a new AgentWorkflow from a mode: template
// AgentWorkflow using the supplied parameter values.
func (s *UIServer) handleRunWorkflowTemplate(w http.ResponseWriter, r *http.Request, ns, name string) {
	if !requireRole(w, r, tenancy.RoleRunner) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var tpl agentorcav1alpha1.AgentWorkflow
	if err := s.crdClient.Get(r.Context(), client.ObjectKey{Name: name, Namespace: ns}, &tpl); err != nil || !canWrite(r.Context(), &tpl, "AgentWorkflow") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if tpl.Spec.Mode != agentorcav1alpha1.WorkflowModeTemplate {
		http.Error(w, "workflow is not a template", http.StatusBadRequest)
		return
	}

	var req runWorkflowTemplateRequest
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "reading request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
	}

	params, err := validateWorkflowParameters(tpl.Spec.Parameters, req.Parameters)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	instanceName := fmt.Sprintf("%s-%s", truncateDNSLabelPrefix(tpl.Name, 54), randomWorkflowSuffix())
	instance := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instanceName,
			Namespace: tpl.Namespace,
			Labels: map[string]string{
				"agentorca.io/workflow-template": tpl.Name,
				"agentorca.io/source":            "ui",
			},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{
				Name:       tpl.Name,
				Parameters: params,
			},
		},
	}
	if t, ok := TenantFromContext(r.Context()); ok && t != nil && t.UserID != "" {
		instance.Annotations = map[string]string{
			AnnotationCreatedBy: t.UserID,
		}
	}
	stampOwner(r.Context(), instance)

	if err := s.crdClient.Create(r.Context(), instance); err != nil {
		http.Error(w, fmt.Sprintf("creating workflow: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"name":      instance.Name,
		"namespace": instance.Namespace,
		"template":  tpl.Name,
	})
}

func validateWorkflowParameters(declared []agentorcav1alpha1.WorkflowParameter, supplied map[string]string) (map[string]string, error) {
	byName := make(map[string]agentorcav1alpha1.WorkflowParameter, len(declared))
	for _, p := range declared {
		byName[p.Name] = p
	}
	for k := range supplied {
		if _, ok := byName[k]; !ok {
			return nil, fmt.Errorf("unknown parameter %q", k)
		}
	}
	out := make(map[string]string, len(supplied))
	for _, p := range declared {
		val, provided := supplied[p.Name]
		if !provided || val == "" {
			if p.Required && p.Default == nil {
				return nil, fmt.Errorf("missing required parameter %q", p.Name)
			}
			continue
		}
		maxLen := p.MaxLength
		if maxLen <= 0 {
			maxLen = defaultWorkflowParamMaxLength
		}
		if len(val) > maxLen {
			return nil, fmt.Errorf("parameter %q exceeds max length %d", p.Name, maxLen)
		}
		switch p.Type {
		case "integer":
			if _, err := strconv.ParseInt(val, 10, 64); err != nil {
				return nil, fmt.Errorf("parameter %q must be an integer", p.Name)
			}
		case "boolean":
			if val != strconv.FormatBool(true) && val != strconv.FormatBool(false) {
				return nil, fmt.Errorf("parameter %q must be true or false", p.Name)
			}
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, val) {
			return nil, fmt.Errorf("parameter %q must be one of %s", p.Name, strings.Join(p.Enum, ", "))
		}
		if p.Pattern != "" {
			re, err := regexp.Compile("^(?:" + p.Pattern + ")$")
			if err == nil && !re.MatchString(val) {
				return nil, fmt.Errorf("parameter %q does not match pattern %q", p.Name, p.Pattern)
			}
		}
		out[p.Name] = val
	}
	return out, nil
}

func truncateDNSLabelPrefix(name string, max int) string {
	if len(name) <= max {
		return strings.TrimRight(name, "-")
	}
	return strings.TrimRight(name[:max], "-")
}

func randomWorkflowSuffix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
