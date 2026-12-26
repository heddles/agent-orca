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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/heddles/agent-orca/internal/runoutput"
	"github.com/heddles/agent-orca/internal/state"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/dispatch/providerdecider"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const workflowPollInterval = 10 * time.Second

// AgentWorkflowReconciler reconciles AgentWorkflow objects.
type AgentWorkflowReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// K8s reads the logs of container steps' pods. nil leaves their output empty.
	K8s kubernetes.Interface
	// StateStore holds the answers of runs (runoutput). nil reads status.output.
	StateStore state.Store
	// Approvals stores the decisions of approval steps (the PostgreSQL store);
	// nil makes approval steps fail with a clear reason.
	Approvals ApprovalStore
	// ApprovalNotifier tells approvers about a new approval step. Optional.
	ApprovalNotifier ApprovalNotifier
	// CompletionNotifier announces workflows that opted in with the
	// notify-on-completion annotation when they finish. Optional.
	CompletionNotifier TextNotifier
	// AllowedRegistries restricts container steps' images, like the webhook does
	// for agents and tools. Empty allows any.
	AllowedRegistries []string
	// Sandboxes runs workflow-owned OpenShell sandboxes. Nil makes spec.sandbox
	// fail with a clear reason; workflows without one keep their existing behavior.
	Sandboxes openshell.Gateway
	// SandboxPlacement chooses the nodes workflow sandbox pods run on.
	SandboxPlacement openshell.Placement
	// GitHubApp mints optional credential-bound tokens for repository checkouts.
	GitHubApp GitHubTokenMinter
	// ClusterDomain is the cluster DNS domain used by sandboxed agent routers.
	ClusterDomain string
	// DecisionProviders resolves protocol: decisions ModelProviders for decision steps.
	// nil defaults to providerdecider.KubeResolver{Reader: r.Client}.
	DecisionProviders providerdecider.Resolver
	// Boards manages auto-created workflow-kind collaboration boards. Nil when
	// Agent Boards are disabled on the operator.
	Boards WorkflowBoardStore
}

// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=agentworkflows,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=agentworkflows/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=agentworkflows/finalizers,verbs=update
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=agentruns,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=agentorca.agentorca.io,resources=sandboxclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get

func (r *AgentWorkflowReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) { //nolint:gocyclo

	logger := log.FromContext(ctx)

	var wf agentorcav1alpha1.AgentWorkflow
	if err := r.Get(ctx, req.NamespacedName, &wf); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A template is a definition: validated, never run (agentworkflow_template.go).
	if wf.Spec.Mode == agentorcav1alpha1.WorkflowModeTemplate {
		return r.reconcileTemplate(ctx, &wf)
	}

	// Gateway sandboxes and credential providers have no Kubernetes ownerRef, so
	// they need a finalizer even when the workflow already reached a terminal phase.
	if !wf.DeletionTimestamp.IsZero() {
		return r.handleWorkflowDeletion(ctx, &wf)
	}
	if wf.Spec.Sandbox != nil && !controllerutil.ContainsFinalizer(&wf, workflowSandboxFinalizer) {
		controllerutil.AddFinalizer(&wf, workflowSandboxFinalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, &wf)
	}

	// A request to retry failed steps comes first: it can revive a workflow that
	// already ended (agentworkflow_retry.go).
	if wf.Annotations[agentorcav1alpha1.RetryStepAnnotation] != "" {
		if r.applyStepRetries(ctx, &wf) {
			if err := r.Status().Update(ctx, &wf); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{Requeue: true}, r.clearRetryRequest(ctx, &wf)
	}

	// Step spend is read from the runs again, because a run's final cost can land
	// after the step copied it. For a workflow that has ended, that is the last
	// chance to show its real cost.
	if isWorkflowTerminal(wf.Status.Phase) && r.refreshWorkflowSpend(ctx, &wf) {
		return ctrl.Result{}, r.Status().Update(ctx, &wf)
	}

	// Terminal workflows need no further execution, but their approvals,
	// auto-created boards, and gateway-side sandboxes still need cleanup.
	if isWorkflowTerminal(wf.Status.Phase) {
		r.withdrawWorkflowApprovals(ctx, &wf)
		r.cleanupWorkflowBoard(ctx, &wf)
		r.notifyWorkflowCompletion(ctx, &wf)
		return r.cleanupWorkflowSandbox(ctx, &wf)
	}

	// A workflow created from a template gets its steps before it can start.
	if wf.Spec.FromTemplate != nil && len(wf.Spec.Steps) == 0 {
		return r.expandFromTemplate(ctx, &wf)
	}

	// A workflow that cannot run (duplicate steps, a missing dependency, a cycle)
	// fails now with the reason instead of waiting forever.
	if wf.Status.StartTime == nil {
		if failed, err := r.checkStructure(ctx, &wf); failed || err != nil {
			return ctrl.Result{}, err
		}
	}

	// Enforce workflow-level timeout.
	if wf.Spec.Timeout != nil && wf.Status.StartTime != nil {
		deadline := wf.Status.StartTime.Add(wf.Spec.Timeout.Duration)
		if time.Now().After(deadline) {
			r.failWorkflow(ctx, &wf, "workflow timeout exceeded")
			return ctrl.Result{}, r.Status().Update(ctx, &wf)
		}
	}

	// The shared checkout must be ready before any agent or container step starts.
	// Provisioning and checkout state are persisted by the same status update.
	ready, result, err := r.ensureWorkflowSandbox(ctx, &wf)
	if err != nil {
		return result, err
	}
	if !ready {
		return result, r.Status().Update(ctx, &wf)
	}

	// Ensure the workflow's collaboration board exists (when multiple agents
	// collaborate and pass bilateral board policy) before starting agent steps.
	if _, _, berr := r.ensureWorkflowBoard(ctx, &wf); berr != nil {
		logger.Error(berr, "ensuring workflow board; continuing without board attachment")
	}

	// Build a fast lookup: step name → current status entry.
	statusIndex := make(map[string]*agentorcav1alpha1.WorkflowStepStatus, len(wf.Status.Steps))
	for i := range wf.Status.Steps {
		statusIndex[wf.Status.Steps[i].Name] = &wf.Status.Steps[i]
	}

	// Ensure every spec step has a status entry (first reconcile).
	for _, step := range wf.Spec.Steps {
		if _, ok := statusIndex[step.Name]; !ok {
			wf.Status.Steps = append(wf.Status.Steps, agentorcav1alpha1.WorkflowStepStatus{
				Name:   step.Name,
				Phase:  agentorcav1alpha1.WorkflowStepPhasePending,
				Source: "static",
			})
		}
	}

	// Ensure every dynamic step has a status entry in DynamicStepStatuses.
	dynStatusIndex := make(map[string]*agentorcav1alpha1.WorkflowStepStatus, len(wf.Status.DynamicStepStatuses))
	for i := range wf.Status.DynamicStepStatuses {
		dynStatusIndex[wf.Status.DynamicStepStatuses[i].Name] = &wf.Status.DynamicStepStatuses[i]
	}
	for _, step := range wf.Status.DynamicSteps {
		if _, ok := dynStatusIndex[step.Name]; !ok {
			wf.Status.DynamicStepStatuses = append(wf.Status.DynamicStepStatuses, agentorcav1alpha1.WorkflowStepStatus{
				Name:   step.Name,
				Phase:  agentorcav1alpha1.WorkflowStepPhasePending,
				Source: "dynamic",
			})
		}
	}

	// Rebuild indices after potential slice growth to avoid dangling pointers.
	statusIndex = make(map[string]*agentorcav1alpha1.WorkflowStepStatus, len(wf.Status.Steps)+len(wf.Status.DynamicStepStatuses))
	for i := range wf.Status.Steps {
		statusIndex[wf.Status.Steps[i].Name] = &wf.Status.Steps[i]
	}
	for i := range wf.Status.DynamicStepStatuses {
		statusIndex[wf.Status.DynamicStepStatuses[i].Name] = &wf.Status.DynamicStepStatuses[i]
	}

	// Merge spec steps and dynamic steps into a unified list for scheduling.
	allSteps := make([]agentorcav1alpha1.WorkflowStep, 0, len(wf.Spec.Steps)+len(wf.Status.DynamicSteps))
	allSteps = append(allSteps, wf.Spec.Steps...)
	allSteps = append(allSteps, wf.Status.DynamicSteps...)

	r.refreshWorkflowSpend(ctx, &wf)
	anyRunning := false
	anyFailed := false
	requeueNow := false

	for i, step := range allSteps {
		_ = i // used only for pointer stability below
		ss := statusIndex[step.Name]

		switch ss.Phase {
		case agentorcav1alpha1.WorkflowStepPhaseSucceeded, agentorcav1alpha1.WorkflowStepPhaseSkipped:
			continue

		case agentorcav1alpha1.WorkflowStepPhaseFailed:
			anyFailed = true
			if wf.Spec.OnStepFailure != onStepFailureContinue {
				r.failWorkflow(ctx, &wf, fmt.Sprintf("step %q failed: %s", step.Name, ss.FailureReason))
				return ctrl.Result{}, r.Status().Update(ctx, &wf)
			}

		case agentorcav1alpha1.WorkflowStepPhaseRunning, agentorcav1alpha1.WorkflowStepPhaseWaitingForInput,
			agentorcav1alpha1.WorkflowStepPhaseWaitingForApproval:
			// Check the step's AgentRun, pod or approval. All mutations stay in-memory; no
			// Status().Update is called here so that the wf.Status.Steps slice is never
			// replaced mid-loop.
			result, err := r.checkStep(ctx, &wf, &allSteps[i], ss)
			if err != nil {
				return result, err
			}
			if result.RequeueAfter > 0 {
				// Step is still running or waiting. Carry on: the steps after it must still be
				// checked and started in this pass, or one slow step (an approval gate can wait
				// for hours) would stall every parallel branch behind it.
				anyRunning = true
				continue
			}
			// A loop gate that just succeeded either ends its loop or sends the body
			// back for another pass (agentworkflow_loop.go).
			if ss.Phase == agentorcav1alpha1.WorkflowStepPhaseSucceeded && step.Loop != nil {
				if advanceLoop(&wf, &allSteps[i], statusIndex) {
					anyRunning = true
					continue
				}
			}
			// Step has transitioned — handle the new phase.
			switch ss.Phase {
			case agentorcav1alpha1.WorkflowStepPhaseSucceeded:
				if overage := r.budgetExceeded(&wf); overage != "" {
					r.failWorkflow(ctx, &wf, overage)
					return ctrl.Result{}, r.Status().Update(ctx, &wf)
				}
			case agentorcav1alpha1.WorkflowStepPhaseFailed:
				anyFailed = true
				if wf.Spec.OnStepFailure != onStepFailureContinue {
					r.failWorkflow(ctx, &wf, fmt.Sprintf("step %q failed", step.Name))
					return ctrl.Result{}, r.Status().Update(ctx, &wf)
				}
			case agentorcav1alpha1.WorkflowStepPhaseRunning, agentorcav1alpha1.WorkflowStepPhaseWaitingForInput,
				agentorcav1alpha1.WorkflowStepPhaseWaitingForApproval:
				anyRunning = true
			}

		case agentorcav1alpha1.WorkflowStepPhasePending:
			// Check if the step is eligible to start.
			if !r.depsReady(step, statusIndex, wf.Spec.OnStepFailure) {
				continue
			}
			// Evaluate optional CEL condition.
			if step.Condition != "" {
				pass, err := evalCondition(step.Condition, statusIndex)
				if err != nil {
					logger.Error(err, "evaluating step condition", "step", step.Name)
				}
				if !pass {
					ss.Phase = agentorcav1alpha1.WorkflowStepPhaseSkipped
					continue
				}
			}
			// Start the step. AgentRun creation is a real API call; all in-memory state
			// mutations are deferred to the single Status().Update at the return site.
			if err := r.startStep(ctx, &wf, &allSteps[i], ss); err != nil {
				return ctrl.Result{}, err
			}
			// Decision steps (and immediate validation failures) finish synchronously.
			switch ss.Phase {
			case agentorcav1alpha1.WorkflowStepPhaseSucceeded:
				if step.Loop != nil && advanceLoop(&wf, &allSteps[i], statusIndex) {
					requeueNow = true
					continue
				}
				if overage := r.budgetExceeded(&wf); overage != "" {
					r.failWorkflow(ctx, &wf, overage)
					return ctrl.Result{}, r.Status().Update(ctx, &wf)
				}
				requeueNow = true
			case agentorcav1alpha1.WorkflowStepPhaseFailed:
				anyFailed = true
				if wf.Spec.OnStepFailure != onStepFailureContinue {
					r.failWorkflow(ctx, &wf, fmt.Sprintf("step %q failed: %s", step.Name, ss.FailureReason))
					return ctrl.Result{}, r.Status().Update(ctx, &wf)
				}
				requeueNow = true
			case agentorcav1alpha1.WorkflowStepPhaseSkipped:
				requeueNow = true
			default:
				anyRunning = true
			}
		}
	}

	// Check overall terminal state (both static and dynamic steps).
	allDone := true
	allStatuses := append(wf.Status.Steps, wf.Status.DynamicStepStatuses...)
	for _, ss := range allStatuses {
		if ss.Phase == agentorcav1alpha1.WorkflowStepPhasePending ||
			ss.Phase == agentorcav1alpha1.WorkflowStepPhaseRunning ||
			ss.Phase == agentorcav1alpha1.WorkflowStepPhaseWaitingForInput ||
			ss.Phase == agentorcav1alpha1.WorkflowStepPhaseWaitingForApproval {
			allDone = false
			break
		}
	}

	if allDone && !anyFailed {
		now := metav1.Now()
		wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseSucceeded
		wf.Status.CompletionTime = &now
		wf.Status.TotalSpendUSD = r.sumSpend(allStatuses)
		return ctrl.Result{}, r.Status().Update(ctx, &wf)
	}

	if requeueNow {
		return ctrl.Result{Requeue: true}, r.Status().Update(ctx, &wf)
	}
	if anyRunning {
		return ctrl.Result{RequeueAfter: workflowPollInterval}, r.Status().Update(ctx, &wf)
	}
	return ctrl.Result{}, r.Status().Update(ctx, &wf)
}

// startStep creates an AgentRun for the given step and marks it Running in-memory.
// The caller is responsible for persisting via Status().Update.
func (r *AgentWorkflowReconciler) startStep(
	ctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	step *agentorcav1alpha1.WorkflowStep,
	ss *agentorcav1alpha1.WorkflowStepStatus,
) error {
	switch stepType(step) {
	case agentorcav1alpha1.WorkflowStepTypeContainer:
		if wf.Spec.Sandbox != nil {
			return r.startSandboxContainerStep(ctx, wf, step, ss)
		}
		return r.startContainerStep(ctx, wf, step, ss)
	case agentorcav1alpha1.WorkflowStepTypeApproval:
		return r.startApprovalStep(ctx, wf, step, ss)
	case agentorcav1alpha1.WorkflowStepTypeDecision:
		return r.startDecisionStep(ctx, wf, step, ss)
	}
	if wf.Spec.Sandbox != nil && step.Sandbox == agentorcav1alpha1.WorkflowStepSandboxFresh {
		return r.startFreshSandboxAgentStep(ctx, wf, step, ss)
	}
	return r.startAgentStep(ctx, wf, step, ss)
}

// startAgentStep creates an AgentRun. With a workflow sandbox, the run uses the
// selected existing checkout and the AgentRun controller launches the agent as
// a job; without one, its behavior is unchanged.
func (r *AgentWorkflowReconciler) startAgentStep(
	ctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	step *agentorcav1alpha1.WorkflowStep,
	ss *agentorcav1alpha1.WorkflowStepStatus,
) error {
	// Resolve template variables in the input (from both static and dynamic step outputs).
	allStatuses := append(wf.Status.Steps, wf.Status.DynamicStepStatuses...)
	input := resolveTemplates(step.Input, allStatuses)

	// Determine timeout: step-level overrides workflow-level.
	var timeout *metav1.Duration
	if step.Timeout != nil {
		timeout = step.Timeout
	} else if wf.Spec.Timeout != nil {
		// Pass remaining workflow time as the step timeout.
		remaining := wf.Spec.Timeout.Duration
		if wf.Status.StartTime != nil {
			remaining = time.Until(wf.Status.StartTime.Add(wf.Spec.Timeout.Duration))
		}
		if remaining > 0 {
			timeout = &metav1.Duration{Duration: remaining}
		}
	}

	if denied, err := tenancy.EnforceRefs(ctx, r.Client, wf); err != nil {
		return err
	} else if denied != "" {
		finishStep(wf, ss, false, "", denied)
		return nil
	}

	runName := workflowAgentRunName(wf, step, ss.NameGeneration())
	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runName,
			Namespace: wf.Namespace,
			Labels: map[string]string{
				"agentorca.io/workflow":      wf.Name,
				"agentorca.io/workflow-step": step.Name,
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef: step.AgentRef,
			Input:    input,
			Timeout:  timeout,
		},
	}
	if wf.Spec.Sandbox != nil {
		if _, err := r.workflowAgent(ctx, wf, step, step.AgentRef); err != nil {
			if errors.Is(err, errWorkflowAgentUnusable) {
				finishStep(wf, ss, false, "", err.Error())
				return nil
			}
			return err
		}

		if step.Sandbox != agentorcav1alpha1.WorkflowStepSandboxFresh && !workflowAgentPolicyIncluded(wf, step) {
			finishStep(wf, ss, false, "", fmt.Sprintf("Agent %q was not included in the shared policy; add it to adaptivePolicy.allowedAgentRefs", step.AgentRef))
			return nil
		}
		sandbox := wf.Status.Sandbox
		fresh := step.Sandbox == agentorcav1alpha1.WorkflowStepSandboxFresh
		if fresh {
			sandbox = ss.Sandbox
		}
		run.Spec.WorkflowSandbox = &agentorcav1alpha1.WorkflowSandboxRef{Name: sandbox.Name, ID: sandbox.ID, Fresh: fresh, ProviderOwner: runName}
		// Workflow step reruns are W5. An AgentRun must not independently rerun
		// a job in a shared worktree after a failure.
		run.Spec.RestartPolicy = &agentorcav1alpha1.AgentRunRestartPolicy{MaxRetries: 0}
		ss.JobID = workflowStepJobID(wf, step, ss.NameGeneration())
	}

	if boardID := wf.Annotations[workflowBoardIDAnnotation]; boardID != "" && r.Boards != nil {
		if tc, terr := r.workflowTenantForNamespace(ctx, wf.Namespace); terr == nil && tc != nil {
			tctx := postgresql.WithTenant(ctx, tenancy.TenantIDOf(tc))
			if members, merr := r.Boards.ListBoardMembers(tctx, boardID); merr == nil {
				for _, m := range members {
					if m.Namespace == wf.Namespace && m.AgentName == step.AgentRef {
						run.Labels[boards.LabelBoardID] = boardID
						run.Spec.Board = &agentorcav1alpha1.AgentRunBoardRef{BoardID: boardID}
						break
					}
				}
			}
		}
	}

	// Set the workflow as owner so kubectl delete agentworkflow cascades.
	if err := tenancy.SetControllerReference(wf, run, r.Scheme); err != nil {
		return fmt.Errorf("setting owner reference on step AgentRun: %w", err)
	}

	if err := r.Create(ctx, run); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating AgentRun for step %q: %w", step.Name, err)
	}

	now := metav1.Now()
	ss.Phase = agentorcav1alpha1.WorkflowStepPhaseRunning
	ss.AgentRunRef = runName
	ss.StartTime = &now

	// Set workflow phase to Running and record StartTime on first step launch.
	if wf.Status.Phase != agentorcav1alpha1.AgentWorkflowPhaseRunning {
		wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseRunning
		wf.Status.StartTime = &now
	}

	return nil
}

// checkStep advances a running or waiting step according to its type.
func (r *AgentWorkflowReconciler) checkStep(
	ctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	step *agentorcav1alpha1.WorkflowStep,
	ss *agentorcav1alpha1.WorkflowStepStatus,
) (ctrl.Result, error) {
	switch stepType(step) {
	case agentorcav1alpha1.WorkflowStepTypeContainer:
		if wf.Spec.Sandbox != nil {
			return r.checkSandboxContainerStep(ctx, wf, step, ss)
		}
		return r.checkContainerStep(ctx, wf, ss)
	case agentorcav1alpha1.WorkflowStepTypeApproval:
		return r.checkApprovalStep(ctx, wf, step, ss)
	}
	if wf.Spec.Sandbox != nil {
		return r.checkSandboxAgentStep(ctx, wf, step, ss)
	}
	return r.checkStepRun(ctx, wf, step, ss)
}

// checkStepRun polls the underlying AgentRun and advances step state in-memory on terminal.
// It does not call Status().Update — the caller is responsible for persisting.
func (r *AgentWorkflowReconciler) checkStepRun(
	ctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	step *agentorcav1alpha1.WorkflowStep, //nolint:unparam

	ss *agentorcav1alpha1.WorkflowStepStatus,
) (ctrl.Result, error) {
	if ss.AgentRunRef == "" {
		return ctrl.Result{RequeueAfter: workflowPollInterval}, nil
	}

	var run agentorcav1alpha1.AgentRun
	if err := r.Get(ctx, client.ObjectKey{Name: ss.AgentRunRef, Namespace: wf.Namespace}, &run); err != nil {
		if apierrors.IsNotFound(err) {
			// AgentRun was deleted externally; treat as failure.
			now := metav1.Now()
			ss.Phase = agentorcav1alpha1.WorkflowStepPhaseFailed
			ss.CompletionTime = &now
			ss.FailureReason = "AgentRun was deleted"
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	switch run.Status.Phase {
	case agentorcav1alpha1.AgentRunPhaseSucceeded:
		now := metav1.Now()
		ss.Phase = agentorcav1alpha1.WorkflowStepPhaseSucceeded
		ss.CompletionTime = &now
		// A step output is carried in the workflow status, so it stays bounded.
		ss.Output = runoutput.ClipTo(r.runOutput(ctx, &run), runoutput.StatusMaxBytes)
		ss.SpendUSD = run.Status.SpendUSD
		return ctrl.Result{}, nil

	case agentorcav1alpha1.AgentRunPhaseFailed:
		now := metav1.Now()
		failureReason := run.Status.FailureReason
		if failureReason == "" {
			failureReason = run.Status.RawOutput
		}
		if failureReason == "" {
			failureReason = fmt.Sprintf("AgentRun %s failed", ss.AgentRunRef)
		}
		ss.CompletionTime = &now
		if wf.Spec.OnStepFailure == onStepFailureContinue {
			// Mark as Skipped so dependents can still be evaluated.
			ss.Phase = agentorcav1alpha1.WorkflowStepPhaseSkipped
			ss.FailureReason = failureReason
			return ctrl.Result{}, nil
		}
		ss.Phase = agentorcav1alpha1.WorkflowStepPhaseFailed
		ss.FailureReason = failureReason
		return ctrl.Result{}, nil

	case agentorcav1alpha1.AgentRunPhaseWaitingForInput:
		// If the human answered and a continuation run was created, follow it.
		if run.Status.ContinuationRunRef != "" {
			ss.AgentRunRef = run.Status.ContinuationRunRef
			if wf.Spec.Sandbox != nil {
				ss.JobID = openshell.WorkflowJobName(wf.Namespace, ss.AgentRunRef)
			}
			ss.Phase = agentorcav1alpha1.WorkflowStepPhaseRunning
			return ctrl.Result{Requeue: true}, nil
		}
		ss.Phase = agentorcav1alpha1.WorkflowStepPhaseWaitingForInput
		return ctrl.Result{RequeueAfter: workflowPollInterval}, nil
	}

	// Still running — poll again.
	return ctrl.Result{RequeueAfter: workflowPollInterval}, nil
}

// depsReady returns true when all DependsOn steps are in a terminal-eligible state.
func (r *AgentWorkflowReconciler) depsReady(
	step agentorcav1alpha1.WorkflowStep,
	index map[string]*agentorcav1alpha1.WorkflowStepStatus,
	onFailure string,
) bool {
	for _, dep := range step.DependsOn {
		s, ok := index[dep]
		if !ok {
			return false
		}
		if s.Phase == agentorcav1alpha1.WorkflowStepPhaseSucceeded {
			continue
		}
		if s.Phase == agentorcav1alpha1.WorkflowStepPhaseSkipped && onFailure == onStepFailureContinue {
			continue
		}
		return false
	}
	return true
}

// failWorkflow marks the workflow as Failed in-memory.
// The caller is responsible for persisting via Status().Update.
func (r *AgentWorkflowReconciler) failWorkflow(ctx context.Context, wf *agentorcav1alpha1.AgentWorkflow, reason string) {
	log.FromContext(ctx).Info("workflow failed", "reason", reason)
	now := metav1.Now()
	wf.Status.Phase = agentorcav1alpha1.AgentWorkflowPhaseFailed
	wf.Status.CompletionTime = &now
	wf.Status.TotalSpendUSD = r.sumSpend(wf.Status.Steps)
}

// budgetExceeded returns a non-empty reason string if the workflow-level budget is exceeded.
func (r *AgentWorkflowReconciler) budgetExceeded(wf *agentorcav1alpha1.AgentWorkflow) string {
	if wf.Spec.BudgetCap == nil || wf.Spec.BudgetCap.Total == "" {
		return ""
	}
	cap := parseFloatSafe(wf.Spec.BudgetCap.Total)
	if cap <= 0 {
		return ""
	}
	spent := 0.0
	for _, ss := range wf.Status.Steps {
		spent += parseFloatSafe(ss.SpendUSD) + parseFloatSafe(ss.PriorSpendUSD)
	}
	if spent >= cap {
		return fmt.Sprintf("workflow budget cap %.4f USD exceeded (spent %.4f USD)", cap, spent)
	}
	return ""
}

// sumSpend returns the total spend across all steps as a formatted string.
func (r *AgentWorkflowReconciler) sumSpend(steps []agentorcav1alpha1.WorkflowStepStatus) string {
	total := 0.0
	for _, ss := range steps {
		total += parseFloatSafe(ss.SpendUSD) + parseFloatSafe(ss.PriorSpendUSD)
	}
	if total == 0 {
		return ""
	}
	return fmt.Sprintf("%.6f", total)
}

// resolveTemplates replaces {{steps.<name>.output}} placeholders in input.
func resolveTemplates(input string, steps []agentorcav1alpha1.WorkflowStepStatus) string {
	for _, ss := range steps {
		placeholder := fmt.Sprintf("{{steps.%s.output}}", ss.Name)
		input = strings.ReplaceAll(input, placeholder, ss.Output)
	}
	return input
}

// evalCondition evaluates a simple CEL-like condition string.
// Currently supports expressions of the form: steps["<name>"].phase == "<value>"
// A full CEL library can be wired in without changing the call sites.
func evalCondition(condition string, index map[string]*agentorcav1alpha1.WorkflowStepStatus) (bool, error) {
	// Simple built-in evaluator: steps["<name>"].phase == "<phase>"
	// Format: steps["gather"].phase == "Succeeded"
	cond := strings.TrimSpace(condition)
	if strings.Contains(cond, "==") {
		parts := strings.SplitN(cond, "==", 2)
		lhs := strings.TrimSpace(parts[0])
		rhs := strings.Trim(strings.TrimSpace(parts[1]), `"'`)

		if strings.HasPrefix(lhs, `steps["`) && strings.HasSuffix(lhs, `"].phase`) {
			stepName := strings.TrimSuffix(strings.TrimPrefix(lhs, `steps["`), `"].phase`)
			if ss, ok := index[stepName]; ok {
				return string(ss.Phase) == rhs, nil
			}
			return false, nil
		}
		if strings.HasPrefix(lhs, `steps["`) && strings.HasSuffix(lhs, `"].output`) {
			stepName := strings.TrimSuffix(strings.TrimPrefix(lhs, `steps["`), `"].output`)
			if ss, ok := index[stepName]; ok {
				return ss.Output == rhs, nil
			}
			return false, nil
		}
	}
	return true, fmt.Errorf("unsupported condition expression: %q (only steps[\"name\"].phase == \"value\" is supported)", condition)
}

const (
	// notifyOnCompletionAnnotation opts a workflow in to a message when it ends.
	notifyOnCompletionAnnotation = "agentorca.io/notify-on-completion"
	// completionNotifiedAnnotation records that the message went out.
	completionNotifiedAnnotation = "agentorca.io/completion-notified"
	annotationTrue               = "true"
)

// notifyWorkflowCompletion sends one message for a finished workflow that asked
// for it. A failed send is retried on the next reconcile; the annotation is
// written only after delivery.
func (r *AgentWorkflowReconciler) notifyWorkflowCompletion(ctx context.Context, wf *agentorcav1alpha1.AgentWorkflow) {
	if r.CompletionNotifier == nil || wf.Annotations[notifyOnCompletionAnnotation] != annotationTrue || wf.Annotations[completionNotifiedAnnotation] != "" {
		return
	}
	logger := log.FromContext(ctx)
	tenantID, _ := tenancy.TenantOf(wf)
	if err := r.CompletionNotifier.NotifyText(ctx, tenantID, wf.Namespace, workflowCompletionMessage(wf)); err != nil {
		logger.Error(err, "notifying workflow completion")
		return
	}
	patch := client.MergeFrom(wf.DeepCopy())
	if wf.Annotations == nil {
		wf.Annotations = map[string]string{}
	}
	wf.Annotations[completionNotifiedAnnotation] = time.Now().UTC().Format(time.RFC3339)
	if err := r.Patch(ctx, wf, patch); err != nil {
		logger.Error(err, "recording workflow completion notice")
	}
}

// workflowCompletionMessage names the outcome and, for a success, the last
// step's output (the factory's last step reports the pull request). Known
// process-wide secrets are masked before truncation so a cut secret cannot slip
// through.
func workflowCompletionMessage(wf *agentorcav1alpha1.AgentWorkflow) string {
	var b strings.Builder
	if wf.Status.Phase == agentorcav1alpha1.AgentWorkflowPhaseSucceeded {
		fmt.Fprintf(&b, ":white_check_mark: Workflow %s/%s finished", wf.Namespace, wf.Name)
	} else {
		fmt.Fprintf(&b, ":x: Workflow %s/%s %s", wf.Namespace, wf.Name, strings.ToLower(string(wf.Status.Phase)))
	}
	if wf.Status.TotalSpendUSD != "" {
		fmt.Fprintf(&b, " (spend $%s)", wf.Status.TotalSpendUSD)
	}
	b.WriteString(".")
	for _, ss := range wf.Status.Steps {
		if ss.Phase == agentorcav1alpha1.WorkflowStepPhaseFailed {
			fmt.Fprintf(&b, " Step %s failed: %s", ss.Name, truncateRunes(redact.String(ss.FailureReason), 300))
			return b.String()
		}
	}
	if n := len(wf.Spec.Steps); n > 0 {
		for _, ss := range wf.Status.Steps {
			if ss.Name == wf.Spec.Steps[n-1].Name && ss.Output != "" {
				fmt.Fprintf(&b, "\n%s", truncateRunes(redact.String(ss.Output), 600))
			}
		}
	}
	return b.String()
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func isWorkflowTerminal(phase agentorcav1alpha1.AgentWorkflowPhase) bool {
	return phase == agentorcav1alpha1.AgentWorkflowPhaseSucceeded ||
		phase == agentorcav1alpha1.AgentWorkflowPhaseFailed ||
		phase == agentorcav1alpha1.AgentWorkflowPhaseCancelled
}

func parseFloatSafe(s string) float64 {
	if s == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// SetupWithManager registers the controller with the Manager.
func (r *AgentWorkflowReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentorcav1alpha1.AgentWorkflow{}).
		Owns(&agentorcav1alpha1.AgentRun{}).
		Owns(&corev1.Pod{}).
		Named("agentworkflow").
		Complete(r)
}

// runOutput is a step run's answer, kept in the state store, not in its status.
func (r *AgentWorkflowReconciler) runOutput(ctx context.Context, run *agentorcav1alpha1.AgentRun) string {
	if r.StateStore == nil {
		return run.Status.Output
	}
	return runoutput.Of(ctx, state.ForTenantIfEnabled(r.StateStore, run.Labels[tenancy.LabelTenantID]), run)
}
