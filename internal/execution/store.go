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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrNoTenantScope     = errors.New("execution: missing tenant scope in context")
	ErrNotFound          = errors.New("execution: resource not found")
	ErrConflict          = errors.New("execution: optimistic lock or state conflict")
	ErrBudgetExceeded    = errors.New("execution: spend budget exceeded")
	ErrInvalidTransition = errors.New("execution: invalid run status transition")
	ErrNotImplemented    = errors.New("execution: not implemented in current phase")
)

type RunStatus string

const (
	RunStatusPending         RunStatus = "Pending"
	RunStatusRunning         RunStatus = "Running"
	RunStatusWaitingForInput RunStatus = "WaitingForInput"
	RunStatusSucceeded       RunStatus = "Succeeded"
	RunStatusFailed          RunStatus = "Failed"
	RunStatusCancelled       RunStatus = "Cancelled"
)

// IsTerminal reports whether s is a terminal run status.
func (s RunStatus) IsTerminal() bool {
	return s == RunStatusSucceeded || s == RunStatusFailed || s == RunStatusCancelled
}

// ValidTransition reports whether transitioning a run from -> to is allowed.
func ValidTransition(from, to RunStatus) bool {
	if from == to {
		return false
	}
	switch from {
	case RunStatusPending:
		return to == RunStatusRunning || to == RunStatusFailed || to == RunStatusCancelled
	case RunStatusRunning:
		return to == RunStatusWaitingForInput || to == RunStatusSucceeded || to == RunStatusFailed || to == RunStatusCancelled
	case RunStatusWaitingForInput:
		return to == RunStatusRunning || to == RunStatusSucceeded || to == RunStatusFailed || to == RunStatusCancelled
	default:
		return false
	}
}

type RunSource string

const (
	RunSourceDeploymentAPI RunSource = "deployment_api"
	RunSourceWorkflowStep  RunSource = "workflow_step"
	RunSourceToolSpawn     RunSource = "tool_spawn"
	RunSourceCRD           RunSource = "crd" // Declarative kubectl-applied AgentRun
	RunSourceSchedule      RunSource = "schedule"
)

type Run struct {
	ID             string
	TenantID       string // Populated from ctx on write; verified by RLS on read
	Namespace      string
	AgentName      string
	Source         RunSource
	DeploymentName string // Optional
	WorkflowName   string // Optional
	ParentRunID    string // Optional (for _spawn or workflow steps)
	SessionID      string // Groups multi-turn runs (replaces PriorRunRef/LastRunRef chains)
	CRDName        string // Populated only when Source == RunSourceCRD
	Status         RunStatus
	StatusMessage  string
	InputPayload   []byte // JSON or ref; avoid storing unbounded blobs if externalized
	OutputPayload  []byte
	IdempotencyKey string
	Version        int64 // Optimistic concurrency version
	CostUSD        float64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

type CreateRunParams struct {
	ID             string // Optional; generated when empty
	Namespace      string
	AgentName      string
	Source         RunSource
	DeploymentName string
	WorkflowName   string
	ParentRunID    string
	SessionID      string
	CRDName        string
	InputPayload   []byte
	IdempotencyKey string
}

type RunTransition struct {
	RunID           string
	ExpectedVersion int64
	ToStatus        RunStatus
	StatusMessage   string
	OutputPayload   []byte
}

type RunFilter struct {
	Namespace      string
	AgentName      string
	DeploymentName string
	WorkflowName   string
	SessionID      string
	ParentRunID    string
	Statuses       []RunStatus
	Limit          int
	Cursor         string // Opaque keyset pagination cursor (created_at, id)
}

type RunList struct {
	Items      []Run
	NextCursor string
}

type Session struct {
	ID                 string
	TenantID           string
	Namespace          string
	AgentName          string
	DeploymentName     string
	ActiveRunID        string
	LatestCheckpointID string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Checkpoint represents an immutable, versioned conversation snapshot (Phase 2).
// ParentCheckpointID enables future session branching/forking without duplicating pods.
type Checkpoint struct {
	ID                 string
	TenantID           string
	RunID              string
	SessionID          string
	ParentCheckpointID string
	Version            int64
	MessagesZstd       []byte // zstd-compressed conversation history
	SummaryText        string // Compaction summary when context approaches limit
	ContextTokens      int64
	CreatedAt          time.Time
}

type SpendDelta struct {
	RunID            string
	SessionID        string
	CostUSD          float64
	PromptTokens     int64
	CompletionTokens int64
	Provider         string
	Model            string
	IdempotencyKey   string // Prevents double-charging on router retry
}

type SpendTotals struct {
	RunID            string
	TotalCostUSD     float64
	PromptTokens     int64
	CompletionTokens int64
	UpdatedAt        time.Time
}

// ExecutionStore is the single authoritative interface for execution lifecycle,
// durable checkpoints, and spend accounting. All methods require a tenant-scoped
// context (or explicitly vetted platform scope for cluster-wide controllers).
type ExecutionStore interface {
	// --- Phase 1: Runs & Sessions ---
	CreateRun(ctx context.Context, params CreateRunParams) (*Run, error)
	GetRun(ctx context.Context, runID string) (*Run, error)
	ListRuns(ctx context.Context, filter RunFilter) (*RunList, error)
	TransitionRun(ctx context.Context, tr RunTransition) (*Run, error)

	// UpsertCRDRun mirrors a declarative AgentRun CRD into Postgres so UI/aoctl
	// have a unified view without moving interactive runs into etcd.
	UpsertCRDRun(ctx context.Context, run Run) (*Run, error)

	EnsureSession(ctx context.Context, sessionID, namespace, agentName, deploymentName string) (*Session, error)
	GetSession(ctx context.Context, sessionID string) (*Session, error)

	// --- Phase 2: Durable Checkpoints & Spend (migrated from Redis) ---
	SaveCheckpoint(ctx context.Context, cp Checkpoint) (*Checkpoint, error)
	LoadLatestCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error)
	LoadCheckpointByID(ctx context.Context, checkpointID string) (*Checkpoint, error)

	// RecordSpend atomically increments spend and enforces budget limits if maxBudgetUSD > 0.
	// Returns ErrBudgetExceeded without mutating totals when the cap would be breached.
	RecordSpend(ctx context.Context, delta SpendDelta, maxBudgetUSD float64) (*SpendTotals, error)
	GetSpend(ctx context.Context, runID string) (*SpendTotals, error)
	GetSessionSpend(ctx context.Context, sessionID string) (*SpendTotals, error)
}

type runCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        string    `json:"id"`
}

// EncodeCursor encodes a keyset pagination cursor for (created_at, id).
func EncodeCursor(createdAt time.Time, id string) string {
	b, _ := json.Marshal(runCursor{CreatedAt: createdAt.UTC(), ID: id})
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor decodes an opaque keyset pagination cursor.
func DecodeCursor(cursor string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid cursor encoding: %w", err)
	}
	var c runCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.ID == "" || c.CreatedAt.IsZero() {
		return time.Time{}, "", errors.New("invalid cursor payload")
	}
	return c.CreatedAt.UTC(), c.ID, nil
}
