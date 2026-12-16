CREATE TABLE IF NOT EXISTS admin_notification_channels (
    channel_id BIGSERIAL PRIMARY KEY,
    name VARCHAR(120) NOT NULL,
    channel_type VARCHAR(30) NOT NULL CHECK (channel_type IN ('telegram', 'bark', 'webhook')),
    scope VARCHAR(20) NOT NULL DEFAULT 'personal' CHECK (scope IN ('global', 'personal')),
    owner_role VARCHAR(20) NOT NULL CHECK (owner_role IN ('admin', 'power_user')),
    owner_username VARCHAR(50) NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    subscribed_events TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    config_json JSONB NOT NULL DEFAULT '{}'::JSONB,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_admin_notification_channels_owner
    ON admin_notification_channels(owner_role, owner_username);
CREATE INDEX IF NOT EXISTS idx_admin_notification_channels_enabled
    ON admin_notification_channels(enabled);

CREATE TABLE IF NOT EXISTS admin_notification_deliveries (
    delivery_id BIGSERIAL PRIMARY KEY,
    channel_id BIGINT NOT NULL REFERENCES admin_notification_channels(channel_id) ON DELETE CASCADE,
    event_type VARCHAR(60) NOT NULL,
    dedupe_key VARCHAR(160) NOT NULL DEFAULT '',
    title VARCHAR(240) NOT NULL,
    body TEXT NOT NULL,
    payload_json JSONB NOT NULL DEFAULT '{}'::JSONB,
    status VARCHAR(20) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed', 'skipped')),
    attempts INT NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMP NOT NULL DEFAULT NOW(),
    http_status INT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    sent_at TIMESTAMP NULL,
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_admin_notification_deliveries_pending
    ON admin_notification_deliveries(status, next_retry_at ASC, delivery_id ASC);
CREATE INDEX IF NOT EXISTS idx_admin_notification_deliveries_channel_created
    ON admin_notification_deliveries(channel_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_admin_notification_deliveries_dedupe
    ON admin_notification_deliveries(channel_id, dedupe_key)
    WHERE dedupe_key <> '';
