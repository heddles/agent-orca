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

package boards

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boardcrypto"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/openshell"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/router"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// Labels stamped on board-woken AgentRuns and warm pods.
const (
	LabelBoardID     = "agentorca.io/board"
	LabelBoardWake   = "agentorca.io/board-wake"
	LabelRunSource   = "agentorca.io/source"
	SourceBoardWake  = "board-wake"
	defaultIdleTTL   = 900 * time.Second
	warmClaimTimeout = 10 * time.Second
	dispatchTimeout  = 30 * time.Second
	maxAsyncWorkers  = 16
)

const (
	labelWarmPool     = "agentorca.io/warm-pool"
	labelWarmStatus   = "agentorca.io/warm-status"
	labelWarmRequests = "agentorca.io/warm-requests"
	warmStatusIdle    = "idle"
	warmStatusClaimed = "claimed"
)

// MessageEvent is emitted after a board message is stored so WakeDispatcher can
// evaluate wake-on-message rules for each addressed recipient.
type MessageEvent struct {
	TenantID   string
	BoardID    string
	Seq        int64
	MsgID      string
	Sender     string   // "<ns>/<agent>" (or human identity when SenderType == "human")
	SenderType string   // "" / "agent" or "human"
	To         []string // agent recipients other than the sender, "<ns>/<name>"
	Wake       bool     // the sender asked to wake To (default true when To is non-empty)
	IsNarrowed bool
}

// WakeStore is the slice of *postgresql.Store the wake engine and workflow
// auto-board lifecycle use.
type WakeStore interface {
	CreateBoard(ctx context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error)
	GetBoard(ctx context.Context, boardID string) (*postgresql.Board, error)
	ListBoards(ctx context.Context, f postgresql.BoardFilter) ([]postgresql.Board, error)
	AddBoardMember(ctx context.Context, boardID string, m postgresql.BoardMember) error
	ListBoardMembers(ctx context.Context, boardID string) ([]postgresql.BoardMember, error)
	SetBoardStatus(ctx context.Context, boardID, status string) error
	UpdateMemberState(ctx context.Context, boardID, namespace, agent, sandboxName, lastRunID, harnessSession string, lastReadSeq int64) error
	AddBoardSpend(ctx context.Context, boardID string, deltaUSD float64) error
	ReserveWake(ctx context.Context, r postgresql.WakeRequest) (*postgresql.BoardWake, error)
	AttachWakeRun(ctx context.Context, wakeID, runID string) error
	CompleteWake(ctx context.Context, wakeID, status, reason string) error
	MissedWake(ctx context.Context, wakeID string) (*postgresql.MissedWake, error)
	ListBoardWakes(ctx context.Context, boardID string, limit int) ([]postgresql.BoardWake, error)
}

var _ WakeStore = (*postgresql.Store)(nil)

// WakePath records which execution path launched a wake.
type WakePath string

const (
	WakePathNone     WakePath = ""
	WakePathWarmPod  WakePath = "warm_pod"
	WakePathSandbox  WakePath = "sandbox"
	WakePathAgentRun WakePath = "agent_run"
)

// WakeOutcome reports what the dispatcher decided for one target agent.
type WakeOutcome struct {
	Target  string
	WakeID  string
	RunID   string
	Path    WakePath
	Status  string // postgresql.WakeRunning / WakeCoalesced / WakeBlocked / WakeFailed
	Reason  string
	Skipped bool
}

// RunCompletion carries terminal wake-run state back from AgentRunReconciler or
// the internal API execution-run completion path so wakes release their
// single-flight slot, continuity state updates, spend accrues without double
// counting, and idle sandboxes enter IdleReclaimer tracking.
type RunCompletion struct {
	TenantID         string
	BoardID          string
	WakeID           string
	Namespace        string
	AgentName        string
	RunID            string
	Succeeded        bool
	FailureReason    string
	SpendDeltaUSD    float64
	HarnessSessionID string
	SandboxName      string
	LastReadSeq      int64
}

type execWakeMeta struct {
	tenantID   string
	boardID    string
	wakeID     string
	namespace  string
	agentName  string
	priorRunID string
}

// WakeDispatcher implements wake-on-message orchestration, active board
// membership authorization, persistent sandbox idle-TTL tracking, and
// board_close cleanup.
type WakeDispatcher struct {
	Store          WakeStore
	Client         client.Client
	ExecStore      execution.ExecutionStore
	Sandboxes      openshell.Gateway
	IdleReclaimer  *compute.IdleReclaimer
	SandboxBackend compute.ComputeBackend
	HTTPClient     *http.Client

	// Async runs MessagePosted in a bounded background goroutine so :8082 does
	// not block on Kubernetes or warm-pod I/O. Leave false in unit tests for
	// deterministic synchronous execution.
	Async bool

	// NewWakeID and NewRunName may be overridden by tests for deterministic IDs.
	NewWakeID  func() string
	NewRunName func(boardID, agentName, wakeID string) string

	semOnce sync.Once
	sem     chan struct{}

	mu        sync.Mutex
	execWakes map[string]execWakeMeta // runID -> metadata for Path A ExecutionStore runs
}

func (d *WakeDispatcher) sandboxBackend() compute.ComputeBackend {
	if d.SandboxBackend != nil {
		return d.SandboxBackend
	}
	if d.Sandboxes == nil {
		return nil
	}
	return &BoardSandboxBackend{Gateway: d.Sandboxes, Client: d.Client}
}

func (d *WakeDispatcher) httpClient() *http.Client {
	if d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: warmClaimTimeout}
}

func (d *WakeDispatcher) wakeID() string {
	if d.NewWakeID != nil {
		return d.NewWakeID()
	}
	return "wk-" + uuid.NewString()
}

func (d *WakeDispatcher) runName(boardID, agentName, wakeID string) string {
	if d.NewRunName != nil {
		return d.NewRunName(boardID, agentName, wakeID)
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s", boardID, agentName, wakeID))
	safeAgent := sanitizeDNSLabel(agentName, 24)
	if safeAgent == "" {
		safeAgent = "agent"
	}
	return fmt.Sprintf("bw-%s-%s", safeAgent, hex.EncodeToString(sum[:])[:12])
}

// MessagePosted satisfies apiserver.BoardWakeHook.
func (d *WakeDispatcher) MessagePosted(ctx context.Context, ev MessageEvent) {
	if d == nil || d.Store == nil || !ev.Wake || len(ev.To) == 0 {
		return
	}
	if !d.Async {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatchTimeout)
		defer cancel()
		if _, err := d.Dispatch(bgCtx, ev); err != nil {
			slog.Warn("board wake dispatch failed", "board", ev.BoardID, "msg", ev.MsgID, "err", err)
		}
		return
	}
	d.semOnce.Do(func() { d.sem = make(chan struct{}, maxAsyncWorkers) })
	bgCtx := context.WithoutCancel(ctx)
	go func() {
		d.sem <- struct{}{}
		defer func() { <-d.sem }()
		runCtx, cancel := context.WithTimeout(bgCtx, dispatchTimeout)
		defer cancel()
		if _, err := d.Dispatch(runCtx, ev); err != nil {
			slog.Warn("board wake dispatch failed", "board", ev.BoardID, "msg", ev.MsgID, "err", err)
		}
	}()
}

// Dispatch evaluates wake-on-message rules for ev.To and launches each eligible
// target through Path A (warm pod), Path B (persistent idle OpenShell sandbox),
// or Path C (one-shot AgentRun CRD).
func (d *WakeDispatcher) Dispatch(ctx context.Context, ev MessageEvent) ([]WakeOutcome, error) {
	if d == nil || d.Store == nil {
		return nil, errors.New("boards: wake dispatcher is not configured")
	}
	if !ev.Wake || len(ev.To) == 0 {
		return nil, nil
	}

	tctx := ctx
	if ev.TenantID != "" {
		tctx = postgresql.WithTenant(ctx, ev.TenantID)
	}
	board, err := d.Store.GetBoard(tctx, ev.BoardID)
	if err != nil {
		return nil, fmt.Errorf("loading board %s: %w", ev.BoardID, err)
	}
	if ev.TenantID == "" {
		ev.TenantID = board.TenantID
		tctx = postgresql.WithTenant(ctx, board.TenantID)
	}

	// Suppress all wakes when the board is paused or closed; do not allocate
	// wakes or launch runs.
	if board.Status != postgresql.BoardOpen {
		outcomes := make([]WakeOutcome, 0, len(ev.To))
		seen := make(map[string]bool, len(ev.To))
		for _, target := range ev.To {
			target = strings.TrimSpace(target)
			if target == "" || seen[target] {
				continue
			}
			seen[target] = true
			outcomes = append(outcomes, WakeOutcome{
				Target: target,
				Status: postgresql.WakeBlocked,
				Reason: "board is " + board.Status,
			})
		}
		return outcomes, nil
	}

	members, err := d.Store.ListBoardMembers(tctx, ev.BoardID)
	if err != nil {
		return nil, fmt.Errorf("listing members of board %s: %w", ev.BoardID, err)
	}
	memberMap := make(map[string]postgresql.BoardMember, len(members))
	for _, m := range members {
		memberMap[m.Namespace+"/"+m.AgentName] = m
	}

	scope, err := d.tenantScope(ctx, board.TenantID, board.Namespace)
	if err != nil {
		return nil, fmt.Errorf("resolving tenant scope for %s: %w", board.TenantID, err)
	}

	isHuman := ev.SenderType == boardcrypto.SenderHuman
	var senderPeer Peer
	if !isHuman {
		var ok bool
		senderPeer, ok, err = d.loadPeer(ctx, board.Namespace, ev.Sender)
		if err != nil {
			return nil, fmt.Errorf("loading sender agent %s: %w", ev.Sender, err)
		}
		if !ok {
			return nil, fmt.Errorf("sender agent %s not found", ev.Sender)
		}
	}

	outcomes := make([]WakeOutcome, 0, len(ev.To))
	seen := make(map[string]bool, len(ev.To))
	for _, rawTarget := range ev.To {
		targetRef := strings.TrimSpace(rawTarget)
		if targetRef == "" {
			continue
		}
		targetNS, targetName := splitPeerRef(board.Namespace, targetRef)
		targetID := targetNS + "/" + targetName
		if seen[targetID] {
			continue
		}
		seen[targetID] = true

		// Self-wake exclusion: an agent is never woken by its own message.
		if !isHuman && targetID == senderPeer.ID() {
			outcomes = append(outcomes, WakeOutcome{
				Target:  targetID,
				Status:  postgresql.WakeBlocked,
				Reason:  "an agent is never woken by its own message",
				Skipped: true,
			})
			continue
		}

		agent, err := d.loadAgent(ctx, targetNS, targetName)
		if err != nil {
			outcomes = append(outcomes, WakeOutcome{
				Target: targetID,
				Status: postgresql.WakeBlocked,
				Reason: fmt.Sprintf("agent %s unavailable: %v", targetID, err),
			})
			continue
		}
		targetPeer := Peer{Namespace: targetNS, Name: targetName, Boards: agent.Spec.Boards}

		var dec Decision
		if isHuman {
			dec = canHumanWake(scope, targetPeer)
		} else {
			dec = CanWake(scope, senderPeer, targetPeer)
		}
		if !dec.Allowed {
			outcomes = append(outcomes, WakeOutcome{
				Target: targetID,
				Status: postgresql.WakeBlocked,
				Reason: dec.Reason,
			})
			continue
		}

		wakeID := d.wakeID()
		reserved, err := d.Store.ReserveWake(tctx, postgresql.WakeRequest{
			WakeID:       wakeID,
			BoardID:      ev.BoardID,
			Namespace:    targetNS,
			AgentName:    targetName,
			TriggerMsgID: ev.MsgID,
		})
		if err != nil {
			outcomes = append(outcomes, WakeOutcome{
				Target: targetID,
				WakeID: wakeID,
				Status: postgresql.WakeFailed,
				Reason: err.Error(),
			})
			continue
		}
		if reserved.Status != postgresql.WakePending {
			outcomes = append(outcomes, WakeOutcome{
				Target: targetID,
				WakeID: reserved.ID,
				Status: reserved.Status,
				Reason: reserved.Reason,
			})
			continue
		}

		member := memberMap[targetID]
		runID, path, launchErr := d.launchTarget(tctx, board, member, agent, ev, wakeID)
		if launchErr != nil {
			// Release the reserved single-flight slot immediately so the member
			// is never stuck waiting on a launch that never started.
			_ = d.Store.CompleteWake(tctx, wakeID, postgresql.WakeFailed, launchErr.Error())
			outcomes = append(outcomes, WakeOutcome{
				Target: targetID,
				WakeID: wakeID,
				Status: postgresql.WakeFailed,
				Reason: launchErr.Error(),
			})
			continue
		}
		if err := d.Store.AttachWakeRun(tctx, wakeID, runID); err != nil {
			slog.Warn("attaching wake run failed", "board", ev.BoardID, "wake", wakeID, "run", runID, "err", err)
		}
		outcomes = append(outcomes, WakeOutcome{
			Target: targetID,
			WakeID: wakeID,
			RunID:  runID,
			Path:   path,
			Status: postgresql.WakeRunning,
		})
	}
	return outcomes, nil
}

// canHumanWake checks whether a human steering message may wake target.
// Humans may wake any non-isolated, wakeable agent within the tenant scope.
func canHumanWake(ts TenantScope, target Peer) Decision {
	if d := CanCommunicate(ts, target, target); !d.Allowed {
		return d
	}
	if target.Boards != nil && target.Boards.AllowWake != nil && !*target.Boards.AllowWake {
		return deny("%s has allowWake: false", target.ID())
	}
	return allow()
}

func (d *WakeDispatcher) launchTarget(
	tctx context.Context,
	board *postgresql.Board,
	member postgresql.BoardMember,
	agent *agentorcav1alpha1.Agent,
	ev MessageEvent,
	wakeID string,
) (string, WakePath, error) {
	runID := d.runName(ev.BoardID, agent.Name, wakeID)
	prompt := buildWakePrompt(board, member, ev)

	// Path A: warm-pod ExecutionStore claim for HTTP-mode non-sandboxed,
	// non-split-pod agents backed by an AgentDeployment with an idle warm pod.
	if agent.Spec.Runtime.Sandbox == nil &&
		agent.Spec.Runtime.InputMode == "http" &&
		(agent.Spec.NetworkIsolation == nil || !agent.Spec.NetworkIsolation.SplitPod) &&
		d.ExecStore != nil && d.Client != nil {
		if claimed, err := d.tryWarmPodLaunch(tctx, board, member, agent, runID, wakeID, prompt); err != nil {
			slog.Warn("board wake warm-pod claim failed; falling back to AgentRun",
				"board", ev.BoardID, "agent", agent.Name, "err", err)
		} else if claimed {
			return runID, WakePathWarmPod, nil
		}
	}

	if d.Client == nil {
		return "", WakePathNone, errors.New("boards: Kubernetes client is not configured")
	}

	// Path B (sandboxed persistent idle sandbox) vs Path C (standard AgentRun).
	boardRef := &agentorcav1alpha1.AgentRunBoardRef{
		BoardID:         ev.BoardID,
		TriggerMsgID:    ev.MsgID,
		ResumeSessionID: member.LastHarnessSessionID,
	}
	path := WakePathAgentRun
	if agent.Spec.Runtime.Sandbox != nil {
		sbName := openshell.BoardSandboxName(agent.Namespace, ev.BoardID, agent.Name)
		boardRef.SandboxName = sbName
		path = WakePathSandbox
		// Untrack from IdleReclaimer so an idle timer cannot reap the sandbox
		// while the new wake run is starting up.
		d.OnSandboxWakeStarted(ev.BoardID, agent.Namespace, agent.Name)
		_ = d.Store.UpdateMemberState(tctx, ev.BoardID, agent.Namespace, agent.Name, sbName, "", "", 0)
	}

	run := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runID,
			Namespace: agent.Namespace,
			Labels: map[string]string{
				tenancy.LabelTenantID: board.TenantID,
				LabelBoardID:          ev.BoardID,
				LabelBoardWake:        wakeID,
				LabelRunSource:        SourceBoardWake,
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef:    agent.Name,
			Input:       prompt,
			PriorRunRef: member.LastRunID,
			Board:       boardRef,
		},
	}
	if err := d.Client.Create(tctx, run); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", WakePathNone, fmt.Errorf("creating board wake AgentRun %s/%s: %w", agent.Namespace, runID, err)
	}
	return runID, path, nil
}

func (d *WakeDispatcher) tryWarmPodLaunch(
	tctx context.Context,
	board *postgresql.Board,
	member postgresql.BoardMember,
	agent *agentorcav1alpha1.Agent,
	runID, wakeID, prompt string,
) (bool, error) {
	var deps agentorcav1alpha1.AgentDeploymentList
	if err := d.Client.List(tctx, &deps, client.InNamespace(agent.Namespace)); err != nil {
		return false, fmt.Errorf("listing AgentDeployments: %w", err)
	}
	var dep *agentorcav1alpha1.AgentDeployment
	for i := range deps.Items {
		cand := &deps.Items[i]
		if cand.DeletionTimestamp.IsZero() && cand.Spec.AgentRef == agent.Name && cand.Spec.WarmPoolSize > 0 {
			dep = cand
			break
		}
	}
	if dep == nil {
		return false, nil
	}

	var pods corev1.PodList
	if err := d.Client.List(tctx, &pods,
		client.InNamespace(agent.Namespace),
		client.MatchingLabels{
			labelWarmPool:   dep.Name,
			labelWarmStatus: warmStatusIdle,
		},
	); err != nil {
		return false, fmt.Errorf("listing warm pods: %w", err)
	}
	var readyPods []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.PodIP == "" || pod.DeletionTimestamp != nil {
			continue
		}
		if !warmPodRouterReady(pod) {
			continue
		}
		readyPods = append(readyPods, pod)
	}
	if len(readyPods) == 0 {
		return false, nil
	}

	sessionID := "board-" + board.ID + "-" + agent.Name
	execRun, err := d.ExecStore.CreateRun(tctx, execution.CreateRunParams{
		ID:             runID,
		Namespace:      agent.Namespace,
		AgentName:      agent.Name,
		Source:         execution.RunSourceDeploymentAPI,
		DeploymentName: dep.Name,
		SessionID:      sessionID,
		InputPayload:   []byte(prompt),
	})
	if err != nil {
		return false, fmt.Errorf("creating execution run: %w", err)
	}

	payload, _ := json.Marshal(router.WarmRunInput{
		RunName:     execRun.ID,
		Input:       prompt,
		PriorRunRef: member.LastRunID,
		SessionID:   sessionID,
	})

	hc := d.httpClient()
	for _, pod := range readyPods {
		claimURL := fmt.Sprintf("http://%s:9090/v1/claim-run", pod.Status.PodIP)
		req, err := http.NewRequestWithContext(tctx, http.MethodPost, claimURL, bytes.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			continue
		}

		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels[labelWarmStatus] = warmStatusClaimed
		pod.Labels[security.LabelAgentRunName] = security.SafeLabelValue(execRun.ID)
		reqs, _ := strconv.Atoi(pod.Labels[labelWarmRequests])
		pod.Labels[labelWarmRequests] = strconv.Itoa(reqs + 1)
		if pErr := d.Client.Patch(tctx, pod, patch); pErr != nil {
			slog.Warn("patching claimed warm pod labels failed", "pod", pod.Name, "run", execRun.ID, "err", pErr)
		}

		if _, trErr := d.ExecStore.TransitionRun(tctx, execution.RunTransition{
			RunID:           execRun.ID,
			ExpectedVersion: execRun.Version,
			ToStatus:        execution.RunStatusRunning,
			StatusMessage:   "dispatched board wake to warm pod " + pod.Name,
		}); trErr != nil {
			slog.Warn("transitioning board wake execution run failed", "run", execRun.ID, "err", trErr)
		}

		d.recordExecWake(execRun.ID, execWakeMeta{
			tenantID:   board.TenantID,
			boardID:    board.ID,
			wakeID:     wakeID,
			namespace:  agent.Namespace,
			agentName:  agent.Name,
			priorRunID: member.LastRunID,
		})
		return true, nil
	}

	// No warm pod accepted the claim: cancel the unlaunched execution run so we
	// can cleanly fall back to creating an AgentRun CRD.
	_, _ = d.ExecStore.TransitionRun(tctx, execution.RunTransition{
		RunID:           execRun.ID,
		ExpectedVersion: execRun.Version,
		ToStatus:        execution.RunStatusCancelled,
		StatusMessage:   "warm pod claim rejected; falling back to AgentRun",
	})
	return false, nil
}

func warmPodRouterReady(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.Name == "model-router" && cs.Ready {
			return true
		}
	}
	return false
}

func (d *WakeDispatcher) recordExecWake(runID string, m execWakeMeta) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.execWakes == nil {
		d.execWakes = map[string]execWakeMeta{}
	}
	d.execWakes[runID] = m
}

func (d *WakeDispatcher) takeExecWake(runID string) (execWakeMeta, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.execWakes[runID]
	if ok {
		delete(d.execWakes, runID)
	}
	return m, ok
}

// IsActiveMember satisfies controller.BoardMembership. It returns true only
// when boardID exists, is not closed, and (namespace, agentName) is a member.
func (d *WakeDispatcher) IsActiveMember(ctx context.Context, boardID, namespace, agentName string) (bool, error) {
	if d == nil || d.Store == nil || boardID == "" || namespace == "" || agentName == "" {
		return false, nil
	}
	b, err := d.Store.GetBoard(postgresql.WithPlatform(ctx), boardID)
	if err != nil {
		if errors.Is(err, postgresql.ErrBoardNotFound) {
			return false, nil
		}
		return false, err
	}
	if b.Status == postgresql.BoardClosed {
		return false, nil
	}
	members, err := d.Store.ListBoardMembers(postgresql.WithTenant(ctx, b.TenantID), boardID)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if m.Namespace == namespace && m.AgentName == agentName {
			return true, nil
		}
	}
	return false, nil
}

// OnSandboxWakeStarted removes a board sandbox from IdleReclaimer tracking
// while a wake turn is active on it.
func (d *WakeDispatcher) OnSandboxWakeStarted(boardID, namespace, agentName string) {
	if d == nil || d.IdleReclaimer == nil {
		return
	}
	d.IdleReclaimer.Untrack(BoardSandboxTrackKey(boardID, namespace, agentName))
}

// OnRunCompleted records wake completion, updates member continuity state
// (last_run_id, last_harness_session_id, last_read_seq, sandbox_name), accounts
// incremental spend without double counting, and hands persistent board
// sandboxes to IdleReclaimer with the board's IdleSandboxTTLSec.
func (d *WakeDispatcher) OnRunCompleted(ctx context.Context, ev RunCompletion) error {
	if d == nil || d.Store == nil || ev.BoardID == "" {
		return nil
	}
	pctx := postgresql.WithPlatform(ctx)
	board, err := d.Store.GetBoard(pctx, ev.BoardID)
	if err != nil {
		if errors.Is(err, postgresql.ErrBoardNotFound) {
			return nil
		}
		return err
	}
	tenantID := ev.TenantID
	if tenantID == "" {
		tenantID = board.TenantID
	}
	tctx := postgresql.WithTenant(ctx, tenantID)

	wakeStatus := postgresql.WakeSucceeded
	reason := ""
	if !ev.Succeeded {
		wakeStatus = postgresql.WakeFailed
		reason = ev.FailureReason
	}
	wakeID := ev.WakeID
	if wakeID == "" && ev.RunID != "" {
		wakeID = d.findActiveWakeID(tctx, ev.BoardID, ev.RunID)
	}
	// released is true only for the report that ends the wake, so repeated
	// reports of one completion cannot wake the member twice.
	released := false
	if wakeID != "" {
		err := d.Store.CompleteWake(tctx, wakeID, wakeStatus, reason)
		if err != nil && !errors.Is(err, postgresql.ErrBoardNotFound) {
			return fmt.Errorf("completing wake %s: %w", wakeID, err)
		}
		released = err == nil
	}

	if ev.Namespace != "" && ev.AgentName != "" {
		if err := d.Store.UpdateMemberState(
			tctx, ev.BoardID, ev.Namespace, ev.AgentName,
			ev.SandboxName, ev.RunID, ev.HarnessSessionID, ev.LastReadSeq,
		); err != nil && !errors.Is(err, postgresql.ErrNotBoardMember) {
			return fmt.Errorf("updating member state for %s/%s on board %s: %w", ev.Namespace, ev.AgentName, ev.BoardID, err)
		}
	}

	if ev.SpendDeltaUSD > 0 {
		if err := d.Store.AddBoardSpend(tctx, ev.BoardID, ev.SpendDeltaUSD); err != nil {
			return fmt.Errorf("accounting board spend on %s: %w", ev.BoardID, err)
		}
	}

	if ev.SandboxName != "" && ev.Namespace != "" && ev.AgentName != "" {
		backend := d.sandboxBackend()
		if backend != nil {
			allocID := BoardSandboxAllocID(ev.Namespace, ev.BoardID, ev.AgentName, ev.SandboxName)
			if board.Status == postgresql.BoardClosed {
				// Board was closed while this turn was in flight: clean up immediately.
				if err := backend.Release(ctx, allocID); err != nil {
					slog.Warn("releasing board sandbox after late wake completion failed",
						"board", ev.BoardID, "sandbox", ev.SandboxName, "err", err)
				}
			} else if d.IdleReclaimer != nil {
				ttl := time.Duration(board.IdleSandboxTTLSec) * time.Second
				if ttl <= 0 {
					ttl = defaultIdleTTL
				}
				d.IdleReclaimer.Track(BoardSandboxTrackKey(ev.BoardID, ev.Namespace, ev.AgentName), allocID, backend, ttl)
			}
		}
	}
	// Last, so the new wake resumes from the state recorded above.
	if released && ev.Namespace != "" && ev.AgentName != "" {
		d.redeliverMissedWake(tctx, tenantID, ev.BoardID, ev.Namespace+"/"+ev.AgentName, wakeID)
	}
	return nil
}

// redeliverMissedWake wakes target again when a message was coalesced into the
// wake that just ended and its run never read it; otherwise nothing would ever
// deliver that message. The usual policy, wake ceiling and budget still apply.
func (d *WakeDispatcher) redeliverMissedWake(tctx context.Context, tenantID, boardID, target, endedWakeID string) {
	missed, err := d.Store.MissedWake(tctx, endedWakeID)
	if err != nil {
		slog.Warn("checking for messages missed by a wake failed", "board", boardID, "wake", endedWakeID, "err", err)
		return
	}
	if missed == nil {
		return
	}
	if _, err := d.Dispatch(tctx, MessageEvent{
		TenantID: tenantID, BoardID: boardID, Seq: missed.Seq, MsgID: missed.MsgID,
		Sender: missed.SenderID, SenderType: missed.SenderType, To: []string{target}, Wake: true,
	}); err != nil {
		slog.Warn("waking again for a missed message failed", "board", boardID, "agent", target, "err", err)
	}
}

// OnExecutionRunTerminal finishes a Path A (ExecutionStore warm-pod) wake run
// when :8082 transitions it to a terminal status.
func (d *WakeDispatcher) OnExecutionRunTerminal(ctx context.Context, runID string, succeeded bool, reason string, spendDeltaUSD float64) {
	if d == nil || runID == "" {
		return
	}
	meta, ok := d.takeExecWake(runID)
	if !ok {
		return
	}
	if err := d.OnRunCompleted(ctx, RunCompletion{
		TenantID:      meta.tenantID,
		BoardID:       meta.boardID,
		WakeID:        meta.wakeID,
		Namespace:     meta.namespace,
		AgentName:     meta.agentName,
		RunID:         runID,
		Succeeded:     succeeded,
		FailureReason: reason,
		SpendDeltaUSD: spendDeltaUSD,
	}); err != nil {
		slog.Warn("finalizing execution board wake failed", "board", meta.boardID, "run", runID, "err", err)
	}
}

// BoardClosed satisfies apiserver.BoardCloseHook. It fails any still-pending or
// running wakes on boardID (releasing single-flight slots) and tears down every
// persistent per-(board, agent) sandbox for the board, whether currently
// tracked in IdleReclaimer or recovered from board_members after an operator
// restart.
func (d *WakeDispatcher) BoardClosed(ctx context.Context, tenantID, boardID string) {
	if d == nil || d.Store == nil || boardID == "" {
		return
	}
	var tctx context.Context
	if tenantID != "" {
		tctx = postgresql.WithTenant(ctx, tenantID)
	} else {
		tctx = postgresql.WithPlatform(ctx)
	}

	if wakes, err := d.Store.ListBoardWakes(tctx, boardID, 200); err == nil {
		for _, w := range wakes {
			if w.Status == postgresql.WakePending || w.Status == postgresql.WakeRunning {
				if cerr := d.Store.CompleteWake(tctx, w.ID, postgresql.WakeFailed, "board closed"); cerr != nil && !errors.Is(cerr, postgresql.ErrBoardNotFound) {
					slog.Warn("completing wake on board close failed", "board", boardID, "wake", w.ID, "err", cerr)
				}
			}
		}
	}

	prefix := BoardSandboxTrackPrefixForBoard(boardID)
	reclaimedKeys := map[string]bool{}
	if d.IdleReclaimer != nil {
		d.IdleReclaimer.ReclaimMatching(ctx, func(sid string) bool {
			if strings.HasPrefix(sid, prefix) {
				reclaimedKeys[sid] = true
				return true
			}
			return false
		})
	}

	backend := d.sandboxBackend()
	if backend == nil {
		return
	}
	members, err := d.Store.ListBoardMembers(tctx, boardID)
	if err != nil {
		slog.Warn("listing board members for close cleanup failed", "board", boardID, "err", err)
		return
	}
	for _, m := range members {
		if m.SandboxName == "" {
			continue
		}
		key := BoardSandboxTrackKey(boardID, m.Namespace, m.AgentName)
		if reclaimedKeys[key] {
			continue
		}
		allocID := BoardSandboxAllocID(m.Namespace, boardID, m.AgentName, m.SandboxName)
		if rerr := backend.Release(ctx, allocID); rerr != nil {
			slog.Warn("releasing member sandbox on board close failed",
				"board", boardID, "sandbox", m.SandboxName, "err", rerr)
		}
	}
}

// Store delegation methods so *WakeDispatcher also serves as the
// AgentWorkflowReconciler's board manager.

func (d *WakeDispatcher) CreateBoard(ctx context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error) {
	return d.Store.CreateBoard(ctx, b, members)
}

func (d *WakeDispatcher) ListBoards(ctx context.Context, f postgresql.BoardFilter) ([]postgresql.Board, error) {
	return d.Store.ListBoards(ctx, f)
}

func (d *WakeDispatcher) AddBoardMember(ctx context.Context, boardID string, m postgresql.BoardMember) error {
	return d.Store.AddBoardMember(ctx, boardID, m)
}

func (d *WakeDispatcher) ListBoardMembers(ctx context.Context, boardID string) ([]postgresql.BoardMember, error) {
	return d.Store.ListBoardMembers(ctx, boardID)
}

func (d *WakeDispatcher) SetBoardStatus(ctx context.Context, boardID, status string) error {
	return d.Store.SetBoardStatus(ctx, boardID, status)
}

func (d *WakeDispatcher) findActiveWakeID(tctx context.Context, boardID, runID string) string {
	wakes, err := d.Store.ListBoardWakes(tctx, boardID, 100)
	if err != nil {
		return ""
	}
	for _, w := range wakes {
		if w.RunID == runID && (w.Status == postgresql.WakePending || w.Status == postgresql.WakeRunning) {
			return w.ID
		}
	}
	return ""
}

func (d *WakeDispatcher) tenantScope(ctx context.Context, tenantID, namespace string) (TenantScope, error) {
	if d.Client == nil {
		return TenantScope{AllowedNamespaces: []string{namespace}}, nil
	}
	var list agentorcav1alpha1.TenantConfigList
	if err := d.Client.List(ctx, &list); err != nil {
		return TenantScope{}, err
	}
	for i := range list.Items {
		tc := &list.Items[i]
		if !tc.DeletionTimestamp.IsZero() {
			continue
		}
		if tenantID != "" && tenancy.TenantIDOf(tc) == tenantID {
			return TenantScopeFromConfig(tc), nil
		}
	}
	for i := range list.Items {
		tc := &list.Items[i]
		if tc.DeletionTimestamp.IsZero() && slices.Contains(tc.Spec.AllowedNamespaces, namespace) {
			return TenantScopeFromConfig(tc), nil
		}
	}
	return TenantScope{}, nil
}

func (d *WakeDispatcher) loadAgent(ctx context.Context, ns, name string) (*agentorcav1alpha1.Agent, error) {
	if d.Client == nil {
		return &agentorcav1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, nil
	}
	var a agentorcav1alpha1.Agent
	if err := d.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

func (d *WakeDispatcher) loadPeer(ctx context.Context, defaultNS, ref string) (Peer, bool, error) {
	ns, name := splitPeerRef(defaultNS, ref)
	a, err := d.loadAgent(ctx, ns, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Peer{}, false, nil
		}
		return Peer{}, false, err
	}
	return Peer{Namespace: ns, Name: name, Boards: a.Spec.Boards}, true, nil
}

func splitPeerRef(defaultNS, ref string) (string, string) {
	if ns, name, ok := strings.Cut(ref, "/"); ok {
		return ns, name
	}
	return defaultNS, ref
}

func buildWakePrompt(board *postgresql.Board, member postgresql.BoardMember, ev MessageEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You were addressed on Agent Board %s", ev.BoardID)
	if board != nil && board.Topic != "" {
		fmt.Fprintf(&b, " (topic: %q)", board.Topic)
	}
	fmt.Fprintf(&b, " by %s (message %s, seq %d).\n", ev.Sender, ev.MsgID, ev.Seq)
	fmt.Fprintf(&b, "Read new board messages via board_read(board_id=%q, after_seq=%d) and respond on the board as appropriate.", ev.BoardID, member.LastReadSeq)
	return b.String()
}

func sanitizeDNSLabel(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
