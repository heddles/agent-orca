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

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/compute"
	"github.com/heddles/agent-orca/internal/execution"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/router"
	"github.com/heddles/agent-orca/internal/runoutput"
	"github.com/heddles/agent-orca/internal/security"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	labelWarmPool     = "agentorca.io/warm-pool"
	labelWarmStatus   = "agentorca.io/warm-status"
	labelWarmRequests = "agentorca.io/warm-requests"
	warmStatusIdle    = "idle"
	warmStatusClaimed = "claimed"
	warmClaimTimeout  = 15 * time.Second
)

// WithExecutionStore attaches a PostgreSQL-backed ExecutionStore to the internal
// API server (:8082) so model-router callbacks (/done, /fail, /clarify, GET)
// transparently update Postgres-backed runs that have no AgentRun CRD in etcd.
func (s *Server) WithExecutionStore(store execution.ExecutionStore) *Server {
	s.execStore = store
	return s
}

// WithExecutionStore overrides the ExecutionStore on UIServer (primarily for tests;
// NewUIServer automatically uses pgStore.ExecutionStore() when pgStore is non-nil).
func (s *UIServer) WithExecutionStore(store execution.ExecutionStore) *UIServer {
	s.execStore = store
	return s
}

// WithCompute attaches a ComputeBackend and IdleReclaimer to UIServer so claimed
// warm-pod allocations are tracked and reclaimed after idleTimeout while
// PostgreSQL retains full session checkpoints and spend totals.
func (s *UIServer) WithCompute(
	backend compute.ComputeBackend,
	reclaimer *compute.IdleReclaimer,
	idleTimeout time.Duration,
) *UIServer {
	s.computeBackend = backend
	s.idleReclaimer = reclaimer
	s.idleTimeout = idleTimeout
	return s
}

// startExecutionChatTurn records a chat turn in PostgreSQL (sessions + runs)
// without creating an AgentRun CRD in etcd, and dispatches the turn to an idle
// warm pod if one is available for the deployment.
func (s *UIServer) startExecutionChatTurn(
	ctx context.Context,
	deployment *agentorcav1alpha1.AgentDeployment,
	namespace, deploymentName, sessionID, input, priorRunRef string,
	labels, annotations map[string]string,
) (*agentorcav1alpha1.AgentRun, *chatError) {
	pctx := pgScope(ctx)

	// CreateRun atomically upserts the session + active_run_id in the same
	// PostgreSQL transaction, avoiding a second round-trip per chat turn.
	execRun, err := s.execStore.CreateRun(pctx, execution.CreateRunParams{
		Namespace:      namespace,
		AgentName:      deployment.Spec.AgentRef,
		Source:         execution.RunSourceDeploymentAPI,
		DeploymentName: deploymentName,
		SessionID:      sessionID,
		InputPayload:   []byte(input),
	})
	if err != nil {
		return nil, &chatError{http.StatusInternalServerError, fmt.Sprintf("creating execution run: %v", err)}
	}

	// Best-effort dispatch to an idle warm pod only when the deployment actually
	// runs a warm pool (avoids an unnecessary Pod list against kube-apiserver).
	if s.crdClient != nil && deployment.Spec.WarmPoolSize > 0 {
		if podName, claimErr := s.claimWarmPodForExecution(ctx, namespace, deploymentName, execRun.ID, input, priorRunRef); claimErr != nil {
			slog.Warn("warm pod claim for execution run failed", "run", execRun.ID, "deployment", deploymentName, "err", claimErr)
		} else if podName != "" {
			if s.idleReclaimer != nil && s.computeBackend != nil && sessionID != "" && s.idleTimeout > 0 {
				s.idleReclaimer.Track(sessionID, namespace+"/"+podName, s.computeBackend, s.idleTimeout)
			}
			if _, trErr := s.execStore.TransitionRun(pctx, execution.RunTransition{
				RunID:           execRun.ID,
				ExpectedVersion: execRun.Version,
				ToStatus:        execution.RunStatusRunning,
				StatusMessage:   fmt.Sprintf("dispatched to warm pod %s", podName),
			}); trErr != nil {
				slog.Warn("transitioning execution run to Running failed", "run", execRun.ID, "err", trErr)
			}
		}
	}

	// Return an in-memory AgentRun view (never written to etcd) so callers
	// (handleExecute, chat widget, checkpoint safety-net) stay compatible.
	synthetic := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      execRun.ID,
			Namespace: namespace,
			Labels: map[string]string{
				"agentorca.io/deployment": deploymentName,
				"agentorca.io/session":    sessionID,
				"agentorca.io/source":     "chat",
			},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef:    deployment.Spec.AgentRef,
			Input:       input,
			PriorRunRef: priorRunRef,
		},
	}
	maps.Copy(synthetic.Labels, labels)
	if len(annotations) > 0 {
		synthetic.Annotations = make(map[string]string, len(annotations))
		maps.Copy(synthetic.Annotations, annotations)
	}
	if execRun.TenantID != "" {
		synthetic.Labels[tenancy.LabelTenantID] = execRun.TenantID
	}
	stampOwner(ctx, synthetic)
	return synthetic, nil
}

// claimWarmPodForExecution finds an idle warm pod for deploymentName, POSTs
// /v1/claim-run to its management port (:9090), and marks the pod claimed.
func (s *UIServer) claimWarmPodForExecution(ctx context.Context, namespace, deploymentName, runID, input, priorRunRef string) (string, error) {
	var pods corev1.PodList
	if err := s.crdClient.List(ctx, &pods,
		client.InNamespace(namespace),
		client.MatchingLabels{
			labelWarmPool:   deploymentName,
			labelWarmStatus: warmStatusIdle,
		},
	); err != nil {
		return "", fmt.Errorf("listing warm pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return "", nil
	}

	claimClient := &http.Client{Timeout: warmClaimTimeout}
	payload, _ := json.Marshal(router.WarmRunInput{
		RunName:     runID,
		Input:       input,
		PriorRunRef: priorRunRef,
	})

	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.PodIP == "" || pod.DeletionTimestamp != nil {
			continue
		}
		routerReady := false
		for _, cs := range pod.Status.InitContainerStatuses {
			if cs.Name == "model-router" && cs.Ready {
				routerReady = true
				break
			}
		}
		if !routerReady {
			continue
		}

		claimURL := fmt.Sprintf("http://%s:9090/v1/claim-run", pod.Status.PodIP)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, claimURL, bytes.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := claimClient.Do(req)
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
			pod.Labels = make(map[string]string)
		}
		pod.Labels[labelWarmStatus] = warmStatusClaimed
		pod.Labels["agentorca.io/run"] = security.SafeLabelValue(runID)
		reqs, _ := strconv.Atoi(pod.Labels[labelWarmRequests])
		pod.Labels[labelWarmRequests] = strconv.Itoa(reqs + 1)
		if err := s.crdClient.Patch(ctx, pod, patch); err != nil {
			slog.Warn("patching claimed warm pod labels failed", "pod", pod.Name, "run", runID, "err", err)
		}
		return pod.Name, nil
	}
	return "", nil
}

func emitExecutionTerminalSSE(w http.ResponseWriter, flusher http.Flusher, run *execution.Run) bool {
	switch run.Status {
	case execution.RunStatusSucceeded:
		writeSSE(w, map[string]any{
			"type":   "finalOutput",
			"output": string(run.OutputPayload),
		})
		flusher.Flush()
		return true
	case execution.RunStatusFailed, execution.RunStatusCancelled:
		msg := run.StatusMessage
		if msg == "" {
			msg = string(run.Status)
		}
		writeSSE(w, map[string]any{
			"type":    "error",
			"message": msg,
		})
		flusher.Flush()
		return true
	case execution.RunStatusWaitingForInput:
		writeSSE(w, map[string]any{
			"type":     "clarify",
			"question": run.StatusMessage,
		})
		flusher.Flush()
		return true
	default:
		return false
	}
}

func (s *UIServer) pollExecutionTerminal(ctx context.Context, runID string, interval time.Duration, terminalRun chan<- *execution.Run, cancel context.CancelFunc) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur, err := s.execStore.GetRun(pgScope(ctx), runID)
			if err != nil {
				continue
			}
			if cur.Status.IsTerminal() || cur.Status == execution.RunStatusWaitingForInput {
				select {
				case terminalRun <- cur:
				default:
				}
				cancel()
				return
			}
		}
	}
}

func (s *UIServer) streamExecutionFromRedis(ctx, pctx context.Context, w http.ResponseWriter, flusher http.Flusher, ns, runID string, owner client.Object, output *strings.Builder) bool {
	streamKey := fmt.Sprintf("tokens:%s:%s", ns, runID)
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	terminalRun := make(chan *execution.Run, 1)
	// Safety-net poll widened to 2s because transitionExecutionRun pushes
	// a terminal sentinel onto the Redis token stream for immediate wake-up.
	go s.pollExecutionTerminal(streamCtx, runID, 2*time.Second, terminalRun, cancelStream)

	tokenCh, streamErr := runState(s.store, owner).TailTokens(streamCtx, streamKey)
	if streamErr == nil {
		for token := range tokenCh {
			if len(token) > 1 && token[0] == '\x00' {
				var evt map[string]any
				if json.Unmarshal([]byte(token[1:]), &evt) == nil {
					if evt["type"] == "__terminal__" {
						cancelStream()
						if cur, getErr := s.execStore.GetRun(pctx, runID); getErr == nil {
							select {
							case terminalRun <- cur:
							default:
							}
						}
						break
					}
					writeSSE(w, evt)
					flusher.Flush()
					continue
				}
			}
			output.WriteString(token)
			writeSSE(w, map[string]any{
				"type":  "token",
				"token": token,
			})
			flusher.Flush()
		}
	}

	select {
	case final := <-terminalRun:
		if len(final.OutputPayload) == 0 && output.Len() > 0 {
			final.OutputPayload = []byte(output.String())
		}
		emitExecutionTerminalSSE(w, flusher, final)
		return true
	default:
		return false
	}
}

// streamExecutionRun streams tokens from Redis and polls ExecutionStore until
// the run reaches a terminal or WaitingForInput state, without touching etcd.
func (s *UIServer) streamExecutionRun(w http.ResponseWriter, r *http.Request, ns, runID string, owner client.Object) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	flusher = newRollingDeadlineFlusher(w, r, flusher, sseWriteIdleTimeout)

	ctx := r.Context()
	pctx := pgScope(ctx)

	initial, err := s.execStore.GetRun(pctx, runID)
	if err != nil {
		if errors.Is(err, execution.ErrNotFound) {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("loading run: %v", err), http.StatusInternalServerError)
		return
	}
	if initial.Namespace != ns {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if emitExecutionTerminalSSE(w, flusher, initial) {
		return
	}

	var output strings.Builder
	if s.store != nil && s.streamExecutionFromRedis(ctx, pctx, w, flusher, ns, runID, owner, &output) {
		return
	}

	// Fallback polling loop when Redis streaming is unavailable or closed early.
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur, err := s.execStore.GetRun(pctx, runID)
			if err != nil {
				continue
			}
			if len(cur.OutputPayload) == 0 && output.Len() > 0 {
				cur.OutputPayload = []byte(output.String())
			}
			if emitExecutionTerminalSSE(w, flusher, cur) {
				return
			}
		}
	}
}

// --- Internal API (:8082) fallbacks for Postgres-backed execution runs ---

func (s *Server) transitionExecutionRun(ctx context.Context, namespace, name string, to execution.RunStatus, statusMsg string, output []byte) (bool, error) {
	if s.execStore == nil {
		return false, nil
	}
	pctx := postgresql.WithPlatform(ctx)
	cur, err := s.execStore.GetRun(pctx, name)
	if err != nil {
		if errors.Is(err, execution.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if cur.Namespace != namespace {
		return false, nil
	}
	// If the run was still Pending (e.g. claimed before TransitionRun committed),
	// advance Pending -> Running first so the state machine stays valid.
	if cur.Status == execution.RunStatusPending && to == execution.RunStatusSucceeded {
		cur, err = s.execStore.TransitionRun(pctx, execution.RunTransition{
			RunID:           cur.ID,
			ExpectedVersion: cur.Version,
			ToStatus:        execution.RunStatusRunning,
		})
		if err != nil {
			return true, err
		}
	}
	updated, err := s.execStore.TransitionRun(pctx, execution.RunTransition{
		RunID:           cur.ID,
		ExpectedVersion: cur.Version,
		ToStatus:        to,
		StatusMessage:   statusMsg,
		OutputPayload:   output,
	})
	if err != nil {
		return true, err
	}
	if to.IsTerminal() || to == execution.RunStatusWaitingForInput {
		if s.store != nil {
			streamKey := fmt.Sprintf("tokens:%s:%s", namespace, name)
			_ = scopedStore(s.store, executionRunToCRD(updated)).SaveToken(ctx, streamKey, "\x00"+`{"type":"__terminal__"}`)
		}
	}
	if to.IsTerminal() {
		s.releaseWarmPodForRun(ctx, namespace, name)
		if s.boards != nil && s.boards.wake != nil {
			if fin, ok := s.boards.wake.(executionWakeFinisher); ok {
				spendUSD := updated.CostUSD
				if spendUSD == 0 {
					if st, serr := s.execStore.GetSpend(pctx, updated.ID); serr == nil && st != nil {
						spendUSD = st.TotalCostUSD
					}
				}
				fin.OnExecutionRunTerminal(ctx, updated.ID, to == execution.RunStatusSucceeded, statusMsg, spendUSD)
			}
		}
	}
	return true, nil
}

func (s *Server) releaseWarmPodForRun(ctx context.Context, namespace, runID string) {
	if s.crdClient == nil {
		return
	}
	var pods corev1.PodList
	if err := s.crdClient.List(ctx, &pods,
		client.InNamespace(namespace),
		client.MatchingLabels{"agentorca.io/run": security.SafeLabelValue(runID)},
	); err != nil {
		return
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Labels[labelWarmPool] == "" {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		pod.Labels[labelWarmStatus] = warmStatusIdle
		delete(pod.Labels, "agentorca.io/run")
		if err := s.crdClient.Patch(ctx, pod, patch); err != nil {
			slog.Warn("releasing warm pod back to idle failed", "pod", pod.Name, "run", runID, "err", err)
		}
	}
}

func (s *Server) getExecutionRunAsCRD(ctx context.Context, namespace, name string) (*agentorcav1alpha1.AgentRun, bool, error) {
	if s.execStore == nil {
		return nil, false, nil
	}
	cur, err := s.execStore.GetRun(postgresql.WithPlatform(ctx), name)
	if err != nil {
		if errors.Is(err, execution.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if cur.Namespace != namespace {
		return nil, false, nil
	}
	out := executionRunToCRD(cur)
	if out.Status.Output == "" && s.store != nil {
		if ans, ok := runoutput.Load(ctx, scopedStore(s.store, out), namespace, name); ok {
			out.Status.Output = ans
		}
	}
	return out, true, nil
}

func executionRunToCRD(r *execution.Run) *agentorcav1alpha1.AgentRun {
	ar := &agentorcav1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              r.ID,
			Namespace:         r.Namespace,
			CreationTimestamp: metav1.NewTime(r.CreatedAt),
			Labels:            map[string]string{},
		},
		Spec: agentorcav1alpha1.AgentRunSpec{
			AgentRef:     r.AgentName,
			Input:        string(r.InputPayload),
			ParentRunRef: r.ParentRunID,
		},
		Status: agentorcav1alpha1.AgentRunStatus{
			Phase:  agentorcav1alpha1.AgentRunPhase(r.Status),
			Output: string(r.OutputPayload),
		},
	}
	if r.TenantID != "" {
		ar.Labels[tenancy.LabelTenantID] = r.TenantID
	}
	if r.DeploymentName != "" {
		ar.Labels["agentorca.io/deployment"] = r.DeploymentName
	}
	if r.SessionID != "" {
		ar.Labels["agentorca.io/session"] = r.SessionID
	}
	if r.Status == execution.RunStatusFailed {
		ar.Status.FailureReason = r.StatusMessage
	}
	if r.Status == execution.RunStatusWaitingForInput {
		ar.Status.ClarifyQuestion = r.StatusMessage
	}
	if r.CompletedAt != nil {
		t := metav1.NewTime(*r.CompletedAt)
		ar.Status.CompletionTime = &t
	}
	if r.CostUSD > 0 {
		ar.Status.SpendUSD = fmt.Sprintf("%.6f", r.CostUSD)
	}
	return ar
}
