ALTER TABLE admin_notification_channels
    DROP CONSTRAINT IF EXISTS admin_notification_channels_owner_role_check;

ALTER TABLE admin_notification_channels
    ADD CONSTRAINT admin_notification_channels_owner_role_check
    CHECK (owner_role IN ('admin', 'power_user', 'user'));

ALTER TABLE admin_notification_channels
    ADD COLUMN IF NOT EXISTS event_priorities JSONB NOT NULL DEFAULT '{}'::JSONB,
    ADD COLUMN IF NOT EXISTS quiet_hours_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS quiet_start_hour SMALLINT NOT NULL DEFAULT 23 CHECK (quiet_start_hour BETWEEN 0 AND 23),
    ADD COLUMN IF NOT EXISTS quiet_end_hour SMALLINT NOT NULL DEFAULT 8 CHECK (quiet_end_hour BETWEEN 0 AND 23);

ALTER TABLE admin_notification_deliveries
    ADD COLUMN IF NOT EXISTS priority VARCHAR(16) NOT NULL DEFAULT 'normal'
    CHECK (priority IN ('low', 'normal', 'high', 'critical'));

CREATE TABLE IF NOT EXISTS user_notification_preferences (
    username VARCHAR(50) PRIMARY KEY,
    points_low_threshold DOUBLE PRECISION NOT NULL DEFAULT 100 CHECK (points_low_threshold >= 0),
    points_low_armed BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);
