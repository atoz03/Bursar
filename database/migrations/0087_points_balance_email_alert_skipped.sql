-- 0087_points_balance_email_alert_skipped.sql：积分余额预警邮件增加终态 skipped
-- 用户没有邮箱、没有平台账号，或连续发送失败达到上限时，把预警标记为 skipped，
-- 不再每 30 分钟重试一次并输出错误日志。

ALTER TABLE points_balance_email_alerts
    DROP CONSTRAINT IF EXISTS points_balance_email_alerts_status_check;

ALTER TABLE points_balance_email_alerts
    ADD CONSTRAINT points_balance_email_alerts_status_check
    CHECK (status IN ('pending', 'sending', 'sent', 'skipped'));
