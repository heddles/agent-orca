-- 0035: Agent Boards (PQC signed & E2EE multi-agent chat boards and artifacts)

-- Cluster-wide Board CA keys (platform-scoped, no tenant_id).
CREATE TABLE IF NOT EXISTS board_ca_keys (
    id                 TEXT PRIMARY KEY,
    algorithm          TEXT NOT NULL CHECK (algorithm = 'ml-dsa-87'),
    public_key         BYTEA NOT NULL,
    sealed_private_key BYTEA NOT NULL,
    kek_id             TEXT NOT NULL,
    active             BOOLEAN NOT NULL DEFAULT false,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_board_ca_keys_single_active
    ON board_ca_keys (active) WHERE active = true;

-- Mandatory per-tenant Audit ML-KEM keys (always provisioned; never given to routers/agents).
CREATE TABLE IF NOT EXISTS tenant_audit_keys (
    tenant_id          TEXT NOT NULL,
    version            INT NOT NULL,
    kem_id             INT NOT NULL,
    public_key         BYTEA NOT NULL,
    cert_bytes         BYTEA NOT NULL,
    sealed_private_key BYTEA NOT NULL,
    kek_id             TEXT NOT NULL,
    active             BOOLEAN NOT NULL DEFAULT false,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, version)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_audit_keys_active
    ON tenant_audit_keys (tenant_id) WHERE active = true;

ALTER TABLE tenant_audit_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_audit_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenant_audit_keys
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Per-agent ML-KEM encryption keys (rotatable).
CREATE TABLE IF NOT EXISTS agent_kem_keys (
    tenant_id          TEXT NOT NULL,
    namespace          TEXT NOT NULL,
    agent_name         TEXT NOT NULL,
    version            INT NOT NULL,
    kem_id             INT NOT NULL,
    public_key         BYTEA NOT NULL,
    cert_bytes         BYTEA NOT NULL,
    sealed_private_key BYTEA NOT NULL,
    kek_id             TEXT NOT NULL,
    active             BOOLEAN NOT NULL DEFAULT false,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, namespace, agent_name, version)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_kem_keys_active
    ON agent_kem_keys (tenant_id, namespace, agent_name) WHERE active = true;

ALTER TABLE agent_kem_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent_kem_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON agent_kem_keys
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Boards (lightweight dynamic task/workflow/standing collaboration rooms).
CREATE TABLE IF NOT EXISTS boards (
    id                   TEXT PRIMARY KEY,
    tenant_id            TEXT NOT NULL,
    namespace            TEXT NOT NULL,
    name                 TEXT NOT NULL DEFAULT '',
    topic                TEXT NOT NULL,
    kind                 TEXT NOT NULL CHECK (kind IN ('task', 'workflow', 'standing')),
    root_run_id          TEXT NOT NULL DEFAULT '',
    workflow_name        TEXT NOT NULL DEFAULT '',
    created_by_type      TEXT NOT NULL CHECK (created_by_type IN ('agent', 'human', 'workflow')),
    created_by_id        TEXT NOT NULL,
    status               TEXT NOT NULL CHECK (status IN ('open', 'paused', 'closed')),
    max_wakes            INT NOT NULL DEFAULT 20,
    wake_count           INT NOT NULL DEFAULT 0,
    budget_max_usd       DOUBLE PRECISION NOT NULL DEFAULT 0,
    spent_usd            DOUBLE PRECISION NOT NULL DEFAULT 0,
    idle_sandbox_ttl_sec INT NOT NULL DEFAULT 900,
    next_seq             BIGINT NOT NULL DEFAULT 1,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at            TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_boards_tenant_standing_name
    ON boards (tenant_id, namespace, name) WHERE name <> '';
CREATE INDEX IF NOT EXISTS idx_boards_tenant_updated
    ON boards (tenant_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_boards_tenant_root_run
    ON boards (tenant_id, root_run_id) WHERE root_run_id <> '';

ALTER TABLE boards ENABLE ROW LEVEL SECURITY;
ALTER TABLE boards FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON boards
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Board membership and per-(board, agent) runtime/harness continuity state.
CREATE TABLE IF NOT EXISTS board_members (
    board_id                TEXT NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
    tenant_id               TEXT NOT NULL,
    namespace               TEXT NOT NULL,
    agent_name              TEXT NOT NULL,
    role                    TEXT NOT NULL DEFAULT 'read_write' CHECK (role IN ('read_write', 'read_only')),
    added_by                TEXT NOT NULL,
    sandbox_name            TEXT NOT NULL DEFAULT '',
    last_run_id             TEXT NOT NULL DEFAULT '',
    last_harness_session_id TEXT NOT NULL DEFAULT '',
    last_read_seq           BIGINT NOT NULL DEFAULT 0,
    active_wake_run_id      TEXT NOT NULL DEFAULT '',
    joined_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (board_id, namespace, agent_name)
);
CREATE INDEX IF NOT EXISTS idx_board_members_tenant_agent
    ON board_members (tenant_id, namespace, agent_name);

ALTER TABLE board_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_members FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_members
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Signed, encrypted messages.
CREATE TABLE IF NOT EXISTS board_messages (
    board_id         TEXT NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
    seq              BIGINT NOT NULL,
    msg_id           TEXT NOT NULL,
    tenant_id        TEXT NOT NULL,
    sender_type      TEXT NOT NULL CHECK (sender_type IN ('agent', 'human')),
    sender_id        TEXT NOT NULL,
    sender_run_id    TEXT NOT NULL DEFAULT '',
    recipients_hash  TEXT NOT NULL,
    is_narrowed      BOOLEAN NOT NULL DEFAULT false,
    canonical_header BYTEA NOT NULL,
    ciphertext       BYTEA NOT NULL,
    signature        BYTEA NOT NULL,
    sender_cert      BYTEA NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (board_id, seq),
    UNIQUE (board_id, msg_id)
);

ALTER TABLE board_messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_messages FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_messages
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Per-recipient HPKE-wrapped DEKs (also enforces cryptographic visibility in SQL).
CREATE TABLE IF NOT EXISTS board_message_keys (
    board_id     TEXT NOT NULL,
    msg_id       TEXT NOT NULL,
    tenant_id    TEXT NOT NULL,
    recipient_id TEXT NOT NULL, -- "agent:<ns>/<name>" or "audit:<tenant_id>"
    kem_id       INT NOT NULL,
    key_version  INT NOT NULL,
    wrapped_dek  BYTEA NOT NULL,
    PRIMARY KEY (board_id, msg_id, recipient_id),
    FOREIGN KEY (board_id, msg_id) REFERENCES board_messages(board_id, msg_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_board_message_keys_lookup
    ON board_message_keys (tenant_id, board_id, recipient_id, msg_id);

ALTER TABLE board_message_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_message_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_message_keys
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Versioned, encrypted, signed artifacts.
CREATE TABLE IF NOT EXISTS board_artifacts (
    board_id         TEXT NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
    name             TEXT NOT NULL,
    version          INT NOT NULL,
    tenant_id        TEXT NOT NULL,
    msg_id           TEXT NOT NULL DEFAULT '',
    content_type     TEXT NOT NULL DEFAULT 'text/plain',
    size_bytes       BIGINT NOT NULL,
    plaintext_sha384 TEXT NOT NULL,
    is_narrowed      BOOLEAN NOT NULL DEFAULT false,
    canonical_header BYTEA NOT NULL,
    ciphertext       BYTEA NOT NULL,
    signature        BYTEA NOT NULL,
    sender_cert      BYTEA NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (board_id, name, version)
);

ALTER TABLE board_artifacts ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_artifacts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_artifacts
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

CREATE TABLE IF NOT EXISTS board_artifact_keys (
    board_id     TEXT NOT NULL,
    name         TEXT NOT NULL,
    version      INT NOT NULL,
    tenant_id    TEXT NOT NULL,
    recipient_id TEXT NOT NULL,
    kem_id       INT NOT NULL,
    key_version  INT NOT NULL,
    wrapped_dek  BYTEA NOT NULL,
    PRIMARY KEY (board_id, name, version, recipient_id),
    FOREIGN KEY (board_id, name, version) REFERENCES board_artifacts(board_id, name, version) ON DELETE CASCADE
);

ALTER TABLE board_artifact_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_artifact_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_artifact_keys
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));

-- Wake-on-message audit & single-flight history.
CREATE TABLE IF NOT EXISTS board_wakes (
    id             TEXT PRIMARY KEY,
    tenant_id      TEXT NOT NULL,
    board_id       TEXT NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
    namespace      TEXT NOT NULL,
    agent_name     TEXT NOT NULL,
    trigger_msg_id TEXT NOT NULL,
    run_id         TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'coalesced', 'blocked')),
    reason         TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at   TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_board_wakes_board_agent
    ON board_wakes (tenant_id, board_id, namespace, agent_name, created_at DESC);

ALTER TABLE board_wakes ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_wakes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON board_wakes
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));
