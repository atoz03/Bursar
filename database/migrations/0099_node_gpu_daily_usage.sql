-- 0099_node_gpu_daily_usage.sql：每台节点每天的 GPU 占用卡时，供容量趋势计算利用率（可重复执行）。
-- usage_daily_summaries.gpu_active_seconds 按进程累计：同一张卡上的多个进程会重复计入，一个进程占多张卡只计一次，
-- 不能除以卡数得到利用率。这里按（卡, 上报周期）去重：同一张卡在一个上报周期内最多计一次，因此不会超过卡数 × 24 小时。
-- 本表由控制器在后台按天从 usage_records 汇总（含保留期内的历史），迁移本身不回填，避免拖慢启动。
CREATE TABLE IF NOT EXISTS node_gpu_daily_usage (
    usage_date DATE NOT NULL,
    node_id VARCHAR(50) NOT NULL,
    busy_gpu_seconds BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (usage_date, node_id)
);
