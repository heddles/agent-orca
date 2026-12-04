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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/evals/compare"
	"github.com/heddles/agent-orca/internal/evals/graders"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// labelAttempt numbers the tries of one slot: 0, or 1 after a platform failure.
const labelAttempt = "agentorca.io/eval-attempt"

// annotationCreatedBy names who started the run, as the UI API does.
const annotationCreatedBy = "agentorca.io/created-by"

// Phases of a result, as in eval_results.phase.
const (
	phaseSucceeded = compare.PhaseSucceeded
	phaseFailed    = compare.PhaseFailed
	phaseTimedOut  = compare.PhaseTimedOut
	phaseCancelled = compare.PhaseCancelled
	phaseSkipped   = compare.PhaseSkipped
)

// state is what one tick sees of an experiment.
type state struct {
	e         postgresql.EvalExperiment
	armBy     map[string]postgresql.EvalArm
	armIndex  map[string]int
	cases     []postgresql.EvalCase
	caseBy    map[int64]postgresql.EvalCase
	done      map[slot]string
	runs      map[slot][]*agentorcav1alpha1.AgentRun
	workflows map[slot][]*agentorcav1alpha1.AgentWorkflow
	graders   []postgresql.EvalGrader
	// spent is what the experiment has spent, the recorded results and the
	// judge's calls included.
	spent float64
	// unrecorded is the cost of the run being graded, not in spent until it is recorded.
	unrecorded float64
	// finished is the spend of the other runs that are over but not recorded yet
	// this tick. Runs in parallel finish together: a judge call for the first
	// must leave room for what the rest already spent.
	finished float64
	// lim is the tenant's limits. With dailyLimited, dailyLeft is what is left of
	// its daily budget for the judge this tick (it can go below zero: the last
	// call may overshoot, the next is refused).
	lim          tenantLimits
	dailyLimited bool
	dailyLeft    float64
	judges       map[int64]judgeEntry
	// traces holds the archived trace of each finished run; deferred the slots
	// whose trace is not archived yet and are recorded on a later tick.
	traces   map[slot]runTrace
	deferred map[slot]bool
}

func isTerminal(run *agentorcav1alpha1.AgentRun) bool {
	switch run.Status.Phase {
	case agentorcav1alpha1.AgentRunPhaseSucceeded, agentorcav1alpha1.AgentRunPhaseFailed, agentorcav1alpha1.AgentRunPhaseHandedOff:
		return true
	}
	return false
}

func attemptOf(run *agentorcav1alpha1.AgentRun) int {
	n, _ := strconv.Atoi(run.Labels[labelAttempt])
	return n
}

func slotOf(run *agentorcav1alpha1.AgentRun) (slot, bool) {
	c, err := strconv.ParseInt(run.Labels[tenancy.LabelEvalCase], 10, 64)
	if err != nil {
		return slot{}, false
	}
	rep, err := strconv.Atoi(run.Labels[tenancy.LabelEvalRepeat])
	if err != nil {
		return slot{}, false
	}
	arm := run.Labels[tenancy.LabelEvalArm]
	return slot{caseID: c, arm: arm, repeat: rep}, arm != ""
}

func (r *Runner) observe(ctx context.Context, e postgresql.EvalExperiment) (*state, error) {
	cases, err := r.store.ListEvalExperimentCases(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	keys, err := r.store.ListEvalExperimentResultKeys(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	gs, err := r.store.ListEvalGraders(ctx, e.DatasetID)
	if err != nil {
		return nil, err
	}
	var list agentorcav1alpha1.AgentRunList
	if err := r.kube.List(ctx, &list, client.InNamespace(e.Namespace),
		client.MatchingLabels{tenancy.LabelEvalExperiment: tenancy.ExperimentLabel(e.ID), tenancy.LabelTenantID: e.TenantID}); err != nil {
		return nil, err
	}
	var wfList agentorcav1alpha1.AgentWorkflowList
	if err := r.kube.List(ctx, &wfList, client.InNamespace(e.Namespace),
		client.MatchingLabels{tenancy.LabelEvalExperiment: tenancy.ExperimentLabel(e.ID), tenancy.LabelTenantID: e.TenantID}); err != nil {
		return nil, err
	}
	st := &state{
		e: e, armBy: map[string]postgresql.EvalArm{}, armIndex: map[string]int{},
		cases: cases, caseBy: map[int64]postgresql.EvalCase{}, done: map[slot]string{},
		runs: map[slot][]*agentorcav1alpha1.AgentRun{}, workflows: map[slot][]*agentorcav1alpha1.AgentWorkflow{},
		graders: gs, spent: e.SpentUSD,
		judges: map[int64]judgeEntry{}, traces: map[slot]runTrace{}, deferred: map[slot]bool{},
	}
	for i, a := range e.Arms {
		st.armBy[a.Label] = a
		st.armIndex[a.Label] = i
	}
	for _, c := range cases {
		st.caseBy[c.ID] = c
	}
	for _, k := range keys {
		st.done[slot{k.CaseID, k.Arm, k.Repeat}] = k.Phase
	}
	for i := range list.Items {
		run := &list.Items[i]
		if s, ok := slotOf(run); ok {
			st.runs[s] = append(st.runs[s], run)
		}
	}
	for s := range st.runs {
		rs := st.runs[s]
		sort.Slice(rs, func(i, j int) bool { return attemptOf(rs[i]) < attemptOf(rs[j]) })
	}
	for i := range wfList.Items {
		wf := &wfList.Items[i]
		if s, ok := workflowSlotOf(wf); ok {
			st.workflows[s] = append(st.workflows[s], wf)
		}
	}
	for s := range st.workflows {
		ws := st.workflows[s]
		sort.Slice(ws, func(i, j int) bool { return workflowAttemptOf(ws[i]) < workflowAttemptOf(ws[j]) })
	}
	return st, nil
}

// latestWorkflow is the newest AgentWorkflow of a workflow-arm slot, nil when it has none.
func (st *state) latestWorkflow(s slot) *agentorcav1alpha1.AgentWorkflow {
	ws := st.workflows[s]
	if len(ws) == 0 {
		return nil
	}
	return ws[len(ws)-1]
}

// latest is the newest run of a slot, nil when it has none.
func (st *state) latest(s slot) *agentorcav1alpha1.AgentRun {
	rs := st.runs[s]
	if len(rs) == 0 {
		return nil
	}
	return rs[len(rs)-1]
}

// slots lists the work in the order it is started: by case, then repeat, then
// arm, so every arm gets the same case before the next case starts and an
// experiment that stops early still has paired data.
func (st *state) slots() []slot {
	out := make([]slot, 0, len(st.cases)*st.e.Repeats*len(st.e.Arms))
	for _, c := range st.cases {
		for rep := 0; rep < st.e.Repeats; rep++ {
			for _, a := range st.e.Arms {
				out = append(out, slot{c.ID, a.Label, rep})
			}
		}
	}
	return out
}

// advance is one step of a running experiment: record the runs that finished,
// start runs while there is room, and end the experiment when it is over.
func (r *Runner) advance(ctx context.Context, e postgresql.EvalExperiment, lim tenantLimits) error {
	if err := r.ensureArmObjects(ctx, e, lim.Name); err != nil {
		return r.failOrRetry(ctx, e, err)
	}
	st, err := r.observe(ctx, e)
	if err != nil {
		return err
	}
	st.lim = lim
	if err := r.openJudgeBudget(ctx, st); err != nil {
		return err
	}
	inflight, committed, err := r.ingest(ctx, st, false)
	if err != nil {
		return err
	}
	all := st.slots()
	remaining := 0
	for _, s := range all {
		if _, ok := st.done[s]; !ok {
			remaining++
		}
	}
	if remaining == 0 {
		return r.complete(ctx, st, "")
	}
	stopped, err := r.start(ctx, st, lim, all, inflight, committed)
	if err != nil {
		return err
	}
	// Synchronous decisionModel arms may have finished every remaining slot in start.
	remaining = 0
	for _, s := range all {
		if _, ok := st.done[s]; !ok {
			remaining++
		}
	}
	if remaining == 0 {
		return r.complete(ctx, st, stopped)
	}
	if stopped != "" && inflight == 0 {
		return r.complete(ctx, st, stopped)
	}
	return nil
}

func (r *Runner) failOrRetry(ctx context.Context, e postgresql.EvalExperiment, err error) error {
	if fatal, ok := err.(*experimentError); ok {
		r.cleanup(ctx, e)
		return r.finish(ctx, e, postgresql.ExperimentFailed, nil, fatal.Error())
	}
	return err
}

// ingest records the runs that are over. It returns how many are still in
// flight and the caps they hold. With cancelling, a run that is not over is
// recorded Cancelled and deleted.
func (r *Runner) ingest(ctx context.Context, st *state, cancelling bool) (inflight int, committed float64, err error) {
	st.finished = st.finishedSpend()
	defer func() { st.finished = 0 }()
	for _, s := range st.slots() {
		if _, ok := st.done[s]; ok {
			continue
		}
		arm := st.armBy[s.arm]
		if arm.EffectiveKind() == postgresql.EvalArmKindWorkflow {
			wf := st.latestWorkflow(s)
			if wf == nil {
				continue
			}
			switch {
			case !isWorkflowTerminal(wf) && cancelling:
				if err := r.recordWorkflow(ctx, st, arm, s, wf, phaseCancelled, "the experiment was cancelled"); err != nil {
					return 0, 0, err
				}
				if err := r.kube.Delete(ctx, wf); client.IgnoreNotFound(err) != nil {
					return 0, 0, err
				}
			case !isWorkflowTerminal(wf):
				inflight++
				committed += workflowCapOf(wf)
			default:
				phase, reason := workflowPhaseOf(wf)
				st.finished -= parseUSD(wf.Status.TotalSpendUSD)
				if err := r.recordWorkflow(ctx, st, arm, s, wf, phase, reason); err != nil {
					return 0, 0, err
				}
			}
			continue
		}
		if arm.EffectiveKind() == postgresql.EvalArmKindDecisionModel {
			continue
		}
		run := st.latest(s)
		if run == nil {
			continue
		}
		switch {
		case !isTerminal(run) && cancelling:
			if err := r.record(ctx, st, s, run, phaseCancelled, "the experiment was cancelled"); err != nil {
				return 0, 0, err
			}
			if err := r.kube.Delete(ctx, run); client.IgnoreNotFound(err) != nil {
				return 0, 0, err
			}
		case !isTerminal(run):
			inflight++
			committed += runCapOf(run)
		default:
			phase, reason := phaseOf(run)
			if phase == phaseSucceeded {
				wait, err := r.loadTrace(ctx, st, s, run, cancelling)
				if err != nil {
					return 0, 0, err
				}
				if wait {
					inflight++
					committed += runCapOf(run)
					continue
				}
			}
			if phase == phaseFailed && platformFailure(reason) {
				if cancelling || attemptOf(run) >= 1 {
					phase = phaseSkipped
					reason = "the platform could not run this case twice: " + reason
				} else {
					// A retry is made by start; this slot stays open.
					continue
				}
			}
			st.finished -= parseUSD(run.Status.SpendUSD)
			if err := r.record(ctx, st, s, run, phase, reason); err != nil {
				return 0, 0, err
			}
		}
	}
	return inflight, committed, nil
}

// openSlots counts the slots of all that have no result yet.
func (st *state) openSlots(all []slot) int {
	n := 0
	for _, s := range all {
		if _, ok := st.done[s]; !ok {
			n++
		}
	}
	return n
}

// finishedSpend sums what the runs and workflows that are over, and not recorded
// yet, spent.
func (st *state) finishedSpend() float64 {
	var sum float64
	for _, s := range st.slots() {
		if _, ok := st.done[s]; ok {
			continue
		}
		if st.armBy[s.arm].EffectiveKind() == postgresql.EvalArmKindWorkflow {
			if wf := st.latestWorkflow(s); wf != nil && isWorkflowTerminal(wf) {
				sum += parseUSD(wf.Status.TotalSpendUSD)
			}
			continue
		}
		if run := st.latest(s); run != nil && isTerminal(run) {
			sum += parseUSD(run.Status.SpendUSD)
		}
	}
	return sum
}

func runCapOf(run *agentorcav1alpha1.AgentRun) float64 {
	if run.Spec.Budget == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(run.Spec.Budget.MaxUSD, 64)
	return v
}

func parseUSD(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// phaseOf maps a finished run to a result phase and the reason it failed.
func phaseOf(run *agentorcav1alpha1.AgentRun) (phase, reason string) {
	switch run.Status.Phase {
	case agentorcav1alpha1.AgentRunPhaseSucceeded, agentorcav1alpha1.AgentRunPhaseHandedOff:
		return phaseSucceeded, ""
	}
	reason = run.Status.FailureReason
	l := strings.ToLower(reason)
	if strings.Contains(l, "deadline") || strings.Contains(l, "timed out") || strings.Contains(l, "timeout") {
		return phaseTimedOut, reason
	}
	return phaseFailed, reason
}

// platformMarkers are failure reasons that say the platform, not the agent,
// could not run the case: a pod that was not scheduled or was evicted, a router
// that could not be built, a sandbox that went away.
var platformMarkers = []string{
	"pod not found", "sandbox", "resolving ", "building router config", "owner ref",
	"evict", "unschedulable", "preempt", "init container", "lost before", "missing from the workflow",
}

// platformFailure reports whether a failure is the platform's. A failing agent
// is data and is not retried; a platform failure is retried once and then the
// case is skipped in every arm.
func platformFailure(reason string) bool {
	l := strings.ToLower(reason)
	for _, m := range platformMarkers {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

// record copies a finished (or cancelled) run into eval_results, with grades.
func (r *Runner) record(ctx context.Context, st *state, s slot, run *agentorcav1alpha1.AgentRun, phase, reason string) error {
	c := st.caseBy[s.caseID]
	res := postgresql.EvalResult{
		CaseID: &c.ID, Arm: s.arm, Repeat: s.repeat, Phase: phase, Error: reason, CreatedBy: runnerUser,
		RunNamespace: run.Namespace, RunName: run.Name,
		Output:  trimOutput(r.output(ctx, run)),
		CostUSD: parseUSD(run.Status.SpendUSD),
	}
	for _, cond := range run.Status.Conditions {
		if cond.Type == "CostCapture" && cond.Status == metav1.ConditionFalse {
			res.CostIncomplete = true
		}
	}
	if run.Status.StartTime != nil && run.Status.CompletionTime != nil {
		res.LatencyMs = max(run.Status.CompletionTime.Sub(run.Status.StartTime.Time).Milliseconds(), 0)
	}
	var grades []postgresql.EvalGrade
	if phase == phaseSucceeded {
		tr := st.traces[s]
		if tr.ToolCalls != nil {
			res.ToolCalls = tr.ToolCalls
		}
		st.unrecorded = res.CostUSD
		var o graders.Outcome
		grades, o = r.gradeRun(ctx, st, c, res, tr)
		setOutcome(&res, o)
		st.unrecorded = 0
	}
	recorded, err := r.store.RecordEvalRunResult(ctx, st.e.ID, res, grades)
	if err != nil {
		return err
	}
	st.done[s] = phase
	delete(st.deferred, s)
	if recorded {
		judgeCost := judgeCostOf(grades)
		st.spent += res.CostUSD + judgeCost
		if st.dailyLimited {
			st.dailyLeft -= judgeCost
		}
	}
	return nil
}

// loadTrace reads a finished run's trace into the state. It reports whether the
// run must wait for a later tick because its trace is not archived yet and a
// grader needs it; once the grace is over, or when cancelling, the run is graded
// without it.
func (r *Runner) loadTrace(ctx context.Context, st *state, s slot, run *agentorcav1alpha1.AgentRun, cancelling bool) (wait bool, err error) {
	if _, ok := st.traces[s]; ok {
		return false, nil
	}
	tr, err := r.traceOf(ctx, run)
	if err != nil {
		return false, err
	}
	if !tr.Known && needsTrace(st.graders) && !cancelling && !r.traceExpired(run) {
		st.deferred[s] = true
		return true, nil
	}
	st.traces[s] = tr
	return false, nil
}

// openJudgeBudget works out what the judge may spend today: what is left of the
// tenant's daily budget, once the tenant's runs and judge calls so far are taken
// off. It does nothing when the dataset has no llm grader or the tenant has no
// daily budget.
func (r *Runner) openJudgeBudget(ctx context.Context, st *state) error {
	if st.lim.DailyUSD <= 0 {
		return nil
	}
	judged := false
	for _, g := range st.graders {
		judged = judged || g.Kind == graders.KindLLM
	}
	if !judged {
		return nil
	}
	used, err := r.todaySpend(ctx, st.e.TenantID)
	if err != nil {
		return err
	}
	st.dailyLimited, st.dailyLeft = true, st.lim.DailyUSD-used
	return nil
}

// recordSkipped records a slot that never got a run.
func (r *Runner) recordSkipped(ctx context.Context, st *state, s slot, reason string) error {
	c := st.caseBy[s.caseID]
	_, err := r.store.RecordEvalRunResult(ctx, st.e.ID, postgresql.EvalResult{
		CaseID: &c.ID, Arm: s.arm, Repeat: s.repeat, Phase: phaseSkipped, Error: reason, CreatedBy: runnerUser,
	}, nil)
	if err == nil {
		st.done[s] = phaseSkipped
	}
	return err
}

// siblingSkipped reports whether another arm's run of the same case and repeat
// was skipped, which drops the pair from the comparison.
func (st *state) siblingSkipped(s slot) bool {
	for _, a := range st.e.Arms {
		if a.Label != s.arm && st.done[slot{s.caseID, a.Label, s.repeat}] == phaseSkipped {
			return true
		}
	}
	return false
}

// start creates runs while there is room. It returns why it stopped early
// ("budget", "daily-budget") when no run can be started however long it waits for
// the runs in flight, and "" otherwise.
func (r *Runner) start(ctx context.Context, st *state, lim tenantLimits, all []slot, inflight int, committed float64) (string, error) {
	e := st.e
	perExp, perTenant := runLimit(e.Concurrency, lim)
	tenantActive, err := r.activeTenantEvalRuns(ctx, e.TenantID)
	if err != nil {
		return "", err
	}
	dailyLeft := -1.0
	if lim.DailyUSD > 0 {
		used, err := r.todaySpend(ctx, e.TenantID)
		if err != nil {
			return "", err
		}
		dailyLeft = lim.DailyUSD - used
	}
	// The budget is shared among as many runs as may be in flight at once.
	shares := min(perExp, st.openSlots(all))
	for _, s := range all {
		if _, ok := st.done[s]; ok {
			continue
		}
		if st.deferred[s] {
			continue
		}
		arm := st.armBy[s.arm]
		kind := arm.EffectiveKind()
		wait, err := r.slotBusy(ctx, st, s, kind)
		if err != nil {
			return "", err
		}
		if wait {
			continue
		}
		if inflight >= perExp || tenantActive >= perTenant {
			return "", nil
		}
		remaining := e.BudgetUSD - st.spent
		if dailyLeft >= 0 && dailyLeft < remaining {
			return StoppedByDailyBudget, nil
		}
		c := runCap(e.RunBudgetUSD, e.BudgetUSD, st.spent, committed, inflight, shares)
		if c < minRunBudgetUSD {
			if remaining < minRunBudgetUSD {
				return StoppedByBudget, nil
			}
			return "", nil // the runs in flight hold the rest; wait for them
		}
		if r.cfg.Limiter != nil && lim.RateLimitRPM > 0 {
			if _, ok := r.cfg.Limiter.Allow(e.TenantID, lim.RateLimitRPM); !ok {
				return "", nil
			}
		}
		started, err := r.launch(ctx, st, lim, arm, s, c)
		if err != nil {
			return "", err
		}
		inflight++
		if started {
			tenantActive++
			committed += c
		}
	}
	return "", nil
}

// slotBusy reports whether a slot is not to be started now: its run is still
// going, or it was recorded skipped because its paired arm was skipped.
func (r *Runner) slotBusy(ctx context.Context, st *state, s slot, kind string) (bool, error) {
	skipPaired := func() (bool, error) {
		return true, r.recordSkipped(ctx, st, s, "the paired arm was skipped for this case")
	}
	switch kind {
	case postgresql.EvalArmKindWorkflow:
		wf := st.latestWorkflow(s)
		if wf != nil && !isWorkflowTerminal(wf) {
			return true, nil
		}
		if wf == nil && st.siblingSkipped(s) {
			return skipPaired()
		}
	case postgresql.EvalArmKindDecisionModel:
		if st.siblingSkipped(s) {
			return skipPaired()
		}
	default:
		run := st.latest(s)
		if run != nil && !isTerminal(run) {
			return true, nil
		}
		if run == nil && st.siblingSkipped(s) {
			return skipPaired()
		}
	}
	return false, nil
}

// launch starts one slot with a spend cap of capUSD. started is true when it
// left a run in flight (a decision-model slot is called and recorded at once).
func (r *Runner) launch(ctx context.Context, st *state, lim tenantLimits, arm postgresql.EvalArm, s slot, capUSD float64) (started bool, err error) {
	switch arm.EffectiveKind() {
	case postgresql.EvalArmKindWorkflow:
		attempt := 0
		if wf := st.latestWorkflow(s); wf != nil {
			attempt = workflowAttemptOf(wf) + 1
		}
		return true, r.createWorkflowRun(ctx, st, lim, arm, st.armIndex[s.arm], s, attempt, capUSD)
	case postgresql.EvalArmKindDecisionModel:
		// Counted toward the per-tick cap by the caller, so huge datasets yield between ticks.
		return false, r.runDecisionSlot(ctx, st, arm, s, capUSD)
	default:
		attempt := 0
		if run := st.latest(s); run != nil {
			attempt = attemptOf(run) + 1
		}
		return true, r.createRun(ctx, st, lim, s, attempt, capUSD)
	}
}

func (r *Runner) createRun(ctx context.Context, st *state, lim tenantLimits, s slot, attempt int, capUSD float64) error {
	e := st.e
	idx := 0
	for i, a := range e.Arms {
		if a.Label == s.arm {
			idx = i
		}
	}
	timeout := metav1.Duration{Duration: time.Duration(e.TimeoutSeconds) * time.Second}
	labels := objectLabels(e, lim.Name)
	labels[tenancy.LabelEvalArm] = s.arm
	labels[tenancy.LabelEvalCase] = strconv.FormatInt(s.caseID, 10)
	labels[tenancy.LabelEvalRepeat] = strconv.Itoa(s.repeat)
	labels[labelAttempt] = strconv.Itoa(attempt)
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: runNameOf(e.ID, idx, s.caseID, s.repeat, attempt), Namespace: e.Namespace, Labels: labels,
			Annotations: map[string]string{annotationCreatedBy: e.CreatedBy},
		},
		// No callbacks and no egress: nothing an evaluation does is published.
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: agentNameOf(e.ID, s.arm),
			Input:    st.caseBy[s.caseID].Input,
			Timeout:  &timeout,
			Budget: &agentorcav1alpha1.RunBudget{
				MaxUSD:     strconv.FormatFloat(capUSD, 'f', 6, 64),
				OnExceeded: agentorcav1alpha1.RunBudgetFail,
			},
		},
	}
	if err := r.kube.Create(ctx, run); err != nil && !k8serrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the run for %s: %w", s, err)
	}
	return nil
}

// ── ending ──────────────────────────────────────────────────────────────────

// Summary is eval_experiments.summary.
type Summary struct {
	// StoppedBy says why the experiment ended before every slot had a result.
	StoppedBy string `json:"stoppedBy,omitempty"`
	// Partial is true when the comparison covers only the cases every arm finished.
	Partial bool `json:"partial,omitempty"`
	// Results is the number of results; Skipped those that were skipped.
	Results  int     `json:"results"`
	Skipped  int     `json:"skipped"`
	SpentUSD float64 `json:"spentUsd"`
	// Comparison is the paired comparison of the arms against the first, absent
	// when there was nothing to compare.
	Comparison      *compare.Summary `json:"comparison,omitempty"`
	ComparisonError string           `json:"comparisonError,omitempty"`
	// Graders is how each grader's grades came out: counted, passed, not graded,
	// invalid judge replies, errors and results still waiting for a human. Results
	// pending review are left out of the comparison, never counted as passes.
	Graders []postgresql.EvalGraderStat `json:"graders,omitempty"`
	// JudgeSpentUSD is what the judge's grades cost, part of SpentUsd with the
	// judge's canary check.
	JudgeSpentUSD float64 `json:"judgeSpentUsd,omitempty"`
	// ReviewPending is the review items still waiting for a label.
	ReviewPending int `json:"reviewPending,omitempty"`
}

// stoppedByOf reads StoppedBy back from a stored summary.
func stoppedByOf(raw json.RawMessage) string {
	var s struct {
		StoppedBy string `json:"stoppedBy"`
	}
	_ = json.Unmarshal(raw, &s)
	return s.StoppedBy
}

func (r *Runner) summarise(ctx context.Context, e postgresql.EvalExperiment, spent float64, stoppedBy string) ([]byte, error) {
	rows, err := r.store.EvalSummaryRows(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	sum := Summary{StoppedBy: stoppedBy, Partial: stoppedBy != "", Results: len(rows), SpentUSD: spent}
	for _, row := range rows {
		if row.Phase == phaseSkipped {
			sum.Skipped++
		}
	}
	stats, err := r.store.EvalGraderStats(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	sum.Graders = stats
	for _, st := range stats {
		sum.JudgeSpentUSD += st.JudgeCostUSD
		sum.ReviewPending += st.Pending
	}
	if len(e.Arms) > 0 {
		cmp, err := compare.Summarize(rows, e.Arms[0].Label, compare.Options{Seed: uint64(e.ID)})
		if err != nil {
			sum.ComparisonError = err.Error()
		} else {
			sum.Comparison = &cmp
		}
	}
	return json.Marshal(sum)
}

// complete ends the experiment's runs: it grades the pairwise comparisons, opens
// the review stage when a human grader has anything to review, and ends the
// experiment as complete, with its summary, or leaves it awaiting review.
func (r *Runner) complete(ctx context.Context, st *state, stoppedBy string) error {
	if err := r.gradePairs(ctx, st); err != nil {
		return err
	}
	pending, err := r.store.PrepareEvalReview(ctx, st.e.ID)
	if err != nil {
		return err
	}
	sum, err := r.summarise(ctx, st.e, st.spent, stoppedBy)
	if err != nil {
		return err
	}
	r.cleanup(ctx, st.e)
	if pending > 0 {
		err := r.store.AwaitEvalReview(ctx, st.e.ID, sum)
		if errors.Is(err, postgresql.ErrExperimentFinished) {
			return nil
		}
		return err
	}
	return r.finish(ctx, st.e, postgresql.ExperimentComplete, sum, "")
}

// cancel stops an experiment: runs that finished are recorded, the rest are
// recorded as cancelled and deleted, and the experiment ends cancelled with a
// summary of the paired data it has.
func (r *Runner) cancel(ctx context.Context, e postgresql.EvalExperiment) error {
	st, err := r.observe(ctx, e)
	if err != nil {
		return err
	}
	if _, _, err := r.ingest(ctx, st, true); err != nil {
		return err
	}
	sum, err := r.summarise(ctx, e, st.spent, StoppedByCancel)
	if err != nil {
		return err
	}
	r.cleanup(ctx, e)
	return r.finish(ctx, e, postgresql.ExperimentCancelled, sum, "")
}

// output is a finished run's answer.
func (r *Runner) output(ctx context.Context, run *agentorcav1alpha1.AgentRun) string {
	if r.cfg.Outputs != nil {
		return r.cfg.Outputs(ctx, run)
	}
	return run.Status.Output
}
