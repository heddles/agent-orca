-- 0033: PostgreSQL-backed execution sessions and runs (Phase 1 scale hardening).
-- Moves high-churn interactive chat runs, workflow steps, and _spawn child runs
-- out of etcd while mirroring declarative AgentRun CRDs (source = 'crd') for a
-- unified operator/UI/aoctl view.

CREATE TABLE IF NOT EXISTS sessions (
    id                   TEXT PRIMARY KEY,
    tenant_id            TEXT NOT NULL,
    namespace            TEXT NOT NULL,
    agent_name           TEXT NOT NULL,
    deployment_name      TEXT NOT NULL DEFAULT '',
    active_run_id        TEXT NOT NULL DEFAULT '',
    latest_checkpoint_id TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_sessions_tenant_deployment_updated
    ON sessions (tenant_id, namespace, deployment_name, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_tenant_updated
    ON sessions (tenant_id, updated_at DESC);

ALTER TABLE sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE sessions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON sessions
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

CREATE TABLE IF NOT EXISTS runs (
    id              TEXT PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    namespace       TEXT NOT NULL,
    agent_name      TEXT NOT NULL,
    source          TEXT NOT NULL CHECK (source IN ('deployment_api', 'workflow_step', 'tool_spawn', 'crd', 'schedule')),
    deployment_name TEXT NOT NULL DEFAULT '',
    workflow_name   TEXT NOT NULL DEFAULT '',
    parent_run_id   TEXT NOT NULL DEFAULT '',
    session_id      TEXT NOT NULL DEFAULT '',
    crd_name        TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK (status IN ('Pending', 'Running', 'WaitingForInput', 'Succeeded', 'Failed', 'Cancelled')),
    status_message  TEXT NOT NULL DEFAULT '',
    input_payload   BYTEA,
    output_payload  BYTEA,
    idempotency_key TEXT NOT NULL DEFAULT '',
    version         BIGINT NOT NULL DEFAULT 1,
    cost_usd        DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at    TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_tenant_idempotency
    ON runs (tenant_id, idempotency_key)
    WHERE idempotency_key <> '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_tenant_crd
    ON runs (tenant_id, namespace, crd_name)
    WHERE source = 'crd' AND crd_name <> '';

CREATE INDEX IF NOT EXISTS idx_runs_tenant_created_id
    ON runs (tenant_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_runs_tenant_session_created
    ON runs (tenant_id, session_id, created_at DESC)
    WHERE session_id <> '';
CREATE INDEX IF NOT EXISTS idx_runs_tenant_deployment_created
    ON runs (tenant_id, deployment_name, created_at DESC)
    WHERE deployment_name <> '';
CREATE INDEX IF NOT EXISTS idx_runs_tenant_parent
    ON runs (tenant_id, parent_run_id)
    WHERE parent_run_id <> '';

ALTER TABLE runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE runs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON runs
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));
