package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ---------- 测试替身 ----------

type fakeAnnualReviewBackend struct {
	mu       sync.Mutex
	settings AnnualReviewSettings
	years    []AnnualReviewYear
	// data 按 用户名 -> 年份 存放；找不到的账号 Found=false。
	data map[string]map[int]annualReviewData
}

func (f *fakeAnnualReviewBackend) LoadAnnualReviewSettings(context.Context) (AnnualReviewSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings, nil
}

func (f *fakeAnnualReviewBackend) SaveAnnualReviewSettings(_ context.Context, settings AnnualReviewSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settings = settings
	return nil
}

func (f *fakeAnnualReviewBackend) ListAnnualReviewYears(context.Context) ([]AnnualReviewYear, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AnnualReviewYear{}, f.years...), nil
}

func (f *fakeAnnualReviewBackend) LoadAnnualReviewData(_ context.Context, username string, from time.Time, _ time.Time) (annualReviewData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	byYear, ok := f.data[username]
	if !ok {
		return annualReviewData{}, nil
	}
	d, ok := byYear[from.Year()]
	if !ok {
		return annualReviewData{Found: true}, nil
	}
	d.Found = true
	return d, nil
}

type annualReviewEnv struct {
	t      *testing.T
	s      *Server
	fb     *fakeAnnualReviewBackend
	router http.Handler
	audits *auditRecorder
}

var annualReviewTestNow = time.Date(2026, 12, 20, 12, 0, 0, 0, beijingLocation)

func newAnnualReviewEnv(t *testing.T) *annualReviewEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token"}, nil)
	fb := &fakeAnnualReviewBackend{data: map[string]map[int]annualReviewData{}}
	audits := &auditRecorder{}
	s.annualReviewStore = fb
	s.annualReviewClock = func() time.Time { return annualReviewTestNow }
	s.auditSink = audits.record
	s.auditClock = func() time.Time { return annualReviewTestNow }

	r := gin.New()
	auth := func(c *gin.Context) {
		user := strings.TrimSpace(c.GetHeader("X-Test-User"))
		role := strings.TrimSpace(c.GetHeader("X-Test-Role"))
		if user == "" || role == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		perms, _ := strconv.ParseUint(strings.TrimSpace(c.GetHeader("X-Test-Perms")), 10, 32)
		c.Set("auth_user", user)
		c.Set("auth_role", role)
		c.Set("auth_perms", uint32(perms))
		c.Next()
	}
	api := r.Group("/api")
	user := api.Group("/user")
	user.Use(auth)
	s.registerAnnualReviewUserRoutes(user)
	admin := api.Group("/admin")
	admin.Use(auth)
	admin.Use(s.adminAuditMiddleware())
	s.registerAnnualReviewAdminRoutes(admin)
	return &annualReviewEnv{t: t, s: s, fb: fb, router: r, audits: audits}
}

func (e *annualReviewEnv) call(method, path string, body any, user, role string) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else if raw, ok := body.(string); ok {
		reader = bytes.NewReader([]byte(raw))
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	req.Header.Set("X-Test-Role", role)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func (e *annualReviewEnv) user(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call(method, path, body, "alice", "user")
}

func (e *annualReviewEnv) admin(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call(method, path, body, "root", "admin")
}

func annualReviewDecode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON：%v，原文：%s", err, w.Body.String())
	}
	return out
}

func annualReviewExpect(t *testing.T, w *httptest.ResponseRecorder, code int, reason string) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("期望 HTTP %d，实际 %d：%s", code, w.Code, w.Body.String())
	}
	if reason == "" {
		return
	}
	body := annualReviewDecode[map[string]any](t, w)
	if got, _ := body["reason"].(string); got != reason {
		t.Fatalf("期望 reason=%q，实际 %q：%s", reason, got, w.Body.String())
	}
}

func annualReviewUsageRow(date, node, model string, gpu, cpu, points float64) annualReviewUsage {
	return annualReviewUsage{Date: date, NodeID: node, NodeModel: model, GPUSeconds: gpu, CPUSeconds: cpu, Points: points}
}

func annualReviewTime(raw string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, beijingLocation)
	if err != nil {
		panic(err)
	}
	return t
}

func annualReviewHourRow(hour, minutes int, first, latest string) annualReviewHour {
	return annualReviewHour{Hour: hour, Minutes: minutes, First: annualReviewTime(first), Latest: annualReviewTime(latest)}
}

// ---------- 纯计算 ----------

func TestAnnualReviewStreakAndBusiestDay(t *testing.T) {
	dates := []string{"2026-01-01", "2026-01-02", "2026-01-04", "2026-01-05", "2026-01-06", "2026-02-28", "2026-03-01"}
	if got := annualReviewStreak(dates); got != 3 {
		t.Fatalf("最长连续天数应为 3，实际 %d", got)
	}
	if got := annualReviewStreak([]string{"2025-12-31", "2026-01-01"}); got != 2 {
		t.Fatalf("跨年连续应为 2，实际 %d", got)
	}
	if got := annualReviewStreak(nil); got != 0 {
		t.Fatalf("空日期应为 0，实际 %d", got)
	}

	// 繁忙日先比 GPU 时长；GPU 时长相同再比积分。
	report := buildAnnualReview(2026, "alice", annualReviewData{
		Found: true, RealName: "爱丽丝",
		DataFrom: "2026-01-01", DataTo: "2026-01-03",
		Usage: []annualReviewUsage{
			annualReviewUsageRow("2026-01-01", "n1", "A100", 3600, 0, 5),
			annualReviewUsageRow("2026-01-02", "n1", "A100", 7200, 0, 1),
			annualReviewUsageRow("2026-01-03", "n2", "A100", 1800, 0, 9),
		},
	})
	if report.BusiestDay == nil || report.BusiestDay.Date != "2026-01-02" || report.BusiestDay.GPUHours != 2 || report.BusiestDay.PointsSpent != 1 {
		t.Fatalf("繁忙日不正确：%+v", report.BusiestDay)
	}
	if report.ActiveDays != 3 || report.FirstActiveDate != "2026-01-01" || report.LongestStreakDays != 3 {
		t.Fatalf("活跃概况不正确：days=%d first=%s streak=%d", report.ActiveDays, report.FirstActiveDate, report.LongestStreakDays)
	}
	if report.TotalGPUHours != 3.5 || report.TotalPointsSpent != 15 || report.NodesUsedCount != 2 || report.TopNodeID != "n1" || report.TopGPUModel != "A100" {
		t.Fatalf("汇总不正确：%+v", report)
	}
}

func TestAnnualReviewZeroAndSparseUser(t *testing.T) {
	zero := buildAnnualReview(2026, "nobody", annualReviewData{Found: true})
	if zero.TotalGPUHours != 0 || zero.TotalCPUHours != 0 || zero.TotalPointsSpent != 0 || zero.TotalPointsCredited != 0 {
		t.Fatalf("零用量汇总应为 0：%+v", zero)
	}
	if zero.ActiveDays != 0 || zero.FirstActiveDate != "" || zero.BusiestDay != nil || zero.LongestStreakDays != 0 {
		t.Fatalf("零用量不应有活跃数据：%+v", zero)
	}
	if zero.PeakHour != nil || zero.LatestActiveAt != nil || zero.HourlyFrom != "" || zero.LateNightRatio != 0 || zero.GPUHoursPercentile != 0 {
		t.Fatalf("零用量不应有作息或排名：%+v", zero)
	}
	if zero.TopNodeID != "" || zero.TopGPUModel != "" || zero.NodesUsedCount != 0 {
		t.Fatalf("零用量不应有硬件：%+v", zero)
	}
	if zero.Persona.Key != "apprentice" {
		t.Fatalf("零用量应为新人，实际 %q", zero.Persona.Key)
	}

	// 只有 CPU、只有一天：仍然算活跃日，不判断作息，没有 GPU 百分位。
	sparse := buildAnnualReview(2026, "sparse", annualReviewData{
		Found: true, DataFrom: "2026-05-01", DataTo: "2026-05-01",
		Usage: []annualReviewUsage{annualReviewUsageRow("2026-05-01", "n1", "", 0, 3600, 2.5)},
		Hours: []annualReviewHour{annualReviewHourRow(2, 10, "2026-05-01 02:00:00", "2026-05-01 02:00:00")},
	})
	if sparse.ActiveDays != 1 || sparse.BusiestDay == nil || sparse.TotalCPUHours != 1 || sparse.TotalGPUHours != 0 {
		t.Fatalf("稀疏用量不正确：%+v", sparse)
	}
	if sparse.GPUHoursPercentile != 0 || sparse.TopGPUModel != "" || sparse.PeakHour == nil || *sparse.PeakHour != 2 {
		t.Fatalf("稀疏用量硬件/作息不正确：%+v", sparse)
	}
	if sparse.Persona.Key != "apprentice" {
		t.Fatalf("一天用量应为新人，实际 %q", sparse.Persona.Key)
	}
}

func TestAnnualReviewPersonaAndSchedule(t *testing.T) {
	base := func(hours []annualReviewHour) AnnualReviewReport {
		return buildAnnualReview(2026, "alice", annualReviewData{
			Found: true,
			Usage: []annualReviewUsage{
				annualReviewUsageRow("2026-01-01", "n1", "A100", 3600*10, 0, 10),
				annualReviewUsageRow("2026-01-02", "n1", "A100", 3600*10, 0, 10),
				annualReviewUsageRow("2026-01-03", "n1", "A100", 3600*10, 0, 10),
			},
			Hours: hours,
		})
	}

	night := base([]annualReviewHour{
		annualReviewHourRow(2, 100, "2026-01-01 02:00:00", "2026-03-01 02:30:00"),
		annualReviewHourRow(14, 50, "2026-01-02 14:00:00", "2026-02-01 14:00:00"),
	})
	if night.Persona.Key != "night_owl" || math.Abs(night.LateNightRatio-2.0/3.0) > 0.0001 {
		t.Fatalf("熬夜人设不正确：%+v ratio=%v", night.Persona, night.LateNightRatio)
	}
	if night.PeakHour == nil || *night.PeakHour != 2 || night.HourlyFrom != "2026-01-01" {
		t.Fatalf("作息峰值不正确：peak=%v from=%q", night.PeakHour, night.HourlyFrom)
	}
	// 最晚活跃按 6 点起算一天：凌晨 2 点晚于下午 14 点。
	if night.LatestActiveAt == nil || night.LatestActiveAt.Format("2006-01-02 15:04") != "2026-03-01 02:30" {
		t.Fatalf("最晚活跃时间不正确：%v", night.LatestActiveAt)
	}

	allDayHours := make([]annualReviewHour, 0, 24)
	for hour := range 24 {
		allDayHours = append(allDayHours, annualReviewHourRow(hour, 10, "2026-01-01 00:00:00", "2026-01-01 00:00:00"))
	}
	if got := base(allDayHours).Persona.Key; got != "all_day" {
		t.Fatalf("全天候人设不正确，实际 %q", got)
	}

	early := base([]annualReviewHour{
		annualReviewHourRow(8, 100, "2026-01-01 08:00:00", "2026-01-01 08:00:00"),
		annualReviewHourRow(12, 20, "2026-01-01 12:00:00", "2026-01-01 12:00:00"),
		annualReviewHourRow(18, 20, "2026-01-01 18:00:00", "2026-01-01 18:00:00"),
	})
	if early.Persona.Key != "early_bird" || early.PeakHour == nil || *early.PeakHour != 8 {
		t.Fatalf("早八人设不正确：%+v peak=%v", early.Persona, early.PeakHour)
	}

	steady := base([]annualReviewHour{
		annualReviewHourRow(13, 100, "2026-01-01 13:00:00", "2026-01-01 13:00:00"),
		annualReviewHourRow(20, 20, "2026-01-01 20:00:00", "2026-01-01 20:00:00"),
	})
	if steady.Persona.Key != "steady" {
		t.Fatalf("稳定人设不正确：%+v", steady.Persona)
	}

	tooFewSamples := base([]annualReviewHour{annualReviewHourRow(2, 30, "2026-01-01 02:00:00", "2026-01-01 02:00:00")})
	if tooFewSamples.Persona.Key != "steady" || tooFewSamples.PeakHour == nil || *tooFewSamples.PeakHour != 2 {
		t.Fatalf("样本不足不应判断熬夜：%+v", tooFewSamples.Persona)
	}
}

func TestAnnualReviewPercentileAndTopGPU(t *testing.T) {
	if got := annualReviewPercentile(10, 10); got != 100 {
		t.Fatalf("第一名应为 100，实际 %v", got)
	}
	if got := annualReviewPercentile(1, 3); got != 33.3 {
		t.Fatalf("1/3 应向下取到 33.3，实际 %v", got)
	}
	if got := annualReviewPercentile(0, 0); got != 0 {
		t.Fatalf("无活跃用户应为 0，实际 %v", got)
	}
	if got := annualReviewPercentile(5, 0); got != 0 {
		t.Fatalf("无活跃用户应为 0，实际 %v", got)
	}

	nodes := map[string]annualReviewTotals{
		"mixed": {gpuSeconds: 36000},
		"plain": {gpuSeconds: 7200},
	}
	registered := map[string]string{"mixed": "A100", "plain": "V100"}
	sample := []annualReviewGPU{
		{NodeID: "mixed", Model: "A100", Count: 1},
		{NodeID: "mixed", Model: "H100", Count: 3},
	}
	if got := annualReviewTopGPU(nodes, registered, sample); got != "H100" {
		t.Fatalf("混合节点应按抽样记录分摊型号，实际 %q", got)
	}

	// 没有抽样记录的节点使用登记的型号。
	if got := annualReviewTopGPU(map[string]annualReviewTotals{"plain": {gpuSeconds: 7200}}, registered, nil); got != "V100" {
		t.Fatalf("无抽样应使用登记型号，实际 %q", got)
	}

	report := buildAnnualReview(2026, "alice", annualReviewData{
		Found:       true,
		Usage:       []annualReviewUsage{annualReviewUsageRow("2026-01-01", "n1", "A100", 7200, 0, 1)},
		ActiveUsers: 4, AtOrBelow: 2,
	})
	if report.GPUHoursPercentile != 50 {
		t.Fatalf("百分位应为 50，实际 %v", report.GPUHoursPercentile)
	}
}

// ---------- 接口 ----------

func TestAnnualReviewDisabledGatingAndStatus(t *testing.T) {
	e := newAnnualReviewEnv(t)
	e.fb.settings = AnnualReviewSettings{Enabled: false, Year: 2026, Greeting: "草稿寄语"}
	e.fb.data["alice"] = map[int]annualReviewData{2026: {
		Found: true, RealName: "爱丽丝",
		Usage: []annualReviewUsage{annualReviewUsageRow("2026-01-01", "n1", "A100", 3600, 0, 1)},
	}}

	w := e.user(http.MethodGet, "/api/user/annual-review/status", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	status := annualReviewDecode[AnnualReviewSettings](t, w)
	if status.Enabled || status.Year != 2026 || status.Greeting != "" {
		t.Fatalf("未开放时状态不应泄露寄语：%+v", status)
	}

	w = e.user(http.MethodGet, "/api/user/annual-review", nil)
	annualReviewExpect(t, w, http.StatusForbidden, "annual_review_disabled")

	// 管理员可以预览未开放年份，但返回内容里没有任何节假日审批信息。
	w = e.admin(http.MethodGet, "/api/admin/annual-review/preview?username=alice&year=2026", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	body := w.Body.String()
	for _, forbidden := range []string{"秒批", "holiday", "auto_approve", "system:holiday"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(forbidden)) {
			t.Fatalf("预览响应泄露了内部字段 %q：%s", forbidden, body)
		}
	}

	e.fb.settings.Enabled = true
	e.fb.settings.Greeting = "新年快乐"
	w = e.user(http.MethodGet, "/api/user/annual-review/status", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	status = annualReviewDecode[AnnualReviewSettings](t, w)
	if !status.Enabled || status.Greeting != "新年快乐" {
		t.Fatalf("开放后状态不正确：%+v", status)
	}

	w = e.user(http.MethodGet, "/api/user/annual-review", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	report := annualReviewDecode[AnnualReviewReport](t, w)
	if report.Year != 2026 || report.Username != "alice" || report.RealName != "爱丽丝" || report.Greeting != "新年快乐" {
		t.Fatalf("报告基本信息不正确：%+v", report)
	}
	if report.TotalGPUHours != 1 || report.ActiveDays != 1 {
		t.Fatalf("报告用量不正确：%+v", report)
	}
}

func TestAnnualReviewAdminSettingsAndPreview(t *testing.T) {
	e := newAnnualReviewEnv(t)
	e.fb.years = []AnnualReviewYear{
		{Year: 2024, ActiveUsers: 3, DataFrom: "2024-03-01", DataTo: "2024-12-01"},
		{Year: 2026, ActiveUsers: 7, DataFrom: "2026-01-02", DataTo: "2026-12-18"},
	}
	e.fb.data["alice"] = map[int]annualReviewData{2025: {
		Found: true, RealName: "爱丽丝",
		Usage: []annualReviewUsage{annualReviewUsageRow("2025-02-01", "n1", "A100", 3600, 0, 3)},
	}}
	e.fb.data["root"] = map[int]annualReviewData{2025: {}}

	// 默认设置：未保存过年份时用北京时间的当年。
	w := e.admin(http.MethodGet, "/api/admin/annual-review/settings", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	view := annualReviewDecode[annualReviewAdminView](t, w)
	if view.Enabled || view.Year != 2026 || view.Greeting != "" {
		t.Fatalf("默认设置不正确：%+v", view.AnnualReviewSettings)
	}
	if view.Stats.Year != 2026 || view.Stats.ActiveUsers != 7 {
		t.Fatalf("当前年份统计不正确：%+v", view.Stats)
	}
	// 年份列表从今年排到最早有数据的年份。
	var years []int
	for _, y := range view.Years {
		years = append(years, y.Year)
	}
	if len(years) != 3 || years[0] != 2026 || years[1] != 2025 || years[2] != 2024 {
		t.Fatalf("年份列表不正确：%v", years)
	}
	if view.Years[1].ActiveUsers != 0 {
		t.Fatalf("无数据的年份也应列出且活跃用户为 0：%+v", view.Years[1])
	}

	// 只改请求中出现的字段，并记录审计。
	w = e.admin(http.MethodPut, "/api/admin/annual-review/settings", map[string]any{"enabled": true})
	annualReviewExpect(t, w, http.StatusOK, "")
	view = annualReviewDecode[annualReviewAdminView](t, w)
	if !view.Enabled || view.Year != 2026 || view.Greeting != "" {
		t.Fatalf("启用后设置不正确：%+v", view.AnnualReviewSettings)
	}
	entry := e.audits.only(t)
	if entry.Action != "annual_review.settings_set" || entry.TargetType != "settings" || entry.Status != auditStatusOK {
		t.Fatalf("审计记录不正确：%+v", entry)
	}
	if after := auditJSONMap(t, entry.After); after["enabled"] != true || after["year"] != float64(2026) {
		t.Fatalf("审计 after 不正确：%v", after)
	}

	w = e.admin(http.MethodPut, "/api/admin/annual-review/settings", map[string]any{"year": 2025, "greeting": "  新年快乐\r\n继续加油  "})
	annualReviewExpect(t, w, http.StatusOK, "")
	view = annualReviewDecode[annualReviewAdminView](t, w)
	if view.Year != 2025 || view.Greeting != "新年快乐\n继续加油" {
		t.Fatalf("年份与寄语未保存：%+v", view.AnnualReviewSettings)
	}
	if view.Stats.Year != 2025 || view.Stats.ActiveUsers != 0 {
		t.Fatalf("切换年份后统计应更新：%+v", view.Stats)
	}

	// 参数校验。
	for _, body := range []any{
		map[string]any{},
		map[string]any{"year": 2019},
		map[string]any{"year": 2027},
		map[string]any{"greeting": strings.Repeat("长", annualReviewGreetingMaxRunes+1)},
	} {
		w = e.admin(http.MethodPut, "/api/admin/annual-review/settings", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("期望 400，实际 %d：%s", w.Code, w.Body.String())
		}
	}

	// 预览：默认用设置里的年份，未开放也能看；不存在账号 404，非法年份 400。
	w = e.admin(http.MethodGet, "/api/admin/annual-review/preview?username=alice", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	preview := annualReviewDecode[AnnualReviewReport](t, w)
	if preview.Year != 2025 || preview.Username != "alice" || preview.TotalGPUHours != 1 || preview.Greeting != "新年快乐\n继续加油" {
		t.Fatalf("预览报告不正确：%+v", preview)
	}

	w = e.admin(http.MethodGet, "/api/admin/annual-review/preview?username=ghost&year=2025", nil)
	annualReviewExpect(t, w, http.StatusNotFound, "not_found")
	if !strings.Contains(w.Body.String(), "账号不存在") {
		t.Fatalf("不存在账号应提示：%s", w.Body.String())
	}
	w = e.admin(http.MethodGet, "/api/admin/annual-review/preview?username=alice&year=2019", nil)
	annualReviewExpect(t, w, http.StatusBadRequest, "invalid_year")

	// 不指定账号时预览当前管理员自己。
	w = e.admin(http.MethodGet, "/api/admin/annual-review/preview?year=2025", nil)
	annualReviewExpect(t, w, http.StatusOK, "")
	if got := annualReviewDecode[AnnualReviewReport](t, w); got.Username != "root" {
		t.Fatalf("默认预览账号应为当前管理员：%+v", got)
	}

	// 普通用户与高级用户不能访问管理接口。
	for _, role := range []string{"user", "power_user"} {
		w = e.call(http.MethodGet, "/api/admin/annual-review/settings", nil, "bob", role)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s 不应访问管理设置：%d %s", role, w.Code, w.Body.String())
		}
		w = e.call(http.MethodPut, "/api/admin/annual-review/settings", map[string]any{"enabled": false}, "bob", role)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s 不应修改管理设置：%d %s", role, w.Code, w.Body.String())
		}
	}
}
