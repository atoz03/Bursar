-- 0089_metric_reports_timestamp_index.sql：metric_reports 按上报时间分批清理需要的索引
-- 每日遥测清理按 timestamp 删除 30 天前的去重记录；没有这个索引时每批都要全表扫描。
-- metric_reports 很大的库可在升级前用 CREATE INDEX CONCURRENTLY 预建同名索引，这里会直接跳过，
-- 避免启动迁移时长时间锁表；新库或小表直接建索引即可。

CREATE INDEX IF NOT EXISTS idx_metric_reports_timestamp ON metric_reports(timestamp);
