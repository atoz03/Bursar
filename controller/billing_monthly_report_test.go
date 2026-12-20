package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

var billingTestNow = time.Date(2026, 12, 19, 10, 0, 0, 0, beijingLocation)

type fakeBillingBackend struct {
	mu          sync.Mutex
	data        monthlyBillingData
	loadErr     error
	loads       [][2]time.Time
	alerted     map[string]map[string]bool // month -> username
	subscribed  map[string]bool
	subErr      map[string]error
	records     []budgetAlertRecord
	recordErr   error
	recordCalls int
}

func (f *fakeBillingBackend) LoadMonthlyBillingData(_ context.Context, from, to time.Time) (monthlyBillingData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, [2]time.Time{from, to})
	return f.data, f.loadErr
}

func (f *fakeBillingBackend) ListBudgetAlertUsers(_ context.Context, monthKey string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for u := range f.alerted[monthKey] {
		out[u] = true
	}
	return out, nil
}

func (f *fakeBillingBackend) HasBudgetAlertSubscription(_ context.Context, username string) (bool, error) {
	if err := f.subErr[username]; err != nil {
		return false, err
	}
	return f.subscribed[username], nil
}

func (f *fakeBillingBackend) RecordBudgetAlert(_ context.Context, rec budgetAlertRecord) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCalls++
	if f.recordErr != nil {
		return false, f.recordErr
	}
	if f.alerted == nil {
		f.alerted = map[string]map[string]bool{}
	}
	if f.alerted[rec.MonthKey] == nil {
		f.alerted[rec.MonthKey] = map[string]bool{}
	}
	if f.alerted[rec.MonthKey][rec.Username] {
		return false, nil
	}
	f.alerted[rec.MonthKey][rec.Username] = true
	f.records = append(f.records, rec)
	return true, nil
}

func billingFixture() monthlyBillingData {
	return monthlyBillingData{
		Accounts: []billingAccountRow{
			{Username: "alice", RealName: "Alice", StudentID: "24B901001", Role: "user"},
			{Username: "bob", RealName: "Bob", StudentID: "24S901002", Role: "user"},
			{Username: "carol", RealName: "=Carol", StudentID: "T001", Role: "user"},
			{Username: "pu1", RealName: "Power", StudentID: "24B000001", Role: "power_user"},
			{Username: "admin", RealName: "Admin", StudentID: "24B000002", Role: "user"},
		},
		Admins: map[string]bool{"admin": true},
		Usage: []billingUsageRow{
			{Username: "alice", NodeID: "60009", NodeType: "NVIDIA A800", GPUSeconds: 36000, Cost: 100},
			{Username: "alice", NodeID: "60010", NodeType: "NVIDIA A800", GPUSeconds: 7200, Cost: 40},
			{Username: "alice", NodeID: "60012", NodeType: "RTX 4090", GPUSeconds: 72000, Cost: 20},
			{Username: "bob", NodeID: "60002", NodeType: "", GPUSeconds: 0, Cost: 12.34567},
			{Username: "local_x", NodeID: "60005", NodeType: "RTX 3090", GPUSeconds: 3600, Cost: 5},
			{Username: "admin", NodeID: "60011", NodeType: "RTX 4090", GPUSeconds: 3600, Cost: 99},
		},
		Grants:    map[string]float64{"bob": 500, "dora": 100, "admin": 1000},
		Balances:  map[string]billingBalanceRow{"alice": {General: 900, Carryover: 300.5, Topup: 0}, "bob": {General: -50.25, Carryover: 0, Topup: 20}},
		Exclusive: map[string]float64{"alice": 150},
		Config:    MonthlyPointsConfig{DoctorPoints: 200, MasterPoints: 100, OtherPoints: 50},
		Special:   map[string]float64{"carol": 300},
	}
}

func findBillingRow(t *testing.T, rows []MonthlyBillingRow, username string) MonthlyBillingRow {
	t.Helper()
	for _, r := range rows {
		if r.Username == username {
			return r
		}
	}
	t.Fatalf("row %s missing", username)
	return MonthlyBillingRow{}
}

func TestMonthlyGrantFor(t *testing.T) {
	cfg := MonthlyPointsConfig{DoctorPoints: 200, MasterPoints: 100, OtherPoints: 50}
	special := map[string]float64{"carol": 300, "pu1": 999}
	cases := []struct {
		acc  billingAccountRow
		want float64
	}{
		{billingAccountRow{Username: "a", StudentID: "24b901", Role: "user"}, 200},
		{billingAccountRow{Username: "b", StudentID: "24S901", Role: "user"}, 100},
		{billingAccountRow{Username: "c", StudentID: "T01", Role: "user"}, 50},
		{billingAccountRow{Username: "carol", StudentID: "24B", Role: "user"}, 300},
		{billingAccountRow{Username: "pu1", StudentID: "24B", Role: "power_user"}, 0},
		{billingAccountRow{Username: "x", StudentID: "24B", Role: ""}, 0},
	}
	for _, tc := range cases {
		if got := monthlyGrantFor(tc.acc, cfg, special); got != tc.want {
			t.Errorf("%+v: got %v want %v", tc.acc, got, tc.want)
		}
	}
}

func TestParseBillingMonth(t *testing.T) {
	from, to, key, err := parseBillingMonth("", billingTestNow)
	if err != nil || key != "2026-12" || from.Format(time.RFC3339) != "2026-12-01T00:00:00+08:00" || to.Format(time.RFC3339) != "2027-01-01T00:00:00+08:00" {
		t.Fatalf("default month: %v %v %q %v", from, to, key, err)
	}
	// UTC 时间也按北京时间归月：12-31 17:00 UTC 是 1 月 1 日凌晨。
	if _, _, key, _ := parseBillingMonth("", time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC)); key != "2027-01" {
		t.Fatalf("Beijing month boundary: %s", key)
	}
	if from, to, key, err := parseBillingMonth("2026-02", billingTestNow); err != nil || key != "2026-02" || to.Sub(from) != 28*24*time.Hour {
		t.Fatalf("february: %v %v %v %v", from, to, key, err)
	}
	for _, bad := range []string{"2027-01", "2026-13", "26-12", "2026/12", "1999-12", "abc"} {
		if _, _, _, err := parseBillingMonth(bad, billingTestNow); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestBuildMonthlyBillingReport(t *testing.T) {
	from, to, key, _ := parseBillingMonth("2026-12", billingTestNow)
	report := buildMonthlyBillingReport(billingFixture(), key, from, to)
	if report.Month != "2026-12" || report.From != "2026-12-01" || report.To != "2026-12-31" {
		t.Fatalf("range: %+v", report)
	}
	names := make([]string, 0, len(report.Rows))
	for _, r := range report.Rows {
		names = append(names, r.Username)
	}
	// 按已用积分降序；管理员不出现；无平台账号但有用量（local_x）或追加发放（dora）的计费名单独成行。
	if strings.Join(names, ",") != "alice,bob,local_x,carol,dora,pu1" {
		t.Fatalf("rows: %v", names)
	}
	alice := findBillingRow(t, report.Rows, "alice")
	if alice.GPUHours != 32 || alice.PointsSpent != 160 || alice.MonthlyGrant != 200 || alice.NodeCount != 3 {
		t.Fatalf("alice usage: %+v", alice)
	}
	if alice.TopNodeType != "NVIDIA A800" || alice.CurrentBalance != 1200.5 || alice.ExclusiveBalance != 150 || alice.SpentRatio == nil || *alice.SpentRatio != 0.8 {
		t.Fatalf("alice facts: %+v ratio=%v", alice, alice.SpentRatio)
	}
	bob := findBillingRow(t, report.Rows, "bob")
	if bob.PointsSpent != 12.3457 || bob.PointsGranted != 500 || bob.CurrentBalance != -30.25 || bob.TopNodeType != "60002" || bob.MonthlyGrant != 100 {
		t.Fatalf("bob: %+v", bob)
	}
	carol := findBillingRow(t, report.Rows, "carol")
	if carol.MonthlyGrant != 300 || carol.PointsSpent != 0 || carol.SpentRatio == nil || *carol.SpentRatio != 0 || carol.TopNodeType != "" {
		t.Fatalf("carol (special rule, no usage): %+v", carol)
	}
	pu1 := findBillingRow(t, report.Rows, "pu1")
	if pu1.MonthlyGrant != 0 || pu1.SpentRatio != nil || pu1.Role != "power_user" {
		t.Fatalf("power users have no monthly grant: %+v", pu1)
	}
	localX := findBillingRow(t, report.Rows, "local_x")
	if localX.Role != "" || localX.GPUHours != 1 || localX.TopNodeType != "RTX 3090" {
		t.Fatalf("unregistered billing name: %+v", localX)
	}
	if report.Totals.Users != 6 || report.Totals.ActiveUsers != 3 || report.Totals.GPUHours != 33 || report.Totals.PointsGranted != 600 {
		t.Fatalf("totals: %+v", report.Totals)
	}
	if math.Abs(report.Totals.PointsSpent-177.3457) > 1e-9 {
		t.Fatalf("total spent: %v", report.Totals.PointsSpent)
	}
}

func TestBuildMonthlyBillingReportTopNodeTypeTieBreak(t *testing.T) {
	data := monthlyBillingData{
		Usage: []billingUsageRow{
			{Username: "u", NodeID: "1", NodeType: "B-type", GPUSeconds: 100, Cost: 10},
			{Username: "u", NodeID: "2", NodeType: "A-type", GPUSeconds: 100, Cost: 10},
			{Username: "v", NodeID: "3", NodeType: "slow", GPUSeconds: 50, Cost: 10},
			{Username: "v", NodeID: "4", NodeType: "busy", GPUSeconds: 500, Cost: 10},
		},
	}
	report := buildMonthlyBillingReport(data, "2026-12", billingTestNow, billingTestNow.Add(time.Hour))
	if u := findBillingRow(t, report.Rows, "u"); u.TopNodeType != "A-type" {
		t.Fatalf("equal cost and time: alphabetical, got %q", u.TopNodeType)
	}
	if v := findBillingRow(t, report.Rows, "v"); v.TopNodeType != "busy" {
		t.Fatalf("equal cost: more GPU time wins, got %q", v.TopNodeType)
	}
}

func TestBudgetAlertRatioConfig(t *testing.T) {
	ratio := func(v float64) *float64 { return &v }
	if r, ok := (Config{}).budgetAlertRatio(); !ok || r != 0.8 {
		t.Fatalf("default: %v %v", r, ok)
	}
	if r, ok := (Config{BudgetAlertRatio: ratio(0.95)}).budgetAlertRatio(); !ok || r != 0.95 {
		t.Fatalf("custom: %v %v", r, ok)
	}
	for _, off := range []float64{0, -1} {
		if _, ok := (Config{BudgetAlertRatio: ratio(off)}).budgetAlertRatio(); ok {
			t.Fatalf("%v must disable the alert", off)
		}
	}
	for _, bad := range []float64{10.5, math.NaN(), math.Inf(1)} {
		c := Config{BudgetAlertRatio: ratio(bad)}
		if err := c.validateBillingGovernance(); err == nil {
			t.Fatalf("%v must fail validation", bad)
		}
	}
	for _, ok := range []float64{0, -1, 0.8, 1, 10} {
		c := Config{BudgetAlertRatio: ratio(ok)}
		if err := c.validateBillingGovernance(); err != nil {
			t.Fatalf("%v must pass validation: %v", ok, err)
		}
	}
}

func TestBudgetAlertCandidates(t *testing.T) {
	ratio := 0.8
	rows := []MonthlyBillingRow{
		{Username: "exact", MonthlyGrant: 1000, PointsSpent: 800},
		{Username: "below", MonthlyGrant: 1000, PointsSpent: 799.99},
		{Username: "over", MonthlyGrant: 100, PointsSpent: 500},
		{Username: "nogrant", MonthlyGrant: 0, PointsSpent: 500},
		{Username: "done", MonthlyGrant: 100, PointsSpent: 100},
	}
	got := budgetAlertCandidates(rows, ratio, map[string]bool{"done": true})
	if len(got) != 2 || got[0].Username != "exact" || got[1].Username != "over" {
		t.Fatalf("candidates: %+v", got)
	}
	if len(budgetAlertCandidates(rows, 0, nil)) != 0 {
		t.Fatal("ratio 0 disables alerts")
	}
}

func TestBudgetAlertEventDefinitionAndContent(t *testing.T) {
	def, ok := findNotificationEventDef(NotifyEventUserPointsBudgetAlert)
	if !ok || def.Category != "user" || def.DefaultPriority != NotifyPriorityNormal || def.Label == "" {
		t.Fatalf("event def: %+v", def)
	}
	if !canReceiveNotificationEvent("user", 0, NotifyEventUserPointsBudgetAlert) || !canReceiveNotificationEvent("power_user", 0, NotifyEventUserPointsBudgetAlert) {
		t.Fatal("users and power users can subscribe to their own budget alert")
	}
	if canReceiveNotificationEvent("admin", ^uint32(0), NotifyEventUserPointsBudgetAlert) {
		t.Fatal("user-category events are personal")
	}
	ev := budgetAlertEvent(MonthlyBillingRow{Username: "alice", PointsSpent: 160, MonthlyGrant: 200, CurrentBalance: 1200.5}, "2026-12", 0.8)
	if ev.TargetUsername != "alice" || ev.DedupeKey != "points_budget:alice:2026-12" || ev.LinkPath != "/user/balance" || ev.EventType != NotifyEventUserPointsBudgetAlert {
		t.Fatalf("event routing: %+v", ev)
	}
	if !strings.Contains(ev.Title, "160.00") || !strings.Contains(ev.Title, "80%") || !strings.Contains(ev.Body, "200.00") || !strings.Contains(ev.Body, "1200.50") {
		t.Fatalf("event text: %q / %q", ev.Title, ev.Body)
	}
}

func newBillingTestServer(t *testing.T, cfg Config, backend *fakeBillingBackend) (*Server, *[]AdminNotificationEvent) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if cfg.AdminToken == "" {
		cfg.AdminToken = "admin-token"
	}
	s := NewServer(cfg, nil)
	s.billingStore = backend
	s.billingClock = func() time.Time { return billingTestNow }
	sent := &[]AdminNotificationEvent{}
	s.budgetAlertNotify = func(ev AdminNotificationEvent) (int, error) {
		*sent = append(*sent, ev)
		return 1, nil
	}
	return s, sent
}

func TestCheckPointsBudgetAlerts(t *testing.T) {
	backend := &fakeBillingBackend{
		data:       billingFixture(),
		subscribed: map[string]bool{"alice": true, "bob": true},
	}
	backend.data.Usage = append(backend.data.Usage, billingUsageRow{Username: "carol", NodeID: "60002", Cost: 299}) // 299/300 ≥ 80%
	s, sent := newBillingTestServer(t, Config{}, backend)

	n, err := s.checkPointsBudgetAlerts(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("first run: n=%d err=%v", n, err)
	}
	// alice 达到 80% 且已订阅；carol 达到但没有订阅通道（不记录，订阅后下一轮仍会提醒）；bob 未达到。
	if len(*sent) != 1 || (*sent)[0].TargetUsername != "alice" || len(backend.records) != 1 {
		t.Fatalf("sent=%+v records=%+v", *sent, backend.records)
	}
	rec := backend.records[0]
	if rec.Username != "alice" || rec.MonthKey != "2026-12" || rec.MonthlyGrant != 200 || rec.PointsSpent != 160 || rec.Ratio != 0.8 || rec.ChannelsEnqueued != 1 {
		t.Fatalf("record: %+v", rec)
	}
	from, to := backend.loads[0][0], backend.loads[0][1]
	if from.Format(time.RFC3339) != "2026-12-01T00:00:00+08:00" || to.Format(time.RFC3339) != "2027-01-01T00:00:00+08:00" {
		t.Fatalf("checks the current Beijing month: %v %v", from, to)
	}

	if n, err := s.checkPointsBudgetAlerts(context.Background()); err != nil || n != 0 || len(*sent) != 1 {
		t.Fatalf("second run must not repeat: n=%d err=%v sent=%d", n, err, len(*sent))
	}

	backend.subscribed["carol"] = true
	if n, _ := s.checkPointsBudgetAlerts(context.Background()); n != 1 || (*sent)[len(*sent)-1].TargetUsername != "carol" {
		t.Fatalf("carol after subscribing: n=%d sent=%+v", n, *sent)
	}
}

func TestCheckPointsBudgetAlertsSkipsStandbyDisabledAndErrors(t *testing.T) {
	backend := &fakeBillingBackend{data: billingFixture(), subscribed: map[string]bool{"alice": true}}
	standby, sent := newBillingTestServer(t, Config{HAEnabled: true, HARole: "standby"}, backend)
	if n, err := standby.checkPointsBudgetAlerts(context.Background()); n != 0 || err != nil || len(*sent) != 0 || len(backend.loads) != 0 {
		t.Fatalf("standby must not check or send: n=%d err=%v sent=%v loads=%d", n, err, *sent, len(backend.loads))
	}
	off := -1.0
	disabled, sent := newBillingTestServer(t, Config{BudgetAlertRatio: &off}, backend)
	if n, _ := disabled.checkPointsBudgetAlerts(context.Background()); n != 0 || len(*sent) != 0 {
		t.Fatal("disabled ratio must not send")
	}

	failing := &fakeBillingBackend{data: billingFixture(), subscribed: map[string]bool{"alice": true}, recordErr: errors.New("db down")}
	s, sent := newBillingTestServer(t, Config{}, failing)
	if n, err := s.checkPointsBudgetAlerts(context.Background()); err != nil || n != 0 || len(*sent) != 1 {
		t.Fatalf("record failure: n=%d err=%v sent=%d", n, err, len(*sent))
	}
	// 记录失败时下一轮会再次入队（依赖去重键不重复投递），直到记录写入成功。
	failing.recordErr = nil
	if n, _ := s.checkPointsBudgetAlerts(context.Background()); n != 1 || len(*sent) != 2 || (*sent)[1].DedupeKey != (*sent)[0].DedupeKey {
		t.Fatalf("retry after record failure: n=%d sent=%+v", n, *sent)
	}

	subFail := &fakeBillingBackend{data: billingFixture(), subErr: map[string]error{"alice": errors.New("boom")}}
	s, sent = newBillingTestServer(t, Config{}, subFail)
	if n, err := s.checkPointsBudgetAlerts(context.Background()); err != nil || n != 0 || len(*sent) != 0 {
		t.Fatalf("subscription lookup failure must skip the user: n=%d err=%v", n, err)
	}
	notifyFail := &fakeBillingBackend{data: billingFixture(), subscribed: map[string]bool{"alice": true}}
	s, _ = newBillingTestServer(t, Config{}, notifyFail)
	s.budgetAlertNotify = func(AdminNotificationEvent) (int, error) { return 0, errors.New("queue down") }
	if n, _ := s.checkPointsBudgetAlerts(context.Background()); n != 0 || notifyFail.recordCalls != 0 {
		t.Fatal("an alert that was not queued must not be recorded")
	}
	loadFail := &fakeBillingBackend{loadErr: errors.New("db down")}
	s, _ = newBillingTestServer(t, Config{}, loadFail)
	if _, err := s.checkPointsBudgetAlerts(context.Background()); err == nil {
		t.Fatal("load errors must surface")
	}
}

func TestHandleAdminBillingMonthlyReport(t *testing.T) {
	backend := &fakeBillingBackend{data: billingFixture()}
	s, _ := newBillingTestServer(t, Config{}, backend)
	rec := &auditRecorder{}
	s.auditSink = rec.record
	router := s.RouterWeb()
	auth := map[string]string{"Authorization": "Bearer admin-token"}

	w := doAuditRequest(t, router, http.MethodGet, "/api/admin/billing/monthly-report", "", auth)
	if w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Month            string               `json:"month"`
		From             string               `json:"from"`
		To               string               `json:"to"`
		Rows             []MonthlyBillingRow  `json:"rows"`
		Totals           monthlyBillingTotals `json:"totals"`
		BudgetAlertRatio *float64             `json:"budget_alert_ratio"`
		GeneratedAt      string               `json:"generated_at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Month != "2026-12" || len(resp.Rows) != 6 || resp.BudgetAlertRatio == nil || *resp.BudgetAlertRatio != 0.8 || resp.GeneratedAt == "" {
		t.Fatalf("json: %+v", resp)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("viewing the report is not audited: %+v", rec.all())
	}

	w = doAuditRequest(t, router, http.MethodGet, "/api/admin/billing/monthly-report?month=2026-11&format=csv", "", auth)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Disposition"), "billing_2026-11.csv") {
		t.Fatalf("csv: %d %v", w.Code, w.Header())
	}
	if got := backend.loads[len(backend.loads)-1][0].Format("2006-01-02"); got != "2026-11-01" {
		t.Fatalf("csv month: %s", got)
	}
	raw := w.Body.Bytes()
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("csv must start with a UTF-8 BOM")
	}
	records, err := csv.NewReader(bytes.NewReader(raw[3:])).ReadAll()
	if err != nil || len(records) != 7 {
		t.Fatalf("csv rows: %d %v", len(records), err)
	}
	header := strings.Join(records[0], ",")
	if header != "month,username,real_name,student_id,role,gpu_hours,points_spent,monthly_grant,points_granted,spent_ratio,current_balance,exclusive_balance,top_node_type,node_count" {
		t.Fatalf("header: %s", header)
	}
	var carol, bob []string
	for _, r := range records[1:] {
		switch r[1] {
		case "carol":
			carol = r
		case "bob":
			bob = r
		}
	}
	if carol[2] != "'=Carol" || bob[10] != "-30.25" || bob[6] != "12.3457" || bob[5] != "0.00" {
		t.Fatalf("csv cells: carol=%q bob=%q", carol, bob)
	}
	e := rec.only(t)
	if e.Action != "billing.monthly_report_export_csv" || e.TargetID != "2026-11" || e.Actor != "admin_token" {
		t.Fatalf("csv export must be audited: %+v", e)
	}

	for _, q := range []string{"month=2027-01", "month=12-2026"} {
		if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/billing/monthly-report?"+q, "", auth); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", q, w.Code)
		}
	}
	roleRouter := auditRoleRouter(s, s.registerBillingReportRoutes)
	if w := doAuditRequest(t, roleRouter, http.MethodGet, "/api/admin/billing/monthly-report", "", map[string]string{"X-Test-Role": "power_user"}); w.Code != http.StatusForbidden {
		t.Fatalf("power user: %d", w.Code)
	}
	backend.loadErr = errors.New("db down")
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/billing/monthly-report", "", auth); w.Code != http.StatusInternalServerError {
		t.Fatalf("backend error: %d", w.Code)
	}
	off := 0.0
	disabled, _ := newBillingTestServer(t, Config{BudgetAlertRatio: &off}, &fakeBillingBackend{data: billingFixture()})
	w = doAuditRequest(t, disabled.RouterWeb(), http.MethodGet, "/api/admin/billing/monthly-report", "", auth)
	if !strings.Contains(w.Body.String(), `"budget_alert_ratio":null`) {
		t.Fatalf("disabled ratio must be null: %s", w.Body.String())
	}
	noStore := NewServer(Config{AdminToken: "admin-token"}, nil)
	if w := doAuditRequest(t, noStore.RouterWeb(), http.MethodGet, "/api/admin/billing/monthly-report", "", auth); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no database: %d", w.Code)
	}
}
