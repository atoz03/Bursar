-- 0101_notification_inbox_fallback_and_channels.sql：个人消息收件箱、邮件兜底、国内 IM 通道与浏览器推送（可重复执行）。

-- 通知通道新增企业微信、飞书、钉钉、PushPlus、Server酱与 ntfy。
ALTER TABLE admin_notification_channels
    DROP CONSTRAINT IF EXISTS admin_notification_channels_channel_type_check;

ALTER TABLE admin_notification_channels
    ADD CONSTRAINT admin_notification_channels_channel_type_check
    CHECK (channel_type IN ('telegram', 'bark', 'webhook', 'wecom', 'feishu', 'dingtalk', 'pushplus', 'serverchan', 'ntfy'));

-- 邮件兜底：没有实时通道收到、且优先级达到 min_priority 的个人消息改发邮件；'off' 与 enabled=FALSE 等价。
ALTER TABLE user_notification_preferences
    ADD COLUMN IF NOT EXISTS email_fallback_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS email_fallback_min_priority TEXT NOT NULL DEFAULT 'high'
        CHECK (email_fallback_min_priority IN ('critical', 'high', 'normal', 'off'));

-- user_notifications：个人消息收件箱。发给某个账号的通知不论有没有绑定通道都写一行；dedupe_key 非空时每人只写一次。
-- read_at 是已读时间；dismissed_at 只表示关闭了页面顶部的紧急横幅，消息仍算未读。
CREATE TABLE IF NOT EXISTS user_notifications (
    id BIGSERIAL PRIMARY KEY,
    username VARCHAR(50) NOT NULL,
    event_type VARCHAR(60) NOT NULL,
    dedupe_key VARCHAR(160) NOT NULL DEFAULT '',
    priority VARCHAR(16) NOT NULL DEFAULT 'normal' CHECK (priority IN ('low', 'normal', 'high', 'critical')),
    title VARCHAR(240) NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    link_path VARCHAR(300) NOT NULL DEFAULT '',
    data_json JSONB NOT NULL DEFAULT '{}'::JSONB,
    read_at TIMESTAMPTZ NULL,
    dismissed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_user_notifications_user_created
    ON user_notifications(username, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_user_notifications_unread
    ON user_notifications(username, created_at DESC)
    WHERE read_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_user_notifications_dedupe
    ON user_notifications(username, dedupe_key)
    WHERE dedupe_key <> '';

-- 外部通道投递对应的个人消息：投递最终失败时据此补发一封邮件。
ALTER TABLE admin_notification_deliveries
    ADD COLUMN IF NOT EXISTS user_notification_id BIGINT NULL
        REFERENCES user_notifications(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_admin_notification_deliveries_user_notification
    ON admin_notification_deliveries(user_notification_id)
    WHERE user_notification_id IS NOT NULL;

-- user_web_push_subscriptions：浏览器推送订阅（每个浏览器一行）。推送服务返回 404/410 时改为 enabled=FALSE。
CREATE TABLE IF NOT EXISTS user_web_push_subscriptions (
    id BIGSERIAL PRIMARY KEY,
    username VARCHAR(50) NOT NULL,
    endpoint TEXT NOT NULL UNIQUE,
    p256dh TEXT NOT NULL,
    auth TEXT NOT NULL,
    user_agent VARCHAR(300) NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    last_error TEXT NOT NULL DEFAULT '',
    last_success_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_user_web_push_subscriptions_user
    ON user_web_push_subscriptions(username, created_at DESC);

-- user_notification_deliveries：个人消息的内置投递队列。kind='email' 是邮件兜底（每条消息至多一封），
-- kind='web_push' 是浏览器推送（每条消息、每个订阅一行）。
CREATE TABLE IF NOT EXISTS user_notification_deliveries (
    delivery_id BIGSERIAL PRIMARY KEY,
    notification_id BIGINT NOT NULL REFERENCES user_notifications(id) ON DELETE CASCADE,
    kind VARCHAR(16) NOT NULL CHECK (kind IN ('email', 'web_push')),
    subscription_id BIGINT NULL REFERENCES user_web_push_subscriptions(id) ON DELETE CASCADE,
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sending', 'sent', 'failed', 'skipped')),
    attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    locked_at TIMESTAMPTZ NULL,
    http_status INT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at TIMESTAMPTZ NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT user_notification_deliveries_target_check
        CHECK ((kind = 'web_push') = (subscription_id IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_user_notification_deliveries_target
    ON user_notification_deliveries(notification_id, kind, COALESCE(subscription_id, 0));
CREATE INDEX IF NOT EXISTS idx_user_notification_deliveries_due
    ON user_notification_deliveries(kind, next_attempt_at)
    WHERE status IN ('pending', 'sending');
CREATE INDEX IF NOT EXISTS idx_user_notification_deliveries_subscription
    ON user_notification_deliveries(subscription_id)
    WHERE subscription_id IS NOT NULL;
