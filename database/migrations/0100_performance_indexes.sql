-- 0100_performance_indexes.sql：按账号读取用量记录的复合索引（可重复执行）。
-- “我的用量”、按账号筛选 / 导出与按天统计都是 WHERE username = ? ORDER BY timestamp DESC LIMIT n。没有复合索引时，规划器
-- 通常按时间倒序扫描并逐条过滤账号，近期没有用量的账号几乎要扫完整个保留期；有了本索引，直接按顺序读取该账号最近的 n 条。
--
-- usage_records 很大（数百万行以上）时，请在升级前预建同名索引，这里会直接跳过：建索引期间写入会被阻塞，
-- 而控制器启动时全部迁移共用 30 秒时限，超时则启动失败。
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_username_timestamp ON usage_records(username, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_usage_username_timestamp ON usage_records(username, timestamp DESC);
