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

package execution

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ScopeExtractor extracts a tenant scope ("*" for platform, or a tenant ID) from ctx.
// Returning ok=false causes MemoryStore to fail closed with ErrNoTenantScope.
type ScopeExtractor func(ctx context.Context) (scope string, ok bool)

const platformScope = "*"

// MemoryStore is an in-memory ExecutionStore for unit tests. It enforces the
// same tenant isolation, optimistic concurrency, idempotency, and state
// transition invariants as the PostgreSQL implementation.
type MemoryStore struct {
	mu           sync.RWMutex
	runs         map[string]Run
	sessions     map[string]Session
	checkpoints  map[string]Checkpoint
	spend        map[string]SpendTotals
	spendTenants map[string]string
	spendSession map[string]string // runID -> sessionID
	spendIdem    map[string]string // tenantID + "\x00" + idempotencyKey -> runID
	extractScope ScopeExtractor
}

var _ ExecutionStore = (*MemoryStore)(nil)

// NewMemoryStore creates a MemoryStore using extractScope to resolve tenant
// scope from each call's context.
func NewMemoryStore(extractScope ScopeExtractor) *MemoryStore {
	return &MemoryStore{
		runs:         make(map[string]Run),
		sessions:     make(map[string]Session),
		checkpoints:  make(map[string]Checkpoint),
		spend:        make(map[string]SpendTotals),
		spendTenants: make(map[string]string),
		spendSession: make(map[string]string),
		spendIdem:    make(map[string]string),
		extractScope: extractScope,
	}
}

func (m *MemoryStore) resolveScope(ctx context.Context) (string, error) {
	if m.extractScope == nil {
		return "", ErrNoTenantScope
	}
	scope, ok := m.extractScope(ctx)
	if !ok || scope == "" {
		return "", ErrNoTenantScope
	}
	return scope, nil
}

func (m *MemoryStore) visible(scope, rowTenant string) bool {
	if scope == platformScope {
		return true
	}
	return rowTenant != "" && rowTenant == scope
}

func (m *MemoryStore) CreateRun(ctx context.Context, params CreateRunParams) (*Run, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := scope
	if scope == platformScope {
		tenantID = ""
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if params.IdempotencyKey != "" {
		for _, existing := range m.runs {
			if existing.TenantID == tenantID && existing.IdempotencyKey == params.IdempotencyKey {
				cp := cloneRun(existing)
				return &cp, nil
			}
		}
	}

	id := params.ID
	if id == "" {
		id = "run-" + uuid.NewString()
	}
	now := time.Now().UTC()
	run := Run{
		ID:             id,
		TenantID:       tenantID,
		Namespace:      params.Namespace,
		AgentName:      params.AgentName,
		Source:         params.Source,
		DeploymentName: params.DeploymentName,
		WorkflowName:   params.WorkflowName,
		ParentRunID:    params.ParentRunID,
		SessionID:      params.SessionID,
		CRDName:        params.CRDName,
		Status:         RunStatusPending,
		InputPayload:   slices.Clone(params.InputPayload),
		IdempotencyKey: params.IdempotencyKey,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	m.runs[id] = run

	if params.SessionID != "" {
		if sess, ok := m.sessions[params.SessionID]; ok && m.visible(scope, sess.TenantID) {
			sess.ActiveRunID = id
			sess.UpdatedAt = now
			m.sessions[params.SessionID] = sess
		} else if !ok {
			m.sessions[params.SessionID] = Session{
				ID:             params.SessionID,
				TenantID:       tenantID,
				Namespace:      params.Namespace,
				AgentName:      params.AgentName,
				DeploymentName: params.DeploymentName,
				ActiveRunID:    id,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
		}
	}

	cp := cloneRun(run)
	return &cp, nil
}

func (m *MemoryStore) GetRun(ctx context.Context, runID string) (*Run, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	run, ok := m.runs[runID]
	if !ok || !m.visible(scope, run.TenantID) {
		return nil, ErrNotFound
	}
	cp := cloneRun(run)
	return &cp, nil
}

func (m *MemoryStore) ListRuns(ctx context.Context, filter RunFilter) (*RunList, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}

	var cursorTime time.Time
	var cursorID string
	if filter.Cursor != "" {
		cursorTime, cursorID, err = DecodeCursor(filter.Cursor)
		if err != nil {
			return nil, err
		}
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var matched []Run
	for _, r := range m.runs {
		if !m.visible(scope, r.TenantID) {
			continue
		}
		if filter.Namespace != "" && r.Namespace != filter.Namespace {
			continue
		}
		if filter.AgentName != "" && r.AgentName != filter.AgentName {
			continue
		}
		if filter.DeploymentName != "" && r.DeploymentName != filter.DeploymentName {
			continue
		}
		if filter.WorkflowName != "" && r.WorkflowName != filter.WorkflowName {
			continue
		}
		if filter.SessionID != "" && r.SessionID != filter.SessionID {
			continue
		}
		if filter.ParentRunID != "" && r.ParentRunID != filter.ParentRunID {
			continue
		}
		if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, r.Status) {
			continue
		}
		if !cursorTime.IsZero() {
			if r.CreatedAt.After(cursorTime) || (r.CreatedAt.Equal(cursorTime) && r.ID >= cursorID) {
				continue
			}
		}
		matched = append(matched, cloneRun(r))
	}

	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID > matched[j].ID
	})

	out := &RunList{}
	if len(matched) > limit {
		out.Items = matched[:limit]
		last := out.Items[len(out.Items)-1]
		out.NextCursor = EncodeCursor(last.CreatedAt, last.ID)
	} else {
		out.Items = matched
	}
	return out, nil
}

func (m *MemoryStore) TransitionRun(ctx context.Context, tr RunTransition) (*Run, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	run, ok := m.runs[tr.RunID]
	if !ok || !m.visible(scope, run.TenantID) {
		return nil, ErrNotFound
	}
	if tr.ExpectedVersion > 0 && run.Version != tr.ExpectedVersion {
		return nil, ErrConflict
	}
	if !ValidTransition(run.Status, tr.ToStatus) {
		return nil, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, run.Status, tr.ToStatus)
	}

	now := time.Now().UTC()
	run.Status = tr.ToStatus
	if tr.StatusMessage != "" {
		run.StatusMessage = tr.StatusMessage
	}
	if tr.OutputPayload != nil {
		run.OutputPayload = slices.Clone(tr.OutputPayload)
	}
	run.Version++
	run.UpdatedAt = now
	if tr.ToStatus.IsTerminal() {
		run.CompletedAt = &now
	}
	m.runs[tr.RunID] = run

	cp := cloneRun(run)
	return &cp, nil
}

func (m *MemoryStore) UpsertCRDRun(ctx context.Context, run Run) (*Run, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	if scope != platformScope {
		run.TenantID = scope
	}
	run.Source = RunSourceCRD
	if run.ID == "" {
		run.ID = fmt.Sprintf("crd:%s/%s", run.Namespace, run.CRDName)
	}
	now := time.Now().UTC()
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
	run.UpdatedAt = now

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.runs[run.ID]; ok {
		if !m.visible(scope, existing.TenantID) {
			return nil, ErrConflict
		}
		run.Version = existing.Version + 1
		run.CreatedAt = existing.CreatedAt
	} else {
		run.Version = 1
	}
	m.runs[run.ID] = cloneRun(run)
	cp := cloneRun(run)
	return &cp, nil
}

func (m *MemoryStore) EnsureSession(ctx context.Context, sessionID, namespace, agentName, deploymentName string) (*Session, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := scope
	if scope == platformScope {
		tenantID = ""
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	if existing, ok := m.sessions[sessionID]; ok {
		if !m.visible(scope, existing.TenantID) {
			return nil, ErrConflict
		}
		existing.UpdatedAt = now
		m.sessions[sessionID] = existing
		return &existing, nil
	}
	sess := Session{
		ID:             sessionID,
		TenantID:       tenantID,
		Namespace:      namespace,
		AgentName:      agentName,
		DeploymentName: deploymentName,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	m.sessions[sessionID] = sess
	return &sess, nil
}

func (m *MemoryStore) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	sess, ok := m.sessions[sessionID]
	if !ok || !m.visible(scope, sess.TenantID) {
		return nil, ErrNotFound
	}
	return &sess, nil
}

func (m *MemoryStore) SaveCheckpoint(ctx context.Context, cp Checkpoint) (*Checkpoint, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := scope
	if scope == platformScope {
		tenantID = cp.TenantID
	} else if cp.TenantID != "" && cp.TenantID != scope {
		return nil, ErrConflict
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if cp.ID == "" {
		cp.ID = "cp-" + uuid.NewString()
	}
	cp.TenantID = tenantID
	if cp.Version <= 0 {
		var maxVer int64
		for _, existing := range m.checkpoints {
			if existing.TenantID == tenantID && ((cp.SessionID != "" && existing.SessionID == cp.SessionID) || (cp.SessionID == "" && existing.RunID == cp.RunID)) {
				if existing.Version > maxVer {
					maxVer = existing.Version
				}
			}
		}
		cp.Version = maxVer + 1
	}
	cp.CreatedAt = time.Now().UTC()
	cp.MessagesZstd = slices.Clone(cp.MessagesZstd)
	m.checkpoints[cp.ID] = cp

	if cp.SessionID != "" {
		if sess, ok := m.sessions[cp.SessionID]; ok && m.visible(scope, sess.TenantID) {
			sess.LatestCheckpointID = cp.ID
			sess.UpdatedAt = cp.CreatedAt
			m.sessions[cp.SessionID] = sess
		}
	}

	out := cp
	out.MessagesZstd = slices.Clone(cp.MessagesZstd)
	return &out, nil
}

func (m *MemoryStore) LoadLatestCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var latest *Checkpoint
	for _, cp := range m.checkpoints {
		if !m.visible(scope, cp.TenantID) {
			continue
		}
		if cp.SessionID != sessionID && cp.RunID != sessionID {
			continue
		}
		if latest == nil || cp.Version > latest.Version || (cp.Version == latest.Version && cp.CreatedAt.After(latest.CreatedAt)) {
			c := cp
			latest = &c
		}
	}
	if latest == nil {
		return nil, ErrNotFound
	}
	latest.MessagesZstd = slices.Clone(latest.MessagesZstd)
	return latest, nil
}

func (m *MemoryStore) LoadCheckpointByID(ctx context.Context, checkpointID string) (*Checkpoint, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	cp, ok := m.checkpoints[checkpointID]
	if !ok || !m.visible(scope, cp.TenantID) {
		return nil, ErrNotFound
	}
	cp.MessagesZstd = slices.Clone(cp.MessagesZstd)
	return &cp, nil
}

func (m *MemoryStore) RecordSpend(ctx context.Context, delta SpendDelta, maxBudgetUSD float64) (*SpendTotals, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	if delta.RunID == "" {
		return nil, fmt.Errorf("execution: runID is required for RecordSpend")
	}
	tenantID := scope
	if scope == platformScope {
		tenantID = ""
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if existingTenant, ok := m.spendTenants[delta.RunID]; ok && !m.visible(scope, existingTenant) {
		return nil, ErrNotFound
	}

	if delta.IdempotencyKey != "" {
		idemKey := tenantID + "\x00" + delta.IdempotencyKey
		if _, seen := m.spendIdem[idemKey]; seen {
			tot := m.spend[delta.RunID]
			return &tot, nil
		}
	}

	cur := m.spend[delta.RunID]
	if cur.RunID == "" {
		cur.RunID = delta.RunID
	}
	if maxBudgetUSD > 0 && cur.TotalCostUSD+delta.CostUSD > maxBudgetUSD {
		return nil, ErrBudgetExceeded
	}

	now := time.Now().UTC()
	cur.TotalCostUSD += delta.CostUSD
	cur.PromptTokens += delta.PromptTokens
	cur.CompletionTokens += delta.CompletionTokens
	cur.UpdatedAt = now
	m.spend[delta.RunID] = cur
	if _, ok := m.spendTenants[delta.RunID]; !ok {
		if r, exists := m.runs[delta.RunID]; exists && r.TenantID != "" {
			m.spendTenants[delta.RunID] = r.TenantID
		} else {
			m.spendTenants[delta.RunID] = tenantID
		}
	}
	sessID := delta.SessionID
	if sessID == "" {
		if r, exists := m.runs[delta.RunID]; exists {
			sessID = r.SessionID
		}
	}
	if m.spendSession[delta.RunID] == "" && sessID != "" {
		m.spendSession[delta.RunID] = sessID
	}
	if delta.IdempotencyKey != "" {
		m.spendIdem[tenantID+"\x00"+delta.IdempotencyKey] = delta.RunID
	}
	if r, exists := m.runs[delta.RunID]; exists && m.visible(scope, r.TenantID) {
		r.CostUSD = cur.TotalCostUSD
		r.UpdatedAt = now
		m.runs[delta.RunID] = r
	}
	return &cur, nil
}

func (m *MemoryStore) GetSpend(ctx context.Context, runID string) (*SpendTotals, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	tot, ok := m.spend[runID]
	if !ok {
		return nil, ErrNotFound
	}
	if !m.visible(scope, m.spendTenants[runID]) {
		return nil, ErrNotFound
	}
	return &tot, nil
}

func (m *MemoryStore) GetSessionSpend(ctx context.Context, sessionID string) (*SpendTotals, error) {
	scope, err := m.resolveScope(ctx)
	if err != nil {
		return nil, err
	}
	if sessionID == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var agg SpendTotals
	found := false
	for runID, sessID := range m.spendSession {
		if sessID != sessionID || !m.visible(scope, m.spendTenants[runID]) {
			continue
		}
		tot, ok := m.spend[runID]
		if !ok {
			continue
		}
		found = true
		agg.TotalCostUSD += tot.TotalCostUSD
		agg.PromptTokens += tot.PromptTokens
		agg.CompletionTokens += tot.CompletionTokens
		if tot.UpdatedAt.After(agg.UpdatedAt) {
			agg.UpdatedAt = tot.UpdatedAt
		}
	}
	if !found {
		return nil, ErrNotFound
	}
	return &agg, nil
}

func cloneRun(r Run) Run {
	r.InputPayload = slices.Clone(r.InputPayload)
	r.OutputPayload = slices.Clone(r.OutputPayload)
	if r.CompletedAt != nil {
		t := *r.CompletedAt
		r.CompletedAt = &t
	}
	return r
}
