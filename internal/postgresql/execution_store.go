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

package postgresql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/heddles/agent-orca/internal/execution"
)

// ExecutionStore implements execution.ExecutionStore on top of Store using
// transaction-scoped PostgreSQL FORCE Row-Level Security (migration 0033).
// It is exposed as a separate view type so GetRun(ctx, runID) does not collide
// with (*Store).GetRun(ctx, namespace, name) for archived_runs.
type ExecutionStore struct {
	store *Store
}

var _ execution.ExecutionStore = (*ExecutionStore)(nil)

// ExecutionStore returns an execution.ExecutionStore backed by this PostgreSQL Store.
// Returns nil when s is nil.
func (s *Store) ExecutionStore() *ExecutionStore {
	if s == nil {
		return nil
	}
	return &ExecutionStore{store: s}
}

func mapScopeErr(err error) error {
	if errors.Is(err, ErrNoTenantScope) {
		return fmt.Errorf("%w: %w", execution.ErrNoTenantScope, err)
	}
	return err
}

func (e *ExecutionStore) CreateRun(ctx context.Context, params execution.CreateRunParams) (*execution.Run, error) {
	if params.Namespace == "" || params.AgentName == "" || params.Source == "" {
		return nil, fmt.Errorf("execution: namespace, agentName, and source are required")
	}

	var out execution.Run
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		tenantID, err := rowTenant(scope, "")
		if err != nil {
			return err
		}

		// Idempotency check inside the tenant-scoped transaction.
		if params.IdempotencyKey != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT id, tenant_id, namespace, agent_name, source,
				       deployment_name, workflow_name, parent_run_id, session_id, crd_name,
				       status, status_message, input_payload, output_payload,
				       idempotency_key, version, cost_usd, created_at, updated_at, completed_at
				FROM runs
				WHERE tenant_id = $1 AND idempotency_key = $2`,
				tenantID, params.IdempotencyKey)
			existing, err := scanExecutionRun(row)
			if err == nil {
				out = existing
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		id := params.ID
		if id == "" {
			id = "run-" + uuid.NewString()
		}

		// Insert run and conditionally upsert session active_run_id in one CTE round trip.
		row := tx.QueryRowContext(ctx, `
			WITH inserted AS (
				INSERT INTO runs (
					id, tenant_id, namespace, agent_name, source,
					deployment_name, workflow_name, parent_run_id, session_id, crd_name,
					status, input_payload, idempotency_key
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7, $8, $9, $10,
					$11, $12, $13
				)
				RETURNING id, tenant_id, namespace, agent_name, source,
				          deployment_name, workflow_name, parent_run_id, session_id, crd_name,
				          status, status_message, input_payload, output_payload,
				          idempotency_key, version, cost_usd, created_at, updated_at, completed_at
			),
			upsert_session AS (
				INSERT INTO sessions (id, tenant_id, namespace, agent_name, deployment_name, active_run_id)
				SELECT i.session_id, i.tenant_id, i.namespace, i.agent_name, i.deployment_name, i.id
				FROM inserted i
				WHERE i.session_id <> ''
				ON CONFLICT (id) DO UPDATE SET
					active_run_id = EXCLUDED.active_run_id,
					updated_at = now()
			)
			SELECT id, tenant_id, namespace, agent_name, source,
			       deployment_name, workflow_name, parent_run_id, session_id, crd_name,
			       status, status_message, input_payload, output_payload,
			       idempotency_key, version, cost_usd, created_at, updated_at, completed_at
			FROM inserted`,
			id, tenantID, params.Namespace, params.AgentName, string(params.Source),
			params.DeploymentName, params.WorkflowName, params.ParentRunID, params.SessionID, params.CRDName,
			string(execution.RunStatusPending), params.InputPayload, params.IdempotencyKey,
		)
		created, err := scanExecutionRun(row)
		if err != nil {
			return fmt.Errorf("inserting run: %w", err)
		}

		out = created
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) GetRun(ctx context.Context, runID string) (*execution.Run, error) {
	var out execution.Run
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		row := tx.QueryRowContext(ctx, `
			SELECT id, tenant_id, namespace, agent_name, source,
			       deployment_name, workflow_name, parent_run_id, session_id, crd_name,
			       status, status_message, input_payload, output_payload,
			       idempotency_key, version, cost_usd, created_at, updated_at, completed_at
			FROM runs
			WHERE id = $1`,
			runID,
		)
		r, err := scanExecutionRun(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}
		out = r
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) ListRuns(ctx context.Context, filter execution.RunFilter) (*execution.RunList, error) {
	var cursorTime time.Time
	var cursorID string
	if filter.Cursor != "" {
		var err error
		cursorTime, cursorID, err = execution.DecodeCursor(filter.Cursor)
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

	var result execution.RunList
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		var conds []string
		var args []any
		add := func(v any) string {
			args = append(args, v)
			return fmt.Sprintf("$%d", len(args))
		}

		if c, ok := tenantFilter(scope, "", add); ok {
			conds = append(conds, c)
		}
		if filter.Namespace != "" {
			conds = append(conds, "namespace = "+add(filter.Namespace))
		}
		if filter.AgentName != "" {
			conds = append(conds, "agent_name = "+add(filter.AgentName))
		}
		if filter.DeploymentName != "" {
			conds = append(conds, "deployment_name = "+add(filter.DeploymentName))
		}
		if filter.WorkflowName != "" {
			conds = append(conds, "workflow_name = "+add(filter.WorkflowName))
		}
		if filter.SessionID != "" {
			conds = append(conds, "session_id = "+add(filter.SessionID))
		}
		if filter.ParentRunID != "" {
			conds = append(conds, "parent_run_id = "+add(filter.ParentRunID))
		}
		if len(filter.Statuses) > 0 {
			placeholders := make([]string, len(filter.Statuses))
			for i, st := range filter.Statuses {
				placeholders[i] = add(string(st))
			}
			conds = append(conds, "status IN ("+strings.Join(placeholders, ",")+")")
		}
		if !cursorTime.IsZero() {
			tPh := add(cursorTime)
			idPh := add(cursorID)
			conds = append(conds, fmt.Sprintf("(created_at, id) < (%s, %s)", tPh, idPh))
		}

		where := ""
		if len(conds) > 0 {
			where = "WHERE " + strings.Join(conds, " AND ")
		}

		query := fmt.Sprintf(`
			SELECT id, tenant_id, namespace, agent_name, source,
			       deployment_name, workflow_name, parent_run_id, session_id, crd_name,
			       status, status_message, input_payload, output_payload,
			       idempotency_key, version, cost_usd, created_at, updated_at, completed_at
			FROM runs
			%s
			ORDER BY created_at DESC, id DESC
			LIMIT %s`, where, add(limit+1))

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("listing runs: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var items []execution.Run
		for rows.Next() {
			r, err := scanExecutionRun(rows)
			if err != nil {
				return err
			}
			items = append(items, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if len(items) > limit {
			result.Items = items[:limit]
			last := result.Items[len(result.Items)-1]
			result.NextCursor = execution.EncodeCursor(last.CreatedAt, last.ID)
		} else {
			result.Items = items
		}
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &result, nil
}

func (e *ExecutionStore) TransitionRun(ctx context.Context, tr execution.RunTransition) (*execution.Run, error) {
	var out execution.Run
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		var curStatus string
		var curVersion int64
		err := tx.QueryRowContext(ctx, `
			SELECT status, version
			FROM runs
			WHERE id = $1
			FOR UPDATE`,
			tr.RunID,
		).Scan(&curStatus, &curVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}

		if tr.ExpectedVersion > 0 && curVersion != tr.ExpectedVersion {
			return execution.ErrConflict
		}
		if !execution.ValidTransition(execution.RunStatus(curStatus), tr.ToStatus) {
			return fmt.Errorf("%w: %s -> %s", execution.ErrInvalidTransition, curStatus, tr.ToStatus)
		}

		var completedExpr string
		if tr.ToStatus.IsTerminal() {
			completedExpr = "COALESCE(completed_at, now())"
		} else {
			completedExpr = "completed_at"
		}

		query := fmt.Sprintf(`
			UPDATE runs
			SET status = $1,
			    status_message = CASE WHEN $2 <> '' THEN $2 ELSE status_message END,
			    output_payload = COALESCE($3, output_payload),
			    version = version + 1,
			    updated_at = now(),
			    completed_at = %s
			WHERE id = $4 AND version = $5
			RETURNING id, tenant_id, namespace, agent_name, source,
			          deployment_name, workflow_name, parent_run_id, session_id, crd_name,
			          status, status_message, input_payload, output_payload,
			          idempotency_key, version, cost_usd, created_at, updated_at, completed_at`,
			completedExpr,
		)

		row := tx.QueryRowContext(ctx, query,
			string(tr.ToStatus), tr.StatusMessage, tr.OutputPayload, tr.RunID, curVersion,
		)
		updated, err := scanExecutionRun(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrConflict
		}
		if err != nil {
			return err
		}
		out = updated
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) UpsertCRDRun(ctx context.Context, run execution.Run) (*execution.Run, error) {
	if run.Namespace == "" || run.CRDName == "" {
		return nil, fmt.Errorf("execution: namespace and crdName are required for UpsertCRDRun")
	}

	var out execution.Run
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		tenantID, err := rowTenant(scope, run.TenantID)
		if err != nil {
			return err
		}
		id := run.ID
		if id == "" {
			id = fmt.Sprintf("crd:%s/%s", run.Namespace, run.CRDName)
		}
		status := run.Status
		if status == "" {
			status = execution.RunStatusPending
		}

		row := tx.QueryRowContext(ctx, `
			INSERT INTO runs (
				id, tenant_id, namespace, agent_name, source,
				deployment_name, workflow_name, parent_run_id, session_id, crd_name,
				status, status_message, input_payload, output_payload, cost_usd, completed_at
			) VALUES (
				$1, $2, $3, $4, 'crd',
				$5, $6, $7, $8, $9,
				$10, $11, $12, $13, $14, $15
			)
			ON CONFLICT (tenant_id, namespace, crd_name) WHERE source = 'crd' AND crd_name <> ''
			DO UPDATE SET
				agent_name = EXCLUDED.agent_name,
				deployment_name = EXCLUDED.deployment_name,
				workflow_name = EXCLUDED.workflow_name,
				parent_run_id = EXCLUDED.parent_run_id,
				session_id = EXCLUDED.session_id,
				status = EXCLUDED.status,
				status_message = EXCLUDED.status_message,
				input_payload = COALESCE(EXCLUDED.input_payload, runs.input_payload),
				output_payload = COALESCE(EXCLUDED.output_payload, runs.output_payload),
				cost_usd = EXCLUDED.cost_usd,
				completed_at = COALESCE(EXCLUDED.completed_at, runs.completed_at),
				version = runs.version + 1,
				updated_at = now()
			RETURNING id, tenant_id, namespace, agent_name, source,
			          deployment_name, workflow_name, parent_run_id, session_id, crd_name,
			          status, status_message, input_payload, output_payload,
			          idempotency_key, version, cost_usd, created_at, updated_at, completed_at`,
			id, tenantID, run.Namespace, run.AgentName,
			run.DeploymentName, run.WorkflowName, run.ParentRunID, run.SessionID, run.CRDName,
			string(status), run.StatusMessage, run.InputPayload, run.OutputPayload, run.CostUSD, run.CompletedAt,
		)
		upserted, err := scanExecutionRun(row)
		if err != nil {
			return fmt.Errorf("upserting CRD run: %w", err)
		}
		out = upserted
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) EnsureSession(ctx context.Context, sessionID, namespace, agentName, deploymentName string) (*execution.Session, error) {
	if sessionID == "" || namespace == "" || agentName == "" {
		return nil, fmt.Errorf("execution: sessionID, namespace, and agentName are required")
	}

	var out execution.Session
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		tenantID, err := rowTenant(scope, "")
		if err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx, `
			INSERT INTO sessions (id, tenant_id, namespace, agent_name, deployment_name)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET
				updated_at = now()
			RETURNING id, tenant_id, namespace, agent_name, deployment_name,
			          active_run_id, latest_checkpoint_id, created_at, updated_at`,
			sessionID, tenantID, namespace, agentName, deploymentName,
		)
		sess, err := scanExecutionSession(row)
		if err != nil {
			return fmt.Errorf("ensuring session: %w", err)
		}
		out = sess
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) GetSession(ctx context.Context, sessionID string) (*execution.Session, error) {
	var out execution.Session
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		row := tx.QueryRowContext(ctx, `
			SELECT id, tenant_id, namespace, agent_name, deployment_name,
			       active_run_id, latest_checkpoint_id, created_at, updated_at
			FROM sessions
			WHERE id = $1`,
			sessionID,
		)
		sess, err := scanExecutionSession(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}
		out = sess
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

// --- Phase 2: Durable Checkpoints & Spend (migrated from Redis) ---

func (e *ExecutionStore) SaveCheckpoint(ctx context.Context, cp execution.Checkpoint) (*execution.Checkpoint, error) {
	if cp.RunID == "" && cp.SessionID == "" {
		return nil, fmt.Errorf("execution: runID or sessionID is required for SaveCheckpoint")
	}

	var out execution.Checkpoint
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		tenantID, err := rowTenant(scope, cp.TenantID)
		if err != nil {
			return err
		}
		id := cp.ID
		if id == "" {
			id = "cp-" + uuid.NewString()
		}
		msgs := cp.MessagesZstd
		if msgs == nil {
			msgs = []byte{}
		}

		// Compute next version (when <= 0), insert checkpoint without returning
		// messages_zstd over the wire, and update sessions.latest_checkpoint_id in one CTE.
		var savedID string
		var savedVersion int64
		var createdAt time.Time
		if err := tx.QueryRowContext(ctx, `
			WITH next_ver AS (
				SELECT CASE
					WHEN $6::bigint > 0 THEN $6::bigint
					WHEN $4::text <> '' THEN COALESCE((SELECT MAX(version) FROM run_checkpoints WHERE session_id = $4), 0) + 1
					ELSE COALESCE((SELECT MAX(version) FROM run_checkpoints WHERE run_id = $3), 0) + 1
				END AS v
			),
			inserted AS (
				INSERT INTO run_checkpoints (
					id, tenant_id, run_id, session_id, parent_checkpoint_id,
					version, messages_zstd, summary_text, context_tokens
				)
				SELECT $1, $2, $3, $4, $5, nv.v, $7, $8, $9
				FROM next_ver nv
				RETURNING id, version, created_at
			),
			upd_session AS (
				UPDATE sessions
				SET latest_checkpoint_id = inserted.id,
				    updated_at = now()
				FROM inserted
				WHERE $4::text <> '' AND sessions.id = $4
			)
			SELECT id, version, created_at FROM inserted`,
			id, tenantID, cp.RunID, cp.SessionID, cp.ParentCheckpointID,
			cp.Version, msgs, cp.SummaryText, cp.ContextTokens,
		).Scan(&savedID, &savedVersion, &createdAt); err != nil {
			return fmt.Errorf("inserting checkpoint: %w", err)
		}

		saved := cp
		saved.ID = savedID
		saved.TenantID = tenantID
		saved.Version = savedVersion
		saved.MessagesZstd = msgs
		saved.CreatedAt = createdAt
		out = saved
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) LoadLatestCheckpoint(ctx context.Context, sessionID string) (*execution.Checkpoint, error) {
	var out execution.Checkpoint
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		row := tx.QueryRowContext(ctx, `
			SELECT id, tenant_id, run_id, session_id, parent_checkpoint_id,
			       version, messages_zstd, summary_text, context_tokens, created_at
			FROM run_checkpoints
			WHERE session_id = $1 OR run_id = $1
			ORDER BY version DESC, created_at DESC
			LIMIT 1`,
			sessionID,
		)
		cp, err := scanExecutionCheckpoint(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}
		out = cp
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) LoadCheckpointByID(ctx context.Context, checkpointID string) (*execution.Checkpoint, error) {
	var out execution.Checkpoint
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		row := tx.QueryRowContext(ctx, `
			SELECT id, tenant_id, run_id, session_id, parent_checkpoint_id,
			       version, messages_zstd, summary_text, context_tokens, created_at
			FROM run_checkpoints
			WHERE id = $1`,
			checkpointID,
		)
		cp, err := scanExecutionCheckpoint(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}
		out = cp
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) RecordSpend(ctx context.Context, delta execution.SpendDelta, maxBudgetUSD float64) (*execution.SpendTotals, error) {
	if delta.RunID == "" {
		return nil, fmt.Errorf("execution: runID is required for RecordSpend")
	}

	var out execution.SpendTotals
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		tenantID, err := rowTenant(scope, "")
		if err != nil {
			return err
		}

		// Collapse idempotency claim, atomic run_spend upsert + budget check, runs.cost_usd
		// sync, and idempotent readback into a single CTE round trip.
		eventID := "sp-" + uuid.NewString()
		row := tx.QueryRowContext(ctx, `
			WITH claim_event AS (
				INSERT INTO run_spend_events (
					id, tenant_id, run_id, session_id,
					cost_usd, prompt_tokens, completion_tokens,
					provider, model, idempotency_key
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (tenant_id, idempotency_key) WHERE idempotency_key <> '' DO NOTHING
				RETURNING id
			),
			upserted AS (
				INSERT INTO run_spend (
					run_id, tenant_id, session_id,
					total_cost_usd, prompt_tokens, completion_tokens, updated_at
				)
				SELECT $3, $2, $4, $5, $6, $7, now()
				FROM claim_event
				WHERE $11::double precision <= 0 OR $5 <= $11::double precision
				ON CONFLICT (run_id) DO UPDATE SET
					session_id        = COALESCE(NULLIF(run_spend.session_id, ''), EXCLUDED.session_id),
					total_cost_usd    = run_spend.total_cost_usd + EXCLUDED.total_cost_usd,
					prompt_tokens     = run_spend.prompt_tokens + EXCLUDED.prompt_tokens,
					completion_tokens = run_spend.completion_tokens + EXCLUDED.completion_tokens,
					updated_at        = now()
				WHERE $11::double precision <= 0
				   OR (run_spend.total_cost_usd + EXCLUDED.total_cost_usd) <= $11::double precision
				RETURNING run_id, total_cost_usd, prompt_tokens, completion_tokens, updated_at
			),
			synced_run AS (
				UPDATE runs
				SET cost_usd = u.total_cost_usd, updated_at = now()
				FROM upserted u
				WHERE runs.id = u.run_id
			)
			SELECT run_id, total_cost_usd, prompt_tokens, completion_tokens, updated_at
			FROM upserted
			UNION ALL
			SELECT rs.run_id, rs.total_cost_usd, rs.prompt_tokens, rs.completion_tokens, rs.updated_at
			FROM run_spend rs
			WHERE rs.run_id = $3
			  AND NOT EXISTS (SELECT 1 FROM claim_event)`,
			eventID, tenantID, delta.RunID, delta.SessionID,
			delta.CostUSD, delta.PromptTokens, delta.CompletionTokens,
			delta.Provider, delta.Model, delta.IdempotencyKey, maxBudgetUSD,
		)
		tot, err := scanSpendTotals(row)
		if errors.Is(err, sql.ErrNoRows) {
			// Distinguish budget breach from the rare concurrent duplicate-key race where
			// another transaction committed the same idempotency_key mid-statement.
			if delta.IdempotencyKey != "" {
				raceRow := tx.QueryRowContext(ctx, `
					SELECT rs.run_id, rs.total_cost_usd, rs.prompt_tokens, rs.completion_tokens, rs.updated_at
					FROM run_spend rs
					JOIN run_spend_events e ON e.run_id = rs.run_id
					WHERE e.tenant_id = $1 AND e.idempotency_key = $2 AND e.id <> $3`,
					tenantID, delta.IdempotencyKey, eventID,
				)
				if raceTot, raceErr := scanSpendTotals(raceRow); raceErr == nil {
					out = raceTot
					return nil
				} else if !errors.Is(raceErr, sql.ErrNoRows) {
					return raceErr
				}
			}
			return execution.ErrBudgetExceeded
		}
		if err != nil {
			return fmt.Errorf("recording spend: %w", err)
		}

		out = tot
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) GetSpend(ctx context.Context, runID string) (*execution.SpendTotals, error) {
	var out execution.SpendTotals
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		row := tx.QueryRowContext(ctx, `
			SELECT run_id, total_cost_usd, prompt_tokens, completion_tokens, updated_at
			FROM run_spend
			WHERE run_id = $1`,
			runID,
		)
		tot, err := scanSpendTotals(row)
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrNotFound
		}
		if err != nil {
			return err
		}
		out = tot
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

func (e *ExecutionStore) GetSessionSpend(ctx context.Context, sessionID string) (*execution.SpendTotals, error) {
	if sessionID == "" {
		return nil, execution.ErrNotFound
	}
	var out execution.SpendTotals
	err := e.store.scoped(ctx, func(tx dbtx, scope string) error {
		var cost float64
		var prompt, completion int64
		var count int64
		var updatedAt sql.NullTime
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(total_cost_usd), 0),
			       COALESCE(SUM(prompt_tokens), 0),
			       COALESCE(SUM(completion_tokens), 0),
			       COUNT(*),
			       MAX(updated_at)
			FROM run_spend
			WHERE session_id = $1`,
			sessionID,
		).Scan(&cost, &prompt, &completion, &count, &updatedAt)
		if err != nil {
			return err
		}
		if count == 0 {
			return execution.ErrNotFound
		}
		out = execution.SpendTotals{
			TotalCostUSD:     cost,
			PromptTokens:     prompt,
			CompletionTokens: completion,
		}
		if updatedAt.Valid {
			out.UpdatedAt = updatedAt.Time
		}
		return nil
	})
	if err != nil {
		return nil, mapScopeErr(err)
	}
	return &out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanExecutionRun(row rowScanner) (execution.Run, error) {
	var r execution.Run
	var source, status string
	var completedAt sql.NullTime
	err := row.Scan(
		&r.ID, &r.TenantID, &r.Namespace, &r.AgentName, &source,
		&r.DeploymentName, &r.WorkflowName, &r.ParentRunID, &r.SessionID, &r.CRDName,
		&status, &r.StatusMessage, &r.InputPayload, &r.OutputPayload,
		&r.IdempotencyKey, &r.Version, &r.CostUSD, &r.CreatedAt, &r.UpdatedAt, &completedAt,
	)
	if err != nil {
		return execution.Run{}, err
	}
	r.Source = execution.RunSource(source)
	r.Status = execution.RunStatus(status)
	if completedAt.Valid {
		t := completedAt.Time
		r.CompletedAt = &t
	}
	return r, nil
}

func scanExecutionSession(row rowScanner) (execution.Session, error) {
	var s execution.Session
	err := row.Scan(
		&s.ID, &s.TenantID, &s.Namespace, &s.AgentName, &s.DeploymentName,
		&s.ActiveRunID, &s.LatestCheckpointID, &s.CreatedAt, &s.UpdatedAt,
	)
	return s, err
}

func scanExecutionCheckpoint(row rowScanner) (execution.Checkpoint, error) {
	var cp execution.Checkpoint
	err := row.Scan(
		&cp.ID, &cp.TenantID, &cp.RunID, &cp.SessionID, &cp.ParentCheckpointID,
		&cp.Version, &cp.MessagesZstd, &cp.SummaryText, &cp.ContextTokens, &cp.CreatedAt,
	)
	return cp, err
}

func scanSpendTotals(row rowScanner) (execution.SpendTotals, error) {
	var t execution.SpendTotals
	err := row.Scan(
		&t.RunID, &t.TotalCostUSD, &t.PromptTokens, &t.CompletionTokens, &t.UpdatedAt,
	)
	return t, err
}
