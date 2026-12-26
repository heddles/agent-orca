-- 0036: per-tenant UI overrides for operational notification targets
-- (approvals, workflows). Takes precedence over TenantConfig spec.notifications
-- and the legacy operator-wide webhook; Git keeps owning TenantConfig, and
-- removing a row resets the tenant back to Git / fallback.
CREATE TABLE IF NOT EXISTS tenant_notification_targets (
    tenant_id    TEXT NOT NULL,
    event        TEXT NOT NULL CHECK (event IN ('approvals', 'workflows')),
    mode         TEXT NOT NULL CHECK (mode IN ('off', 'chat', 'channel')),
    chat_kind    TEXT NOT NULL DEFAULT '',
    chat_app     TEXT NOT NULL DEFAULT '',
    channel_id   TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    user_name    TEXT NOT NULL DEFAULT '',
    channel_ref  TEXT NOT NULL DEFAULT '',
    set_by       TEXT NOT NULL,
    set_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, event),
    CHECK (
        (mode = 'off'     AND chat_kind = '' AND chat_app = '' AND channel_id = '' AND user_id = '' AND channel_ref = '') OR
        (mode = 'channel' AND channel_ref <> '' AND chat_kind = '' AND chat_app = '' AND channel_id = '' AND user_id = '') OR
        (mode = 'chat'    AND chat_kind <> '' AND chat_app <> '' AND channel_ref = '' AND ((channel_id <> '') <> (user_id <> '')))
    )
);

ALTER TABLE tenant_notification_targets ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_notification_targets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenant_notification_targets
    USING (agentorca_tenant_visible(tenant_id))
    WITH CHECK (agentorca_tenant_visible(tenant_id));
