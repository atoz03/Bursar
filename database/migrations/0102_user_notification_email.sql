-- 0102_user_notification_email.sql：常用通知邮箱，不限校内邮箱（可重复执行）。

-- 用户自己绑定的收信地址。两列同时有值才算已绑定，通知邮件优先发到这里；没有绑定时仍发到注册邮箱。
ALTER TABLE user_notification_preferences
    ADD COLUMN IF NOT EXISTS notification_email TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS notification_email_verified_at TIMESTAMPTZ;

-- user_notification_email_verifications：绑定常用通知邮箱的验证码。每次发送写一行，created_at 同时用于限制发送频率；
-- 只保存哈希。used_at 非空表示已使用或已作废。
CREATE TABLE IF NOT EXISTS user_notification_email_verifications (
    id BIGSERIAL PRIMARY KEY,
    username VARCHAR(50) NOT NULL,
    email TEXT NOT NULL,
    code_hash TEXT NOT NULL,
    attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_user_notification_email_verifications_user
    ON user_notification_email_verifications(username, created_at DESC);
