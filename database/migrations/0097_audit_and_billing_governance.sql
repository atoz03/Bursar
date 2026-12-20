-- 0097_audit_and_billing_governance.sql：全局管理操作审计日志与月度预算预警记录（可重复执行）。

-- admin_audit_logs：管理员 / 高级用户在后台发起的变更操作，含失败（error）与权限不足（denied）。
-- before_json / after_json 在写入前已脱敏：不含密码、令牌、私钥、提取码等字段。
CREATE TABLE IF NOT EXISTS admin_audit_logs (
    id BIGSERIAL PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    actor TEXT NOT NULL,
    actor_role TEXT NOT NULL,
    action TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target_id TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    before_json JSONB,
    after_json JSONB,
    status TEXT NOT NULL DEFAULT 'ok',
    error_message TEXT NOT NULL DEFAULT '',
    client_ip TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_created
    ON admin_audit_logs(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_actor_created
    ON admin_audit_logs(actor, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_action_created
    ON admin_audit_logs(action, created_at DESC);

-- user_points_budget_alerts：月度预算预警（user.points.budget_alert）每个账号每月最多触发一次。
-- 记录触发时的本月已用积分、月度额度与预警比例，便于事后核对。
CREATE TABLE IF NOT EXISTS user_points_budget_alerts (
    username VARCHAR(50) NOT NULL,
    month_key VARCHAR(7) NOT NULL,
    monthly_grant DOUBLE PRECISION NOT NULL DEFAULT 0,
    points_spent DOUBLE PRECISION NOT NULL DEFAULT 0,
    alert_ratio DOUBLE PRECISION NOT NULL DEFAULT 0,
    channels_enqueued INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (username, month_key)
);

CREATE INDEX IF NOT EXISTS idx_user_points_budget_alerts_month
    ON user_points_budget_alerts(month_key);
