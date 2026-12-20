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
	"github.com/lib/pq"
)

// 月度账单与预算预警（第二期）：
//   - GET /api/admin/billing/monthly-report?month=YYYY-MM（超级管理员，默认北京时间当月），?format=csv 导出。
//     逐账号列出当月 GPU 进程时长、已用积分、月度额度、追加发放、当前余额、节点专属余额与用量最多的节点类型。
//     用量来自 usage_daily_summaries（永久保留）；追加发放是 recharge_records 中金额为正、且不是月初重置 / 结转的记录。
//     月度额度按当前配置计算（特殊规则优先，其次按学号类别），只有普通用户（role=user）有月度额度。
//   - 月度预算预警 user.points.budget_alert：每 10 分钟检查一次当月已用积分，达到月度额度 × budget_alert_ratio
//     （默认 0.8）时向该用户订阅了此事件的个人通道发送，每个账号每月最多一次（user_points_budget_alerts）。
//     HA 备机不发送；没有订阅通道的账号不记录，订阅后的下一轮检查仍会提醒。

const (
	defaultBudgetAlertRatio  = 0.8
	maxBudgetAlertRatio      = 10.0
	budgetAlertCheckInterval = 10 * time.Minute
	budgetAlertFirstDelay    = time.Minute
	billingMonthKeyLayout    = "2006-01"
)

// billingResetMethods 是月初重置写入积分记录的方法名，不计入“追加发放”。
var billingResetMethods = []string{"monthly_reset", "monthly_carryover_reset"}

// ---------- 配置 ----------

// budgetAlertRatio 返回预算预警比例；未配置时为 0.8，配置为 0 或负数时关闭预警。
func (c Config) budgetAlertRatio() (float64, bool) {
	if c.BudgetAlertRatio == nil {
		return defaultBudgetAlertRatio, true
	}
	r := *c.BudgetAlertRatio
	if math.IsNaN(r) || r <= 0 {
		return 0, false
	}
	return r, true
}

func (c *Config) validateBillingGovernance() error {
	if c.BudgetAlertRatio == nil {
		return nil
	}
	r := *c.BudgetAlertRatio
	if math.IsNaN(r) || math.IsInf(r, 0) || r > maxBudgetAlertRatio {
		return fmt.Errorf("budget_alert_ratio 必须是不超过 %.0f 的数字（0 或负数表示关闭）", maxBudgetAlertRatio)
	}
	return nil
}

// ---------- 数据 ----------

type billingAccountRow struct {
	Username  string
	RealName  string
	StudentID string
	Role      string
}

type billingUsageRow struct {
	Username   string
	NodeID     string
	NodeType   string // 节点 GPU 型号；没有 GPU 型号时为空
	GPUSeconds float64
	Cost       float64
}

type billingBalanceRow struct {
	General   float64
	Carryover float64
	Topup     float64
}

type monthlyBillingData struct {
	Accounts  []billingAccountRow
	Admins    map[string]bool
	Usage     []billingUsageRow
	Grants    map[string]float64
	Balances  map[string]billingBalanceRow
	Exclusive map[string]float64
	Config    MonthlyPointsConfig
	Special   map[string]float64
}

type budgetAlertRecord struct {
	Username         string
	MonthKey         string
	MonthlyGrant     float64
	PointsSpent      float64
	Ratio            float64
	ChannelsEnqueued int
}

type billingReportBackend interface {
	LoadMonthlyBillingData(ctx context.Context, from, to time.Time) (monthlyBillingData, error)
	ListBudgetAlertUsers(ctx context.Context, monthKey string) (map[string]bool, error)
	HasBudgetAlertSubscription(ctx context.Context, username string) (bool, error)
	RecordBudgetAlert(ctx context.Context, rec budgetAlertRecord) (bool, error)
}

func (s *Server) billingBackend() billingReportBackend {
	if s.billingStore != nil {
		return s.billingStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

func (s *Server) billingNow() time.Time {
	if s.billingClock != nil {
		return s.billingClock()
	}
	return time.Now()
}

// ---------- 报表 ----------

type MonthlyBillingRow struct {
	Username         string   `json:"username"`
	RealName         string   `json:"real_name"`
	StudentID        string   `json:"student_id"`
	Role             string   `json:"role"`
	GPUHours         float64  `json:"gpu_hours"`
	PointsSpent      float64  `json:"points_spent"`
	MonthlyGrant     float64  `json:"monthly_grant"`
	PointsGranted    float64  `json:"points_granted"`
	SpentRatio       *float64 `json:"spent_ratio"`
	CurrentBalance   float64  `json:"current_balance"`
	ExclusiveBalance float64  `json:"exclusive_balance"`
	TopNodeType      string   `json:"top_node_type"`
	NodeCount        int      `json:"node_count"`
}

type monthlyBillingTotals struct {
	Users         int     `json:"users"`
	ActiveUsers   int     `json:"active_users"`
	GPUHours      float64 `json:"gpu_hours"`
	PointsSpent   float64 `json:"points_spent"`
	PointsGranted float64 `json:"points_granted"`
}

type monthlyBillingReport struct {
	Month  string               `json:"month"`
	From   string               `json:"from"`
	To     string               `json:"to"`
	Rows   []MonthlyBillingRow  `json:"rows"`
	Totals monthlyBillingTotals `json:"totals"`
}

// monthlyGrantFor 返回账号当月的月度额度：只有普通用户有额度，特殊规则优先，其次按学号类别。
func monthlyGrantFor(acc billingAccountRow, cfg MonthlyPointsConfig, special map[string]float64) float64 {
	if strings.TrimSpace(acc.Role) != "user" {
		return 0
	}
	if v, ok := special[strings.TrimSpace(acc.Username)]; ok {
		return v
	}
	return monthlyBasePointsByStudentID(acc.StudentID, cfg)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// buildMonthlyBillingReport 是账单的纯计算部分：平台账号（管理员除外）每人一行，当月有用量或追加发放、
// 但没有平台账号的计费名（例如未绑定的本地账号）也各占一行。
func buildMonthlyBillingReport(data monthlyBillingData, monthKey string, from, to time.Time) monthlyBillingReport {
	type nodeTypeAgg struct {
		cost       float64
		gpuSeconds float64
	}
	type userAgg struct {
		gpuSeconds float64
		cost       float64
		nodes      map[string]bool
		types      map[string]*nodeTypeAgg
	}
	usage := map[string]*userAgg{}
	for _, u := range data.Usage {
		name := strings.TrimSpace(u.Username)
		if name == "" {
			continue
		}
		agg := usage[name]
		if agg == nil {
			agg = &userAgg{nodes: map[string]bool{}, types: map[string]*nodeTypeAgg{}}
			usage[name] = agg
		}
		agg.gpuSeconds += u.GPUSeconds
		agg.cost += u.Cost
		node := strings.TrimSpace(u.NodeID)
		if node != "" {
			agg.nodes[node] = true
		}
		key := strings.TrimSpace(u.NodeType)
		if key == "" {
			key = node
		}
		if key == "" {
			continue
		}
		t := agg.types[key]
		if t == nil {
			t = &nodeTypeAgg{}
			agg.types[key] = t
		}
		t.cost += u.Cost
		t.gpuSeconds += u.GPUSeconds
	}

	rowsByUser := map[string]*MonthlyBillingRow{}
	ensure := func(name string) *MonthlyBillingRow {
		r := rowsByUser[name]
		if r == nil {
			r = &MonthlyBillingRow{Username: name}
			rowsByUser[name] = r
		}
		return r
	}
	for _, acc := range data.Accounts {
		name := strings.TrimSpace(acc.Username)
		if name == "" || data.Admins[name] {
			continue
		}
		r := ensure(name)
		r.RealName = strings.TrimSpace(acc.RealName)
		r.StudentID = strings.TrimSpace(acc.StudentID)
		r.Role = strings.TrimSpace(acc.Role)
		r.MonthlyGrant = round4(monthlyGrantFor(acc, data.Config, data.Special))
	}
	for name := range usage {
		if !data.Admins[name] {
			ensure(name)
		}
	}
	for name, granted := range data.Grants {
		name = strings.TrimSpace(name)
		if name != "" && granted > 0 && !data.Admins[name] {
			ensure(name)
		}
	}

	out := monthlyBillingReport{
		Month: monthKey,
		From:  inBeijing(from).Format("2006-01-02"),
		To:    inBeijing(to.Add(-time.Nanosecond)).Format("2006-01-02"),
		Rows:  make([]MonthlyBillingRow, 0, len(rowsByUser)),
	}
	for name, r := range rowsByUser {
		if agg := usage[name]; agg != nil {
			r.GPUHours = round2(agg.gpuSeconds / 3600)
			r.PointsSpent = round4(agg.cost)
			r.NodeCount = len(agg.nodes)
			bestKey := ""
			var best *nodeTypeAgg
			for key, t := range agg.types {
				switch {
				case best == nil,
					t.cost > best.cost,
					t.cost == best.cost && t.gpuSeconds > best.gpuSeconds,
					t.cost == best.cost && t.gpuSeconds == best.gpuSeconds && key < bestKey:
					best, bestKey = t, key
				}
			}
			r.TopNodeType = bestKey
		}
		r.PointsGranted = round4(data.Grants[name])
		if bal, ok := data.Balances[name]; ok {
			r.CurrentBalance = round4(bal.General + bal.Carryover + bal.Topup)
		}
		r.ExclusiveBalance = round4(data.Exclusive[name])
		if r.MonthlyGrant > 0 {
			ratio := math.Round(r.PointsSpent/r.MonthlyGrant*10000) / 10000
			r.SpentRatio = &ratio
		}
		out.Rows = append(out.Rows, *r)
		out.Totals.Users++
		if r.PointsSpent > 0 || r.GPUHours > 0 {
			out.Totals.ActiveUsers++
		}
		out.Totals.GPUHours += r.GPUHours
		out.Totals.PointsSpent += r.PointsSpent
		out.Totals.PointsGranted += r.PointsGranted
	}
	out.Totals.GPUHours = round2(out.Totals.GPUHours)
	out.Totals.PointsSpent = round4(out.Totals.PointsSpent)
	out.Totals.PointsGranted = round4(out.Totals.PointsGranted)
	sort.Slice(out.Rows, func(i, j int) bool {
		a, b := out.Rows[i], out.Rows[j]
		if a.PointsSpent != b.PointsSpent {
			return a.PointsSpent > b.PointsSpent
		}
		if a.GPUHours != b.GPUHours {
			return a.GPUHours > b.GPUHours
		}
		return a.Username < b.Username
	})
	return out
}

// billingMonthRange 返回 t 所在月份（北京时间）的起止时刻与 YYYY-MM。
func billingMonthRange(t time.Time) (time.Time, time.Time, string) {
	t = inBeijing(t)
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, beijingLocation)
	return start, start.AddDate(0, 1, 0), start.Format(billingMonthKeyLayout)
}

// parseBillingMonth 解析 YYYY-MM；为空时取 now 所在月份，不接受未来月份。
func parseBillingMonth(raw string, now time.Time) (time.Time, time.Time, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		start, end, key := billingMonthRange(now)
		return start, end, key, nil
	}
	t, err := time.ParseInLocation(billingMonthKeyLayout, raw, beijingLocation)
	if err != nil || t.Year() < 2000 {
		return time.Time{}, time.Time{}, "", errors.New("month 格式应为 YYYY-MM")
	}
	start, end, key := billingMonthRange(t)
	if start.After(inBeijing(now)) {
		return time.Time{}, time.Time{}, "", errors.New("month 不能晚于当前月份")
	}
	return start, end, key, nil
}

// ---------- 存储 ----------

func (s *Store) LoadMonthlyBillingData(ctx context.Context, from, to time.Time) (monthlyBillingData, error) {
	out := monthlyBillingData{
		Admins:    map[string]bool{},
		Grants:    map[string]float64{},
		Balances:  map[string]billingBalanceRow{},
		Exclusive: map[string]float64{},
		Special:   map[string]float64{},
	}
	if s == nil || s.db == nil {
		return out, errors.New("database unavailable")
	}
	from, to = inBeijing(from), inBeijing(to)
	cfg, err := s.GetMonthlyPointsConfig(ctx)
	if err != nil {
		return out, err
	}
	out.Config = cfg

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
SELECT username, COALESCE(real_name, ''), COALESCE(student_id, ''), COALESCE(role, '')
FROM user_accounts
ORDER BY username`, func(rows *sql.Rows) error {
		var a billingAccountRow
		if err := rows.Scan(&a.Username, &a.RealName, &a.StudentID, &a.Role); err != nil {
			return err
		}
		out.Accounts = append(out.Accounts, a)
		return nil
	}); err != nil {
		return out, err
	}
	if err := query(`SELECT username FROM admin_accounts`, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		out.Admins[strings.TrimSpace(name)] = true
		return nil
	}); err != nil {
		return out, err
	}
	if err := query(`
SELECT uds.username, uds.node_id, COALESCE(n.gpu_model, ''),
       COALESCE(SUM(uds.gpu_active_seconds), 0)::double precision,
       COALESCE(SUM(uds.total_cost), 0)::double precision
FROM usage_daily_summaries uds
LEFT JOIN nodes n ON n.node_id = uds.node_id
WHERE uds.usage_date >= $1::date AND uds.usage_date < $2::date
GROUP BY uds.username, uds.node_id, n.gpu_model`, func(rows *sql.Rows) error {
		var u billingUsageRow
		if err := rows.Scan(&u.Username, &u.NodeID, &u.NodeType, &u.GPUSeconds, &u.Cost); err != nil {
			return err
		}
		out.Usage = append(out.Usage, u)
		return nil
	}, from.Format("2006-01-02"), to.Format("2006-01-02")); err != nil {
		return out, err
	}
	// recharge_records.created_at 是北京时间墙上时间（TIMESTAMP），按墙上时间比较。
	if err := query(`
SELECT username, COALESCE(SUM(amount), 0)::double precision
FROM recharge_records
WHERE created_at >= $1::timestamp AND created_at < $2::timestamp
  AND amount > 0
  AND method <> ALL($3::text[])
GROUP BY username`, func(rows *sql.Rows) error {
		var name string
		var granted float64
		if err := rows.Scan(&name, &granted); err != nil {
			return err
		}
		out.Grants[strings.TrimSpace(name)] = granted
		return nil
	}, from.Format("2006-01-02 15:04:05"), to.Format("2006-01-02 15:04:05"), pq.Array(billingResetMethods)); err != nil {
		return out, err
	}
	if err := query(`
SELECT username, balance::double precision, carryover_balance::double precision, topup_balance::double precision
FROM users`, func(rows *sql.Rows) error {
		var name string
		var b billingBalanceRow
		if err := rows.Scan(&name, &b.General, &b.Carryover, &b.Topup); err != nil {
			return err
		}
		out.Balances[strings.TrimSpace(name)] = b
		return nil
	}); err != nil {
		return out, err
	}
	if err := query(`
SELECT username, COALESCE(SUM(balance), 0)::double precision
FROM user_node_exclusive_points
GROUP BY username`, func(rows *sql.Rows) error {
		var name string
		var v float64
		if err := rows.Scan(&name, &v); err != nil {
			return err
		}
		out.Exclusive[strings.TrimSpace(name)] = v
		return nil
	}); err != nil {
		return out, err
	}
	if err := query(`
SELECT username, monthly_points::double precision
FROM special_monthly_points_rules
WHERE enabled = TRUE`, func(rows *sql.Rows) error {
		var name string
		var v float64
		if err := rows.Scan(&name, &v); err != nil {
			return err
		}
		out.Special[strings.TrimSpace(name)] = v
		return nil
	}); err != nil {
		return out, err
	}
	return out, nil
}

func (s *Store) ListBudgetAlertUsers(ctx context.Context, monthKey string) (map[string]bool, error) {
	out := map[string]bool{}
	if s == nil || s.db == nil {
		return out, errors.New("database unavailable")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT username FROM user_points_budget_alerts WHERE month_key = $1`, monthKey)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return out, err
		}
		out[strings.TrimSpace(name)] = true
	}
	return out, rows.Err()
}

// HasBudgetAlertSubscription 判断账号是否有启用且订阅了预算预警的个人通道。
func (s *Store) HasBudgetAlertSubscription(ctx context.Context, username string) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("database unavailable")
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1 FROM admin_notification_channels
  WHERE enabled = TRUE AND scope = 'personal' AND owner_username = $1 AND $2 = ANY(subscribed_events)
)`, strings.TrimSpace(username), NotifyEventUserPointsBudgetAlert).Scan(&ok)
	return ok, err
}

// RecordBudgetAlert 记录某账号当月已触发预算预警；已有记录时返回 false。
func (s *Store) RecordBudgetAlert(ctx context.Context, rec budgetAlertRecord) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("database unavailable")
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO user_points_budget_alerts(username, month_key, monthly_grant, points_spent, alert_ratio, channels_enqueued)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (username, month_key) DO NOTHING`,
		rec.Username, rec.MonthKey, rec.MonthlyGrant, rec.PointsSpent, rec.Ratio, rec.ChannelsEnqueued)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---------- 预算预警 ----------

// budgetAlertCandidates 返回达到预警比例、本月尚未提醒过的账号（只看有月度额度的账号）。
func budgetAlertCandidates(rows []MonthlyBillingRow, ratio float64, alerted map[string]bool) []MonthlyBillingRow {
	out := make([]MonthlyBillingRow, 0)
	if ratio <= 0 {
		return out
	}
	for _, r := range rows {
		if r.MonthlyGrant <= 0 || alerted[r.Username] {
			continue
		}
		if r.PointsSpent+1e-9 >= r.MonthlyGrant*ratio {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func budgetAlertEvent(row MonthlyBillingRow, monthKey string, ratio float64) AdminNotificationEvent {
	pct := strconv.FormatFloat(math.Round(ratio*1000)/10, 'f', -1, 64)
	return AdminNotificationEvent{
		EventType:      NotifyEventUserPointsBudgetAlert,
		TargetUsername: row.Username,
		DedupeKey:      fmt.Sprintf("points_budget:%s:%s", row.Username, monthKey),
		Title:          fmt.Sprintf("[月度预算预警] %s 已用 %.2f 积分，达到月度额度的 %s%%", monthKey, row.PointsSpent, pct),
		Body: fmt.Sprintf(
			"账号：%s\n月份：%s\n本月已用积分：%.2f\n月度额度：%.2f（预警比例 %s%%）\n当前可用余额（通用+结转+充值）：%.2f\n本月不再重复提醒。",
			row.Username, monthKey, row.PointsSpent, row.MonthlyGrant, pct, row.CurrentBalance,
		),
		LinkPath: "/user/balance",
		Data: map[string]any{
			"username":        row.Username,
			"month":           monthKey,
			"points_spent":    round4(row.PointsSpent),
			"monthly_grant":   round4(row.MonthlyGrant),
			"alert_ratio":     ratio,
			"current_balance": round4(row.CurrentBalance),
		},
	}
}

func (s *Server) emitBudgetAlert(ctx context.Context, ev AdminNotificationEvent) (int, error) {
	if s.budgetAlertNotify != nil {
		return s.budgetAlertNotify(ev)
	}
	if s.store == nil || s.store.db == nil {
		return 0, errors.New("database unavailable")
	}
	n, err := s.store.EnqueueAdminNotification(ctx, ev)
	if err == nil && n > 0 {
		s.wakeAdminNotificationWorker()
	}
	return n, err
}

// checkPointsBudgetAlerts 检查当月预算并发送预警，返回本轮新提醒的账号数。HA 备机直接跳过。
// 先按去重键入队（重复执行不会重复发送），再写入当月记录；两步之间失败时下一轮会补上记录。
func (s *Server) checkPointsBudgetAlerts(ctx context.Context) (int, error) {
	if s == nil || s.isHAStandbyController() {
		return 0, nil
	}
	ratio, enabled := s.cfg.budgetAlertRatio()
	if !enabled {
		return 0, nil
	}
	backend := s.billingBackend()
	if backend == nil {
		return 0, errors.New("database unavailable")
	}
	start, end, monthKey := billingMonthRange(s.billingNow())
	data, err := backend.LoadMonthlyBillingData(ctx, start, end)
	if err != nil {
		return 0, err
	}
	alerted, err := backend.ListBudgetAlertUsers(ctx, monthKey)
	if err != nil {
		return 0, err
	}
	report := buildMonthlyBillingReport(data, monthKey, start, end)
	sent := 0
	for _, row := range budgetAlertCandidates(report.Rows, ratio, alerted) {
		subscribed, err := backend.HasBudgetAlertSubscription(ctx, row.Username)
		if err != nil {
			log.Printf("[warn] 预算预警检查订阅失败：username=%s err=%v", row.Username, err)
			continue
		}
		if !subscribed {
			continue
		}
		n, err := s.emitBudgetAlert(ctx, budgetAlertEvent(row, monthKey, ratio))
		if err != nil {
			log.Printf("[warn] 预算预警入队失败：username=%s err=%v", row.Username, err)
			continue
		}
		inserted, err := backend.RecordBudgetAlert(ctx, budgetAlertRecord{
			Username:         row.Username,
			MonthKey:         monthKey,
			MonthlyGrant:     row.MonthlyGrant,
			PointsSpent:      row.PointsSpent,
			Ratio:            ratio,
			ChannelsEnqueued: n,
		})
		if err != nil {
			log.Printf("[warn] 预算预警记录写入失败：username=%s err=%v", row.Username, err)
			continue
		}
		if inserted {
			sent++
		}
	}
	return sent, nil
}

// StartPointsBudgetAlertScheduler 启动后约 1 分钟首次检查，之后每 10 分钟一次。
func (s *Server) StartPointsBudgetAlertScheduler(ctx context.Context) {
	if _, enabled := s.cfg.budgetAlertRatio(); !enabled {
		log.Printf("月度预算预警已关闭（budget_alert_ratio <= 0）")
		return
	}
	go func() {
		run := func() {
			jobCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if n, err := s.checkPointsBudgetAlerts(jobCtx); err != nil {
				log.Printf("月度预算预警检查异常：%v", err)
			} else if n > 0 {
				log.Printf("月度预算预警：本轮提醒 %d 个账号", n)
			}
		}
		timer := time.NewTimer(budgetAlertFirstDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		run()
		ticker := time.NewTicker(budgetAlertCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
}

// ---------- 接口 ----------

func billingAmountText(v float64) string {
	return strconv.FormatFloat(round4(v), 'f', -1, 64)
}

func writeMonthlyBillingCSV(c *gin.Context, report monthlyBillingReport) {
	filename := fmt.Sprintf("billing_%s.csv", report.Month)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{
		"month", "username", "real_name", "student_id", "role", "gpu_hours", "points_spent", "monthly_grant",
		"points_granted", "spent_ratio", "current_balance", "exclusive_balance", "top_node_type", "node_count",
	})
	for _, r := range report.Rows {
		ratio := ""
		if r.SpentRatio != nil {
			ratio = strconv.FormatFloat(*r.SpentRatio, 'f', -1, 64)
		}
		_ = w.Write([]string{
			report.Month,
			csvSafeCell(r.Username),
			csvSafeCell(r.RealName),
			csvSafeCell(r.StudentID),
			csvSafeCell(r.Role),
			strconv.FormatFloat(r.GPUHours, 'f', 2, 64),
			billingAmountText(r.PointsSpent),
			billingAmountText(r.MonthlyGrant),
			billingAmountText(r.PointsGranted),
			ratio,
			billingAmountText(r.CurrentBalance),
			billingAmountText(r.ExclusiveBalance),
			csvSafeCell(r.TopNodeType),
			strconv.Itoa(r.NodeCount),
		})
	}
	w.Flush()
}

// handleAdminBillingMonthlyReport：GET /api/admin/billing/monthly-report（超级管理员），?format=csv 导出。
func (s *Server) handleAdminBillingMonthlyReport(c *gin.Context) {
	backend := s.billingBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	now := s.billingNow()
	from, to, monthKey, err := parseBillingMonth(c.Query("month"), now)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	data, err := backend.LoadMonthlyBillingData(c.Request.Context(), from, to)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	report := buildMonthlyBillingReport(data, monthKey, from, to)
	if auditWhenCSV(c) {
		writeMonthlyBillingCSV(c, report)
		return
	}
	var alertRatio any
	if ratio, enabled := s.cfg.budgetAlertRatio(); enabled {
		alertRatio = ratio
	}
	c.JSON(http.StatusOK, gin.H{
		"month":              report.Month,
		"from":               report.From,
		"to":                 report.To,
		"rows":               report.Rows,
		"totals":             report.Totals,
		"budget_alert_ratio": alertRatio,
		"generated_at":       formatRFC3339InBeijing(now),
	})
}

func (s *Server) registerBillingReportRoutes(admin *gin.RouterGroup) {
	admin.GET("/billing/monthly-report", s.requireSuperAdmin(), s.handleAdminBillingMonthlyReport)
}
