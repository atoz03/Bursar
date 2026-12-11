package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestNextTelemetryPruneAt(t *testing.T) {
	at := func(day, hour, minute int) time.Time {
		return time.Date(2026, 12, day, hour, minute, 0, 0, beijingLocation)
	}
	cases := []struct {
		now  time.Time
		want time.Time
	}{
		{at(1, 14, 0), at(2, 4, 30)},
		{at(2, 4, 29), at(2, 4, 30)},
		{at(2, 4, 30), at(3, 4, 30)}, // 恰好到点也排到下一天，避免同一分钟内重复执行
		{at(31, 23, 59), time.Date(2027, 1, 1, 4, 30, 0, 0, beijingLocation)},
		{at(2, 4, 0).UTC(), at(2, 4, 30)}, // 非北京时区的输入按北京时间计算
	}
	for _, tc := range cases {
		if got := nextTelemetryPruneAt(tc.now, 4, 30); !got.Equal(tc.want) {
			t.Errorf("nextTelemetryPruneAt(%s)=%s，期望 %s", tc.now, got, tc.want)
		}
	}
}

func TestTelemetryRetentionCutoff(t *testing.T) {
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, beijingLocation)
	cutoff, ok := telemetryRetentionCutoff(now, 30)
	if !ok || !cutoff.Equal(time.Date(2026, 11, 1, 14, 0, 0, 0, beijingLocation)) {
		t.Fatalf("cutoff=%s ok=%v", cutoff, ok)
	}
	if _, ok := telemetryRetentionCutoff(now, 0); ok {
		t.Fatal("retention_days=0 应关闭清理")
	}
}

func intPtr(v int) *int { return &v }

func TestTelemetryRetentionConfigDefaultsAndValidation(t *testing.T) {
	var c Config
	if c.metricsMaxReportAge() != 7*24*time.Hour || c.telemetryRetentionDays() != 30 || c.telemetryPruneBatchSize() != 5000 {
		t.Fatalf("默认值不对：max_age=%s retention=%d batch=%d", c.metricsMaxReportAge(), c.telemetryRetentionDays(), c.telemetryPruneBatchSize())
	}
	if h, m, err := c.telemetryPruneClock(); err != nil || h != 4 || m != 30 {
		t.Fatalf("默认清理时间应为 04:30：%d:%d err=%v", h, m, err)
	}
	if err := c.validateTelemetryRetention(); err != nil {
		t.Fatalf("默认配置应合法：%v", err)
	}

	bad := []Config{
		{TelemetryPruneTime: "02:30"},               // 备份窗口
		{TelemetryPruneTime: "03:10"},               // 主备同步窗口
		{TelemetryPruneTime: "4.30"},                // 格式错误
		{MetricsMaxReportAgeHours: intPtr(0)},       // 清理开启时不能关闭拒收
		{MetricsMaxReportAgeHours: intPtr(30 * 24)}, // 拒收线不早于清理线
		{MetricsMaxReportAgeHours: intPtr(-1)},      // 负数
		{TelemetryRetentionDays: intPtr(-1)},        // 负数
		{TelemetryPruneBatchSize: 200000},           // 批量过大
		{TelemetryRetentionDays: intPtr(5)},         // 5 天保留 < 7 天拒收线
		{TelemetryRetentionDays: intPtr(8), TelemetryPruneTime: "02:05"},
	}
	for i, cfg := range bad {
		if err := cfg.validateTelemetryRetention(); err == nil {
			t.Errorf("第 %d 个配置应被拒绝：%+v", i, cfg)
		}
	}
	good := []Config{
		{TelemetryRetentionDays: intPtr(0), MetricsMaxReportAgeHours: intPtr(0)}, // 两者都关闭
		{TelemetryRetentionDays: intPtr(8)},                                      // 8 天保留、7 天拒收
		{TelemetryPruneTime: "23:15", TelemetryPruneBatchSize: 1000},
	}
	for i, cfg := range good {
		if err := cfg.validateTelemetryRetention(); err != nil {
			t.Errorf("第 %d 个配置应合法：%v", i, err)
		}
	}
}

// 超过 7 天的上报（包括补报）以 422 拒收：不入账、不写 metric_reports，agent 会把它移入死信队列。
func TestIntegrationMetricsRejectsReportsOlderThanMaxAge(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-old-" + e.suffix
	user := "ito" + e.suffix
	proc := UserProcess{Username: user, PID: 500, CPUPercent: 100, MemoryMB: 64, Command: "python old.py"}

	before := e.server.metr.reportsTooOldTotal.Load()
	stale := e.report(nodeID, "stale-"+e.suffix, "sess-old", time.Now().Add(-8*24*time.Hour), proc)
	stale.Replay = true
	code, body := e.post(stale)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("8 天前的补报 = %d %s，期望 422", code, body)
	}
	if n := e.count(`SELECT COUNT(*) FROM metric_reports WHERE report_id=$1`, stale.ReportID); n != 0 {
		t.Fatalf("被拒收的上报不应写入 metric_reports")
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1`, nodeID); n != 0 {
		t.Fatalf("被拒收的上报不应入账：%d", n)
	}
	if got := e.server.metr.reportsTooOldTotal.Load() - before; got != 1 {
		t.Fatalf("reports_too_old_total 增加 %d，期望 1", got)
	}

	recent := e.report(nodeID, "recent-"+e.suffix, "sess-old", time.Now().Add(-6*24*time.Hour), proc)
	recent.Replay = true
	if code, body := e.post(recent); code != http.StatusOK {
		t.Fatalf("6 天前的补报 = %d %s，期望 200", code, body)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1`, nodeID); n != 1 {
		t.Fatalf("7 天内的补报应正常入账：%d", n)
	}

	// 没有有效上报时间的补报无法判断新旧，拒收；实时上报仍按当前时间入账。
	undated := e.report(nodeID, "undated-"+e.suffix, "sess-old", time.Now(), proc)
	undated.Timestamp = ""
	undated.Replay = true
	if code, body := e.post(undated); code != http.StatusUnprocessableEntity {
		t.Fatalf("没有上报时间的补报 = %d %s，期望 422", code, body)
	}
	live := e.report(nodeID, "live-"+e.suffix, "sess-old", time.Now(), proc)
	live.Timestamp = "not-a-time"
	if code, body := e.post(live); code != http.StatusOK {
		t.Fatalf("上报时间无效的实时上报 = %d %s，期望 200", code, body)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1`, nodeID); n != 2 {
		t.Fatalf("实时上报应按当前时间入账，补报不应入账：%d", n)
	}
}

func TestIntegrationTelemetryPruneDeletesOnlyExpiredRowsInBatches(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	nodeID := "it-prune-" + e.suffix
	// 用很早的时间戳，确保只会删到本用例插入的行。
	old := time.Date(2001, 1, 10, 12, 0, 0, 0, beijingLocation)
	kept := time.Date(2001, 3, 1, 12, 0, 0, 0, beijingLocation)
	for i := 0; i < 7; i++ {
		ts := old.Add(time.Duration(i) * time.Minute)
		if _, err := e.store.db.Exec(`INSERT INTO metric_reports(report_id, node_id, timestamp, interval_seconds) VALUES($1,$2,$3,60)`,
			fmt.Sprintf("%s-old-%d", nodeID, i), nodeID, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.db.Exec(`INSERT INTO node_runtime_snapshots(report_id, node_id, report_ts) VALUES($1,$2,$3)`,
			fmt.Sprintf("%s-old-%d", nodeID, i), nodeID, ts); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		ts := kept.Add(time.Duration(i) * time.Minute)
		if _, err := e.store.db.Exec(`INSERT INTO metric_reports(report_id, node_id, timestamp, interval_seconds) VALUES($1,$2,$3,60)`,
			fmt.Sprintf("%s-new-%d", nodeID, i), nodeID, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.db.Exec(`INSERT INTO node_runtime_snapshots(report_id, node_id, report_ts) VALUES($1,$2,$3)`,
			fmt.Sprintf("%s-new-%d", nodeID, i), nodeID, ts); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := e.store.PruneTableBefore(ctx, "metric_reports", "timestamp", time.Date(2001, 2, 1, 0, 0, 0, 0, beijingLocation), 2, 0)
	if err != nil || deleted != 7 {
		t.Fatalf("分批删除 metric_reports：deleted=%d err=%v，期望 7", deleted, err)
	}
	if n := e.count(`SELECT COUNT(*) FROM metric_reports WHERE node_id=$1`, nodeID); n != 3 {
		t.Fatalf("保留窗口内的 metric_reports 剩余 %d，期望 3", n)
	}

	// 定时任务入口：30 天保留，now 取 2001-03-01，截止线 2001-01-30，只删 node_runtime_snapshots 里的旧行。
	e.server.cfg.TelemetryPruneBatchSize = 3
	if err := e.server.runTelemetryPruneOnce(ctx, time.Date(2001, 3, 1, 0, 0, 0, 0, beijingLocation)); err != nil {
		t.Fatalf("runTelemetryPruneOnce：%v", err)
	}
	if n := e.count(`SELECT COUNT(*) FROM node_runtime_snapshots WHERE node_id=$1`, nodeID); n != 3 {
		t.Fatalf("node_runtime_snapshots 剩余 %d，期望 3", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM node_runtime_snapshots WHERE node_id=$1 AND report_ts < $2`, nodeID, time.Date(2001, 2, 1, 0, 0, 0, 0, beijingLocation)); n != 0 {
		t.Fatalf("过期快照未删净：%d", n)
	}
}

func insertUsageFixture(t *testing.T, e *integrationEnv, nodeID, username string, ts time.Time, cost float64) {
	t.Helper()
	if err := e.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return e.store.InsertUsageRecordTx(context.Background(), tx, nodeID, username, ts, 60, UserProcess{
			Username: username, PID: 1, CPUPercent: 100, MemoryMB: 10, Command: "fixture",
		}, cost)
	}); err != nil {
		t.Fatalf("写入用量记录失败：%v", err)
	}
}

type summaryRow struct {
	records int64
	cost    float64
}

func usageSummary(t *testing.T, e *integrationEnv, nodeID, username string, day time.Time) (summaryRow, bool) {
	t.Helper()
	var r summaryRow
	err := e.store.db.QueryRow(`
SELECT usage_records, total_cost::float8 FROM usage_daily_summaries
WHERE usage_date=$1::date AND node_id=$2 AND username=$3`, day.Format("2006-01-02"), nodeID, username).Scan(&r.records, &r.cost)
	if err == sql.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatalf("读取日汇总失败：%v", err)
	}
	return r, true
}

// 按保留天数自动清理原始记录时，日汇总必须原样保留（之前每小时的清理会把 30 天前的日汇总一起清空）。
func TestIntegrationUsageAutoPruneKeepsDailySummaries(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	nodeID := "it-sum-" + e.suffix
	user := "itsum" + e.suffix
	day := time.Date(2001, 1, 5, 10, 0, 0, 0, beijingLocation)
	insertUsageFixture(t, e, nodeID, user, day, 1.25)
	insertUsageFixture(t, e, nodeID, user, day.Add(time.Hour), 0.75)

	deleted, err := e.store.DeleteUsageRange(ctx, "", "", false, false, time.Time{}, true, time.Date(2001, 1, 31, 0, 0, 0, 0, beijingLocation), true)
	if err != nil || deleted != 2 {
		t.Fatalf("自动清理：deleted=%d err=%v，期望 2", deleted, err)
	}
	got, ok := usageSummary(t, e, nodeID, user, day)
	if !ok || got.records != 2 || got.cost != 2 {
		t.Fatalf("自动清理后日汇总应保留：%+v ok=%v", got, ok)
	}
}

// 管理员手动删除一段用量时，从日汇总里减去被删的量，而不是按剩余原始记录重建。
func TestIntegrationUsageManualDeleteSubtractsFromSummaries(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	nodeID := "it-del-" + e.suffix
	user := "itdel" + e.suffix
	day := time.Date(2002, 2, 2, 9, 0, 0, 0, beijingLocation)
	insertUsageFixture(t, e, nodeID, user, day, 1.5)
	insertUsageFixture(t, e, nodeID, user, day.Add(2*time.Hour), 0.5)

	deleted, err := e.store.DeleteUsageRange(ctx, user, "", false, true, day.Add(time.Hour), true, day.Add(3*time.Hour), false)
	if err != nil || deleted != 1 {
		t.Fatalf("手动删除：deleted=%d err=%v，期望 1", deleted, err)
	}
	got, ok := usageSummary(t, e, nodeID, user, day)
	if !ok || got.records != 1 || got.cost != 1.5 {
		t.Fatalf("手动删除后日汇总应减去被删的量：%+v ok=%v", got, ok)
	}

	if _, err := e.store.DeleteUsageRange(ctx, user, "", false, true, day.Add(-time.Hour), true, day.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if got, ok := usageSummary(t, e, nodeID, user, day); ok {
		t.Fatalf("记录删光后日汇总应删除：%+v", got)
	}
}

func TestIntegrationRenameMergesDailySummaries(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	nodeID := "it-mv-" + e.suffix
	oldUser := "itold" + e.suffix
	newUser := "itnew" + e.suffix
	day := time.Date(2003, 3, 3, 9, 0, 0, 0, beijingLocation)
	insertUsageFixture(t, e, nodeID, oldUser, day, 2)
	insertUsageFixture(t, e, nodeID, newUser, day, 3)
	// 原始记录早已被自动清理，只剩日汇总。
	if _, err := e.store.DeleteUsageRange(ctx, "", "", false, false, time.Time{}, true, time.Date(2003, 3, 31, 0, 0, 0, 0, beijingLocation), true); err != nil {
		t.Fatal(err)
	}
	if err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		return mergeUsageDailySummariesForUsernameTx(ctx, tx, oldUser, newUser)
	}); err != nil {
		t.Fatalf("合并日汇总失败：%v", err)
	}
	if _, ok := usageSummary(t, e, nodeID, oldUser, day); ok {
		t.Fatal("旧用户名的日汇总应并入新用户名")
	}
	got, ok := usageSummary(t, e, nodeID, newUser, day)
	if !ok || got.records != 2 || got.cost != 5 {
		t.Fatalf("合并后的日汇总不对：%+v ok=%v", got, ok)
	}
}
