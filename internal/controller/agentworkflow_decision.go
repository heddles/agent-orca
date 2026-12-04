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
	"fmt"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	decisionapi "github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/dispatch/providerdecider"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	defaultDecisionStepTimeout = 15 * time.Second
	decisionStepQuestionID     = "decision"
)

// validateDecisionStep checks the semantic validity of a decision step.
func validateDecisionStep(s *agentorcav1alpha1.WorkflowStep) []string {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf("step %q: ", s.Name)+fmt.Sprintf(format, args...))
	}
	d := s.Decision
	if d == nil {
		add("is a decision step and needs a decision block")
		return problems
	}
	if strings.TrimSpace(d.ProviderRef) == "" {
		add("decision.providerRef is required")
	}
	hasInput := strings.TrimSpace(d.Input) != ""
	hasParts := len(d.Parts) > 0
	if !hasInput && !hasParts {
		add("decision.input or decision.parts is required")
	}
	if hasInput && hasParts {
		add("decision.input and decision.parts are mutually exclusive")
	}
	validateDecisionParts(d.Parts, add)
	validateDecisionQuestion(d, add)
	validateDecisionRoute(d, add)
	return problems
}

// decisionProblem records one problem found in a decision step.
type decisionProblem func(format string, args ...any)

func validateDecisionParts(parts []agentorcav1alpha1.DecisionInputPart, add decisionProblem) {
	for i, p := range parts {
		switch p.Type {
		case agentorcav1alpha1.CapabilityText:
			if strings.TrimSpace(p.Text) == "" {
				add("decision.parts[%d] (text) needs text", i)
			}
		case agentorcav1alpha1.CapabilityImage, agentorcav1alpha1.CapabilityAudio:
			// Recognized in schema; rejected at runtime until multimodal inputs are implemented.
		default:
			add("decision.parts[%d] has unknown type %q", i, p.Type)
		}
	}
}

func validateDecisionQuestion(d *agentorcav1alpha1.DecisionStep, add decisionProblem) {
	q := d.Question
	switch q.Type {
	case decisionapi.TypeNoul:
		if strings.TrimSpace(q.Instructions) == "" {
			add("decision.question.instructions is required for type noul")
		}
		if len(q.Criteria) > 0 || len(q.Scale) > 0 {
			add("decision.question of type noul cannot set criteria or scale")
		}
		if len(d.Route) == 0 {
			add("decision.route is required for type noul")
		}
	case decisionapi.TypeChoice:
		if len(q.Criteria) == 0 {
			add("decision.question.criteria is required for type choice")
		}
		if len(q.Scale) > 0 {
			add("decision.question of type choice cannot set scale")
		}
	case decisionapi.TypeScore:
		if len(q.Scale) < 2 {
			add("decision.question.scale needs at least 2 levels for type score")
		}
		if len(q.Criteria) > 0 {
			add("decision.question of type score cannot set criteria")
		}
		if len(d.Route) == 0 {
			add("decision.route is required for type score")
		}
	default:
		add("decision.question.type %q must be noul, choice, or score", q.Type)
	}
}

func validateDecisionRoute(d *agentorcav1alpha1.DecisionStep, add decisionProblem) {
	q := d.Question
	for i, rule := range d.Route {
		if strings.TrimSpace(rule.Output) == "" {
			add("decision.route[%d].output is required", i)
		}
		var minVal, maxVal float64
		var hasMin, hasMax bool
		if rule.Min != "" {
			v, err := strconv.ParseFloat(rule.Min, 64)
			if err != nil || v < 0 {
				add("decision.route[%d].min %q is not a valid non-negative number", i, rule.Min)
			} else {
				minVal, hasMin = v, true
			}
		}
		if rule.Max != "" {
			v, err := strconv.ParseFloat(rule.Max, 64)
			if err != nil || v < 0 {
				add("decision.route[%d].max %q is not a valid non-negative number", i, rule.Max)
			} else {
				maxVal, hasMax = v, true
			}
		}
		if hasMin && hasMax && minVal > maxVal {
			add("decision.route[%d].min (%s) exceeds max (%s)", i, rule.Min, rule.Max)
		}
		if rule.MinProbability != "" {
			v, err := strconv.ParseFloat(rule.MinProbability, 64)
			if err != nil || v < 0 || v > 1 {
				add("decision.route[%d].minProbability %q must be between 0 and 1", i, rule.MinProbability)
			}
		}
		if rule.Choice != "" && q.Type == decisionapi.TypeChoice {
			if _, ok := q.Criteria[rule.Choice]; !ok {
				add("decision.route[%d].choice %q is not in decision.question.criteria", i, rule.Choice)
			}
		}
	}
}

// startDecisionStep executes a deterministic decision step directly from the
// operator (no AgentRun, no LLM call), records telemetry and spend, and marks
// the step terminal in-memory.
func (r *AgentWorkflowReconciler) startDecisionStep(
	ctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	step *agentorcav1alpha1.WorkflowStep,
	ss *agentorcav1alpha1.WorkflowStepStatus,
) error {
	now := metav1.Now()
	ss.StartTime = &now
	markWorkflowStarted(wf, now)

	if problems := validateDecisionStep(step); len(problems) > 0 {
		finishStep(wf, ss, false, "", strings.Join(problems, "; "))
		return nil
	}
	if denied, err := tenancy.EnforceRefs(ctx, r.Client, wf); err != nil {
		return err
	} else if denied != "" {
		finishStep(wf, ss, false, "", denied)
		return nil
	}

	resolver := r.DecisionProviders
	if resolver == nil {
		resolver = providerdecider.KubeResolver{Reader: r.Client}
	}

	d := step.Decision
	resolved, err := resolver.Resolve(ctx, workflowCaller(wf), wf.Namespace, d.ProviderRef)
	if err != nil {
		finishStep(wf, ss, false, "", err.Error())
		return nil
	}

	allStatuses := append(append([]agentorcav1alpha1.WorkflowStepStatus{}, wf.Status.Steps...), wf.Status.DynamicStepStatuses...)
	state, err := buildDecisionState(d, allStatuses)
	if err != nil {
		finishStep(wf, ss, false, "", err.Error())
		return nil
	}

	q := decisionapi.Question{
		Type:         d.Question.Type,
		Instructions: d.Question.Instructions,
		Criteria:     d.Question.Criteria,
		Scale:        d.Question.Scale,
	}
	req := decisionapi.Request{
		Tenant:    wf.Labels[tenancy.LabelTenantID],
		State:     state,
		Questions: map[string]decisionapi.Question{decisionStepQuestionID: q},
	}

	res, callErr := providerdecider.ProviderDecider{
		Provider: resolved,
		Timeout:  stepTimeout(wf, step, defaultDecisionStepTimeout),
	}.Decide(ctx, req)

	recordDecisionUsage(ss, resolved.Name, q.Type, res)
	if callErr != nil {
		finishStep(wf, ss, false, "", fmt.Sprintf("decision call failed: %v", callErr))
		return nil
	}

	ans, ok := validateDecisionAnswer(q, res)
	if !ok {
		reason := "decision model returned no usable answer"
		if raw, exists := res.Answers[decisionStepQuestionID]; exists && raw.Type == decisionapi.TypeRefusal && raw.Reason != "" {
			reason = "decision model refused: " + raw.Reason
		}
		finishStep(wf, ss, false, "", reason)
		return nil
	}
	recordDecisionAnswer(ss, q, ans)

	label, matched, err := evaluateDecisionRoute(q, ans, d.Route)
	if err != nil {
		finishStep(wf, ss, false, "", err.Error())
		return nil
	}
	if !matched {
		finishStep(wf, ss, false, "", "decision answer did not match any route rule")
		return nil
	}

	finishStep(wf, ss, true, label, "")
	return nil
}

func workflowCaller(wf *agentorcav1alpha1.AgentWorkflow) tenancy.Caller {
	return tenancy.Caller{
		TenantID:   wf.Labels[tenancy.LabelTenantID],
		TenantName: wf.Labels["agentorca.io/tenant"],
		Namespaces: []string{wf.Namespace},
	}
}

func buildDecisionState(d *agentorcav1alpha1.DecisionStep, statuses []agentorcav1alpha1.WorkflowStepStatus) (decisionapi.State, error) {
	if len(d.Parts) > 0 {
		parts := make([]decisionapi.Part, 0, len(d.Parts))
		for _, p := range d.Parts {
			switch p.Type {
			case agentorcav1alpha1.CapabilityText:
				parts = append(parts, decisionapi.Part{
					Type: string(decisionapi.ModalityText),
					Text: resolveTemplates(p.Text, statuses),
				})
			case agentorcav1alpha1.CapabilityImage, agentorcav1alpha1.CapabilityAudio:
				return decisionapi.State{}, fmt.Errorf("%w: %s parts are not yet implemented", decisionapi.ErrUnsupportedModality, p.Type)
			default:
				return decisionapi.State{}, fmt.Errorf("unknown input part type %q", p.Type)
			}
		}
		return decisionapi.PartsState(parts...), nil
	}
	resolved := resolveTemplates(d.Input, statuses)
	if strings.TrimSpace(resolved) == "" {
		return decisionapi.State{}, fmt.Errorf("decision input is empty after template resolution")
	}
	return decisionapi.TextState(resolved), nil
}

func validateDecisionAnswer(q decisionapi.Question, res decisionapi.Response) (decisionapi.Answer, bool) {
	switch q.Type {
	case decisionapi.TypeNoul:
		return res.NoulAnswer(decisionStepQuestionID, q)
	case decisionapi.TypeChoice:
		return res.ChoiceAnswer(decisionStepQuestionID, q)
	case decisionapi.TypeScore:
		return res.ScoreAnswer(decisionStepQuestionID, q)
	default:
		return decisionapi.Answer{}, false
	}
}

func recordDecisionUsage(ss *agentorcav1alpha1.WorkflowStepStatus, providerName, qType string, res decisionapi.Response) {
	st := &agentorcav1alpha1.DecisionStepStatus{
		Provider:     res.Provider,
		Model:        res.Model,
		QuestionType: qType,
		InputTokens:  res.Usage.InputTokens,
		OutputTokens: res.Usage.OutputTokens,
	}
	if st.Provider == "" {
		st.Provider = providerName
	}
	if res.Usage.CostUSD > 0 {
		costStr := fmt.Sprintf("%.6f", res.Usage.CostUSD)
		st.CostUSD = costStr
		ss.SpendUSD = costStr
	}
	ss.Decision = st
}

func recordDecisionAnswer(ss *agentorcav1alpha1.WorkflowStepStatus, q decisionapi.Question, ans decisionapi.Answer) {
	if ss.Decision == nil {
		ss.Decision = &agentorcav1alpha1.DecisionStepStatus{QuestionType: q.Type}
	}
	st := ss.Decision
	if ans.Confidence > 0 {
		st.Confidence = formatDecimal(ans.Confidence)
	}
	switch q.Type {
	case decisionapi.TypeNoul:
		if ans.Noul != nil {
			st.Score = formatDecimal(*ans.Noul)
		}
	case decisionapi.TypeChoice:
		st.Choice = ans.Choice
		if len(ans.Probabilities) > 0 {
			st.Probabilities = make(map[string]string, len(ans.Probabilities))
			for k, v := range ans.Probabilities {
				st.Probabilities[k] = formatDecimal(v)
			}
		}
	case decisionapi.TypeScore:
		if ans.Score != nil {
			st.Score = formatDecimal(*ans.Score)
		}
		if len(ans.ScaleProbabilities) > 0 {
			st.Probabilities = make(map[string]string, len(ans.ScaleProbabilities))
			for i, v := range ans.ScaleProbabilities {
				st.Probabilities[strconv.Itoa(i)] = formatDecimal(v)
			}
		}
	}
}

func formatDecimal(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// evaluateDecisionRoute evaluates route rules top-to-bottom (first match wins).
func evaluateDecisionRoute(q decisionapi.Question, ans decisionapi.Answer, rules []agentorcav1alpha1.DecisionRouteRule) (string, bool, error) {
	switch q.Type {
	case decisionapi.TypeNoul, decisionapi.TypeScore:
		var val float64
		if q.Type == decisionapi.TypeNoul {
			if ans.Noul == nil {
				return "", false, fmt.Errorf("missing noul value")
			}
			val = *ans.Noul
		} else {
			if ans.Score == nil {
				return "", false, fmt.Errorf("missing score value")
			}
			val = *ans.Score
		}
		for _, r := range rules {
			if r.Min != "" {
				minVal, err := strconv.ParseFloat(r.Min, 64)
				if err != nil {
					return "", false, fmt.Errorf("invalid route min %q: %w", r.Min, err)
				}
				if val < minVal {
					continue
				}
			}
			if r.Max != "" {
				maxVal, err := strconv.ParseFloat(r.Max, 64)
				if err != nil {
					return "", false, fmt.Errorf("invalid route max %q: %w", r.Max, err)
				}
				if val > maxVal {
					continue
				}
			}
			return r.Output, true, nil
		}
		return "", false, nil

	case decisionapi.TypeChoice:
		if len(rules) == 0 {
			return ans.Choice, true, nil
		}
		prob := ans.Confidence
		if p, ok := ans.Probabilities[ans.Choice]; ok {
			prob = p
		}
		for _, r := range rules {
			if r.Choice != "" && r.Choice != ans.Choice {
				continue
			}
			if r.MinProbability != "" {
				minP, err := strconv.ParseFloat(r.MinProbability, 64)
				if err != nil {
					return "", false, fmt.Errorf("invalid route minProbability %q: %w", r.MinProbability, err)
				}
				if prob < minP {
					continue
				}
			}
			return r.Output, true, nil
		}
		return "", false, nil

	default:
		return "", false, fmt.Errorf("unsupported question type %q", q.Type)
	}
}
