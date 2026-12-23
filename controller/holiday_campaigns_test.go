package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 内存后端 ----------

type fakeHolidayBackend struct {
	mu        sync.Mutex
	mode      bool
	campaigns []HolidayCampaign
	nextID    int64
	points    *wsFakeBackend // 自动通过的申请从这里读取

	billed       float64
	billedCalls  [][2]time.Time
	activeErr    error
	billedErr    error
	claimBlocked bool // 模拟另一个进程已经写入 summary_sent_at
}

func (f *fakeHolidayBackend) HolidayModeEnabled(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mode, nil
}

func (f *fakeHolidayBackend) SetHolidayModeEnabled(_ context.Context, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode = enabled
	return nil
}

func (f *fakeHolidayBackend) ListHolidayCampaigns(context.Context) ([]HolidayCampaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]HolidayCampaign{}, f.campaigns...), nil
}

func (f *fakeHolidayBackend) ActiveHolidayCampaign(_ context.Context, at time.Time) (*HolidayCampaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeErr != nil {
		return nil, f.activeErr
	}
	for _, c := range f.campaigns {
		if f.mode && c.Enabled && c.covers(at) {
			return &c, nil
		}
	}
	return nil, nil
}

func (f *fakeHolidayBackend) SaveHolidayCampaign(_ context.Context, id int64, mutate func(cur *HolidayCampaign, all []HolidayCampaign) error) (HolidayCampaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var cur HolidayCampaign
	at := -1
	for i, c := range f.campaigns {
		if id != 0 && c.ID == id {
			cur, at = c, i
		}
	}
	if id != 0 && at < 0 {
		return HolidayCampaign{}, sql.ErrNoRows
	}
	if err := mutate(&cur, append([]HolidayCampaign{}, f.campaigns...)); err != nil {
		return HolidayCampaign{}, err
	}
	if id == 0 {
		f.nextID++
		cur.ID = f.nextID
		f.campaigns = append(f.campaigns, cur)
		return cur, nil
	}
	f.campaigns[at] = cur
	return cur, nil
}

func (f *fakeHolidayBackend) DeleteHolidayCampaign(_ context.Context, id int64) (HolidayCampaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.campaigns {
		if c.ID == id {
			f.campaigns = append(f.campaigns[:i:i], f.campaigns[i+1:]...)
			return c, nil
		}
	}
	return HolidayCampaign{}, sql.ErrNoRows
}

func (f *fakeHolidayBackend) ListUnsentHolidaySummaries(_ context.Context, now time.Time) ([]HolidayCampaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []HolidayCampaign{}
	for _, c := range f.campaigns {
		if c.SummarySentAt == nil && !c.EndAt.After(now) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeHolidayBackend) ClaimHolidaySummary(_ context.Context, id int64, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.campaigns {
		c := &f.campaigns[i]
		if c.ID == id && c.SummarySentAt == nil && !c.EndAt.After(now) && !f.claimBlocked {
			c.SummarySentAt = &now
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeHolidayBackend) ListHolidayApprovedRequests(_ context.Context, campaignID int64) ([]HolidayAuditRequest, error) {
	out := []HolidayAuditRequest{}
	if f.points == nil {
		return out, nil
	}
	f.points.mu.Lock()
	defer f.points.mu.Unlock()
	for _, r := range f.points.points {
		if r.ReviewedBy == holidayAutoReviewer && strings.HasSuffix(r.ReviewNote, fmt.Sprintf(" (#%d)", campaignID)) {
			out = append(out, HolidayAuditRequest{PointsRequest: r, RealName: f.points.realNames[r.Username]})
		}
	}
	return out, nil
}

func (f *fakeHolidayBackend) SumBilledCost(_ context.Context, from time.Time, to time.Time) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.billedErr != nil {
		return 0, f.billedErr
	}
	f.billedCalls = append(f.billedCalls, [2]time.Time{from, to})
	return f.billed, nil
}

type holidayEnv struct {
	*wsEnv
	hb     *fakeHolidayBackend
	mu     sync.Mutex
	events []AdminNotificationEvent
}

func newHolidayEnv(t *testing.T) *holidayEnv {
	t.Helper()
	e := &holidayEnv{wsEnv: newWSEnv(t)}
	e.hb = &fakeHolidayBackend{mode: true, points: e.fb}
	e.s.holidayStore = e.hb
	e.s.holidayClock = e.clock.Now
	e.s.holidayNotify = func(ev AdminNotificationEvent) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.events = append(e.events, ev)
	}
	return e
}

func (e *holidayEnv) setNow(at time.Time) {
	e.clock.mu.Lock()
	defer e.clock.mu.Unlock()
	e.clock.now = at
}

func holidayTime(raw string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, beijingLocation)
	if err != nil {
		panic(err)
	}
	return t
}

// holidayBody 是一个 2026-12-24 18:00 – 2027-01-03 23:59 的半价活动，overrides 覆盖同名字段。
func holidayBody(overrides map[string]any) map[string]any {
	body := map[string]any{
		"name": "双旦连享", "preset_key": "christmas_new_year",
		"start_at": "2026-12-24 18:00:00", "end_at": "2027-01-03 23:59:59",
	}
	for k, v := range overrides {
		body[k] = v
	}
	return body
}

type holidaySaveResp struct {
	OK       bool                `json:"ok"`
	Campaign holidayCampaignView `json:"campaign"`
}

func (e *holidayEnv) create(overrides map[string]any) holidayCampaignView {
	e.t.Helper()
	w := e.adminCall(http.MethodPost, "/api/admin/holidays/campaigns", holidayBody(overrides))
	wsExpect(e.t, w, http.StatusOK, "")
	resp := wsDecode[holidaySaveResp](e.t, w)
	if !resp.OK || resp.Campaign.ID <= 0 {
		e.t.Fatalf("新建活动响应不正确：%s", w.Body.String())
	}
	return resp.Campaign
}

func (e *holidayEnv) update(id int64, body map[string]any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.adminCall(http.MethodPut, fmt.Sprintf("/api/admin/holidays/campaigns/%d", id), body)
}

// ---------- 预设 ----------

func holidayPresetWindow(t *testing.T, presets []HolidayPreset, key string) string {
	t.Helper()
	for _, p := range presets {
		if p.Key == key {
			const layout = "2006-01-02 15:04:05"
			return p.StartAt.Format(layout) + " ~ " + p.EndAt.Format(layout)
		}
	}
	return ""
}

func TestHolidayPresetsUseNextOccurrenceInBeijing(t *testing.T) {
	// 传入 UTC 时间：北京时间已是 12-22 07:00。
	now := time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC)
	presets := holidayPresetsAt(now)
	for key, want := range map[string]string{
		"winter_solstice":    "2026-12-22 00:00:00 ~ 2026-12-22 23:59:59",
		"christmas":          "2026-12-24 18:00:00 ~ 2026-12-26 23:59:59",
		"christmas_new_year": "2026-12-24 18:00:00 ~ 2027-01-03 23:59:59",
		"new_years_eve":      "2026-12-31 18:00:00 ~ 2027-01-01 23:59:59",
		"new_year":           "2027-01-01 00:00:00 ~ 2027-01-03 23:59:59",
		"laba":               "2027-01-15 00:00:00 ~ 2027-01-15 23:59:59",
		"winter_break":       "2027-01-15 00:00:00 ~ 2027-02-28 23:59:59",
		"spring_eve":         "2027-02-05 00:00:00 ~ 2027-02-05 23:59:59",
		"spring_festival":    "2027-02-06 00:00:00 ~ 2027-02-12 23:59:59",
		"valentines_day":     "2027-02-14 00:00:00 ~ 2027-02-14 23:59:59",
		"lantern_festival":   "2027-02-20 00:00:00 ~ 2027-02-20 23:59:59",
		"womens_day":         "2027-03-08 00:00:00 ~ 2027-03-08 23:59:59",
		"april_fools":        "2027-04-01 00:00:00 ~ 2027-04-01 23:59:59",
		"qingming":           "2027-04-03 00:00:00 ~ 2027-04-05 23:59:59", // 周一，连前面的周末
		"labor_day":          "2027-05-01 00:00:00 ~ 2027-05-05 23:59:59",
		"youth_day":          "2027-05-04 00:00:00 ~ 2027-05-04 23:59:59",
		"childrens_day":      "2027-06-01 00:00:00 ~ 2027-06-01 23:59:59",
		"graduation":         "2027-06-01 00:00:00 ~ 2027-06-30 23:59:59",
		"dragon_boat":        "2027-06-09 00:00:00 ~ 2027-06-11 23:59:59", // 周三，从当天起
		"summer_break":       "2027-07-15 00:00:00 ~ 2027-08-31 23:59:59",
		"qixi":               "2027-08-08 00:00:00 ~ 2027-08-08 23:59:59",
		"teachers_day":       "2027-09-10 00:00:00 ~ 2027-09-10 23:59:59",
		"mid_autumn":         "2027-09-15 00:00:00 ~ 2027-09-17 23:59:59",
		"national_day":       "2027-10-01 00:00:00 ~ 2027-10-07 23:59:59",
		"double_ninth":       "2027-10-08 00:00:00 ~ 2027-10-08 23:59:59",
		"programmers_day":    "2027-10-24 00:00:00 ~ 2027-10-24 23:59:59",
		"halloween":          "2027-10-31 00:00:00 ~ 2027-11-01 23:59:59",
		"singles_day":        "2027-11-11 00:00:00 ~ 2027-11-11 23:59:59",
		"thanksgiving":       "2027-11-25 00:00:00 ~ 2027-11-25 23:59:59",
	} {
		if got := holidayPresetWindow(t, presets, key); got != want {
			t.Errorf("%s：%q，期望 %q", key, got, want)
		}
	}
	if len(presets) != 29 || len(holidayPresetDefs) != 29 {
		t.Fatalf("预设数量 %d / %d，期望 29", len(presets), len(holidayPresetDefs))
	}

	seen := map[string]bool{}
	for i, p := range presets {
		if i > 0 && p.StartAt.Before(presets[i-1].StartAt) {
			t.Fatalf("预设没有按开始时间排序：%s 在 %s 之后", p.Key, presets[i-1].Key)
		}
		if _, offset := p.StartAt.Zone(); offset != 8*3600 {
			t.Fatalf("%s 的时间不是北京时间：%v", p.Key, p.StartAt)
		}
		if seen[p.Key] || seen[p.Name] {
			t.Fatalf("预设重复：%s %s", p.Key, p.Name)
		}
		seen[p.Key], seen[p.Name] = true, true
		// 每个预设都能原样保存。
		c := HolidayCampaign{Name: p.Name, PresetKey: p.Key, StartAt: p.StartAt, EndAt: p.EndAt, DiscountRate: p.DiscountRate, AtmosphereEffect: p.AtmosphereEffect}
		if err := validateHolidayCampaign(&c); err != nil {
			t.Fatalf("%s 不能通过校验：%v", p.Key, err)
		}
		if p.DiscountRate != 0.5 || p.AtmosphereEffect == holidayEffectAuto || resolveHolidayEffect(holidayEffectAuto, p.Key) != p.AtmosphereEffect {
			t.Fatalf("%s 的默认倍率或特效不正确：%+v", p.Key, p)
		}
	}
}

func TestHolidayPresetsAroundWindowEdges(t *testing.T) {
	// 跨年的双旦连享进行中时仍返回这一次；结束那一刻起换成下一年。
	running := holidayPresetsAt(holidayTime("2027-01-03 23:59:58"))
	if got := holidayPresetWindow(t, running, "christmas_new_year"); got != "2026-12-24 18:00:00 ~ 2027-01-03 23:59:59" {
		t.Fatalf("进行中的双旦连享：%q", got)
	}
	next := holidayPresetsAt(holidayTime("2027-01-03 23:59:59"))
	if got := holidayPresetWindow(t, next, "christmas_new_year"); got != "2027-12-24 18:00:00 ~ 2028-01-03 23:59:59" {
		t.Fatalf("结束后的双旦连享：%q", got)
	}
	// 农历表用完后不再给出农历节日，公历节日不受影响。
	late := holidayPresetsAt(holidayTime("2031-01-01 00:00:00"))
	for _, key := range []string{"spring_festival", "spring_eve", "lantern_festival", "qingming", "dragon_boat", "qixi", "mid_autumn", "double_ninth", "winter_solstice", "laba"} {
		if got := holidayPresetWindow(t, late, key); got != "" {
			t.Fatalf("农历表之外不应返回 %s：%q", key, got)
		}
	}
	if got := holidayPresetWindow(t, late, "labor_day"); got != "2031-05-01 00:00:00 ~ 2031-05-05 23:59:59" {
		t.Fatalf("劳动节：%q", got)
	}
}

func TestHolidayLunarTableCoversEveryYearOnce(t *testing.T) {
	for key, dates := range holidayLunarDates {
		if len(dates) != 6 {
			t.Fatalf("%s 有 %d 个日期，期望 2025–2030 共 6 个", key, len(dates))
		}
		for i, raw := range dates {
			day, err := time.ParseInLocation("2006-01-02", raw, beijingLocation)
			if err != nil || day.Year() != 2025+i {
				t.Fatalf("%s 第 %d 个日期不正确：%q %v", key, i+1, raw, err)
			}
		}
	}
	// 三天小长假都包含节日当天，除周三外都连上周末。
	for _, key := range []string{"qingming", "dragon_boat", "mid_autumn"} {
		for i, w := range lunarLongWeekend(key)(0) {
			day, _ := time.ParseInLocation("2006-01-02", holidayLunarDates[key][i], beijingLocation)
			weekend := false
			days := 0
			for d := w.Start; d.Before(w.End); d = d.AddDate(0, 0, 1) {
				days++
				weekend = weekend || d.Weekday() == time.Saturday || d.Weekday() == time.Sunday
			}
			if days != 3 || day.Before(w.Start) || !day.Before(w.End) || (!weekend && day.Weekday() != time.Wednesday) {
				t.Fatalf("%s %s（%s）的时段不正确：%v ~ %v", key, holidayLunarDates[key][i], day.Weekday(), w.Start, w.End)
			}
		}
	}
}

// ---------- 规则 ----------

func TestHolidayCampaignRules(t *testing.T) {
	c := HolidayCampaign{ID: 1, Enabled: true, StartAt: holidayTime("2026-12-24 18:00:00"), EndAt: holidayTime("2027-01-03 23:59:59"), DiscountEnabled: true, DiscountRate: 0.5}
	for _, tc := range []struct {
		at      string
		covers  bool
		status  string // 总开关开启
		statusB string // 总开关关闭
	}{
		{"2026-12-24 17:59:59", false, "upcoming", "upcoming"},
		{"2026-12-24 18:00:00", true, "active", "disabled"},
		{"2027-01-03 23:59:58", true, "active", "disabled"},
		{"2027-01-03 23:59:59", false, "ended", "ended"},
	} {
		at := holidayTime(tc.at)
		if got := c.covers(at.UTC()); got != tc.covers {
			t.Errorf("covers(%s)=%v", tc.at, got)
		}
		if got := c.statusAt(at, true); got != tc.status {
			t.Errorf("statusAt(%s, on)=%s，期望 %s", tc.at, got, tc.status)
		}
		if got := c.statusAt(at, false); got != tc.statusB {
			t.Errorf("statusAt(%s, off)=%s，期望 %s", tc.at, got, tc.statusB)
		}
		off := c
		off.Enabled = false
		if got := off.statusAt(at, true); got != "disabled" {
			t.Errorf("停用的活动 statusAt(%s)=%s", tc.at, got)
		}
	}

	noDiscount, free, full := c, c, c
	noDiscount.DiscountEnabled = false
	free.DiscountRate = 0
	full.DiscountRate = 1
	for name, tc := range map[string]struct {
		c    *HolidayCampaign
		want float64
	}{"没有活动": {nil, 1}, "半价": {&c, 0.5}, "未开折扣": {&noDiscount, 1}, "免费": {&free, 0}, "原价": {&full, 1}} {
		if got := tc.c.costMultiplier(); got != tc.want {
			t.Errorf("%s：倍率 %v，期望 %v", name, got, tc.want)
		}
	}
	for rate, want := range map[float64]string{0: "免费", 0.5: "5 折", 0.7: "7 折", 0.85: "8.5 折", 0.123: "1.23 折", 1: "原价"} {
		if got := holidayDiscountText(rate); got != want {
			t.Errorf("holidayDiscountText(%v)=%q，期望 %q", rate, got, want)
		}
	}

	// 折后费用反推优惠额；免费活动无法反推。
	for name, tc := range map[string]struct {
		c    HolidayCampaign
		want *float64
	}{"半价": {c, floatPtr(100)}, "未开折扣": {noDiscount, floatPtr(0)}, "原价": {full, floatPtr(0)}, "免费": {free, nil}} {
		got := estimateHolidaySavings(tc.c, 100)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s：优惠额 %v，期望 %v", name, got, tc.want)
		}
	}
}

func TestHolidayCampaignEffectiveWindow(t *testing.T) {
	start, end := holidayTime("2026-12-24 18:00:00"), holidayTime("2027-01-03 23:59:59")
	created := holidayTime("2026-12-20 09:00:00")
	for name, tc := range map[string]struct {
		enabled bool
		created time.Time
		updated time.Time
		to      time.Time
		ran     bool
	}{
		"一直启用":        {true, created, created, end, true},
		"活动中途停用":      {false, created, holidayTime("2026-12-28 12:00:00"), holidayTime("2026-12-28 12:00:00"), true},
		"开始前停用":       {false, created, holidayTime("2026-12-23 12:00:00"), time.Time{}, false},
		"结束后停用":       {false, created, holidayTime("2027-01-04 00:00:10"), end, true},
		"建好就是停用状态":    {false, holidayTime("2026-12-25 09:00:00"), holidayTime("2026-12-25 09:00:00"), time.Time{}, false},
		"开始时刻停用不算生效过": {false, created, start, time.Time{}, false},
	} {
		c := HolidayCampaign{Enabled: tc.enabled, StartAt: start, EndAt: end, CreatedAt: tc.created, UpdatedAt: tc.updated}
		from, to, ran := c.effectiveWindow()
		if ran != tc.ran || (ran && (!from.Equal(start) || !to.Equal(tc.to))) {
			t.Errorf("%s：%v ~ %v ran=%v", name, from, to, ran)
		}
	}
}

// ---------- 管理接口 ----------

func TestHolidayCampaignCreateDefaultsAndTimezone(t *testing.T) {
	e := newHolidayEnv(t)
	w := e.adminCall(http.MethodPost, "/api/admin/holidays/campaigns", map[string]any{
		"name": "  元旦   特惠 ", "start_at": "2027-01-01 00:00:00", "end_at": "2027-01-03T15:59:59Z",
	})
	wsExpect(t, w, http.StatusOK, "")
	c := wsDecode[holidaySaveResp](t, w).Campaign
	if c.Name != "元旦 特惠" || !c.Enabled || !c.DiscountEnabled || c.DiscountRate != 0.5 || c.AutoApprovePointsRequests || c.AutoApproveMaxAmount != 0 || c.AtmosphereEffect != "auto" || c.CreatedBy != "root" || c.UpdatedBy != "root" || c.Status != "upcoming" {
		t.Fatalf("默认值不正确：%+v", c)
	}
	// 不带时区按北京时间；带时区的换算成北京时间；响应统一带 +08:00。
	if !c.StartAt.Equal(holidayTime("2027-01-01 00:00:00")) || !c.EndAt.Equal(holidayTime("2027-01-03 23:59:59")) {
		t.Fatalf("时间不正确：%v ~ %v", c.StartAt, c.EndAt)
	}
	for _, want := range []string{`"start_at":"2027-01-01T00:00:00+08:00"`, `"end_at":"2027-01-03T23:59:59+08:00"`, `"summary_sent_at":null`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("响应缺少 %s：%s", want, w.Body.String())
		}
	}
}

func TestHolidayCampaignValidation(t *testing.T) {
	e := newHolidayEnv(t)
	for name, tc := range map[string]struct {
		body   map[string]any
		reason string
	}{
		"名称为空":       {map[string]any{"name": "  "}, "invalid_name"},
		"名称过长":       {map[string]any{"name": strings.Repeat("节", 61)}, "invalid_name"},
		"预设不存在":      {map[string]any{"preset_key": "mars_day"}, "invalid_preset"},
		"缺少开始时间":     {map[string]any{"start_at": ""}, "invalid_window"},
		"时间格式错误":     {map[string]any{"end_at": "2027/01/03"}, "invalid_window"},
		"结束早于开始":     {map[string]any{"end_at": "2026-12-24 17:00:00"}, "invalid_window"},
		"结束等于开始":     {map[string]any{"end_at": "2026-12-24 18:00:00"}, "invalid_window"},
		"超过 366 天":   {map[string]any{"end_at": "2062-01-03 23:59:59"}, "invalid_window"},
		"已经结束":       {map[string]any{"start_at": "2026-12-01 00:00:00", "end_at": "2026-12-14 10:00:00"}, "invalid_window"},
		"倍率为负":       {map[string]any{"discount_rate": -0.1}, "invalid_discount_rate"},
		"倍率大于 1":     {map[string]any{"discount_rate": 1.01}, "invalid_discount_rate"},
		"单笔上限为负":     {map[string]any{"auto_approve_max_amount": -1}, "invalid_max_amount"},
		"特效不存在":      {map[string]any{"atmosphere_effect": "tornado"}, "invalid_effect"},
		"备注过长":       {map[string]any{"note": strings.Repeat("字", 501)}, "invalid_note"},
		"倍率不是数字":     {map[string]any{"discount_rate": "half"}, ""},
		"enabled 类型": {map[string]any{"enabled": "yes"}, ""},
	} {
		w := e.adminCall(http.MethodPost, "/api/admin/holidays/campaigns", holidayBody(tc.body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s：期望 400，实际 %d %s", name, w.Code, w.Body.String())
		}
		if got, _ := wsDecode[map[string]any](t, w)["reason"].(string); got != tc.reason {
			t.Fatalf("%s：reason=%q，期望 %q", name, got, tc.reason)
		}
	}
	nan := HolidayCampaign{Name: "x", StartAt: holidayTime("2027-01-01 00:00:00"), EndAt: holidayTime("2027-01-02 00:00:00"), DiscountRate: math.NaN(), AtmosphereEffect: "auto"}
	if err := validateHolidayCampaign(&nan); err == nil {
		t.Fatal("NaN 倍率应被拒绝")
	}
	if len(e.hb.campaigns) != 0 {
		t.Fatalf("校验失败时不应写入：%+v", e.hb.campaigns)
	}
	// 边界值可以保存：倍率 0（免费）、开始时间早于现在。
	if c := e.create(map[string]any{"discount_rate": 0, "start_at": "2026-12-14 08:00:00"}); c.DiscountRate != 0 || c.Status != "active" {
		t.Fatalf("免费活动：%+v", c)
	}
}

func TestHolidayCampaignOverlap(t *testing.T) {
	e := newHolidayEnv(t)
	first := e.create(nil)

	w := e.adminCall(http.MethodPost, "/api/admin/holidays/campaigns", holidayBody(map[string]any{"name": "元旦", "start_at": "2027-01-01 00:00:00"}))
	wsExpect(t, w, http.StatusConflict, "holiday_campaign_overlap")
	if !strings.Contains(w.Body.String(), "「双旦连享」（2026-12-24 18:00 – 2027-01-03 23:59）") {
		t.Fatalf("错误信息应指出冲突的活动：%s", w.Body.String())
	}
	// 停用状态不参与冲突检查，启用时才检查。
	second := e.create(map[string]any{"name": "元旦", "start_at": "2027-01-01 00:00:00", "enabled": false})
	if second.Status != "disabled" {
		t.Fatalf("停用的活动状态：%s", second.Status)
	}
	wsExpect(t, e.update(second.ID, map[string]any{"enabled": true}), http.StatusConflict, "holiday_campaign_overlap")
	// 首尾相接不算重叠；修改自己不与自己冲突。
	wsExpect(t, e.update(first.ID, map[string]any{"end_at": "2027-01-01 00:00:00"}), http.StatusOK, "")
	wsExpect(t, e.update(second.ID, map[string]any{"enabled": true}), http.StatusOK, "")
	wsExpect(t, e.update(first.ID, map[string]any{"end_at": "2027-01-01 00:00:01"}), http.StatusConflict, "holiday_campaign_overlap")
	// 停用其中一个后可以改到重叠的时间。
	wsExpect(t, e.update(second.ID, map[string]any{"enabled": false}), http.StatusOK, "")
	wsExpect(t, e.update(first.ID, map[string]any{"end_at": "2027-01-02 00:00:00"}), http.StatusOK, "")
}

func TestHolidayCampaignPartialUpdateAndDelete(t *testing.T) {
	e := newHolidayEnv(t)
	c := e.create(map[string]any{"discount_rate": 0.7, "auto_approve_points_requests": true, "auto_approve_max_amount": 500, "atmosphere_effect": "snow", "note": "内部备注"})
	e.clock.Advance(time.Minute)
	w := e.do(wsCall{method: http.MethodPut, path: fmt.Sprintf("/api/admin/holidays/campaigns/%d", c.ID), user: "ops", role: "admin", body: map[string]any{"enabled": false}})
	wsExpect(t, w, http.StatusOK, "")
	got := wsDecode[holidaySaveResp](t, w).Campaign
	if got.Enabled || got.UpdatedBy != "ops" || got.CreatedBy != "root" || !got.UpdatedAt.After(got.CreatedAt) {
		t.Fatalf("启停开关：%+v", got)
	}
	got.HolidayCampaign.Enabled, got.UpdatedBy, got.UpdatedAt = c.Enabled, c.UpdatedBy, c.UpdatedAt
	if wsMarshal(t, got.HolidayCampaign) != wsMarshal(t, c.HolidayCampaign) {
		t.Fatalf("只提交 enabled 时其余字段应保持不变：\n%+v\n%+v", got, c)
	}
	wsExpect(t, e.update(999, map[string]any{"enabled": true}), http.StatusNotFound, "not_found")
	wsExpect(t, e.adminCall(http.MethodDelete, fmt.Sprintf("/api/admin/holidays/campaigns/%d", c.ID), nil), http.StatusOK, "")
	wsExpect(t, e.adminCall(http.MethodDelete, fmt.Sprintf("/api/admin/holidays/campaigns/%d", c.ID), nil), http.StatusNotFound, "not_found")
	wsExpect(t, e.adminCall(http.MethodGet, fmt.Sprintf("/api/admin/holidays/campaigns/%d/audit", c.ID), nil), http.StatusNotFound, "not_found")
}

func TestHolidayAdminOverviewAndMasterSwitch(t *testing.T) {
	e := newHolidayEnv(t)
	e.create(nil)
	e.setNow(holidayTime("2026-12-25 10:00:00"))
	type overview struct {
		ModeEnabled bool                  `json:"holiday_mode_enabled"`
		Active      *holidayCampaignView  `json:"active_campaign"`
		Campaigns   []holidayCampaignView `json:"campaigns"`
		Presets     []HolidayPreset       `json:"presets"`
	}
	get := func() overview {
		t.Helper()
		w := e.adminCall(http.MethodGet, "/api/admin/holidays", nil)
		wsExpect(t, w, http.StatusOK, "")
		return wsDecode[overview](t, w)
	}
	if o := get(); !o.ModeEnabled || o.Active == nil || o.Active.Name != "双旦连享" || len(o.Campaigns) != 1 || o.Campaigns[0].Status != "active" || len(o.Presets) != 29 {
		t.Fatalf("概览不正确：%+v", o)
	}
	wsExpect(t, e.adminCall(http.MethodPut, "/api/admin/holidays/settings", map[string]any{}), http.StatusBadRequest, "")
	wsExpect(t, e.adminCall(http.MethodPut, "/api/admin/holidays/settings", map[string]any{"holiday_mode_enabled": false}), http.StatusOK, "")
	if o := get(); o.ModeEnabled || o.Active != nil || o.Campaigns[0].Status != "disabled" || !o.Campaigns[0].Enabled {
		t.Fatalf("总开关关闭后：%+v", o)
	}

	// 只有超级管理员可以访问。
	for _, call := range []wsCall{
		{method: http.MethodGet, path: "/api/admin/holidays"},
		{method: http.MethodPut, path: "/api/admin/holidays/settings"},
		{method: http.MethodPost, path: "/api/admin/holidays/campaigns"},
		{method: http.MethodPut, path: "/api/admin/holidays/campaigns/1"},
		{method: http.MethodDelete, path: "/api/admin/holidays/campaigns/1"},
		{method: http.MethodGet, path: "/api/admin/holidays/campaigns/1/audit"},
	} {
		call.user, call.role, call.perms = "pu", "power_user", ^uint32(0)
		wsExpect(t, e.do(call), http.StatusForbidden, "")
	}
}

func TestHolidayCampaignRulesLockedAfterSummary(t *testing.T) {
	e := newHolidayEnv(t)
	c := e.create(nil)
	e.setNow(holidayTime("2027-01-04 00:00:00"))
	if n, err := e.s.sendDueHolidaySummaries(context.Background()); err != nil || n != 1 {
		t.Fatalf("发送总结：%d %v", n, err)
	}
	for name, body := range map[string]map[string]any{
		"延长时间":   {"end_at": "2027-01-10 23:59:59"},
		"改倍率":    {"discount_rate": 0.7},
		"关折扣":    {"discount_enabled": false},
		"开自动审批":  {"auto_approve_points_requests": true},
		"改单笔上限":  {"auto_approve_max_amount": 10},
		"改开始时间":  {"start_at": "2026-12-25 00:00:00"},
		"一起改也不行": {"name": "新名称", "discount_rate": 0.7},
	} {
		w := e.update(c.ID, body)
		if w.Code != http.StatusConflict || wsDecode[map[string]any](t, w)["reason"] != "holiday_campaign_summarized" {
			t.Fatalf("%s：%d %s", name, w.Code, w.Body.String())
		}
	}
	wsExpect(t, e.update(c.ID, map[string]any{"name": "双旦连享 2026", "note": "已复盘", "enabled": false}), http.StatusOK, "")
}

// ---------- 用户接口 ----------

func TestUserHolidayActiveOnlyExposesPublicFields(t *testing.T) {
	e := newHolidayEnv(t)
	c := e.create(map[string]any{"auto_approve_points_requests": true, "auto_approve_max_amount": 321, "note": "内部备注"})
	type resp struct {
		Active   bool           `json:"active"`
		Campaign map[string]any `json:"campaign"`
	}
	if raw := e.getRaw("alice", "/api/user/holiday-active"); raw != `{"active":false,"campaign":null}` {
		t.Fatalf("活动开始前：%s", raw)
	}
	e.setNow(holidayTime("2026-12-25 10:00:00"))
	raw := e.getRaw("alice", "/api/user/holiday-active")
	var got resp
	if err := json.Unmarshal([]byte(raw), &got); err != nil || !got.Active {
		t.Fatalf("活动期间：%s %v", raw, err)
	}
	wsAssertKeys(t, "用户可见的活动字段", got.Campaign, "atmosphere_effect", "discount_enabled", "discount_rate", "end_at", "name", "preset_key", "start_at")
	if got.Campaign["name"] != "双旦连享" || got.Campaign["discount_rate"] != 0.5 || got.Campaign["atmosphere_effect"] != "snow" || got.Campaign["end_at"] != "2027-01-03T23:59:59+08:00" {
		t.Fatalf("活动内容不正确：%s", raw)
	}
	wsAssertNoLeak(t, "holiday-active", raw, "auto_approve", "321", "内部备注", "root", "审批")

	// 没有折扣也没有特效的活动对用户不可见，避免出现说不清用途的横幅。
	wsExpect(t, e.update(c.ID, map[string]any{"discount_enabled": false, "atmosphere_effect": "none"}), http.StatusOK, "")
	if raw := e.getRaw("alice", "/api/user/holiday-active"); raw != `{"active":false,"campaign":null}` {
		t.Fatalf("没有公开内容的活动：%s", raw)
	}
	wsExpect(t, e.update(c.ID, map[string]any{"atmosphere_effect": "auto"}), http.StatusOK, "")
	if raw := e.getRaw("alice", "/api/user/holiday-active"); !strings.Contains(raw, `"active":true`) || !strings.Contains(raw, `"discount_enabled":false`) {
		t.Fatalf("只有特效的活动：%s", raw)
	}
	e.hb.mode = false
	if raw := e.getRaw("alice", "/api/user/holiday-active"); raw != `{"active":false,"campaign":null}` {
		t.Fatalf("总开关关闭：%s", raw)
	}
}

// ---------- 积分申请自动审批 ----------

// holidayUserSecrets 是任何发给用户的内容都不能出现的字样。
var holidayUserSecrets = []string{"自动", "秒批", "auto", holidayAutoReviewer, "(#", "holiday"}

func TestHolidayAutoApprovalCreditsTemporaryPointsWithoutTellingTheUser(t *testing.T) {
	e := newHolidayEnv(t)
	e.fb.accounts["alice"] = true
	e.fb.general["alice"] = 20
	c := e.create(map[string]any{"auto_approve_points_requests": true, "auto_approve_max_amount": 500})
	e.setNow(holidayTime("2026-12-25 10:00:00"))

	w := e.do(wsCall{method: http.MethodPost, path: "/api/user/points-requests", user: "alice", body: map[string]any{"requested_amount": 500, "category": "课程实验", "reason": "跑实验"}})
	wsExpect(t, w, http.StatusOK, "")
	item := wsDecode[wsPointsResp](t, w).Item
	if item.Status != "approved" || item.ApprovedAmount == nil || *item.ApprovedAmount != 500 || item.ReviewedAt == nil || item.ReviewedBy != "" || item.ReviewNote != "临时假期积分：双旦连享" {
		t.Fatalf("返回给用户的申请不正确：%+v", item)
	}
	wsAssertNoLeak(t, "提交响应", w.Body.String(), holidayUserSecrets...)
	wsAssertKeys(t, "提交响应", wsDecode[map[string]any](t, w), "item", "ok")
	wsAssertNoLeak(t, "用户申请列表", e.getRaw("alice", "/api/user/points-requests"), holidayUserSecrets...)

	// 计入会随月初重置的通用积分，积分记录单独标为临时假期积分。
	if e.fb.general["alice"] != 520 || len(e.fb.nodeExcl) != 0 || len(e.fb.ledger) != 1 {
		t.Fatalf("入账不正确：general=%v ledger=%+v", e.fb.general, e.fb.ledger)
	}
	entry := e.fb.ledger[0]
	if entry.Scope != "general" || entry.Amount != 500 || entry.Method != "points_holiday_temp" || entry.Reason != fmt.Sprintf("临时假期积分：双旦连享（积分申请 #%d）", item.RequestID) {
		t.Fatalf("积分记录不正确：%+v", entry)
	}
	wsAssertNoLeak(t, "积分记录备注", entry.Reason, holidayUserSecrets...)
	if got := userPointsRecordReason(PointsOperationRecord{Method: entry.Method}); got != "临时假期积分" {
		t.Fatalf("没有备注时的说明：%q", got)
	}
	if len(e.fb.refreshed) != 1 || e.fb.refreshed[0] != "alice" {
		t.Fatalf("入账后应刷新限速：%v", e.fb.refreshed)
	}

	// 只通知申请人，内容与普通审批通过一致。
	if len(e.events) != 1 {
		t.Fatalf("通知：%+v", e.events)
	}
	ev := e.events[0]
	if ev.EventType != NotifyEventUserPointsRequestReviewed || ev.TargetUsername != "alice" || ev.DedupeKey != fmt.Sprintf("points_req_review:%d:approved", item.RequestID) || !strings.Contains(ev.Title, "到账 500.00 积分") || !strings.Contains(ev.Body, "临时假期积分：双旦连享") {
		t.Fatalf("通知内容不正确：%+v", ev)
	}
	wsAssertNoLeak(t, "用户通知", ev.Title+ev.Body+wsMarshal(t, ev.Data), holidayUserSecrets...)
	enTitle, enBody := localizeNotificationToEnglish(ev.EventType, ev.Title, ev.Body, ev.Data)
	if !strings.Contains(enTitle, "Approved") {
		t.Fatalf("英文通知标题：%q", enTitle)
	}
	wsAssertNoLeak(t, "英文通知", enTitle+enBody, "auto", "Auto", "holiday", "Holiday")

	// 管理员看到完整的审批人与活动编号，有审批权限的高级用户看不到。
	raw := e.adminCall(http.MethodGet, "/api/admin/points-requests", nil).Body.String()
	for _, want := range []string{`"reviewed_by":"system:holiday"`, fmt.Sprintf("节假日自动审批：双旦连享 (#%d)", c.ID)} {
		if !strings.Contains(raw, want) {
			t.Fatalf("管理端列表缺少 %q：%s", want, raw)
		}
	}
	w = e.do(wsCall{method: http.MethodGet, path: "/api/admin/points-requests", user: "pu", role: "power_user", perms: permPointsUsers})
	wsExpect(t, w, http.StatusOK, "")
	if !strings.Contains(w.Body.String(), "临时假期积分：双旦连享") {
		t.Fatalf("高级用户的列表：%s", w.Body.String())
	}
	wsAssertNoLeak(t, "高级用户的列表", w.Body.String(), holidayUserSecrets...)
}

func TestHolidayAutoApprovalFallsBackToPending(t *testing.T) {
	node := "n1"
	for name, tc := range map[string]struct {
		campaign map[string]any
		setup    func(e *holidayEnv)
		request  map[string]any
	}{
		"活动未开自动审批": {campaign: map[string]any{}},
		"超过单笔上限":   {campaign: map[string]any{"auto_approve_points_requests": true, "auto_approve_max_amount": 99.99}},
		"总开关关闭":    {campaign: map[string]any{"auto_approve_points_requests": true}, setup: func(e *holidayEnv) { e.hb.mode = false }},
		"活动已停用":    {campaign: map[string]any{"auto_approve_points_requests": true, "enabled": false}},
		"活动未开始":    {campaign: map[string]any{"auto_approve_points_requests": true, "start_at": "2026-12-25 10:00:01"}},
		"活动已结束":    {campaign: map[string]any{"auto_approve_points_requests": true, "end_at": "2026-12-25 10:00:00"}},
		"查询活动失败":   {campaign: map[string]any{"auto_approve_points_requests": true}, setup: func(e *holidayEnv) { e.hb.activeErr = errors.New("db down") }},
		"账号已不存在":   {campaign: map[string]any{"auto_approve_points_requests": true}, setup: func(e *holidayEnv) { delete(e.fb.accounts, "alice") }},
		"节点专属积分申请": {campaign: map[string]any{"auto_approve_points_requests": true}, request: map[string]any{"points_type": "node_exclusive", "node_id": node}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHolidayEnv(t)
			e.fb.accounts["alice"] = true
			e.fb.mapUser(node, "la", "alice")
			e.create(tc.campaign)
			e.setNow(holidayTime("2026-12-25 10:00:00"))
			if tc.setup != nil {
				tc.setup(e)
			}
			body := map[string]any{"requested_amount": 100, "reason": "跑实验"}
			for k, v := range tc.request {
				body[k] = v
			}
			item := e.createPoints("alice", body)
			if item.Status != "pending" || item.ApprovedAmount != nil || item.ReviewedBy != "" || item.ReviewNote != "" {
				t.Fatalf("应保持待审批：%+v", item)
			}
			if len(e.fb.ledger) != 0 || len(e.fb.refreshed) != 0 || len(e.events) != 0 {
				t.Fatalf("待审批的申请不应入账或通知用户：%+v %+v", e.fb.ledger, e.events)
			}
			if e.fb.points[0].Status != "pending" {
				t.Fatalf("存储中的状态：%+v", e.fb.points[0])
			}
		})
	}
}

func TestHolidayAutoApprovalLimitIsPerRequest(t *testing.T) {
	e := newHolidayEnv(t)
	e.fb.accounts["alice"] = true
	e.create(map[string]any{"auto_approve_points_requests": true})
	e.setNow(holidayTime("2026-12-24 18:00:00")) // 开始时刻即生效
	for i := 0; i < 2; i++ {
		if item := e.createPoints("alice", map[string]any{"requested_amount": pointsRequestMaxAmount, "reason": "x"}); item.Status != "approved" {
			t.Fatalf("上限为 0 表示不限：%+v", item)
		}
	}
	if e.fb.general["alice"] != 2*pointsRequestMaxAmount {
		t.Fatalf("余额：%v", e.fb.general["alice"])
	}
}

func TestHolidayTempPointsLabelNeverEchoesInternalNotes(t *testing.T) {
	for note, want := range map[string]string{
		holidayAutoApproveNote(HolidayCampaign{ID: 7, Name: "双旦连享"}):    "临时假期积分：双旦连享",
		holidayAutoApproveNote(HolidayCampaign{ID: 7, Name: "春节 (#2)"}): "临时假期积分：春节 (#2)",
		"内部说明": "临时假期积分",
		"":     "临时假期积分",
	} {
		if got := holidayTempPointsLabel(note); got != want {
			t.Errorf("holidayTempPointsLabel(%q)=%q，期望 %q", note, got, want)
		}
	}
	manual := PointsRequest{ReviewedBy: "admin", ReviewNote: "按课题组额度"}
	if got := maskHolidayPointsRequest(manual); got.ReviewedBy != "admin" || got.ReviewNote != "按课题组额度" {
		t.Fatalf("人工审批的结果不应改动：%+v", got)
	}
}

// ---------- 活动总结 ----------

func TestHolidaySummarySentOnceWithTotals(t *testing.T) {
	e := newHolidayEnv(t)
	for _, u := range []string{"alice", "bob"} {
		e.fb.accounts[u] = true
	}
	e.fb.realNames["alice"] = "爱丽丝"
	c := e.create(map[string]any{"auto_approve_points_requests": true})
	e.setNow(holidayTime("2026-12-25 10:00:00"))
	e.createPoints("alice", map[string]any{"requested_amount": 300, "reason": "x"})
	e.createPoints("bob", map[string]any{"requested_amount": 1000, "reason": "x"})
	e.createPoints("alice", map[string]any{"requested_amount": 200.5, "reason": "x"})
	e.events = nil
	e.hb.billed = 1234.5
	ctx := context.Background()

	e.setNow(holidayTime("2027-01-03 23:59:58"))
	if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 {
		t.Fatalf("结束前不应发送：%d %v", n, err)
	}
	e.setNow(holidayTime("2027-01-03 23:59:59"))
	if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 1 || len(e.events) != 1 {
		t.Fatalf("结束时应发送一次：%d %v %+v", n, err, e.events)
	}
	ev := e.events[0]
	if ev.EventType != NotifyEventHolidaySummary || ev.TargetUsername != "" || ev.DedupeKey != fmt.Sprintf("holiday_summary:%d", c.ID) || ev.LinkPath != "/admin/fun?tab=holidays" || ev.Title != "[节假日活动总结] 双旦连享" {
		t.Fatalf("总结通知不正确：%+v", ev)
	}
	want := strings.Join([]string{
		"活动时间：2026-12-24 18:00 – 2027-01-03 23:59",
		"自动审批：3 笔，2 人，共 1500.50 临时假期积分",
		"到账最多：bob 1000.00（1 笔）；爱丽丝（alice） 500.50（2 笔）",
		"活动期间计费：1234.50 积分",
		"折扣：GPU/CPU 5 折，约优惠 1234.50 积分",
	}, "\n")
	if ev.Body != want {
		t.Fatalf("总结正文：\n%s\n期望：\n%s", ev.Body, want)
	}
	if len(e.hb.billedCalls) != 1 || !e.hb.billedCalls[0][0].Equal(c.StartAt) || !e.hb.billedCalls[0][1].Equal(c.EndAt) {
		t.Fatalf("计费统计时段：%v", e.hb.billedCalls)
	}
	// 再次执行（包括重启后的新进程）不会重复发送。
	for i := 0; i < 2; i++ {
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 || len(e.events) != 1 {
			t.Fatalf("重复发送：%d %v %d", n, err, len(e.events))
		}
	}
}

func TestHolidaySummarySkipsAndRetries(t *testing.T) {
	ctx := context.Background()
	after := holidayTime("2027-01-04 00:05:00")

	t.Run("统计失败时不占用，下一轮重试", func(t *testing.T) {
		e := newHolidayEnv(t)
		e.create(nil)
		e.setNow(after)
		e.hb.billedErr = errors.New("timeout")
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 || e.hb.campaigns[0].SummarySentAt != nil {
			t.Fatalf("统计失败：%d %v %+v", n, err, e.hb.campaigns[0])
		}
		e.hb.billedErr = nil
		if n, _ := e.s.sendDueHolidaySummaries(ctx); n != 1 || len(e.events) != 1 {
			t.Fatalf("重试：%d %+v", n, e.events)
		}
	})
	t.Run("其他进程已写入时不发送", func(t *testing.T) {
		e := newHolidayEnv(t)
		e.create(nil)
		e.setNow(after)
		e.hb.claimBlocked = true
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 || len(e.events) != 0 {
			t.Fatalf("%d %v %+v", n, err, e.events)
		}
	})
	t.Run("HA 备机不发送", func(t *testing.T) {
		e := newHolidayEnv(t)
		e.create(nil)
		e.setNow(after)
		e.s.cfg.HAEnabled, e.s.cfg.HARole = true, "standby"
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 || len(e.events) != 0 || e.hb.campaigns[0].SummarySentAt != nil {
			t.Fatalf("%d %v %+v", n, err, e.events)
		}
	})
	t.Run("开始前停用的活动不发送", func(t *testing.T) {
		e := newHolidayEnv(t)
		c := e.create(nil)
		e.clock.Advance(time.Hour)
		wsExpect(t, e.update(c.ID, map[string]any{"enabled": false}), http.StatusOK, "")
		e.setNow(after)
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 0 || len(e.events) != 0 {
			t.Fatalf("%d %v %+v", n, err, e.events)
		}
	})
	t.Run("中途停用的活动到原定结束时间发送，只统计到停用为止", func(t *testing.T) {
		e := newHolidayEnv(t)
		c := e.create(map[string]any{"discount_rate": 0})
		stopped := holidayTime("2026-12-28 12:00:00")
		e.setNow(stopped)
		wsExpect(t, e.update(c.ID, map[string]any{"enabled": false}), http.StatusOK, "")
		if n, _ := e.s.sendDueHolidaySummaries(ctx); n != 0 {
			t.Fatal("原定结束时间之前不发送")
		}
		e.setNow(after)
		if n, err := e.s.sendDueHolidaySummaries(ctx); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		if calls := e.hb.billedCalls; len(calls) != 1 || !calls[0][1].Equal(stopped) {
			t.Fatalf("计费统计时段：%v", calls)
		}
		for _, want := range []string{"提前停用：2026-12-28 12:00", "自动审批：未开启", "免费，优惠额无法由计费反推"} {
			if !strings.Contains(e.events[0].Body, want) {
				t.Fatalf("总结缺少 %q：%s", want, e.events[0].Body)
			}
		}
	})
}

func TestHolidayCampaignAuditEndpoint(t *testing.T) {
	e := newHolidayEnv(t)
	e.fb.accounts["alice"], e.fb.accounts["bob"] = true, true
	e.fb.realNames["bob"] = "鲍勃"
	c := e.create(map[string]any{"auto_approve_points_requests": true, "discount_rate": 0.8})
	type audit struct {
		Campaign holidayCampaignView   `json:"campaign"`
		Summary  HolidayAuditSummary   `json:"summary"`
		Requests []HolidayAuditRequest `json:"requests"`
	}
	get := func() (audit, string) {
		t.Helper()
		w := e.adminCall(http.MethodGet, fmt.Sprintf("/api/admin/holidays/campaigns/%d/audit", c.ID), nil)
		wsExpect(t, w, http.StatusOK, "")
		return wsDecode[audit](t, w), w.Body.String()
	}
	before, raw := get()
	if before.Summary.UsageFrom != nil || before.Summary.BilledCost != 0 || !strings.Contains(raw, `"requests":[]`) || !strings.Contains(raw, `"users":[]`) || len(e.hb.billedCalls) != 0 {
		t.Fatalf("未开始的活动：%s", raw)
	}

	now := holidayTime("2026-12-25 10:00:00")
	e.setNow(now)
	e.hb.billed = 80
	e.createPoints("bob", map[string]any{"requested_amount": 40, "reason": "x"})
	e.createPoints("alice", map[string]any{"requested_amount": 40, "reason": "x"})
	got, raw := get()
	if got.Campaign.Status != "active" || got.Summary.RequestCount != 2 || got.Summary.UniqueUsers != 2 || got.Summary.ApprovedPoints != 80 || got.Summary.BilledCost != 80 || got.Summary.EstimatedSaved == nil || *got.Summary.EstimatedSaved != 20 {
		t.Fatalf("审计汇总不正确：%s", raw)
	}
	// 额度相同时按用户名排序；进行中的活动只统计到当前时间。
	if got.Summary.Users[0].Username != "alice" || got.Summary.Users[1].RealName != "鲍勃" || !got.Summary.UsageTo.Equal(now) {
		t.Fatalf("按人汇总不正确：%s", raw)
	}
	if len(got.Requests) != 2 || got.Requests[0].ReviewedBy != holidayAutoReviewer {
		t.Fatalf("申请明细不正确：%s", raw)
	}
}
