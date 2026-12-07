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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/boards"
	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/tenancy"
)

const (
	// workflowBoardIDAnnotation caches the auto-created workflow board's ID on
	// the AgentWorkflow without requiring a CRD schema change.
	workflowBoardIDAnnotation = "agentorca.io/board-id"
	// workflowBoardOptAnnotation lets a workflow opt out ("false") or force
	// board creation even for a single-agent workflow ("true").
	workflowBoardOptAnnotation = "agentorca.io/workflow-board"
	workflowBoardKind          = "workflow"
	workflowBoardCreatorType   = "workflow"
	workflowBoardDefaultTTLSec = 900
)

// WorkflowBoardStore is the board lifecycle slice AgentWorkflowReconciler uses
// to auto-create, populate and close workflow-kind boards. *boards.WakeDispatcher
// implements it.
type WorkflowBoardStore interface {
	CreateBoard(ctx context.Context, b postgresql.Board, members []postgresql.BoardMember) (*postgresql.Board, error)
	ListBoards(ctx context.Context, f postgresql.BoardFilter) ([]postgresql.Board, error)
	AddBoardMember(ctx context.Context, boardID string, m postgresql.BoardMember) error
	ListBoardMembers(ctx context.Context, boardID string) ([]postgresql.BoardMember, error)
	SetBoardStatus(ctx context.Context, boardID, status string) error
	BoardClosed(ctx context.Context, tenantID, boardID string)
}

var _ WorkflowBoardStore = (*boards.WakeDispatcher)(nil)

// workflowBoardID derives a deterministic board ID for one AgentWorkflow
// instance so concurrent reconciles never create duplicate boards, while a
// deleted-and-recreated workflow (new UID) gets a fresh board.
func workflowBoardID(wf *agentorcav1alpha1.AgentWorkflow) string {
	key := wf.Namespace + "/" + wf.Name
	if wf.UID != "" {
		key += "/" + string(wf.UID)
	}
	sum := sha256.Sum256([]byte(key))
	return "brd-wf-" + hex.EncodeToString(sum[:])[:16]
}

// workflowAgentRefs collects every distinct AgentRef referenced by static steps,
// dynamic steps, and adaptivePolicy.allowedAgentRefs, sorted deterministically.
func workflowAgentRefs(wf *agentorcav1alpha1.AgentWorkflow) []string {
	seen := map[string]bool{}
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref != "" {
			seen[ref] = true
		}
	}
	for i := range wf.Spec.Steps {
		s := &wf.Spec.Steps[i]
		if stepType(s) == agentorcav1alpha1.WorkflowStepTypeAgent {
			add(s.AgentRef)
		}
	}
	for i := range wf.Status.DynamicSteps {
		s := &wf.Status.DynamicSteps[i]
		if stepType(s) == agentorcav1alpha1.WorkflowStepTypeAgent {
			add(s.AgentRef)
		}
	}
	if wf.Spec.AdaptivePolicy != nil {
		for _, ref := range wf.Spec.AdaptivePolicy.AllowedAgentRefs {
			add(ref)
		}
	}
	out := make([]string, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	slices.Sort(out)
	return out
}

// workflowTenantForNamespace resolves the TenantConfig claiming namespace.
func (r *AgentWorkflowReconciler) workflowTenantForNamespace(ctx context.Context, namespace string) (*agentorcav1alpha1.TenantConfig, error) {
	var list agentorcav1alpha1.TenantConfigList
	if err := r.List(ctx, &list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		tc := &list.Items[i]
		if tc.DeletionTimestamp.IsZero() && slices.Contains(tc.Spec.AllowedNamespaces, namespace) && tenancy.TenantIDOf(tc) != "" {
			return tc, nil
		}
	}
	return nil, nil
}

// eligibleWorkflowBoardPeers returns the subset of workflow agent peers that
// are permitted by bilateral board policy to collaborate on one workflow board.
// Isolated or out-of-scope agents are excluded; restricted agents are only
// included when mutually allowed with every other admitted board member.
func eligibleWorkflowBoardPeers(scope boards.TenantScope, peers []boards.Peer, optIn bool) []boards.Peer {
	var nonIsolated []boards.Peer
	for _, p := range peers {
		if boards.CanCommunicate(scope, p, p).Allowed {
			nonIsolated = append(nonIsolated, p)
		}
	}
	if len(nonIsolated) == 0 {
		return nil
	}
	if len(nonIsolated) == 1 {
		if optIn {
			return nonIsolated
		}
		return nil
	}
	// Find the largest mutually-allowed clique starting from the earliest
	// ordered peer with at least one mutual partner, so admission is
	// deterministic and never places a restricted agent alongside a peer it
	// did not allow.
	var best []boards.Peer
	for i, seed := range nonIsolated {
		clique := []boards.Peer{seed}
		for j, cand := range nonIsolated {
			if j == i {
				continue
			}
			ok := true
			for _, m := range clique {
				if !boards.CanCommunicate(scope, m, cand).Allowed {
					ok = false
					break
				}
			}
			if ok {
				clique = append(clique, cand)
			}
		}
		if len(clique) > len(best) {
			best = clique
		}
	}
	if len(best) < 2 && !optIn {
		return nil
	}
	return best
}

// ensureWorkflowBoard creates or updates the workflow's collaboration board
// when board participation applies. It returns the board ID and the set of
// agent names admitted to the board.
func (r *AgentWorkflowReconciler) ensureWorkflowBoard(ctx context.Context, wf *agentorcav1alpha1.AgentWorkflow) (string, map[string]bool, error) {
	if r.Boards == nil || wf.Annotations[workflowBoardOptAnnotation] == "false" {
		return "", nil, nil
	}
	tc, err := r.workflowTenantForNamespace(ctx, wf.Namespace)
	if err != nil {
		return "", nil, fmt.Errorf("resolving tenant for workflow board: %w", err)
	}
	if tc == nil {
		return "", nil, nil
	}
	tid := tenancy.TenantIDOf(tc)
	scope := boards.TenantScopeFromConfig(tc)

	refs := workflowAgentRefs(wf)
	if len(refs) == 0 {
		return "", nil, nil
	}
	peers := make([]boards.Peer, 0, len(refs))
	for _, ref := range refs {
		var agent agentorcav1alpha1.Agent
		if err := r.Get(ctx, client.ObjectKey{Namespace: wf.Namespace, Name: ref}, &agent); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", nil, fmt.Errorf("loading agent %q for workflow board: %w", ref, err)
		}
		peers = append(peers, boards.Peer{Namespace: wf.Namespace, Name: agent.Name, Boards: agent.Spec.Boards})
	}

	optIn := wf.Annotations[workflowBoardOptAnnotation] == annotationTrue
	eligible := eligibleWorkflowBoardPeers(scope, peers, optIn)
	if len(eligible) == 0 {
		return "", nil, nil
	}

	tctx := postgresql.WithTenant(ctx, tid)
	boardID, err := r.findWorkflowBoardID(tctx, wf)
	if err != nil {
		return "", nil, err
	}

	creatorID := wf.Namespace + "/" + wf.Name
	if boardID == "" {
		boardID, err = r.createWorkflowBoard(tctx, wf, tc, tid, creatorID, eligible)
		if err != nil {
			return "", nil, err
		}
	} else if err := r.syncWorkflowBoardMembers(tctx, boardID, creatorID, eligible); err != nil {
		return "", nil, err
	}

	if wf.Annotations[workflowBoardIDAnnotation] != boardID {
		patch := client.MergeFrom(wf.DeepCopy())
		if wf.Annotations == nil {
			wf.Annotations = map[string]string{}
		}
		wf.Annotations[workflowBoardIDAnnotation] = boardID
		if err := r.Patch(ctx, wf, patch); err != nil {
			log.FromContext(ctx).Error(err, "recording workflow board annotation", "board", boardID)
		}
	}

	memberSet := make(map[string]bool, len(eligible))
	for _, p := range eligible {
		memberSet[p.Name] = true
	}
	return boardID, memberSet, nil
}

func (r *AgentWorkflowReconciler) findWorkflowBoardID(tctx context.Context, wf *agentorcav1alpha1.AgentWorkflow) (string, error) {
	if id := wf.Annotations[workflowBoardIDAnnotation]; id != "" {
		return id, nil
	}
	existing, err := r.Boards.ListBoards(tctx, postgresql.BoardFilter{
		Namespace:    wf.Namespace,
		WorkflowName: wf.Name,
		Limit:        10,
	})
	if err != nil {
		return "", fmt.Errorf("checking existing workflow board: %w", err)
	}
	for _, b := range existing {
		if b.Kind == workflowBoardKind && b.Status != postgresql.BoardClosed {
			return b.ID, nil
		}
	}
	return "", nil
}

func (r *AgentWorkflowReconciler) createWorkflowBoard(
	tctx context.Context,
	wf *agentorcav1alpha1.AgentWorkflow,
	tc *agentorcav1alpha1.TenantConfig,
	tid, creatorID string,
	eligible []boards.Peer,
) (string, error) {
	boardID := workflowBoardID(wf)
	maxWakes := agentorcav1alpha1.DefaultMaxWakesPerBoard
	idleTTLSec := int32(workflowBoardDefaultTTLSec)
	if tc.Spec.Boards != nil {
		if tc.Spec.Boards.MaxWakesPerBoard > 0 {
			maxWakes = tc.Spec.Boards.MaxWakesPerBoard
		}
		if tc.Spec.Boards.IdleSandboxTTL != nil && tc.Spec.Boards.IdleSandboxTTL.Duration > 0 {
			idleTTLSec = int32(tc.Spec.Boards.IdleSandboxTTL.Duration / time.Second)
		}
	}
	topic := strings.TrimSpace(wf.Spec.Description)
	if topic == "" {
		topic = "Workflow " + wf.Name
	}
	budgetMax := 0.0
	if wf.Spec.BudgetCap != nil && wf.Spec.BudgetCap.Total != "" {
		budgetMax = parseFloatSafe(wf.Spec.BudgetCap.Total)
	}
	members := make([]postgresql.BoardMember, 0, len(eligible))
	for _, p := range eligible {
		members = append(members, postgresql.BoardMember{
			Namespace: p.Namespace,
			AgentName: p.Name,
			Role:      "read_write",
			AddedBy:   creatorID,
		})
	}
	if _, err := r.Boards.CreateBoard(tctx, postgresql.Board{
		ID:                boardID,
		TenantID:          tid,
		Namespace:         wf.Namespace,
		Topic:             topic,
		Kind:              workflowBoardKind,
		WorkflowName:      wf.Name,
		CreatedByType:     workflowBoardCreatorType,
		CreatedByID:       creatorID,
		Status:            postgresql.BoardOpen,
		MaxWakes:          maxWakes,
		BudgetMaxUSD:      budgetMax,
		IdleSandboxTTLSec: idleTTLSec,
	}, members); err != nil && !errors.Is(err, postgresql.ErrBoardConflict) {
		return "", fmt.Errorf("creating workflow board %s: %w", boardID, err)
	}
	return boardID, nil
}

func (r *AgentWorkflowReconciler) syncWorkflowBoardMembers(tctx context.Context, boardID, creatorID string, eligible []boards.Peer) error {
	existingMembers, err := r.Boards.ListBoardMembers(tctx, boardID)
	if err != nil {
		return fmt.Errorf("listing workflow board members: %w", err)
	}
	have := make(map[string]bool, len(existingMembers))
	for _, m := range existingMembers {
		have[m.Namespace+"/"+m.AgentName] = true
	}
	for _, p := range eligible {
		if have[p.ID()] {
			continue
		}
		if err := r.Boards.AddBoardMember(tctx, boardID, postgresql.BoardMember{
			Namespace: p.Namespace,
			AgentName: p.Name,
			Role:      "read_write",
			AddedBy:   creatorID,
		}); err != nil && !errors.Is(err, postgresql.ErrBoardClosed) {
			return fmt.Errorf("adding agent %s to workflow board %s: %w", p.ID(), boardID, err)
		}
	}
	return nil
}

// cleanupWorkflowBoard closes the workflow's auto-created board and triggers
// board_close wake and idle sandbox cleanup on terminal workflow completion or
// deletion. Safe to call repeatedly.
func (r *AgentWorkflowReconciler) cleanupWorkflowBoard(ctx context.Context, wf *agentorcav1alpha1.AgentWorkflow) {
	if r.Boards == nil {
		return
	}
	logger := log.FromContext(ctx)
	tc, err := r.workflowTenantForNamespace(ctx, wf.Namespace)
	if err != nil || tc == nil {
		return
	}
	tid := tenancy.TenantIDOf(tc)
	tctx := postgresql.WithTenant(ctx, tid)

	var boardIDs []string
	if id := wf.Annotations[workflowBoardIDAnnotation]; id != "" {
		boardIDs = append(boardIDs, id)
	} else if list, err := r.Boards.ListBoards(tctx, postgresql.BoardFilter{
		Namespace:    wf.Namespace,
		WorkflowName: wf.Name,
		Limit:        10,
	}); err == nil {
		for _, b := range list {
			if b.Kind == workflowBoardKind && b.Status != postgresql.BoardClosed {
				boardIDs = append(boardIDs, b.ID)
			}
		}
	}
	for _, id := range boardIDs {
		if err := r.Boards.SetBoardStatus(tctx, id, postgresql.BoardClosed); err != nil {
			if errors.Is(err, postgresql.ErrBoardNotFound) {
				continue // already closed or never created
			}
			logger.Error(err, "closing workflow board", "board", id)
			continue
		}
		r.Boards.BoardClosed(tctx, tid, id)
	}
}
