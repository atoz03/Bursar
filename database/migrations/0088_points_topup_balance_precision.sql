-- 0088_points_topup_balance_precision.sql：不过期充值积分池，积分精度提升到 4 位小数
--
-- 1) users.balance、recharge_records.amount 原为 NUMERIC(10,2)。每分钟扣费精确到 4 位小数
--    （如 CPU 0.005 积分/核·分钟），写回 2 位小数的余额时会被四舍五入吞掉或放大，因此统一改为 NUMERIC(14,4)。
-- 2) 新增 users.topup_balance：管理员手动充值进入这个不过期的池子。月初重置只重置月度额度
--    （balance）并把结转封顶，不再清掉充值。扣费顺序：节点专属 → 结转 → 月度额度 → 充值。
-- 3) 删除账号时把充值余额一并归档，恢复账号时还原。

ALTER TABLE users
    ALTER COLUMN balance TYPE NUMERIC(14,4);

ALTER TABLE recharge_records
    ALTER COLUMN amount TYPE NUMERIC(14,4);

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS topup_balance NUMERIC(14,4) NOT NULL DEFAULT 0;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'users'::regclass AND conname = 'users_topup_balance_check'
    ) THEN
        ALTER TABLE users
            ADD CONSTRAINT users_topup_balance_check CHECK (topup_balance >= 0);
    END IF;
END
$$;

ALTER TABLE deleted_user_accounts
    ADD COLUMN IF NOT EXISTS topup_balance DOUBLE PRECISION NOT NULL DEFAULT 0;
