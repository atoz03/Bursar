package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

var capacityTestNow = time.Date(2026, 12, 20, 0, 30, 0, 0, beijingLocation)

func capDay(s string) time.Time {
	t, err := time.ParseInLocation(dateLayout, s, beijingLocation)
	if err != nil {
		panic(err)
	}
	return t
}

func capDays(days []time.Time) []string {
	out := make([]string, 0, len(days))
	for _, d := range days {
		out = append(out, d.Format(dateLayout))
	}
	return out
}

func pctValue(v *float64) float64 {
	if v == nil {
		return -1
	}
	return *v
}

func TestCapacityWindowUsesCompleteRolledUpDays(t *testing.T) {
	for name, tc := range map[string]struct {
		days             int
		first, last      string
		wantFrom, wantTo string
		wantDays         int
	}{
		"止于昨天，不含当天":     {7, "2026-11-01", "2026-12-19", "2026-12-13", "2026-12-19", 7},
		"昨天尚未汇总时止于前天":   {7, "2026-11-01", "2026-12-18", "2026-12-12", "2026-12-18", 7},
		"数据不足时从最早一天算起":  {30, "2026-12-15", "2026-12-19", "2026-12-15", "2026-12-19", 5},
		"只有一天":          {1, "2026-12-19", "2026-12-19", "2026-12-19", "2026-12-19", 1},
		"时钟回拨导致汇总日期在将来": {7, "2026-12-25", "2026-12-26", "", "", 0},
	} {
		from, to, days := capacityWindow(tc.days, capacityTestNow, capDay(tc.first), capDay(tc.last))
		if days != tc.wantDays || (days > 0 && (from.Format(dateLayout) != tc.wantFrom || to.Format(dateLayout) != tc.wantTo)) {
			t.Errorf("%s：%s..%s %d 天", name, from.Format(dateLayout), to.Format(dateLayout), days)
		}
	}
}

func capacityFixture() capacityTrendData {
	const hour = 3600.0
	return capacityTrendData{
		Nodes: []capacityNode{
			{NodeID: "60009", NodeName: "gpu-60009", GPUModel: "A100", GPUCount: 4},
			{NodeID: "60010", NodeName: "gpu-60010", GPUModel: "A100", GPUCount: 8},
			{NodeID: "60001", NodeName: "=cmd()", GPUModel: "RTX 3090", GPUCount: 2},
			{NodeID: "cpu1", NodeName: "cpu1"},
			{NodeID: "cpu2", NodeName: "cpu2"},
		},
		Busy: []capacityBusyDay{
			{"2026-12-18", "60009", 24 * hour},
			{"2026-12-19", "60009", 72 * hour},
			{"2026-12-19", "60010", 96 * hour},
			{"2026-12-01", "60010", 999 * hour}, // 区间外
		},
		Usage: []capacityUsageDay{
			{"2026-12-18", "60009", "alice", 10.5},
			{"2026-12-19", "60009", "alice", 1.25},
			{"2026-12-19", "60009", "bob", 2},
			{"2026-12-19", "60010", "alice", 3},
			{"2026-12-19", "cpu1", "carol", 0.5},
			{"2026-12-19", "removed", "dave", 4}, // 已从节点表删除
			{"2026-12-01", "60009", "erin", 100}, // 区间外
		},
	}
}

func TestBuildCapacityTrend(t *testing.T) {
	r := buildCapacityTrend(capacityFixture(), capDay("2026-12-18"), capDay("2026-12-19"), 2)
	s := r.Summary
	// 14 张卡 × 24 小时 × 2 天 = 672 卡时；占用 24+72+96 = 192 卡时。
	if r.From != "2026-12-18" || r.To != "2026-12-19" || r.Days != 2 || s.NodeCount != 3 || s.GPUCount != 14 || s.CapacityGPUHours != 672 || s.ActiveGPUHours != 192 {
		t.Fatalf("汇总：%+v", r)
	}
	if pctValue(s.UtilizationPct) != 28.57 || s.ActiveUsers != 4 || s.PointsConsumed != 21.25 {
		t.Fatalf("汇总：利用率=%v 用户=%d 积分=%v", pctValue(s.UtilizationPct), s.ActiveUsers, s.PointsConsumed)
	}

	byNode := map[string]CapacityNodeRow{}
	order := []string{}
	for _, n := range r.ByNode {
		byNode[n.NodeID] = n
		order = append(order, n.NodeID)
	}
	if !reflect.DeepEqual(order, []string{"60001", "60009", "60010", "cpu1", "removed"}) {
		t.Fatalf("没有 GPU 也没有用量的节点不列出，其余按编号排序：%v", order)
	}
	a := byNode["60009"]
	if a.CapacityGPUHours != 192 || a.ActiveGPUHours != 96 || pctValue(a.UtilizationPct) != 50 || pctValue(a.IdlePct) != 50 || a.ActiveUsers != 2 || a.PointsConsumed != 13.75 || a.PeakDay != "2026-12-19" || a.PeakGPUHours != 72 {
		t.Fatalf("60009：%+v", a)
	}
	if idle := byNode["60001"]; pctValue(idle.UtilizationPct) != 0 || pctValue(idle.IdlePct) != 100 || idle.PeakDay != "" {
		t.Fatalf("完全空闲的节点：%+v", idle)
	}
	for _, id := range []string{"cpu1", "removed"} {
		if n := byNode[id]; n.UtilizationPct != nil || n.IdlePct != nil || n.ActiveUsers != 1 {
			t.Fatalf("%s 没有容量，利用率应为空而不是 0：%+v", id, n)
		}
	}

	if len(r.ByModel) != 2 || r.ByModel[0].GPUModel != "A100" || r.ByModel[1].GPUModel != "RTX 3090" {
		t.Fatalf("型号：%+v", r.ByModel)
	}
	if m := r.ByModel[0]; m.NodeCount != 2 || m.GPUCount != 12 || m.CapacityGPUHours != 576 || m.ActiveGPUHours != 192 || pctValue(m.UtilizationPct) != 33.33 || m.PointsConsumed != 16.75 {
		t.Fatalf("A100：%+v", m)
	}

	if len(r.Daily) != 2 || r.Daily[0].Date != "2026-12-18" || r.Daily[0].CapacityGPUHours != 336 || r.Daily[0].ActiveGPUHours != 24 || r.Daily[0].ActiveUsers != 1 {
		t.Fatalf("逐日：%+v", r.Daily)
	}
	if d := r.Daily[1]; d.ActiveGPUHours != 168 || pctValue(d.UtilizationPct) != 50 || d.ActiveUsers != 4 || d.PointsConsumed != 10.75 {
		t.Fatalf("逐日：%+v", d)
	}

	// 当前卡数少于历史占用（例如掉卡）时如实给出超过 100% 的利用率，空闲不出现负数。
	over := buildCapacityTrend(capacityTrendData{
		Nodes: []capacityNode{{NodeID: "n", GPUCount: 1}},
		Busy:  []capacityBusyDay{{"2026-12-19", "n", 48 * 3600}},
	}, capDay("2026-12-19"), capDay("2026-12-19"), 1)
	if pctValue(over.ByNode[0].UtilizationPct) != 200 || pctValue(over.ByNode[0].IdlePct) != 0 {
		t.Fatalf("超过容量：%+v", over.ByNode[0])
	}
}

func TestCapacityRollupDays(t *testing.T) {
	now := capacityTestNow // 12-20 00:30
	today := beijingDate(now)
	// 首次部署：原始记录从 12-09 起完整，全部补齐，新的在前；当天不汇总。
	if got := capDays(capacityRollupDays(capDay("2026-12-16"), now, nil)); !reflect.DeepEqual(got, []string{"2026-12-19", "2026-12-18", "2026-12-17", "2026-12-16"}) {
		t.Fatalf("首次补齐：%v", got)
	}
	if got := capacityRollupDays(capDay("2026-12-20"), now, nil); len(got) != 0 {
		t.Fatalf("没有完整的一天时不汇总：%v", capDays(got))
	}
	if got := capacityRollupDays(capDay("2020-01-01"), now, nil); len(got) != capacityTrendMaxDays {
		t.Fatalf("最多回补 %d 天：%d", capacityTrendMaxDays, len(got))
	}

	done := map[string]time.Time{}
	for d := capDay("2026-12-01"); d.Before(today); d = d.AddDate(0, 0, 1) {
		done[d.Format(dateLayout)] = today.Add(-time.Hour) // 昨天更新过
	}
	delete(done, "2026-12-05")
	got := capDays(capacityRollupDays(capDay("2026-12-01"), now, done))
	want := []string{"2026-12-19", "2026-12-18", "2026-12-17", "2026-12-16", "2026-12-15", "2026-12-14", "2026-12-13", "2026-12-12", "2026-12-05"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("最近 8 天每天重算一次（补报），更早的只补缺失：%v", got)
	}
	for d := range done {
		done[d] = today.Add(10 * time.Minute)
	}
	done["2026-12-05"] = today
	if got := capacityRollupDays(capDay("2026-12-01"), now, done); len(got) != 0 {
		t.Fatalf("当天已重算过时没有待办：%v", capDays(got))
	}
}

func TestParseCapacityDays(t *testing.T) {
	for raw, want := range map[string]int{"": 30, " 7 ": 7, "0": 1, "-5": 1, "1": 1, "90": 90, "365": 90} {
		if got, err := parseCapacityDays(raw); err != nil || got != want {
			t.Errorf("days=%q：%d %v，期望 %d", raw, got, err, want)
		}
	}
	if _, err := parseCapacityDays("week"); err == nil {
		t.Error("非整数应返回错误")
	}
}

type fakeCapacityBackend struct {
	data        capacityTrendData
	first, last string
	err         error
	from, to    string
}

func (f *fakeCapacityBackend) CapacityRollupRange(context.Context) (time.Time, time.Time, bool, error) {
	if f.err != nil || f.first == "" {
		return time.Time{}, time.Time{}, false, f.err
	}
	return capDay(f.first), capDay(f.last), true, nil
}

func (f *fakeCapacityBackend) LoadCapacityTrendData(_ context.Context, from, to time.Time) (capacityTrendData, error) {
	f.from, f.to = from.Format(dateLayout), to.Format(dateLayout)
	return f.data, nil
}

func TestCapacityTrendEndpoint(t *testing.T) {
	s, rec := newAuditTestServer(t)
	b := &fakeCapacityBackend{data: capacityFixture(), first: "2026-11-01", last: "2026-12-19"}
	s.capacityStore = b
	s.capacityClock = func() time.Time { return capacityTestNow }
	router := auditRoleRouter(s, s.registerCapacityTrendRoutes)
	admin := map[string]string{"X-Test-Role": "admin", "X-Test-User": "opsadmin"}

	w := doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend?days=7", "", admin)
	if w.Code != http.StatusOK || b.from != "2026-12-13" || b.to != "2026-12-19" {
		t.Fatalf("7 天：%d %s..%s %s", w.Code, b.from, b.to, w.Body.String())
	}
	type respBody struct {
		RequestedDays int                `json:"requested_days"`
		Days          int                `json:"days"`
		Summary       CapacitySummary    `json:"summary"`
		ByNode        []CapacityNodeRow  `json:"by_node"`
		ByModel       []CapacityModelRow `json:"by_model"`
		Daily         []CapacityDayRow   `json:"daily"`
	}
	resp := wsDecode[respBody](t, w)
	if resp.RequestedDays != 7 || resp.Days != 7 || resp.Summary.CapacityGPUHours != 14*24*7 || len(resp.Daily) != 7 {
		t.Fatalf("响应：%+v", resp)
	}
	doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend", "", admin)
	if b.from != "2026-11-20" {
		t.Fatalf("默认 30 天：%s", b.from)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("查询不写审计：%+v", rec.all())
	}

	w = doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend?days=2&format=csv", "", admin)
	raw := w.Body.Bytes()
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "capacity_2026-12-18_2026-12-19.csv") {
		t.Fatalf("CSV 响应头：%d %v", w.Code, w.Header())
	}
	rows, err := csv.NewReader(bytes.NewReader(raw[3:])).ReadAll()
	if err != nil || len(rows) != 6 {
		t.Fatalf("CSV：%v %v", rows, err)
	}
	if want := []string{"2026-12-18", "2026-12-19", "2", "60001", "'=cmd()", "RTX 3090", "2", "96.00", "0.00", "0.00", "100.00", "0", "0", "", "0.00"}; !reflect.DeepEqual(rows[1], want) {
		t.Fatalf("CSV 第一行（公式须被中和）：%q", rows[1])
	}
	if cpu := rows[4]; cpu[3] != "cpu1" || cpu[9] != "" || cpu[10] != "" || cpu[12] != "0.5" {
		t.Fatalf("没有容量的节点利用率留空：%q", cpu)
	}
	if e := rec.only(t); e.Action != "usage.capacity_trend_export_csv" || e.Summary != "days=2" || e.Status != auditStatusOK {
		t.Fatalf("导出应写审计：%+v", e)
	}

	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend?days=abc", "", admin); w.Code != http.StatusBadRequest {
		t.Fatalf("days 不合法：%d", w.Code)
	}
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend", "", map[string]string{"X-Test-Role": "power_user", "X-Test-User": "pu"}); w.Code != http.StatusForbidden {
		t.Fatalf("与进程审计同一权限，高级用户应被拒绝：%d", w.Code)
	}

	// 还没有汇总：返回空报表，而不是把没有数据的日期当成空闲。
	b.first = ""
	w = doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend", "", admin)
	resp = wsDecode[respBody](t, w)
	if w.Code != http.StatusOK || resp.Days != 0 || resp.Summary.UtilizationPct != nil || resp.ByNode == nil || resp.Daily == nil || len(resp.Daily) != 0 {
		t.Fatalf("没有汇总数据：%d %s", w.Code, w.Body.String())
	}
	b.err = errors.New("db down")
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/usage/capacity-trend", "", admin); w.Code != http.StatusInternalServerError {
		t.Fatalf("数据库错误：%d", w.Code)
	}
}
