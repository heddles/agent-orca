-- 0030: event sources for AgentWorkflow templates (docs/integrations.md).
--
-- A trigger can now start an AgentWorkflow from a template instead of one agent's
-- run, and can be authenticated the way alerting tools actually send:
--   auth_mode  hmac               AgentOrca's own X-AgentOrca-Signature (the default, unchanged)
--              bearer             Authorization: Bearer <secret> (Elastic, Alertmanager, Splunk, Grafana)
--              standard_webhooks  webhook-id / webhook-timestamp / webhook-signature (standardwebhooks.com)
--   protocol   raw | cloudevents  CloudEvents 1.0 HTTP binding, structured or binary
-- Existing rows keep working: every new column has a default that means "as before".
ALTER TABLE triggers
    ADD COLUMN IF NOT EXISTS target_kind        TEXT NOT NULL DEFAULT 'agent'  CHECK (target_kind IN ('agent', 'workflow')),
    ADD COLUMN IF NOT EXISTS workflow_template  TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS target_param       TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS auth_mode          TEXT NOT NULL DEFAULT 'hmac'   CHECK (auth_mode IN ('hmac', 'bearer', 'standard_webhooks')),
    ADD COLUMN IF NOT EXISTS protocol           TEXT NOT NULL DEFAULT 'raw'    CHECK (protocol IN ('raw', 'cloudevents')),
    ADD COLUMN IF NOT EXISTS preset             TEXT NOT NULL DEFAULT 'generic',
    ADD COLUMN IF NOT EXISTS refused_count      BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_auth_error    TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_auth_error_at TIMESTAMPTZ;

-- A workflow trigger has no agent; its name is unique per template instead.
ALTER TABLE triggers DROP CONSTRAINT IF EXISTS triggers_tenant_id_namespace_agent_name_key;
CREATE UNIQUE INDEX IF NOT EXISTS idx_triggers_unique_name
    ON triggers (tenant_id, namespace, target_kind, agent, workflow_template, name);
CREATE INDEX IF NOT EXISTS idx_triggers_workflow ON triggers (tenant_id, namespace, workflow_template)
    WHERE target_kind = 'workflow';

-- Alerting systems retry. A delivery id (webhook-id, ce-id or Idempotency-Key) is claimed
-- once per trigger, so a retried alert answers with the workflow it already started
-- instead of starting a second triage.
CREATE TABLE IF NOT EXISTS trigger_deliveries (
    trigger_id    TEXT NOT NULL,
    tenant_id     TEXT NOT NULL,
    delivery_id   TEXT NOT NULL,
    workflow_name TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (trigger_id, delivery_id)
);

CREATE INDEX IF NOT EXISTS idx_trigger_deliveries_created ON trigger_deliveries (created_at);

ALTER TABLE trigger_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE trigger_deliveries FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON trigger_deliveries USING (agentorca_tenant_visible(tenant_id)) WITH CHECK (agentorca_tenant_visible(tenant_id));
