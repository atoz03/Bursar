package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 年度回顾：每个用户看自己一年用量的故事卡片（页面 /user/annual-review），由超级管理员在“趣味 → 年度回顾”开放。
//
// 按年开放的功能，不需要时整块删除：本文件与 annual_review_test.go，api.go 的两处注册与 Server 字段，
// audit_log.go 的一行，app_settings 的三个 annual_review_* 键，以及前端 annualReview / AnnualReviewPanel / UserAnnualReview 相关文件。没有自己的表和后台任务。
//
// 数据口径：
//   - 时长、积分、活跃日、连续天数与节点来自 usage_daily_summaries（永久保留）。时长按进程累计，与月度账单一致。
//   - 作息（深夜占比、活跃时段、最晚活跃）来自逐分钟的 usage_records。它只保留最近若干天，因此同时返回
//     样本起点 hourly_from；一条记录都没有时不判断作息。
//   - 积分只给到账总额，不按来源拆分；百分位只返回一个比例。两者都不带其他用户或审批方式的信息。

const (
	appSettingAnnualReviewEnabled  = "annual_review_enabled"
	appSettingAnnualReviewYear     = "annual_review_year"
	appSettingAnnualReviewGreeting = "annual_review_greeting"

	annualReviewMinYear          = 2020
	annualReviewGreetingMaxRunes = 200

	// annualReviewGPUSample 是判断 GPU 型号时读取的最近 GPU 进程记录数上限，避免解析一整年的 JSONB。
	annualReviewGPUSample = 20000

	// 人设规则。活跃不足 3 天或累计不足 10 小时算新人；逐分钟样本不足 1 小时不判断作息。
	annualReviewNewcomerDays  = 3
	annualReviewNewcomerHours = 10.0
	annualReviewMinSample     = 60
	// 一天里均匀运行时 0–6 点占 25%，明显高于它才算熬夜；四个 6 小时时段都不低于 18% 算全天候。
	annualReviewNightRatio  = 0.35
	annualReviewAllDayRatio = 0.18
)

var errAnnualReviewDisabled = newWorkspaceError(http.StatusForbidden, "annual_review_disabled", "年度回顾暂未开放")

// ---------- 数据 ----------

type AnnualReviewSettings struct {
	Enabled  bool   `json:"enabled"`
	Year     int    `json:"year"`
	Greeting string `json:"greeting"`
}

// AnnualReviewYear 是某一年的数据概况，活跃用户是当年有使用记录的平台账号（不含管理员）。
type AnnualReviewYear struct {
	Year        int    `json:"year"`
	ActiveUsers int    `json:"active_users"`
	DataFrom    string `json:"data_from"`
	DataTo      string `json:"data_to"`
}

type annualReviewAdminView struct {
	AnnualReviewSettings
	Stats AnnualReviewYear   `json:"stats"` // 当前所选年份
	Years []AnnualReviewYear `json:"years"` // 可选年份，新的在前
}

type AnnualReviewDay struct {
	Date        string  `json:"date"`
	GPUHours    float64 `json:"gpu_hours"`
	PointsSpent float64 `json:"points_spent"`
}

type AnnualReviewPersona struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
}

// AnnualReviewReport 是一个用户的年度回顾。没有数据的日期与编号为空字符串，没有数据的对象与时刻为 null。
type AnnualReviewReport struct {
	Year     int    `json:"year"`
	Username string `json:"username"`
	RealName string `json:"real_name"`
	Greeting string `json:"greeting"`
	// DataFrom / DataTo 是平台当年有用量数据的首末日期，可能晚于 1 月 1 日。
	DataFrom string `json:"data_from"`
	DataTo   string `json:"data_to"`

	TotalGPUHours       float64 `json:"total_gpu_hours"`
	TotalCPUHours       float64 `json:"total_cpu_hours"`
	TotalPointsSpent    float64 `json:"total_points_spent"`
	TotalPointsCredited float64 `json:"total_points_credited"`
	ActiveDays          int     `json:"active_days"`
	FirstActiveDate     string  `json:"first_active_date"`

	BusiestDay        *AnnualReviewDay `json:"busiest_day"`
	LongestStreakDays int              `json:"longest_streak_days"`

	// HourlyMinutes 是样本中一天 24 个小时各自有进程运行的分钟数，HourlyFrom 是样本的第一天。
	HourlyMinutes  [24]int             `json:"hourly_minutes"`
	HourlyFrom     string              `json:"hourly_from"`
	LateNightRatio float64             `json:"late_night_ratio"` // 0–6 点所占比例，0–1
	PeakHour       *int                `json:"peak_hour"`
	LatestActiveAt *time.Time          `json:"latest_active_at"`
	Persona        AnnualReviewPersona `json:"persona"`

	TopNodeID      string `json:"top_node_id"`
	TopGPUModel    string `json:"top_gpu_model"`
	NodesUsedCount int    `json:"nodes_used_count"`

	// GPUHoursPercentile 是 GPU 时长不超过本人的活跃用户占比（0–100，含本人）；没有用过 GPU 时为 0。
	GPUHoursPercentile float64 `json:"gpu_hours_percentile"`
}

// annualReviewUsage 是一个用户一天在一台节点上的用量。
type annualReviewUsage struct {
	Date       string
	NodeID     string
	NodeModel  string // 节点登记的 GPU 型号；节点已删除时为空
	GPUSeconds float64
	CPUSeconds float64
	Points     float64
}

// annualReviewHour 是逐分钟样本中某个小时的活跃情况，First 与 Latest 分别是最早的一天和最晚的钟点。
type annualReviewHour struct {
	Hour    int
	Minutes int
	First   time.Time
	Latest  time.Time
}

// annualReviewGPU 是抽样记录里某台节点上某种 GPU 出现的次数。
type annualReviewGPU struct {
	NodeID string
	Model  string
	Count  float64
}

type annualReviewData struct {
	Found    bool // 平台账号存在
	RealName string
	DataFrom string
	DataTo   string
	Usage    []annualReviewUsage // 按日期升序
	Hours    []annualReviewHour
	GPUs     []annualReviewGPU
	Credited float64
	// ActiveUsers 是当年活跃用户数，AtOrBelow 是其中 GPU 时长不超过本人的人数。
	ActiveUsers int
	AtOrBelow   int
}

// ---------- 计算 ----------

// annualReviewWindow 返回某年的北京时间范围 [1 月 1 日 0 点, 次年 1 月 1 日 0 点)。
func annualReviewWindow(year int) (from time.Time, to time.Time) {
	from = time.Date(year, time.January, 1, 0, 0, 0, 0, beijingLocation)
	return from, from.AddDate(1, 0, 0)
}

type annualReviewTotals struct {
	gpuSeconds float64
	cpuSeconds float64
	points     float64
}

func (t *annualReviewTotals) add(u annualReviewUsage) {
	t.gpuSeconds += u.GPUSeconds
	t.cpuSeconds += u.CPUSeconds
	t.points += u.Points
}

// above 先比 GPU 时长，只用 CPU 的用户依次比积分与 CPU 时长。
func (t annualReviewTotals) above(o annualReviewTotals) bool {
	if t.gpuSeconds != o.gpuSeconds {
		return t.gpuSeconds > o.gpuSeconds
	}
	if t.points != o.points {
		return t.points > o.points
	}
	return t.cpuSeconds > o.cpuSeconds
}

func annualReviewHours(seconds float64) float64 {
	return round2(seconds / 3600)
}

// buildAnnualReview 是年度回顾的纯计算部分，零用量用户得到全零的报告。
func buildAnnualReview(year int, username string, d annualReviewData) AnnualReviewReport {
	r := AnnualReviewReport{
		Year:                year,
		Username:            username,
		RealName:            d.RealName,
		DataFrom:            d.DataFrom,
		DataTo:              d.DataTo,
		TotalPointsCredited: round2(d.Credited),
	}
	var total annualReviewTotals
	days := map[string]annualReviewTotals{}
	nodes := map[string]annualReviewTotals{}
	models := map[string]string{}
	for _, u := range d.Usage {
		total.add(u)
		day, node := days[u.Date], nodes[u.NodeID]
		day.add(u)
		node.add(u)
		days[u.Date], nodes[u.NodeID] = day, node
		models[u.NodeID] = u.NodeModel
	}
	r.TotalGPUHours = annualReviewHours(total.gpuSeconds)
	r.TotalCPUHours = annualReviewHours(total.cpuSeconds)
	r.TotalPointsSpent = round2(total.points)

	dates := sortedKeys(days)
	r.ActiveDays = len(dates)
	r.LongestStreakDays = annualReviewStreak(dates)
	if len(dates) > 0 {
		r.FirstActiveDate = dates[0]
		busiest := dates[0]
		for _, date := range dates[1:] {
			if days[date].above(days[busiest]) {
				busiest = date
			}
		}
		r.BusiestDay = &AnnualReviewDay{Date: busiest, GPUHours: annualReviewHours(days[busiest].gpuSeconds), PointsSpent: round2(days[busiest].points)}
	}

	r.NodesUsedCount = len(nodes)
	for _, id := range sortedKeys(nodes) {
		if r.TopNodeID == "" || nodes[id].above(nodes[r.TopNodeID]) {
			r.TopNodeID = id
		}
	}
	r.TopGPUModel = annualReviewTopGPU(nodes, models, d.GPUs)
	if total.gpuSeconds > 0 {
		r.GPUHoursPercentile = annualReviewPercentile(d.AtOrBelow, d.ActiveUsers)
	}
	r.fillSchedule(d.Hours)
	r.Persona = annualReviewPersona(r)
	return r
}

// annualReviewStreak 返回最长连续天数，dates 升序且不重复。
func annualReviewStreak(dates []string) int {
	longest, run := 0, 0
	var next string
	for _, date := range dates {
		if date != next {
			run = 0
		}
		run++
		longest = max(longest, run)
		day, err := time.Parse(dateLayout, date)
		if err != nil {
			next = ""
			continue
		}
		next = day.AddDate(0, 0, 1).Format(dateLayout)
	}
	return longest
}

// annualReviewTopGPU 返回 GPU 时长最多的型号。全年时长只精确到节点，因此按抽样记录里该用户在这台节点上
// 实际用过的型号分摊（混插节点登记的只是第一张卡）；没有抽样记录的节点用登记的型号。
func annualReviewTopGPU(nodes map[string]annualReviewTotals, registered map[string]string, sample []annualReviewGPU) string {
	counts := map[string]float64{}
	for _, g := range sample {
		if g.Model != "" {
			counts[g.NodeID] += g.Count
		}
	}
	seconds := map[string]float64{}
	for _, g := range sample {
		if g.Model != "" && g.Count > 0 {
			seconds[g.Model] += nodes[g.NodeID].gpuSeconds * g.Count / counts[g.NodeID]
		}
	}
	for id, node := range nodes {
		if counts[id] == 0 && registered[id] != "" {
			seconds[registered[id]] += node.gpuSeconds
		}
	}
	top := ""
	for _, model := range sortedKeys(seconds) {
		if seconds[model] > 0 && (top == "" || seconds[model] > seconds[top]) {
			top = model
		}
	}
	return top
}

// annualReviewPercentile 向下取到一位小数，只有第一名才会是 100。
func annualReviewPercentile(atOrBelow int, active int) float64 {
	if active <= 0 {
		return 0
	}
	return float64(min(max(atOrBelow, 0), active)*1000/active) / 10
}

// fillSchedule 由逐分钟样本得到作息。“最晚活跃”把清晨 6 点当作一天的开始，因此凌晨 5:59 最晚。
func (r *AnnualReviewReport) fillSchedule(hours []annualReviewHour) {
	total, night, latest := 0, 0, -1
	var first time.Time
	for _, h := range hours {
		if h.Hour < 0 || h.Hour > 23 || h.Minutes <= 0 {
			continue
		}
		r.HourlyMinutes[h.Hour] = h.Minutes
		total += h.Minutes
		if h.Hour < 6 {
			night += h.Minutes
		}
		if first.IsZero() || h.First.Before(first) {
			first = h.First
		}
		if order := (h.Hour + 18) % 24; order > latest {
			latest = order
			at := h.Latest
			r.LatestActiveAt = &at
		}
	}
	if total == 0 {
		return
	}
	peak := 0
	for hour, minutes := range r.HourlyMinutes {
		if minutes > r.HourlyMinutes[peak] {
			peak = hour
		}
	}
	r.PeakHour = &peak
	r.LateNightRatio = round4(float64(night) / float64(total))
	r.HourlyFrom = first.Format(dateLayout)
}

func annualReviewPersona(r AnnualReviewReport) AnnualReviewPersona {
	total := 0
	var quarters [4]int // 每 6 小时一段，从 0 点开始
	for hour, minutes := range r.HourlyMinutes {
		total += minutes
		quarters[hour/6] += minutes
	}
	allDay := true
	for _, minutes := range quarters {
		allDay = allDay && float64(minutes) >= annualReviewAllDayRatio*float64(total)
	}
	switch {
	case r.ActiveDays < annualReviewNewcomerDays || r.TotalGPUHours+r.TotalCPUHours < annualReviewNewcomerHours:
		return AnnualReviewPersona{"apprentice", "新晋炼丹学徒", "丹炉刚刚生火，好戏还在后头"}
	case total < annualReviewMinSample:
		// 逐分钟记录太少或已过保留期，不判断作息。
	case r.LateNightRatio >= annualReviewNightRatio:
		return AnnualReviewPersona{"night_owl", "午夜炼丹师", "夜深人静，正是炉火最旺的时候"}
	case allDay:
		return AnnualReviewPersona{"all_day", "全天候算力战士", "从清晨到深夜，算力从不打烊"}
	case *r.PeakHour >= 6 && *r.PeakHour < 10:
		return AnnualReviewPersona{"early_bird", "早八卷王", "别人刚起床，你的任务已经在跑了"}
	}
	return AnnualReviewPersona{"steady", "稳定输出派", "不疾不徐，把每一度电都炼成结果"}
}

// ---------- 存储 ----------

type annualReviewBackend interface {
	// LoadAnnualReviewSettings 返回保存过的设置；没有保存过年份时 Year 为 0。
	LoadAnnualReviewSettings(ctx context.Context) (AnnualReviewSettings, error)
	SaveAnnualReviewSettings(ctx context.Context, settings AnnualReviewSettings) error
	// ListAnnualReviewYears 返回有用量数据的年份，新的在前。
	ListAnnualReviewYears(ctx context.Context) ([]AnnualReviewYear, error)
	LoadAnnualReviewData(ctx context.Context, username string, from time.Time, to time.Time) (annualReviewData, error)
}

// annualReviewUsers 是参与统计的平台账号，与运营看板一致：不含管理员，也不含未绑定的节点本地账号。
const annualReviewUsers = `(
  SELECT ua.username FROM user_accounts ua
  WHERE NOT EXISTS (SELECT 1 FROM admin_accounts aa WHERE aa.username = ua.username)
)`

func (s *Store) LoadAnnualReviewSettings(ctx context.Context) (AnnualReviewSettings, error) {
	var out AnnualReviewSettings
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM app_settings WHERE key = ANY($1)`,
		pq.Array([]string{appSettingAnnualReviewEnabled, appSettingAnnualReviewYear, appSettingAnnualReviewGreeting}))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return out, err
		}
		switch key {
		case appSettingAnnualReviewEnabled:
			out.Enabled = parseSettingBool(value, false)
		case appSettingAnnualReviewYear:
			out.Year = parseSettingInt(value, 0)
		case appSettingAnnualReviewGreeting:
			out.Greeting = value
		}
	}
	return out, rows.Err()
}

func (s *Store) SaveAnnualReviewSettings(ctx context.Context, settings AnnualReviewSettings) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at)
VALUES ($1, $2, NOW()), ($3, $4, NOW()), ($5, $6, NOW())
ON CONFLICT (key) DO UPDATE
SET value=EXCLUDED.value, updated_at=NOW()`,
		appSettingAnnualReviewEnabled, strconv.FormatBool(settings.Enabled),
		appSettingAnnualReviewYear, strconv.Itoa(settings.Year),
		appSettingAnnualReviewGreeting, settings.Greeting)
	return err
}

func (s *Store) ListAnnualReviewYears(ctx context.Context) ([]AnnualReviewYear, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT EXTRACT(YEAR FROM uds.usage_date)::int, COUNT(DISTINCT pu.username),
       to_char(MIN(uds.usage_date), 'YYYY-MM-DD'), to_char(MAX(uds.usage_date), 'YYYY-MM-DD')
FROM usage_daily_summaries uds
LEFT JOIN `+annualReviewUsers+` pu ON pu.username = uds.username
GROUP BY 1
ORDER BY 1 DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AnnualReviewYear, 0)
	for rows.Next() {
		var y AnnualReviewYear
		if err := rows.Scan(&y.Year, &y.ActiveUsers, &y.DataFrom, &y.DataTo); err != nil {
			return nil, err
		}
		out = append(out, y)
	}
	return out, rows.Err()
}

// LoadAnnualReviewData 在同一个只读快照里读取全部数据，期间到达的上报不会让本人的时长与排名对不上。
func (s *Store) LoadAnnualReviewData(ctx context.Context, username string, from time.Time, to time.Time) (annualReviewData, error) {
	var out annualReviewData
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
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
	fromDate, toDate := from.Format(dateLayout), to.Format(dateLayout)
	fromTime, toTime := fromDate+" 00:00:00", toDate+" 00:00:00" // TIMESTAMP 列保存北京时间墙上时间

	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
         SELECT 1 FROM user_accounts WHERE username = $1
         UNION ALL SELECT 1 FROM power_users WHERE username = $1
         UNION ALL SELECT 1 FROM admin_accounts WHERE username = $1
       ),
       COALESCE((SELECT TRIM(real_name) FROM user_accounts WHERE username = $1), '')`, username).Scan(&out.Found, &out.RealName); err != nil {
		return out, err
	}
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(to_char(MIN(usage_date), 'YYYY-MM-DD'), ''), COALESCE(to_char(MAX(usage_date), 'YYYY-MM-DD'), '')
FROM usage_daily_summaries
WHERE usage_date >= $1::date AND usage_date < $2::date`, fromDate, toDate).Scan(&out.DataFrom, &out.DataTo); err != nil {
		return out, err
	}

	gpuSeconds := 0.0
	if err := query(`
SELECT to_char(uds.usage_date, 'YYYY-MM-DD'), uds.node_id, TRIM(COALESCE(n.gpu_model, '')),
       uds.gpu_active_seconds::double precision, uds.cpu_active_seconds::double precision, uds.total_cost::double precision
FROM usage_daily_summaries uds
LEFT JOIN nodes n ON n.node_id = uds.node_id
WHERE uds.username = $1 AND uds.usage_date >= $2::date AND uds.usage_date < $3::date
ORDER BY uds.usage_date, uds.node_id`, func(rows *sql.Rows) error {
		var u annualReviewUsage
		if err := rows.Scan(&u.Date, &u.NodeID, &u.NodeModel, &u.GPUSeconds, &u.CPUSeconds, &u.Points); err != nil {
			return err
		}
		gpuSeconds += u.GPUSeconds
		out.Usage = append(out.Usage, u)
		return nil
	}, username, fromDate, toDate); err != nil {
		return out, err
	}
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(SUM(amount), 0)::double precision
FROM recharge_records
WHERE username = $1 AND amount > 0 AND created_at >= $2::timestamp AND created_at < $3::timestamp`,
		username, fromTime, toTime).Scan(&out.Credited); err != nil {
		return out, err
	}
	if len(out.Usage) == 0 {
		return out, nil
	}

	if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*), COUNT(*) FILTER (WHERE gpu_seconds <= $3)
FROM (
  SELECT SUM(uds.gpu_active_seconds)::double precision AS gpu_seconds
  FROM usage_daily_summaries uds
  JOIN `+annualReviewUsers+` pu ON pu.username = uds.username
  WHERE uds.usage_date >= $1::date AND uds.usage_date < $2::date
  GROUP BY uds.username
) totals`, fromDate, toDate, gpuSeconds).Scan(&out.ActiveUsers, &out.AtOrBelow); err != nil {
		return out, err
	}
	// 同一分钟内的多个进程只算一分钟，否则多进程任务会左右作息。
	if err := query(`
SELECT EXTRACT(HOUR FROM active_at)::int, COUNT(*), MIN(active_at),
       (ARRAY_AGG(active_at ORDER BY active_at::time DESC, active_at DESC))[1]
FROM (
  SELECT DISTINCT date_trunc('minute', timestamp) AS active_at
  FROM usage_records
  WHERE username = $1 AND timestamp >= $2::timestamp AND timestamp < $3::timestamp
) minutes
GROUP BY 1`, func(rows *sql.Rows) error {
		var h annualReviewHour
		if err := rows.Scan(&h.Hour, &h.Minutes, &h.First, &h.Latest); err != nil {
			return err
		}
		h.First, h.Latest = asBeijingWallTime(h.First), asBeijingWallTime(h.Latest)
		out.Hours = append(out.Hours, h)
		return nil
	}, username, fromTime, toTime); err != nil {
		return out, err
	}
	if gpuSeconds == 0 {
		return out, nil
	}
	err = query(`
SELECT r.node_id, TRIM(COALESCE(gpu.item->>'gpu_model', '')), COUNT(*)::double precision
FROM (
  SELECT node_id, gpu_usage
  FROM usage_records
  WHERE username = $1 AND timestamp >= $2::timestamp AND timestamp < $3::timestamp AND gpu_count > 0
  ORDER BY timestamp DESC
  LIMIT $4
) r
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(r.gpu_usage) = 'array' THEN r.gpu_usage ELSE '[]'::jsonb END) AS gpu(item)
GROUP BY 1, 2`, func(rows *sql.Rows) error {
		var g annualReviewGPU
		if err := rows.Scan(&g.NodeID, &g.Model, &g.Count); err != nil {
			return err
		}
		out.GPUs = append(out.GPUs, g)
		return nil
	}, username, fromTime, toTime, annualReviewGPUSample)
	return out, err
}

// ---------- 接口 ----------

// registerAnnualReviewUserRoutes 挂在 /api/user 下，只返回登录用户自己的数据。
func (s *Server) registerAnnualReviewUserRoutes(user *gin.RouterGroup) {
	user.GET("/annual-review/status", s.handleUserAnnualReviewStatus)
	user.GET("/annual-review", s.handleUserAnnualReview)
}

// registerAnnualReviewAdminRoutes 挂在 /api/admin 下，仅超级管理员。
func (s *Server) registerAnnualReviewAdminRoutes(admin *gin.RouterGroup) {
	admin.GET("/annual-review/settings", s.requireSuperAdmin(), s.handleAdminAnnualReviewSettings)
	admin.PUT("/annual-review/settings", s.requireSuperAdmin(), s.handleAdminAnnualReviewSettingsSet)
	admin.GET("/annual-review/preview", s.requireSuperAdmin(), s.handleAdminAnnualReviewPreview)
}

func (s *Server) annualReviewYearNow() int {
	if s.annualReviewClock != nil {
		return inBeijing(s.annualReviewClock()).Year()
	}
	return nowInBeijing().Year()
}

// annualReviewSettings 返回存储与当前设置；没有保存过年份时用北京时间的当年。
func (s *Server) annualReviewSettings(ctx context.Context) (annualReviewBackend, AnnualReviewSettings, error) {
	b := s.annualReviewStore
	if b == nil {
		if s.store == nil || s.store.db == nil {
			return nil, AnnualReviewSettings{}, errors.New("存储未初始化")
		}
		b = s.store
	}
	settings, err := b.LoadAnnualReviewSettings(ctx)
	if err == nil && s.checkAnnualReviewYear(settings.Year) != nil {
		settings.Year = s.annualReviewYearNow()
	}
	return b, settings, err
}

func (s *Server) checkAnnualReviewYear(year int) error {
	if current := s.annualReviewYearNow(); year < annualReviewMinYear || year > current {
		return workspaceBadRequest("invalid_year", fmt.Sprintf("年份需在 %d 到 %d 之间", annualReviewMinYear, current))
	}
	return nil
}

func (s *Server) loadAnnualReview(ctx context.Context, b annualReviewBackend, username string, year int, greeting string) (AnnualReviewReport, bool, error) {
	from, to := annualReviewWindow(year)
	data, err := b.LoadAnnualReviewData(ctx, username, from, to)
	if err != nil {
		return AnnualReviewReport{}, false, err
	}
	report := buildAnnualReview(year, username, data)
	report.Greeting = greeting
	return report, data.Found, nil
}

// handleUserAnnualReviewStatus：GET /api/user/annual-review/status。未开放时不返回寄语，避免提前看到草稿。
func (s *Server) handleUserAnnualReviewStatus(c *gin.Context) {
	_, settings, err := s.annualReviewSettings(c.Request.Context())
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	if !settings.Enabled {
		settings.Greeting = ""
	}
	c.JSON(http.StatusOK, settings)
}

// handleUserAnnualReview：GET /api/user/annual-review
func (s *Server) handleUserAnnualReview(c *gin.Context) {
	ctx := c.Request.Context()
	b, settings, err := s.annualReviewSettings(ctx)
	if err == nil && !settings.Enabled {
		err = errAnnualReviewDisabled
	}
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	report, _, err := s.loadAnnualReview(ctx, b, strings.TrimSpace(c.GetString("auth_user")), settings.Year, settings.Greeting)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	c.JSON(http.StatusOK, report)
}

// annualReviewAdminView 补齐统计；当前年份与所选年份没有数据时也列出，方便提前设置。
func (s *Server) annualReviewAdminView(ctx context.Context, b annualReviewBackend, settings AnnualReviewSettings) (annualReviewAdminView, error) {
	stored, err := b.ListAnnualReviewYears(ctx)
	if err != nil {
		return annualReviewAdminView{}, err
	}
	byYear := make(map[int]AnnualReviewYear, len(stored))
	first := min(settings.Year, s.annualReviewYearNow())
	for _, y := range stored {
		byYear[y.Year] = y
		if y.Year >= annualReviewMinYear {
			first = min(first, y.Year)
		}
	}
	view := annualReviewAdminView{AnnualReviewSettings: settings}
	for year := s.annualReviewYearNow(); year >= first; year-- {
		stats := byYear[year]
		stats.Year = year
		view.Years = append(view.Years, stats)
		if year == settings.Year {
			view.Stats = stats
		}
	}
	return view, nil
}

// handleAdminAnnualReviewSettings：GET /api/admin/annual-review/settings
func (s *Server) handleAdminAnnualReviewSettings(c *gin.Context) {
	ctx := c.Request.Context()
	b, settings, err := s.annualReviewSettings(ctx)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	view, err := s.annualReviewAdminView(ctx, b, settings)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	c.JSON(http.StatusOK, view)
}

// handleAdminAnnualReviewSettingsSet：PUT /api/admin/annual-review/settings，只修改请求中出现的字段。
func (s *Server) handleAdminAnnualReviewSettingsSet(c *gin.Context) {
	var req struct {
		Enabled  *bool   `json:"enabled"`
		Year     *int    `json:"year"`
		Greeting *string `json:"greeting"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.Enabled == nil && req.Year == nil && req.Greeting == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	ctx := c.Request.Context()
	b, prev, err := s.annualReviewSettings(ctx)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	next := prev
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.Year != nil {
		if err := s.checkAnnualReviewYear(*req.Year); err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.Year = *req.Year
	}
	if req.Greeting != nil {
		next.Greeting = clipWorkspaceText(strings.ReplaceAll(*req.Greeting, "\r\n", "\n"), 0)
		if utf8.RuneCountInString(next.Greeting) > annualReviewGreetingMaxRunes {
			writeWorkspaceError(c, workspaceBadRequest("invalid_greeting", fmt.Sprintf("寄语不能超过 %d 个字", annualReviewGreetingMaxRunes)), "")
			return
		}
	}
	// 三项一起写入：年份从此固定，开放后跨年不会自动换到新的一年。
	if err := b.SaveAnnualReviewSettings(ctx, next); err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before, e.After = prev, next
	}
	view, err := s.annualReviewAdminView(ctx, b, next)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	c.JSON(http.StatusOK, view)
}

// handleAdminAnnualReviewPreview：GET /api/admin/annual-review/preview?username=&year=，未开放时也能查看。
// username 默认是当前管理员，year 默认是设置中的年份。
func (s *Server) handleAdminAnnualReviewPreview(c *gin.Context) {
	ctx := c.Request.Context()
	b, settings, err := s.annualReviewSettings(ctx)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	year := settings.Year
	if raw := strings.TrimSpace(c.Query("year")); raw != "" {
		year = parseSettingInt(raw, 0)
		if err := s.checkAnnualReviewYear(year); err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
	}
	username := strings.TrimSpace(c.Query("username"))
	if username == "" {
		username = strings.TrimSpace(c.GetString("auth_user"))
	}
	if username == "" {
		writeWorkspaceError(c, workspaceBadRequest("username_required", "请指定要预览的账号"), "")
		return
	}
	report, found, err := s.loadAnnualReview(ctx, b, username, year, settings.Greeting)
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	if err != nil {
		writeWorkspaceError(c, err, "账号不存在")
		return
	}
	c.JSON(http.StatusOK, report)
}
