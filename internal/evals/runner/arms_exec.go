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

package runner

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/dispatch/decision"
	"github.com/heddles/agent-orca/internal/dispatch/providerdecider"
	"github.com/heddles/agent-orca/internal/evals/graders"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

func (r *Runner) decideForArm(ctx context.Context, e postgresql.EvalExperiment, providerRef string, capUSD float64, req decision.Request) (decision.Response, error) {
	if r.cfg.Decider != nil {
		return r.cfg.Decider.Decide(ctx, req)
	}
	res := providerdecider.KubeResolver{Reader: r.kube}
	caller := tenancy.Caller{TenantID: e.TenantID, Namespaces: []string{e.Namespace}}
	resolved, err := res.Resolve(ctx, caller, e.Namespace, providerRef)
	if err != nil {
		return decision.Response{}, err
	}
	d := providerdecider.ProviderDecider{
		Provider: resolved,
		Guard:    func(pending float64) bool { return capUSD <= 0 || pending <= capUSD },
	}
	return d.Decide(ctx, req)
}

func isWorkflowTerminal(wf *agentorcav1alpha1.AgentWorkflow) bool {
	switch wf.Status.Phase {
	case agentorcav1alpha1.AgentWorkflowPhaseSucceeded,
		agentorcav1alpha1.AgentWorkflowPhaseFailed,
		agentorcav1alpha1.AgentWorkflowPhaseCancelled:
		return true
	}
	return false
}

func workflowCapOf(wf *agentorcav1alpha1.AgentWorkflow) float64 {
	if wf.Spec.BudgetCap == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(wf.Spec.BudgetCap.Total, 64)
	return v
}

func workflowAttemptOf(wf *agentorcav1alpha1.AgentWorkflow) int {
	n, _ := strconv.Atoi(wf.Labels[labelAttempt])
	return n
}

func workflowSlotOf(wf *agentorcav1alpha1.AgentWorkflow) (slot, bool) {
	c, err := strconv.ParseInt(wf.Labels[tenancy.LabelEvalCase], 10, 64)
	if err != nil {
		return slot{}, false
	}
	rep, err := strconv.Atoi(wf.Labels[tenancy.LabelEvalRepeat])
	if err != nil {
		return slot{}, false
	}
	arm := wf.Labels[tenancy.LabelEvalArm]
	return slot{caseID: c, arm: arm, repeat: rep}, arm != ""
}

func workflowPhaseOf(wf *agentorcav1alpha1.AgentWorkflow) (phase, reason string) {
	switch wf.Status.Phase {
	case agentorcav1alpha1.AgentWorkflowPhaseSucceeded:
		return phaseSucceeded, ""
	case agentorcav1alpha1.AgentWorkflowPhaseCancelled:
		return phaseCancelled, "the workflow was cancelled"
	}
	for _, st := range wf.Status.Steps {
		if st.Phase == agentorcav1alpha1.WorkflowStepPhaseFailed && st.FailureReason != "" {
			reason = st.FailureReason
			break
		}
	}
	l := strings.ToLower(reason)
	if strings.Contains(l, "deadline") || strings.Contains(l, "timed out") || strings.Contains(l, "timeout") {
		return phaseTimedOut, reason
	}
	return phaseFailed, reason
}

// workflowGradedStep extracts the graded text from a finished AgentWorkflow
// (the pinned outputStep if named, otherwise the last succeeded step with
// output) and whether a decision step produced it, in which case the output is
// a route label, not an answer.
func workflowGradedStep(wf *agentorcav1alpha1.AgentWorkflow, outputStep string) (output string, decided bool) {
	if outputStep != "" {
		for _, st := range wf.Status.Steps {
			if st.Name == outputStep {
				return st.Output, st.Decision != nil
			}
		}
	}
	for _, st := range wf.Status.Steps {
		if st.Phase == agentorcav1alpha1.WorkflowStepPhaseSucceeded && st.Output != "" {
			output, decided = st.Output, st.Decision != nil
		}
	}
	return output, decided
}

// workflowSteps is what a grader sees of a workflow's steps. A decision step's
// output is the route it took.
func workflowSteps(wf *agentorcav1alpha1.AgentWorkflow) map[string]graders.StepTrace {
	steps := make(map[string]graders.StepTrace, len(wf.Status.Steps))
	for _, st := range wf.Status.Steps {
		t := graders.StepTrace{Output: st.Output, Phase: string(st.Phase)}
		if st.Decision != nil {
			t.Route = st.Output
		}
		steps[st.Name] = t
	}
	return steps
}

// workflowStepFailure names the first step that failed without failing its
// workflow (a skipped step with a failure reason), or returns "".
func workflowStepFailure(wf *agentorcav1alpha1.AgentWorkflow) string {
	for _, st := range wf.Status.Steps {
		if st.FailureReason != "" && st.Phase != agentorcav1alpha1.WorkflowStepPhaseSucceeded {
			return fmt.Sprintf("step %s: %s", st.Name, st.FailureReason)
		}
	}
	return ""
}

func (r *Runner) createWorkflowRun(ctx context.Context, st *state, lim tenantLimits, arm postgresql.EvalArm, armIdx int, s slot, attempt int, capUSD float64) error {
	e := st.e
	timeout := metav1.Duration{Duration: time.Duration(e.TimeoutSeconds) * time.Second}
	labels := objectLabels(e, lim.Name)
	labels[tenancy.LabelEvalArm] = s.arm
	labels[tenancy.LabelEvalCase] = strconv.FormatInt(s.caseID, 10)
	labels[tenancy.LabelEvalRepeat] = strconv.Itoa(s.repeat)
	labels[labelAttempt] = strconv.Itoa(attempt)
	labels["agentorca.io/workflow-template"] = arm.WorkflowTemplate

	wf := &agentorcav1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:        runNameOf(e.ID, armIdx, s.caseID, s.repeat, attempt),
			Namespace:   e.Namespace,
			Labels:      labels,
			Annotations: map[string]string{annotationCreatedBy: e.CreatedBy},
		},
		Spec: agentorcav1alpha1.AgentWorkflowSpec{
			FromTemplate: &agentorcav1alpha1.WorkflowFromTemplate{
				Name:       arm.WorkflowTemplate,
				Parameters: map[string]string{arm.InputParam: st.caseBy[s.caseID].Input},
			},
			Timeout:   &timeout,
			BudgetCap: &agentorcav1alpha1.WorkflowBudgetCap{Total: strconv.FormatFloat(capUSD, 'f', 6, 64)},
		},
	}
	if err := r.kube.Create(ctx, wf); err != nil && !k8serrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the workflow for %s: %w", s, err)
	}
	return nil
}

func (r *Runner) recordWorkflow(ctx context.Context, st *state, arm postgresql.EvalArm, s slot, wf *agentorcav1alpha1.AgentWorkflow, phase, reason string) error {
	c := st.caseBy[s.caseID]
	res := postgresql.EvalResult{
		CaseID:       &c.ID,
		Arm:          s.arm,
		Repeat:       s.repeat,
		Phase:        phase,
		Error:        reason,
		CreatedBy:    runnerUser,
		RunNamespace: wf.Namespace,
		RunName:      wf.Name,
		CostUSD:      parseUSD(wf.Status.TotalSpendUSD),
	}
	out, decided := workflowGradedStep(wf, arm.OutputStep)
	res.Output = trimOutput(out)
	if phase == phaseSucceeded && decided {
		// A decision routed the case on, and the step it routed to failed and
		// was skipped: the workflow succeeded, but the case got no answer.
		if failed := workflowStepFailure(wf); failed != "" {
			phase, res.Phase, res.Error = phaseFailed, phaseFailed, failed
		}
	}
	if wf.Status.StartTime != nil && wf.Status.CompletionTime != nil {
		res.LatencyMs = max(wf.Status.CompletionTime.Sub(wf.Status.StartTime.Time).Milliseconds(), 0)
	}
	var grades []postgresql.EvalGrade
	switch {
	case phase == phaseSucceeded && decided && len(arm.DecisionOutcomes) > 0:
		grades, res.CasePass = gradeDecisionRoute(st.graders, c, out, arm.DecisionOutcomes)
	case phase == phaseSucceeded:
		st.unrecorded = res.CostUSD
		var o graders.Outcome
		grades, o = r.gradeRun(ctx, st, c, res, runTrace{Steps: workflowSteps(wf)})
		setOutcome(&res, o)
		st.unrecorded = 0
	}
	recorded, err := r.store.RecordEvalRunResult(ctx, st.e.ID, res, grades)
	if err != nil {
		return err
	}
	st.done[s] = phase
	if recorded {
		judgeCost := judgeCostOf(grades)
		st.spent += res.CostUSD + judgeCost
		if st.dailyLimited {
			st.dailyLeft -= judgeCost
		}
	}
	return nil
}

// runDecisionSlot calls a decision-protocol ModelProvider directly for one case,
// grades its routed output, and records the result immediately (no pod or AgentRun).
func (r *Runner) runDecisionSlot(ctx context.Context, st *state, arm postgresql.EvalArm, s slot, capUSD float64) error {
	c := st.caseBy[s.caseID]
	q, err := buildEvalDecisionQuestion(arm.Question)
	if err != nil {
		return r.recordDecisionFailure(ctx, st, s, err.Error(), 0, 0)
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(st.e.TimeoutSeconds)*time.Second)
	defer cancel()

	start := r.cfg.Now()
	resp, err := r.decideForArm(callCtx, st.e, arm.ModelProvider, capUSD, decision.Request{
		Tenant:    st.e.TenantID,
		State:     decision.State{Text: c.Input},
		Questions: map[string]decision.Question{"q0": q},
	})
	latencyMs := max(r.cfg.Now().Sub(start).Milliseconds(), 0)
	if err != nil {
		return r.recordDecisionFailure(ctx, st, s, err.Error(), resp.Usage.CostUSD, latencyMs)
	}
	ans, ok := resp.Answers["q0"]
	if !ok {
		return r.recordDecisionFailure(ctx, st, s, "decision provider returned no answer for q0", resp.Usage.CostUSD, latencyMs)
	}
	output, err := evaluateEvalDecisionOutput(arm.Question, ans, arm.Route)
	if err != nil {
		return r.recordDecisionFailure(ctx, st, s, err.Error(), resp.Usage.CostUSD, latencyMs)
	}
	res := postgresql.EvalResult{
		CaseID:       &c.ID,
		Arm:          s.arm,
		Repeat:       s.repeat,
		Phase:        phaseSucceeded,
		CreatedBy:    runnerUser,
		RunNamespace: st.e.Namespace,
		Output:       trimOutput(output),
		CostUSD:      resp.Usage.CostUSD,
		LatencyMs:    latencyMs,
	}
	var grades []postgresql.EvalGrade
	if len(arm.DecisionOutcomes) > 0 {
		grades, res.CasePass = gradeDecisionRoute(st.graders, c, output, arm.DecisionOutcomes)
	} else {
		st.unrecorded = res.CostUSD
		var o graders.Outcome
		grades, o = r.gradeRun(ctx, st, c, res, runTrace{})
		setOutcome(&res, o)
		st.unrecorded = 0
	}
	recorded, err := r.store.RecordEvalRunResult(ctx, st.e.ID, res, grades)
	if err != nil {
		return err
	}
	st.done[s] = phaseSucceeded
	if recorded {
		judgeCost := judgeCostOf(grades)
		st.spent += res.CostUSD + judgeCost
		if st.dailyLimited {
			st.dailyLeft -= judgeCost
		}
	}
	return nil
}

func (r *Runner) recordDecisionFailure(ctx context.Context, st *state, s slot, reason string, costUSD float64, latencyMs int64) error {
	c := st.caseBy[s.caseID]
	res := postgresql.EvalResult{
		CaseID:       &c.ID,
		Arm:          s.arm,
		Repeat:       s.repeat,
		Phase:        phaseFailed,
		Error:        reason,
		CreatedBy:    runnerUser,
		RunNamespace: st.e.Namespace,
		CostUSD:      costUSD,
		LatencyMs:    latencyMs,
	}
	recorded, err := r.store.RecordEvalRunResult(ctx, st.e.ID, res, nil)
	if err != nil {
		return err
	}
	st.done[s] = phaseFailed
	if recorded {
		st.spent += costUSD
	}
	return nil
}

func buildEvalDecisionQuestion(spec *agentorcav1alpha1.DecisionQuestion) (decision.Question, error) {
	if spec == nil {
		return decision.Question{}, fmt.Errorf("decision arm has no question")
	}
	return decision.Question{
		Type:         spec.Type,
		Instructions: spec.Instructions,
		Criteria:     spec.Criteria,
		Scale:        spec.Scale,
	}, nil
}

func evaluateEvalDecisionOutput(spec *agentorcav1alpha1.DecisionQuestion, ans decision.Answer, rules []agentorcav1alpha1.DecisionRouteRule) (string, error) {
	switch spec.Type {
	case decision.TypeNoul, decision.TypeScore:
		var val float64
		if spec.Type == decision.TypeNoul {
			if ans.Noul == nil {
				return "", fmt.Errorf("decision response missing noul value")
			}
			val = *ans.Noul
		} else {
			if ans.Score == nil {
				return "", fmt.Errorf("decision response missing score value")
			}
			val = *ans.Score
		}
		for _, rule := range rules {
			if rule.Min != "" {
				minV, err := strconv.ParseFloat(rule.Min, 64)
				if err != nil {
					return "", fmt.Errorf("invalid route min %q: %w", rule.Min, err)
				}
				if val < minV {
					continue
				}
			}
			if rule.Max != "" {
				maxV, err := strconv.ParseFloat(rule.Max, 64)
				if err != nil {
					return "", fmt.Errorf("invalid route max %q: %w", rule.Max, err)
				}
				if val > maxV {
					continue
				}
			}
			return rule.Output, nil
		}
		return strconv.FormatFloat(val, 'f', 4, 64), nil
	case decision.TypeChoice:
		for _, rule := range rules {
			if rule.Choice != "" && rule.Choice != ans.Choice {
				continue
			}
			if rule.MinProbability != "" {
				minP, err := strconv.ParseFloat(rule.MinProbability, 64)
				if err != nil {
					return "", fmt.Errorf("invalid route minProbability %q: %w", rule.MinProbability, err)
				}
				prob := ans.Confidence
				if p, ok := ans.Probabilities[ans.Choice]; ok {
					prob = p
				}
				if prob < minP {
					continue
				}
			}
			return rule.Output, nil
		}
		return ans.Choice, nil
	default:
		return "", fmt.Errorf("unsupported question type %q", spec.Type)
	}
}
