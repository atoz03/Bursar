package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 第二期治理（审计日志 / SSH 拦截灰度预览 / 月度账单）的数据库集成测试。
// 需要 GPUOPS_TEST_DATABASE_URL（库名以 _test 结尾），否则跳过；只写入带随机后缀的数据，结束时清理。

func TestIntegrationMigration0097IsIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0097_audit_and_billing_governance.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := store.db.Exec(string(raw)); err != nil {
			t.Fatalf("re-running 0097 (pass %d) failed: %v", i+1, err)
		}
	}
	var n int
	if err := store.db.QueryRow(`
SELECT COUNT(*) FROM pg_indexes
WHERE tablename = 'admin_audit_logs'
  AND indexname IN ('idx_admin_audit_logs_created', 'idx_admin_audit_logs_actor_created', 'idx_admin_audit_logs_action_created')`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("audit indexes: n=%d err=%v", n, err)
	}
}

func TestIntegrationAdminAuditLogStoreAndFilters(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff)
	actor := "it-audit-" + suffix
	t.Cleanup(func() {
		_, _ = store.db.Exec(`DELETE FROM admin_audit_logs WHERE actor LIKE $1`, "it-audit-"+suffix+"%")
	})

	base := time.Date(2026, 12, 18, 9, 0, 0, 0, beijingLocation)
	s := NewServer(Config{}, store)
	entries := []AdminAuditEntry{
		{CreatedAt: base, Actor: actor, ActorRole: "admin", Action: "points.adjust", TargetType: "user", TargetID: "alice_" + suffix,
			Summary: "delta=100 reason=50%_off", Before: map[string]any{"usable_balance": 1}, After: map[string]any{"usable_balance": 101, "password": "x"}},
		{CreatedAt: base.Add(time.Hour), Actor: actor, ActorRole: "admin", Action: "points.batch_grant", TargetType: "points", Status: auditStatusError, ErrorMessage: "db down"},
		{CreatedAt: base.Add(2 * time.Hour), Actor: actor + "-pu", ActorRole: "power_user", Action: "node.ssh_guard_set", TargetType: "node", TargetID: "60009", Status: auditStatusDenied, ErrorMessage: "forbidden"},
	}
	for _, e := range entries {
		if err := store.InsertAdminAuditLog(ctx, s.prepareAdminAuditEntry(nil, e)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	// q 同时匹配 target_id 与 actor：三条记录的 actor 都带后缀。
	all, total, err := store.ListAdminAuditLogs(ctx, adminAuditFilter{Query: suffix, Limit: 10})
	if err != nil || total != 3 || len(all) != 3 {
		t.Fatalf("q filter: total=%d len=%d err=%v", total, len(all), err)
	}
	if all[0].CreatedAt.Before(all[len(all)-1].CreatedAt) {
		t.Fatal("logs must be newest first")
	}
	byActor, total, err := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor, Limit: 10})
	if err != nil || total != 2 || len(byActor) != 2 {
		t.Fatalf("actor filter: total=%d err=%v", total, err)
	}
	first := byActor[1]
	if first.Action != "points.adjust" || first.Status != auditStatusOK || first.CreatedAt.Location().String() != beijingLocation.String() || !first.CreatedAt.Equal(base) {
		t.Fatalf("round trip: %+v", first)
	}
	var after map[string]any
	if err := json.Unmarshal(first.After.(json.RawMessage), &after); err != nil || after["password"] != auditRedacted || after["usable_balance"] != float64(101) {
		t.Fatalf("after_json: %v %v", after, err)
	}

	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor, Action: "points", Limit: 10}); total != 2 || len(rows) != 2 {
		t.Fatalf("action prefix: total=%d", total)
	}
	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor, Action: "points.adjust", Limit: 10}); total != 1 || rows[0].Action != "points.adjust" {
		t.Fatalf("exact action: total=%d", total)
	}
	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Query: "50%_off", Actor: actor, Limit: 10}); total != 1 || rows[0].TargetID != "alice_"+suffix {
		t.Fatalf("q with LIKE metacharacters: total=%d", total)
	}
	if _, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Query: "50%x", Actor: actor, Limit: 10}); total != 0 {
		t.Fatalf("%% must be literal: total=%d", total)
	}
	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor + "-pu", Status: auditStatusDenied, Limit: 10}); total != 1 || rows[0].ErrorMessage != "forbidden" {
		t.Fatalf("status filter: total=%d", total)
	}
	from, to := base.Add(30*time.Minute), base.Add(90*time.Minute)
	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor, From: &from, To: &to, Limit: 10}); total != 1 || rows[0].Action != "points.batch_grant" {
		t.Fatalf("time range: total=%d", total)
	}
	if rows, total, _ := store.ListAdminAuditLogs(ctx, adminAuditFilter{Actor: actor, Limit: 1, Offset: 1}); total != 2 || len(rows) != 1 || rows[0].Action != "points.adjust" {
		t.Fatalf("limit/offset: total=%d rows=%+v", total, rows)
	}
	actors, err := store.ListAdminAuditActors(ctx)
	if err != nil || !strings.Contains(strings.Join(actors, ","), actor) {
		t.Fatalf("actors: %v %v", actors, err)
	}
}

func TestIntegrationAdminAuditEndToEndThroughRouter(t *testing.T) {
	store := openIntegrationStore(t)
	suffix := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff)
	nodeID := "it-audit-node-" + suffix
	t.Cleanup(func() { _, _ = store.db.Exec(`DELETE FROM admin_audit_logs WHERE target_id = $1`, nodeID) })
	s := NewServer(Config{AdminToken: "integration-admin-token"}, store)
	router := s.RouterWeb()

	req := httptest.NewRequest(http.MethodPost, "/api/admin/cluster/doctor/"+nodeID+"/gpu-baseline", nil)
	req.Header.Set("Authorization", "Bearer integration-admin-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown node: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	var rows []AdminAuditEntry
	for time.Now().Before(deadline) {
		got, _, err := store.ListAdminAuditLogs(context.Background(), adminAuditFilter{Query: nodeID, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) > 0 {
			rows = got
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(rows) != 1 || rows[0].Action != "node.gpu_baseline_reset" || rows[0].Status != auditStatusError || rows[0].Actor != "admin_token" || rows[0].TargetID != nodeID {
		t.Fatalf("async audit row: %+v", rows)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/admin/audit-logs?q="+nodeID+"&status=error", nil)
	req.Header.Set("Authorization", "Bearer integration-admin-token")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":1`) || !strings.Contains(w.Body.String(), "node.gpu_baseline_reset") {
		t.Fatalf("list endpoint: %d %s", w.Code, w.Body.String())
	}
}

func TestIntegrationSSHGuardDryRunFromRealReport(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	nodeID := "it-guard-" + e.suffix
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.store.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	userX, userBob, userAlice, billingAlice := "itx"+e.suffix, "itbob"+e.suffix, "italice"+e.suffix, "italicep"+e.suffix
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM usage_records WHERE node_id=$1`,
			`DELETE FROM usage_daily_summaries WHERE node_id=$1`,
			`DELETE FROM node_runtime_snapshots WHERE node_id=$1`,
			`DELETE FROM node_local_users WHERE node_id=$1`,
			`DELETE FROM node_policies WHERE node_id=$1`,
			`DELETE FROM ssh_whitelist WHERE node_id=$1`,
			`DELETE FROM user_node_accounts WHERE node_id=$1`,
			`DELETE FROM node_monitor_status WHERE node_id=$1`,
			`DELETE FROM metric_reports WHERE node_id=$1`,
			`DELETE FROM nodes WHERE node_id=$1`,
		} {
			_, _ = e.store.db.Exec(q, nodeID)
		}
		for _, u := range []string{userX, userBob, userAlice, billingAlice} {
			_, _ = e.store.db.Exec(`DELETE FROM users WHERE username=$1`, u)
		}
	})

	now := time.Now()
	report := e.report(nodeID, "itg-r1-"+e.suffix, "itg-sess", now,
		UserProcess{Username: userX, PID: 101, CPUPercent: 90, MemoryMB: 1024, GPUUsage: []GPUUsage{{GPUID: 0, GPUModel: "NVIDIA A800", MemoryMB: 4000}}, Command: "python train.py"},
		UserProcess{Username: userX, PID: 102, CPUPercent: 50, MemoryMB: 512, Command: "python prep.py"},
	)
	report.SSHUsers = []string{userX, "root"}
	lastLogin := now.Add(-48 * time.Hour)
	report.LocalUsers = append(report.LocalUsers,
		NodeLocalUser{LocalUsername: userBob, LastLoginAt: &lastLogin},
		NodeLocalUser{LocalUsername: userAlice, LastLoginAt: &lastLogin},
	)
	if code, body := e.post(report); code != http.StatusOK {
		t.Fatalf("POST metrics: %d %s", code, body)
	}
	exec(`INSERT INTO node_policies(node_id, ssh_guard_enabled, updated_by) VALUES ($1, TRUE, 'it')`, nodeID)
	exec(`INSERT INTO user_node_accounts(node_id, local_username, billing_username) VALUES ($1, $2, $3)`, nodeID, userAlice, billingAlice)
	exec(`INSERT INTO ssh_whitelist(node_id, local_username, created_by) VALUES ($1, 'it-wl', 'it')`, nodeID)

	since := inBeijing(now).AddDate(0, 0, -30)
	data, err := e.store.LoadSSHGuardDryRunData(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	res := buildSSHGuardDryRun(data, inBeijing(now), 30, nil, nil)
	node := findDryRunNode(t, res, nodeID)
	if !node.Online || !node.SSHGuardEnabled || node.AllowlistCount != 2 || node.WouldImpactNow != 1 || node.WouldRefuseNextLogin != 2 {
		t.Fatalf("node facts: %+v", node)
	}
	x, ok := findDryRunUser(res.WouldImpactNow, nodeID, userX)
	if !ok || !x.SSHSessionNow || x.GPUProcessesNow != 1 || x.ProcessesNow != 2 || x.Reason != sshGuardReasonNotInAllowlist {
		t.Fatalf("live user from the report: %+v (all=%+v)", x, res.WouldImpactNow)
	}
	bob, ok := findDryRunUser(res.WouldRefuseNextLogin, nodeID, userBob)
	if !ok || bob.ActiveNow || bob.LastLoginAt == nil {
		t.Fatalf("recent login: %+v", bob)
	}
	if _, ok := findDryRunUser(res.WouldRefuseNextLogin, nodeID, userAlice); ok {
		t.Fatal("mapped accounts stay allowed")
	}

	// 只读事务：灰度预览不改动任何表。
	var guardRows int
	if err := e.store.db.QueryRow(`SELECT COUNT(*) FROM node_policies WHERE node_id=$1 AND ssh_guard_enabled`, nodeID).Scan(&guardRows); err != nil || guardRows != 1 {
		t.Fatalf("policy rows: %d %v", guardRows, err)
	}
}

func TestIntegrationMonthlyBillingAndBudgetAlertStore(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff)
	alice, bob, local := "itbill_a"+suffix, "itbill_b"+suffix, "itbill_l"+suffix
	nodeA, nodeB := "itbill-n1-"+suffix, "itbill-n2-"+suffix
	month := "2001-03"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, u := range []string{alice, bob, local} {
			for _, q := range []string{
				`DELETE FROM usage_daily_summaries WHERE username=$1`,
				`DELETE FROM recharge_records WHERE username=$1`,
				`DELETE FROM user_node_exclusive_points WHERE username=$1`,
				`DELETE FROM special_monthly_points_rules WHERE username=$1`,
				`DELETE FROM user_points_budget_alerts WHERE username=$1`,
				`DELETE FROM admin_notification_channels WHERE owner_username=$1`,
				`DELETE FROM users WHERE username=$1`,
				`DELETE FROM user_accounts WHERE username=$1`,
			} {
				_, _ = store.db.Exec(q, u)
			}
		}
		_, _ = store.db.Exec(`DELETE FROM nodes WHERE node_id IN ($1, $2)`, nodeA, nodeB)
	})

	for _, u := range []struct{ name, sid string }{{alice, "01B001"}, {bob, "01S002"}} {
		exec(`INSERT INTO user_accounts(username, email, password_hash, real_name, student_id, advisor, expected_graduation_year, phone)
		      VALUES ($1, $2, 'x', $3, $4, '导师', 2030, '13800000000')`, u.name, u.name+"@example.com", "姓名"+u.name, u.sid)
	}
	exec(`INSERT INTO users(username, balance, carryover_balance, topup_balance) VALUES ($1, 100.5, 20, 5), ($2, -30.25, 0, 0)`, alice, bob)
	exec(`INSERT INTO nodes(node_id, last_seen_at, last_report_id, last_report_ts, interval_seconds, gpu_model) VALUES
	      ($1, NOW(), 'r1', NOW(), 60, 'NVIDIA A800'), ($2, NOW(), 'r2', NOW(), 60, 'RTX 4090')`, nodeA, nodeB)
	exec(`INSERT INTO usage_daily_summaries(usage_date, node_id, username, usage_records, gpu_process_records, gpu_active_seconds, total_cost, gpu_cost, last_usage_at) VALUES
	      ('2001-03-02', $1, $3, 10, 10, 7200, 300.5, 300.5, '2001-03-02 10:00:00'),
	      ('2001-03-20', $2, $3, 10, 10, 3600, 100, 100, '2001-03-20 10:00:00'),
	      ('2001-04-01', $1, $3, 10, 10, 3600, 999, 999, '2001-04-01 10:00:00'),
	      ('2001-03-05', $2, $4, 1, 1, 1800, 7.25, 7.25, '2001-03-05 10:00:00')`, nodeA, nodeB, alice, local)
	exec(`INSERT INTO recharge_records(username, amount, method, points_scope, created_at) VALUES
	      ($1, 200, 'points_adjust_plus', 'general', '2001-03-10 12:00:00'),
	      ($1, 200, 'monthly_reset', 'general', '2001-03-01 00:00:10'),
	      ($1, -50, 'points_adjust_minus', 'general', '2001-03-11 12:00:00'),
	      ($1, 80, 'points_adjust_plus', 'general', '2001-04-01 00:00:00'),
	      ($2, 30, 'points_batch_topup_plus', 'topup', '2001-03-31 23:59:59')`, alice, bob)
	exec(`INSERT INTO user_node_exclusive_points(username, node_id, balance) VALUES ($1, $2, 40), ($1, $3, 2)`, alice, nodeA, nodeB)
	exec(`INSERT INTO special_monthly_points_rules(username, monthly_points, enabled) VALUES ($1, 3000, TRUE)`, bob)

	from, to, key, err := parseBillingMonth(month, time.Now())
	if err != nil || key != month {
		t.Fatal(err)
	}
	data, err := store.LoadMonthlyBillingData(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	report := buildMonthlyBillingReport(data, key, from, to)
	a := findBillingRow(t, report.Rows, alice)
	if a.GPUHours != 3 || a.PointsSpent != 400.5 || a.PointsGranted != 200 || a.CurrentBalance != 125.5 || a.ExclusiveBalance != 42 || a.TopNodeType != "NVIDIA A800" || a.NodeCount != 2 {
		t.Fatalf("alice: %+v", a)
	}
	if a.MonthlyGrant != data.Config.DoctorPoints || a.RealName != "姓名"+alice {
		t.Fatalf("alice grant/name: %+v cfg=%+v", a, data.Config)
	}
	b := findBillingRow(t, report.Rows, bob)
	if b.MonthlyGrant != 3000 || b.PointsGranted != 30 || b.CurrentBalance != -30.25 || b.PointsSpent != 0 {
		t.Fatalf("bob: %+v", b)
	}
	l := findBillingRow(t, report.Rows, local)
	if l.Role != "" || l.PointsSpent != 7.25 || l.GPUHours != 0.5 || l.TopNodeType != "RTX 4090" {
		t.Fatalf("unregistered billing name: %+v", l)
	}

	if ok, err := store.HasBudgetAlertSubscription(ctx, alice); err != nil || ok {
		t.Fatalf("no channel yet: %v %v", ok, err)
	}
	exec(`INSERT INTO admin_notification_channels(name, channel_type, scope, owner_role, owner_username, enabled, subscribed_events, config_json)
	      VALUES ('it', 'webhook', 'personal', 'user', $1, TRUE, ARRAY[$2]::text[], '{}'::jsonb)`, alice, NotifyEventUserPointsBudgetAlert)
	if ok, err := store.HasBudgetAlertSubscription(ctx, alice); err != nil || !ok {
		t.Fatalf("subscribed channel: %v %v", ok, err)
	}
	rec := budgetAlertRecord{Username: alice, MonthKey: month, MonthlyGrant: 200, PointsSpent: 160, Ratio: 0.8, ChannelsEnqueued: 1}
	if inserted, err := store.RecordBudgetAlert(ctx, rec); err != nil || !inserted {
		t.Fatalf("first record: %v %v", inserted, err)
	}
	if inserted, err := store.RecordBudgetAlert(ctx, rec); err != nil || inserted {
		t.Fatalf("second record must be a no-op: %v %v", inserted, err)
	}
	alerted, err := store.ListBudgetAlertUsers(ctx, month)
	if err != nil || !alerted[alice] || alerted[bob] {
		t.Fatalf("alerted: %v %v", alerted, err)
	}
}
