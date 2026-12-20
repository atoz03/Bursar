package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// 容量趋势：按天、按节点、按 GPU 型号统计占用卡时、容量与利用率。
//   - GET /api/admin/usage/capacity-trend?days=30（超级管理员，默认 30，限 1..90），?format=csv 导出逐节点明细。
//
// 统计区间是截至最近一个已汇总日（通常是昨天，北京时间）的若干个完整自然日，不含当天：当天没有过完，按 24 小时
// 计算容量会低估利用率。容量 = 节点当前 GPU 数 × 24 小时 × 天数；活跃用户与积分来自 usage_daily_summaries。
//
// 占用卡时来自 node_gpu_daily_usage，不用 usage_daily_summaries.gpu_active_seconds：后者按进程累计，同一张卡上的
// 多个进程会重复计入，一个进程占多张卡只计一次，除以容量得不到利用率。node_gpu_daily_usage 由本文件的后台任务
// 按天从 usage_records 汇总，同一张卡在一个上报周期内最多计一次（补报与主动同步产生的额外上报不会重复计入）。

const (
	capacityTrendDefaultDays = 30
	capacityTrendMaxDays     = 90

	capacityRollupFirstDelay = 2 * time.Minute
	capacityRollupInterval   = time.Hour
	capacityRollupDayTimeout = 5 * time.Minute
	capacityRollupPause      = 500 * time.Millisecond
	// 补报最晚可在 168 小时后到达（metrics_max_report_age_hours 默认值），最近 8 个完整日每天重算一次。
	capacityRollupRecomputeDays = 8

	dateLayout = "2006-01-02"
)

// ---------- 数据 ----------

type capacityNode struct {
	NodeID   string
	NodeName string
	GPUModel string
	GPUCount int
}

// capacityBusyDay 是一台节点一天的占用卡时（秒）。
type capacityBusyDay struct {
	Date        string
	NodeID      string
	BusySeconds float64
}

// capacityUsageDay 是一个计费账号一天在一台节点上的积分；有这一行即当天有用量记录。
type capacityUsageDay struct {
	Date     string
	NodeID   string
	Username string
	Points   float64
}

type capacityTrendData struct {
	Nodes []capacityNode
	Busy  []capacityBusyDay
	Usage []capacityUsageDay
}

type capacityTrendBackend interface {
	// CapacityRollupRange 返回 node_gpu_daily_usage 已汇总的最早与最晚日期；还没有汇总时 ok=false。
	CapacityRollupRange(ctx context.Context) (first time.Time, last time.Time, ok bool, err error)
	LoadCapacityTrendData(ctx context.Context, from, to time.Time) (capacityTrendData, error)
}

func (s *Server) capacityBackend() capacityTrendBackend {
	if s.capacityStore != nil {
		return s.capacityStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

func (s *Server) capacityNow() time.Time {
	if s.capacityClock != nil {
		return s.capacityClock()
	}
	return time.Now()
}

// ---------- 报表 ----------

type CapacitySummary struct {
	NodeCount        int      `json:"node_count"`
	GPUCount         int      `json:"gpu_count"`
	CapacityGPUHours float64  `json:"capacity_gpu_hours"`
	ActiveGPUHours   float64  `json:"active_gpu_hours"`
	UtilizationPct   *float64 `json:"utilization_pct"`
	ActiveUsers      int      `json:"active_users"`
	PointsConsumed   float64  `json:"points_consumed"`
}

type CapacityNodeRow struct {
	NodeID           string   `json:"node_id"`
	NodeName         string   `json:"node_name"`
	GPUModel         string   `json:"gpu_model"`
	GPUCount         int      `json:"gpu_count"`
	CapacityGPUHours float64  `json:"capacity_gpu_hours"`
	ActiveGPUHours   float64  `json:"active_gpu_hours"`
	UtilizationPct   *float64 `json:"utilization_pct"`
	IdlePct          *float64 `json:"idle_pct"`
	ActiveUsers      int      `json:"active_users"`
	PointsConsumed   float64  `json:"points_consumed"`
	PeakDay          string   `json:"peak_day"`
	PeakGPUHours     float64  `json:"peak_gpu_hours"`
}

type CapacityModelRow struct {
	GPUModel         string   `json:"gpu_model"`
	NodeCount        int      `json:"node_count"`
	GPUCount         int      `json:"gpu_count"`
	CapacityGPUHours float64  `json:"capacity_gpu_hours"`
	ActiveGPUHours   float64  `json:"active_gpu_hours"`
	UtilizationPct   *float64 `json:"utilization_pct"`
	PointsConsumed   float64  `json:"points_consumed"`
}

type CapacityDayRow struct {
	Date             string   `json:"date"`
	ActiveGPUHours   float64  `json:"active_gpu_hours"`
	CapacityGPUHours float64  `json:"capacity_gpu_hours"`
	UtilizationPct   *float64 `json:"utilization_pct"`
	ActiveUsers      int      `json:"active_users"`
	PointsConsumed   float64  `json:"points_consumed"`
}

type capacityTrendReport struct {
	From    string             `json:"from"`
	To      string             `json:"to"`
	Days    int                `json:"days"`
	Summary CapacitySummary    `json:"summary"`
	ByNode  []CapacityNodeRow  `json:"by_node"`
	ByModel []CapacityModelRow `json:"by_model"`
	Daily   []CapacityDayRow   `json:"daily"`
}

// utilizationPct 返回占用 / 容量的百分比（两位小数）；没有容量时为 nil，表示不适用而不是 0。
func utilizationPct(active, capacity float64) *float64 {
	if capacity <= 0 {
		return nil
	}
	v := round2(active / capacity * 100)
	return &v
}

func beijingDate(t time.Time) time.Time {
	t = inBeijing(t)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, beijingLocation)
}

// capacityWindow 返回统计区间（含首尾两天）与天数：止于昨天与最近已汇总日中较早的一天，
// 不早于最早已汇总日，因此没有汇总数据的日期不会被当成空闲容量。
func capacityWindow(days int, now, first, last time.Time) (time.Time, time.Time, int) {
	to := beijingDate(now).AddDate(0, 0, -1)
	if last.Before(to) {
		to = last
	}
	from := to.AddDate(0, 0, -(days - 1))
	if from.Before(first) {
		from = first
	}
	if from.After(to) {
		return to, to, 0
	}
	return from, to, int(math.Round(to.Sub(from).Hours()/24)) + 1
}

// buildCapacityTrend 是容量趋势的纯计算部分。没有 GPU、区间内也没有用量的节点不列出；
// 已从节点表删除但区间内仍有用量的节点保留一行（没有容量）。
func buildCapacityTrend(data capacityTrendData, from, to time.Time, days int) capacityTrendReport {
	type nodeAgg struct {
		node   capacityNode
		busy   float64
		byDay  map[string]float64
		users  map[string]bool
		points float64
	}
	type dayAgg struct {
		busy   float64
		users  map[string]bool
		points float64
	}
	nodes := map[string]*nodeAgg{}
	ensure := func(id string) *nodeAgg {
		a := nodes[id]
		if a == nil {
			a = &nodeAgg{node: capacityNode{NodeID: id}, byDay: map[string]float64{}, users: map[string]bool{}}
			nodes[id] = a
		}
		return a
	}
	for _, n := range data.Nodes {
		ensure(n.NodeID).node = n
	}
	byDate := map[string]*dayAgg{}
	for i := 0; i < days; i++ {
		byDate[from.AddDate(0, 0, i).Format(dateLayout)] = &dayAgg{users: map[string]bool{}}
	}
	for _, b := range data.Busy {
		if d := byDate[b.Date]; d != nil {
			a := ensure(b.NodeID)
			a.busy += b.BusySeconds
			a.byDay[b.Date] += b.BusySeconds
			d.busy += b.BusySeconds
		}
	}
	users := map[string]bool{}
	for _, u := range data.Usage {
		d := byDate[u.Date]
		if d == nil {
			continue
		}
		a := ensure(u.NodeID)
		a.points += u.Points
		d.points += u.Points
		if u.Username != "" {
			a.users[u.Username], d.users[u.Username], users[u.Username] = true, true, true
		}
	}

	report := capacityTrendReport{
		Days: days, ByNode: []CapacityNodeRow{}, ByModel: []CapacityModelRow{}, Daily: make([]CapacityDayRow, 0, days),
	}
	if days > 0 {
		report.From, report.To = from.Format(dateLayout), to.Format(dateLayout)
	}
	hours := func(seconds float64) float64 { return seconds / 3600 }
	models := map[string]*CapacityModelRow{}
	totalBusy, totalPoints := 0.0, 0.0
	for id, a := range nodes {
		if a.node.GPUCount <= 0 && a.busy == 0 && len(a.users) == 0 && a.points == 0 {
			continue
		}
		capacity := float64(a.node.GPUCount) * 24 * float64(days)
		row := CapacityNodeRow{
			NodeID:           id,
			NodeName:         a.node.NodeName,
			GPUModel:         a.node.GPUModel,
			GPUCount:         a.node.GPUCount,
			CapacityGPUHours: capacity,
			ActiveGPUHours:   round2(hours(a.busy)),
			UtilizationPct:   utilizationPct(hours(a.busy), capacity),
			ActiveUsers:      len(a.users),
			PointsConsumed:   round4(a.points),
		}
		if row.UtilizationPct != nil {
			idle := round2(math.Max(0, 100-*row.UtilizationPct))
			row.IdlePct = &idle
		}
		peak := 0.0
		for _, date := range sortedKeys(a.byDay) {
			if a.byDay[date] > peak {
				peak, row.PeakDay = a.byDay[date], date
			}
		}
		row.PeakGPUHours = round2(hours(peak))
		report.ByNode = append(report.ByNode, row)

		totalBusy += a.busy
		totalPoints += a.points
		if a.node.GPUCount <= 0 && a.busy == 0 {
			continue // 没有 GPU 的节点只计入积分与活跃用户
		}
		report.Summary.NodeCount++
		report.Summary.GPUCount += a.node.GPUCount
		m := models[a.node.GPUModel]
		if m == nil {
			m = &CapacityModelRow{GPUModel: a.node.GPUModel}
			models[a.node.GPUModel] = m
		}
		m.NodeCount++
		m.GPUCount += a.node.GPUCount
		m.CapacityGPUHours += capacity
		m.ActiveGPUHours += hours(a.busy)
		m.PointsConsumed += a.points
	}
	sort.Slice(report.ByNode, func(i, j int) bool { return naturalLess(report.ByNode[i].NodeID, report.ByNode[j].NodeID) })
	for _, key := range sortedKeys(models) {
		m := models[key]
		m.UtilizationPct = utilizationPct(m.ActiveGPUHours, m.CapacityGPUHours)
		m.ActiveGPUHours = round2(m.ActiveGPUHours)
		m.PointsConsumed = round4(m.PointsConsumed)
		report.ByModel = append(report.ByModel, *m)
	}
	dayCapacity := float64(report.Summary.GPUCount) * 24
	for _, date := range sortedKeys(byDate) {
		d := byDate[date]
		report.Daily = append(report.Daily, CapacityDayRow{
			Date:             date,
			ActiveGPUHours:   round2(hours(d.busy)),
			CapacityGPUHours: dayCapacity,
			UtilizationPct:   utilizationPct(hours(d.busy), dayCapacity),
			ActiveUsers:      len(d.users),
			PointsConsumed:   round4(d.points),
		})
	}
	report.Summary.CapacityGPUHours = dayCapacity * float64(days)
	report.Summary.ActiveGPUHours = round2(hours(totalBusy))
	report.Summary.UtilizationPct = utilizationPct(hours(totalBusy), report.Summary.CapacityGPUHours)
	report.Summary.ActiveUsers = len(users)
	report.Summary.PointsConsumed = round4(totalPoints)
	return report
}

// ---------- 存储 ----------

func (s *Store) CapacityRollupRange(ctx context.Context) (time.Time, time.Time, bool, error) {
	var first, last sql.NullString
	if err := s.db.QueryRowContext(ctx, `
SELECT TO_CHAR(MIN(usage_date), 'YYYY-MM-DD'), TO_CHAR(MAX(usage_date), 'YYYY-MM-DD')
FROM node_gpu_daily_usage`).Scan(&first, &last); err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	if !first.Valid || !last.Valid {
		return time.Time{}, time.Time{}, false, nil
	}
	a, errA := time.ParseInLocation(dateLayout, first.String, beijingLocation)
	b, errB := time.ParseInLocation(dateLayout, last.String, beijingLocation)
	return a, b, true, errors.Join(errA, errB)
}

func (s *Store) LoadCapacityTrendData(ctx context.Context, from, to time.Time) (capacityTrendData, error) {
	var out capacityTrendData
	if s == nil || s.db == nil {
		return out, errors.New("database unavailable")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	query := func(q string, scan func(*sql.Rows) error, args ...any) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	if err := query(`
SELECT n.node_id, COALESCE(NULLIF(TRIM(m.health_json->>'hostname'), ''), n.node_id), TRIM(COALESCE(n.gpu_model, '')), COALESCE(n.gpu_count, 0)
FROM nodes n
LEFT JOIN node_monitor_status m ON m.node_id = n.node_id`, func(rows *sql.Rows) error {
		var n capacityNode
		if err := rows.Scan(&n.NodeID, &n.NodeName, &n.GPUModel, &n.GPUCount); err != nil {
			return err
		}
		out.Nodes = append(out.Nodes, n)
		return nil
	}); err != nil {
		return out, err
	}
	a, b := from.Format(dateLayout), to.Format(dateLayout)
	if err := query(`
SELECT TO_CHAR(usage_date, 'YYYY-MM-DD'), node_id, busy_gpu_seconds::double precision
FROM node_gpu_daily_usage
WHERE usage_date BETWEEN $1::date AND $2::date AND busy_gpu_seconds > 0`, func(rows *sql.Rows) error {
		var d capacityBusyDay
		if err := rows.Scan(&d.Date, &d.NodeID, &d.BusySeconds); err != nil {
			return err
		}
		out.Busy = append(out.Busy, d)
		return nil
	}, a, b); err != nil {
		return out, err
	}
	err = query(`
SELECT TO_CHAR(usage_date, 'YYYY-MM-DD'), node_id, TRIM(username), total_cost::double precision
FROM usage_daily_summaries
WHERE usage_date BETWEEN $1::date AND $2::date`, func(rows *sql.Rows) error {
		var u capacityUsageDay
		if err := rows.Scan(&u.Date, &u.NodeID, &u.Username, &u.Points); err != nil {
			return err
		}
		out.Usage = append(out.Usage, u)
		return nil
	}, a, b)
	return out, err
}

// ---------- 按天汇总 ----------

// capacityRollupDays 返回需要（重新）汇总的完整日，新的在前：还没有汇总的日期，以及最近 8 天里今天尚未重算过的日期。
// firstFull 是原始记录完整保留的最早一天；done 是已汇总日期的更新时间。
func capacityRollupDays(firstFull, now time.Time, done map[string]time.Time) []time.Time {
	today := beijingDate(now)
	recomputeFrom := today.AddDate(0, 0, -capacityRollupRecomputeDays)
	oldest := today.AddDate(0, 0, -capacityTrendMaxDays)
	if oldest.Before(firstFull) {
		oldest = firstFull
	}
	out := make([]time.Time, 0)
	for day := today.AddDate(0, 0, -1); !day.Before(oldest); day = day.AddDate(0, 0, -1) {
		updated, ok := done[day.Format(dateLayout)]
		if !ok || (!day.Before(recomputeFrom) && updated.Before(today)) {
			out = append(out, day)
		}
	}
	return out
}

// listCapacityRollupDays 读取原始记录的最早时间与已有汇总，决定要汇总哪些天。原始记录按保留天数滚动删除，
// 最早一条所在的那天不完整，从次日算起。
func (s *Store) listCapacityRollupDays(ctx context.Context, now time.Time) ([]time.Time, error) {
	var oldest sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(timestamp) FROM usage_records`).Scan(&oldest); err != nil || !oldest.Valid {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT TO_CHAR(usage_date, 'YYYY-MM-DD'), MIN(updated_at)
FROM node_gpu_daily_usage
WHERE usage_date >= $1::date
GROUP BY usage_date`, beijingDate(now).AddDate(0, 0, -capacityTrendMaxDays).Format(dateLayout))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]time.Time{}
	for rows.Next() {
		var day string
		var updated time.Time
		if err := rows.Scan(&day, &updated); err != nil {
			return nil, err
		}
		done[day] = updated
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return capacityRollupDays(beijingDate(asBeijingWallTime(oldest.Time)).AddDate(0, 0, 1), now, done), nil
}

// RollupNodeGPUDay 重算一天各节点的占用卡时：同一张卡在一个上报周期内不论有几个进程、几次上报都只计一次。
// 周期取该次上报自带的间隔（metric_reports），因此之后修改节点的上报间隔不会改变历史；上报记录已清理的日期
// 用节点当前的间隔。无法映射到序号的进程（gpu_id=-1）按总线号识别卡。有 GPU 但当天没有占用的节点也写一行 0，
// 表示这一天已汇总。
func (s *Store) RollupNodeGPUDay(ctx context.Context, day time.Time) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO node_gpu_daily_usage(usage_date, node_id, busy_gpu_seconds, updated_at)
SELECT $1::date, n.node_id, COALESCE(b.seconds, 0), NOW()
FROM nodes n
LEFT JOIN (
  SELECT x.node_id, SUM(x.step) AS seconds
  FROM (
    SELECT DISTINCT ur.node_id, p.step,
           CASE WHEN COALESCE((g->>'gpu_id')::int, -1) >= 0 THEN g->>'gpu_id' ELSE 'bus:' || COALESCE(g->>'gpu_bus_id', '') END AS card,
           FLOOR(EXTRACT(EPOCH FROM ur.timestamp) / p.step) AS slot
    FROM usage_records ur
    JOIN nodes nd ON nd.node_id = ur.node_id
    LEFT JOIN (
      SELECT node_id, timestamp, MAX(interval_seconds) AS interval_seconds
      FROM metric_reports
      WHERE timestamp >= $1::date AND timestamp < $1::date + 1
      GROUP BY node_id, timestamp
    ) mr ON mr.node_id = ur.node_id AND mr.timestamp = ur.timestamp
    CROSS JOIN LATERAL (SELECT GREATEST(COALESCE(mr.interval_seconds, nd.interval_seconds), 1) AS step) p
    CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(ur.gpu_usage) = 'array' THEN ur.gpu_usage ELSE '[]'::jsonb END
    ) AS g
    WHERE ur.timestamp >= $1::date AND ur.timestamp < $1::date + 1
      AND ur.gpu_count > 0
  ) x
  GROUP BY x.node_id
) b ON b.node_id = n.node_id
WHERE n.gpu_count > 0 OR b.seconds > 0
ON CONFLICT (usage_date, node_id) DO UPDATE
SET busy_gpu_seconds = EXCLUDED.busy_gpu_seconds, updated_at = EXCLUDED.updated_at`, day.Format(dateLayout))
	return err
}

func (s *Server) runCapacityRollupOnce(ctx context.Context, now time.Time) (int, error) {
	days, err := s.store.listCapacityRollupDays(ctx, now)
	if err != nil {
		return 0, err
	}
	for i, day := range days {
		dayCtx, cancel := context.WithTimeout(ctx, capacityRollupDayTimeout)
		err := s.store.RollupNodeGPUDay(dayCtx, day)
		cancel()
		if err != nil {
			return i, fmt.Errorf("汇总 %s 失败：%w", day.Format(dateLayout), err)
		}
		select {
		case <-ctx.Done():
			return i + 1, ctx.Err()
		case <-time.After(capacityRollupPause):
		}
	}
	return len(days), nil
}

// StartCapacityRollupScheduler 启动约 2 分钟后首次汇总（首次部署会补齐保留期内的历史），之后每小时检查一次。
// HA 备机的数据库整体来自主控，不在本机汇总。
func (s *Server) StartCapacityRollupScheduler(ctx context.Context) {
	if s == nil || s.store == nil || s.isHAStandbyController() {
		return
	}
	go func() {
		timer := time.NewTimer(capacityRollupFirstDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			started := time.Now()
			if n, err := s.runCapacityRollupOnce(ctx, started); err != nil {
				log.Printf("GPU 占用卡时汇总异常（已完成 %d 天）：%v", n, err)
			} else if n > 0 {
				log.Printf("GPU 占用卡时汇总完成：%d 天，用时 %s", n, time.Since(started).Round(time.Millisecond))
			}
			timer.Reset(capacityRollupInterval)
		}
	}()
}

// ---------- 接口 ----------

// parseCapacityDays 解析 days：为空取 30，超出 1..90 时取边界值。
func parseCapacityDays(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return capacityTrendDefaultDays, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("days 必须是整数")
	}
	return min(max(n, 1), capacityTrendMaxDays), nil
}

func writeCapacityTrendCSV(c *gin.Context, report capacityTrendReport) {
	filename := fmt.Sprintf("capacity_%s_%s.csv", report.From, report.To)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{
		"from", "to", "days", "node_id", "node_name", "gpu_model", "gpu_count", "capacity_gpu_hours", "active_gpu_hours",
		"utilization_pct", "idle_pct", "active_users", "points_consumed", "peak_day", "peak_gpu_hours",
	})
	hours := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	pct := func(v *float64) string {
		if v == nil {
			return ""
		}
		return hours(*v)
	}
	for _, r := range report.ByNode {
		_ = w.Write([]string{
			report.From,
			report.To,
			strconv.Itoa(report.Days),
			csvSafeCell(r.NodeID),
			csvSafeCell(r.NodeName),
			csvSafeCell(r.GPUModel),
			strconv.Itoa(r.GPUCount),
			hours(r.CapacityGPUHours),
			hours(r.ActiveGPUHours),
			pct(r.UtilizationPct),
			pct(r.IdlePct),
			strconv.Itoa(r.ActiveUsers),
			billingAmountText(r.PointsConsumed),
			r.PeakDay,
			hours(r.PeakGPUHours),
		})
	}
	w.Flush()
}

// handleAdminCapacityTrend：GET /api/admin/usage/capacity-trend
func (s *Server) handleAdminCapacityTrend(c *gin.Context) {
	b := s.capacityBackend()
	if b == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	requested, err := parseCapacityDays(c.Query("days"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, now := c.Request.Context(), s.capacityNow()
	first, last, ok, err := b.CapacityRollupRange(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	from, to, days := time.Time{}, time.Time{}, 0
	if ok {
		from, to, days = capacityWindow(requested, now, first, last)
	}
	var data capacityTrendData
	if days > 0 {
		if data, err = b.LoadCapacityTrendData(ctx, from, to); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	report := buildCapacityTrend(data, from, to, days)
	if auditWhenCSV(c) {
		writeCapacityTrendCSV(c, report)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"requested_days": requested,
		"days":           report.Days,
		"from":           report.From,
		"to":             report.To,
		"summary":        report.Summary,
		"by_node":        report.ByNode,
		"by_model":       report.ByModel,
		"daily":          report.Daily,
		"generated_at":   formatRFC3339InBeijing(now),
	})
}

func (s *Server) registerCapacityTrendRoutes(admin *gin.RouterGroup) {
	admin.GET("/usage/capacity-trend", s.requireSuperAdmin(), s.handleAdminCapacityTrend)
}
