package main

import (
	"context"
	"fmt"
	"log"
	"time"
)

// 遥测表的滚动清理：node_runtime_snapshots（每次上报一行的节点运行快照）与
// metric_reports（上报去重表）只保留最近 telemetry_retention_days 天。
// 每天在北京时间 telemetry_prune_time（默认 04:30）分批删除，避开 02:00 起的每日备份与 03:00 主备同步窗口；
// 控制器启动时不执行，避免部署或重启时与业务高峰叠加。
// usage_daily_summaries 永久保留，不在这里清理。

type telemetryPruneTarget struct {
	table    string
	tsColumn string
}

var telemetryPruneTargets = []telemetryPruneTarget{
	{table: "node_runtime_snapshots", tsColumn: "report_ts"},
	{table: "metric_reports", tsColumn: "timestamp"},
}

// telemetryPruneBatchPause 是两批删除之间的停顿，给并发上报与 autovacuum 留出余量。
const telemetryPruneBatchPause = 200 * time.Millisecond

// nextTelemetryPruneAt 返回 now 之后（不含 now）下一个北京时间 hour:minute。
func nextTelemetryPruneAt(now time.Time, hour int, minute int) time.Time {
	now = inBeijing(now)
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, beijingLocation)
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// telemetryRetentionCutoff 返回保留窗口的下界（北京墙上时间）：早于它的行会被删除。
func telemetryRetentionCutoff(now time.Time, retentionDays int) (time.Time, bool) {
	if retentionDays <= 0 {
		return time.Time{}, false
	}
	return inBeijing(now).AddDate(0, 0, -retentionDays), true
}

// PruneTableBefore 分批删除 table 中 tsColumn 早于 cutoff 的行，返回删除总数。
// 每批一个独立的短事务，按 ctid 删除，不长时间持锁；table/tsColumn 只来自 telemetryPruneTargets。
func (s *Store) PruneTableBefore(ctx context.Context, table string, tsColumn string, cutoff time.Time, batchSize int, pause time.Duration) (int64, error) {
	if batchSize <= 0 {
		return 0, fmt.Errorf("batch size 必须为正数：%d", batchSize)
	}
	query := fmt.Sprintf(`
DELETE FROM %[1]s
WHERE ctid = ANY(ARRAY(
  SELECT ctid FROM %[1]s
  WHERE %[2]s < $1
  LIMIT $2
))`, table, tsColumn)
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, query, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return total, ctx.Err()
			case <-time.After(pause):
			}
		}
	}
}

func (s *Server) runTelemetryPruneOnce(ctx context.Context, now time.Time) error {
	cutoff, enabled := telemetryRetentionCutoff(now, s.cfg.telemetryRetentionDays())
	if !enabled {
		return nil
	}
	batchSize := s.cfg.telemetryPruneBatchSize()
	for _, target := range telemetryPruneTargets {
		started := time.Now()
		deleted, err := s.store.PruneTableBefore(ctx, target.table, target.tsColumn, cutoff, batchSize, telemetryPruneBatchPause)
		if err != nil {
			return fmt.Errorf("清理 %s 失败（已删除 %d 行）：%w", target.table, deleted, err)
		}
		log.Printf("遥测表清理完成 table=%s retention_days=%d cutoff=%s deleted=%d batch=%d elapsed=%s",
			target.table, s.cfg.telemetryRetentionDays(), formatRFC3339InBeijing(cutoff), deleted, batchSize, time.Since(started).Round(time.Millisecond))
	}
	return nil
}

// StartTelemetryPruneScheduler 每天在配置的北京时间执行一次遥测表清理。
func (s *Server) StartTelemetryPruneScheduler(ctx context.Context) {
	if s.cfg.telemetryRetentionDays() <= 0 {
		log.Printf("遥测表清理已关闭（telemetry_retention_days=0）")
		return
	}
	hour, minute, err := s.cfg.telemetryPruneClock()
	if err != nil {
		log.Printf("遥测表清理未启动：%v", err)
		return
	}
	go func() {
		for {
			next := nextTelemetryPruneAt(nowInBeijing(), hour, minute)
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			runCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
			if err := s.runTelemetryPruneOnce(runCtx, nowInBeijing()); err != nil {
				log.Printf("遥测表清理任务异常：%v", err)
			}
			cancel()
		}
	}()
}
