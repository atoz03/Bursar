-- 0104_holiday_campaigns.sql：节假日活动（计费折扣、积分申请自动审批与页面氛围特效，可重复执行）。

-- 活动在 [start_at, end_at) 内生效；已启用的活动时间不能重叠，由控制器在保存时检查。
-- discount_rate 是 GPU 与 CPU 费用共用的倍率：0.5 为半价，0 为免费。
-- auto_approve_max_amount 是单笔自动通过的上限，0 表示不限。自动审批只有管理员知道，用户接口不返回这两列。
-- atmosphere_effect 是用户页面的氛围特效：none 关闭，auto 按预设选择，其余取值由控制器校验。
-- summary_sent_at 在发送活动总结前写入，保证每个活动只发送一次。
-- 总开关存放在 app_settings 的 holiday_mode_enabled，没有这一行时按开启处理。
CREATE TABLE IF NOT EXISTS holiday_campaigns (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    preset_key TEXT NOT NULL DEFAULT '',
    start_at TIMESTAMPTZ NOT NULL,
    end_at TIMESTAMPTZ NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    discount_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    discount_rate DOUBLE PRECISION NOT NULL DEFAULT 0.5 CHECK (discount_rate >= 0 AND discount_rate <= 1),
    auto_approve_points_requests BOOLEAN NOT NULL DEFAULT FALSE,
    auto_approve_max_amount DOUBLE PRECISION NOT NULL DEFAULT 0 CHECK (auto_approve_max_amount >= 0),
    atmosphere_effect TEXT NOT NULL DEFAULT 'auto',
    note TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    updated_by TEXT NOT NULL DEFAULT '',
    summary_sent_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (end_at > start_at)
);

CREATE INDEX IF NOT EXISTS idx_holiday_campaigns_active
    ON holiday_campaigns(enabled, start_at, end_at);
CREATE INDEX IF NOT EXISTS idx_holiday_campaigns_summary
    ON holiday_campaigns(summary_sent_at, end_at);
