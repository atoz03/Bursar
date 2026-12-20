-- 0096_node_health_and_governance.sql：全集群巡检诊断快照与每台节点的应有 GPU 数。
-- health_json 为 Agent 上报的诊断快照（旧版 Agent 不上报时保留上一份）；health_report_ts 为该快照的上报时间。
-- gpu_expected_count 取该节点观测到的最大 GPU 数（只升不降），掉卡告警以它为基准。
ALTER TABLE node_monitor_status
    ADD COLUMN IF NOT EXISTS health_json JSONB NULL,
    ADD COLUMN IF NOT EXISTS health_report_ts TIMESTAMP NULL,
    ADD COLUMN IF NOT EXISTS gpu_expected_count INT NOT NULL DEFAULT 0;

-- 回填：用当前逐卡快照与 nodes.gpu_count 中较大者作为初始基准（可重复执行）。
UPDATE node_monitor_status m
SET gpu_expected_count = GREATEST(
        m.gpu_expected_count,
        CASE WHEN jsonb_typeof(m.gpu_devices) = 'array' THEN jsonb_array_length(m.gpu_devices) ELSE 0 END,
        COALESCE((SELECT n.gpu_count FROM nodes n WHERE n.node_id = m.node_id), 0)
    )
WHERE m.gpu_expected_count = 0;
