-- 0034: Durable conversation checkpoints and atomic idempotent spend ledger
-- (Phase 2 scale hardening — migrated from Redis to PostgreSQL).

CREATE TABLE IF NOT EXISTS run_checkpoints (
    id                   TEXT PRIMARY KEY,
    tenant_id            TEXT NOT NULL,
    run_id               TEXT NOT NULL,
    session_id           TEXT NOT NULL DEFAULT '',
    parent_checkpoint_id TEXT NOT NULL DEFAULT '',
    version              BIGINT NOT NULL DEFAULT 1,
    messages_zstd        BYTEA NOT NULL,
    summary_text         TEXT NOT NULL DEFAULT '',
    context_tokens       BIGINT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_run_checkpoints_tenant_session_ver
    ON run_checkpoints (tenant_id, session_id, version DESC, created_at DESC)
    WHERE session_id <> '';
CREATE INDEX IF NOT EXISTS idx_run_checkpoints_tenant_run_created
    ON run_checkpoints (tenant_id, run_id, created_at DESC);

ALTER TABLE run_checkpoints ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_checkpoints FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON run_checkpoints
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

CREATE TABLE IF NOT EXISTS run_spend (
    run_id            TEXT PRIMARY KEY,
    tenant_id         TEXT NOT NULL,
    session_id        TEXT NOT NULL DEFAULT '',
    total_cost_usd    DOUBLE PRECISION NOT NULL DEFAULT 0,
    prompt_tokens     BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_run_spend_tenant_session
    ON run_spend (tenant_id, session_id)
    WHERE session_id <> '';

ALTER TABLE run_spend ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_spend FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON run_spend
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

CREATE TABLE IF NOT EXISTS run_spend_events (
    id                TEXT PRIMARY KEY,
    tenant_id         TEXT NOT NULL,
    run_id            TEXT NOT NULL,
    session_id        TEXT NOT NULL DEFAULT '',
    cost_usd          DOUBLE PRECISION NOT NULL DEFAULT 0,
    prompt_tokens     BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    provider          TEXT NOT NULL DEFAULT '',
    model             TEXT NOT NULL DEFAULT '',
    idempotency_key   TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_run_spend_events_tenant_idempotency
    ON run_spend_events (tenant_id, idempotency_key)
    WHERE idempotency_key <> '';
CREATE INDEX IF NOT EXISTS idx_run_spend_events_tenant_run
    ON run_spend_events (tenant_id, run_id, created_at DESC);

ALTER TABLE run_spend_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_spend_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON run_spend_events
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));
