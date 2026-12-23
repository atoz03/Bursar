package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// 节假日活动的数据库集成测试：真实 PostgreSQL 上的折扣计费、并发保存与总结、自动审批入账与通知。
// 活动与总开关对全库生效，用例结束时必须删除自己创建的活动，否则会影响其他计费用例。需要 GPUOPS_TEST_DATABASE_URL。

type holidayIntegration struct {
	*wsIntegration
}

func newHolidayIntegration(t *testing.T) *holidayIntegration {
	t.Helper()
	h := &holidayIntegration{wsIntegration: newWSIntegration(t)}
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM holiday_campaigns WHERE name LIKE '%' || $1`,
			`DELETE FROM admin_notification_channels WHERE name LIKE '%' || $1`,
		} {
			if _, err := h.store.db.Exec(q, h.suffix); err != nil {
				t.Errorf("%s：%v", q, err)
			}
		}
		if _, err := h.store.db.Exec(`DELETE FROM app_settings WHERE key=$1`, appSettingHolidayModeEnabled); err != nil {
			t.Error(err)
		}
	})
	return h
}

// save 按正式规则保存活动；now 决定“结束时间必须晚于当前时间”等校验，便于构造已经结束的活动。
func (h *holidayIntegration) save(id int64, now time.Time, change func(req *holidayCampaignReq)) (HolidayCampaign, error) {
	name := "集成测试" + h.suffix
	req := holidayCampaignReq{}
	if id == 0 {
		req.Name = &name
	}
	change(&req)
	return h.store.SaveHolidayCampaign(context.Background(), id, func(cur *HolidayCampaign, all []HolidayCampaign) error {
		return changeHolidayCampaign(cur, all, req, "it-admin", now)
	})
}

func (h *holidayIntegration) mustSave(id int64, now time.Time, change func(req *holidayCampaignReq)) HolidayCampaign {
	h.t.Helper()
	c, err := h.save(id, now, change)
	if err != nil {
		h.t.Fatalf("保存活动失败：%v", err)
	}
	return c
}

func holidayReqWindow(req *holidayCampaignReq, from time.Time, to time.Time) {
	start, end := from.Format(time.RFC3339), to.Format(time.RFC3339)
	req.StartAt, req.EndAt = &start, &end
}

// adminChannel 新建一个订阅指定事件的管理员全局通道，返回按事件统计投递数的函数。
func (h *holidayIntegration) adminChannel(events ...string) func(event string) int {
	h.t.Helper()
	var id int64
	if err := h.store.db.QueryRow(`
INSERT INTO admin_notification_channels(name, channel_type, scope, owner_role, owner_username, subscribed_events)
VALUES ($1, 'webhook', 'global', 'admin', 'admin', string_to_array($2, ',')) RETURNING channel_id`,
		"holiday"+h.suffix, strings.Join(events, ",")).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	return func(event string) int {
		return h.count(`SELECT COUNT(*) FROM admin_notification_deliveries WHERE channel_id=$1 AND event_type=$2`, id, event)
	}
}

func TestIntegrationHolidayDiscountFollowsReportTime(t *testing.T) {
	h := newHolidayIntegration(t)
	ctx := context.Background()
	node, user := "it-hol-"+h.suffix, "ithol"+h.suffix
	base := time.Now().Truncate(time.Second)
	start, end := base.Add(-3*time.Hour), base.Add(-time.Hour)
	billed := func() float64 {
		t.Helper()
		total, err := h.store.SumBilledCost(ctx, start, end)
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	billedBefore := billed()
	c := h.mustSave(0, start, func(req *holidayCampaignReq) { holidayReqWindow(req, start, end) })

	// 1 块 GPU（0.1/分钟）加 2 个 CPU 核（0.01/核/分钟）：原价 0.12，半价 0.06。
	// 只折 GPU 会得到 0.07，只折 CPU 会得到 0.11。
	if err := h.store.UpsertNodePricePolicy(ctx, node, floatPtr(0.1), floatPtr(0.01), nil, "it"); err != nil {
		t.Fatal(err)
	}
	proc := UserProcess{Username: user, PID: 7, CPUPercent: 200, MemoryMB: 64, Command: "python train.py", GPUUsage: []GPUUsage{{GPUID: 0, GPUModel: "it-gpu-" + h.suffix, MemoryMB: 1024}}}
	spent := 0.0
	seq := 0
	report := func(what string, ts time.Time, want float64) {
		t.Helper()
		seq++
		if code, body := h.post(h.report(node, fmt.Sprintf("hol-%d-%s", seq, h.suffix), "sess-hol", ts, proc)); code != http.StatusOK {
			t.Fatalf("%s：POST /api/metrics = %d %s", what, code, body)
		}
		var got float64
		if err := h.store.db.QueryRow(`SELECT cost FROM usage_records WHERE node_id=$1 AND timestamp=$2`, node, inBeijing(ts)).Scan(&got); err != nil {
			t.Fatalf("%s：%v", what, err)
		}
		if got != want {
			t.Fatalf("%s：计费 %.4f，期望 %.4f", what, got, want)
		}
		spent += want
	}
	report("开始前 1 秒", start.Add(-time.Second), 0.12)
	report("开始时刻", start, 0.06)
	report("活动中的延迟上报", base.Add(-2*time.Hour), 0.06)
	report("结束前 1 秒", end.Add(-time.Second), 0.06)
	report("结束时刻", end, 0.12)
	report("活动结束后的实时上报", base, 0.12)
	if got := round4(billed() - billedBefore); got != 0.18 {
		t.Fatalf("[start, end) 计费合计 %.4f，期望 0.18", got)
	}

	if err := h.store.SetHolidayModeEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	report("总开关关闭", start.Add(10*time.Minute), 0.12)
	if err := h.store.SetHolidayModeEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	h.mustSave(c.ID, base, func(req *holidayCampaignReq) { req.DiscountEnabled = boolPtr(false) })
	report("活动未开折扣", start.Add(20*time.Minute), 0.12)
	h.mustSave(c.ID, base, func(req *holidayCampaignReq) { req.DiscountEnabled, req.DiscountRate = boolPtr(true), floatPtr(0) })
	report("免费", start.Add(30*time.Minute), 0)
	h.mustSave(c.ID, base, func(req *holidayCampaignReq) { req.Enabled = boolPtr(false) })
	report("活动已停用", start.Add(40*time.Minute), 0.12)

	// 扣费、按日汇总与用量记录一致，月度账单取的就是按日汇总。
	if got := 100 - h.balance(user); math.Abs(got-spent) > 1e-9 {
		t.Fatalf("余额扣减 %.4f，期望 %.4f", got, spent)
	}
	var daily float64
	if err := h.store.db.QueryRow(`SELECT SUM(total_cost) FROM usage_daily_summaries WHERE node_id=$1`, node).Scan(&daily); err != nil || math.Abs(daily-spent) > 1e-9 {
		t.Fatalf("按日汇总 %.4f，期望 %.4f（%v）", daily, spent, err)
	}
}

func TestIntegrationHolidayCampaignConcurrency(t *testing.T) {
	h := newHolidayIntegration(t)
	ctx := context.Background()
	from := time.Now().Truncate(time.Second).Add(48 * time.Hour)
	to := from.Add(24 * time.Hour)
	race := func(fn func() (bool, error)) (wins int, failures []error) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := fn()
				mu.Lock()
				defer mu.Unlock()
				if ok {
					wins++
				}
				if err != nil {
					failures = append(failures, err)
				}
			}()
		}
		wg.Wait()
		return wins, failures
	}

	// 同时新建同一时段的活动，只有一个能成功。
	name := "集成测试" + h.suffix
	req := holidayCampaignReq{Name: &name}
	holidayReqWindow(&req, from, to)
	wins, failures := race(func() (bool, error) {
		_, err := h.store.SaveHolidayCampaign(ctx, 0, func(cur *HolidayCampaign, all []HolidayCampaign) error {
			time.Sleep(10 * time.Millisecond) // 拉开读取与写入：没有加锁时会同时通过重叠检查
			return changeHolidayCampaign(cur, all, req, "it-admin", time.Now())
		})
		return err == nil, err
	})
	if wins != 1 || len(failures) != 7 {
		t.Fatalf("并发新建成功 %d 个：%v", wins, failures)
	}
	for _, err := range failures {
		var we *workspaceError
		if !errors.As(err, &we) || we.Reason != "holiday_campaign_overlap" {
			t.Fatalf("冲突的保存应返回 holiday_campaign_overlap：%v", err)
		}
	}
	var id int64
	if err := h.store.db.QueryRow(`SELECT id FROM holiday_campaigns WHERE name LIKE '%' || $1`, h.suffix).Scan(&id); err != nil {
		t.Fatal(err)
	}

	// 结束前不能写入总结时间；结束后同时写入只有一个成功。
	if ok, err := h.store.ClaimHolidaySummary(ctx, id, to.Add(-time.Second)); ok || err != nil {
		t.Fatalf("结束前写入：%v %v", ok, err)
	}
	if wins, failures = race(func() (bool, error) { return h.store.ClaimHolidaySummary(ctx, id, to) }); wins != 1 || len(failures) != 0 {
		t.Fatalf("并发写入总结时间成功 %d 次：%v", wins, failures)
	}
	if _, err := h.save(id, time.Now(), func(req *holidayCampaignReq) { holidayReqWindow(req, from, to.Add(time.Hour)) }); !errors.Is(err, errHolidayCampaignSummarized) {
		t.Fatalf("总结发送后延长活动：%v", err)
	}
	// 建表约束兜底。
	for _, q := range []string{
		`UPDATE holiday_campaigns SET end_at=start_at WHERE id=$1`,
		`UPDATE holiday_campaigns SET discount_rate=1.1 WHERE id=$1`,
		`UPDATE holiday_campaigns SET auto_approve_max_amount=-1 WHERE id=$1`,
	} {
		if _, err := h.store.db.Exec(q, id); err == nil {
			t.Fatalf("约束没有生效：%s", q)
		}
	}
}

func TestIntegrationHolidayAdminAPIAndAuditLog(t *testing.T) {
	h := newHolidayIntegration(t)
	admin := wsAuth{bearer: wsIntegrationAdminToken}
	_, userAuth := h.platformUser("itholu", "")
	from := time.Now().Truncate(time.Second).Add(time.Hour)

	var saved holidaySaveResp
	h.mustCall(http.MethodPost, "/api/admin/holidays/campaigns", admin, map[string]any{
		"name": "元旦" + h.suffix, "preset_key": "new_year", "start_at": from.Format(time.RFC3339), "end_at": from.Add(time.Hour).Format(time.RFC3339),
		"auto_approve_points_requests": true, "note": "n",
	}, http.StatusOK, "", &saved)
	c := saved.Campaign
	if c.ID <= 0 || c.Status != "upcoming" || !c.Enabled || c.DiscountRate != 0.5 || c.AtmosphereEffect != "auto" || c.CreatedBy != "admin" || c.SummarySentAt != nil || !c.StartAt.Equal(from) {
		t.Fatalf("新建活动：%+v", c)
	}
	path := fmt.Sprintf("/api/admin/holidays/campaigns/%d", c.ID)
	h.mustCall(http.MethodPut, path, admin, map[string]any{"enabled": false}, http.StatusOK, "", &saved)
	if got := saved.Campaign; got.Enabled || got.Status != "disabled" || got.Note != "n" || !got.AutoApprovePointsRequests || !got.CreatedAt.Equal(c.CreatedAt) {
		t.Fatalf("启停开关：%+v", got)
	}
	h.mustCall(http.MethodPut, "/api/admin/holidays/settings", admin, map[string]any{"holiday_mode_enabled": false}, http.StatusOK, "", nil)
	var overview struct {
		ModeEnabled bool                  `json:"holiday_mode_enabled"`
		Campaigns   []holidayCampaignView `json:"campaigns"`
	}
	h.mustCall(http.MethodGet, "/api/admin/holidays", admin, nil, http.StatusOK, "", &overview)
	if overview.ModeEnabled || len(overview.Campaigns) == 0 {
		t.Fatalf("概览：%+v", overview)
	}
	h.mustCall(http.MethodGet, path+"/audit", admin, nil, http.StatusOK, "", nil)
	h.mustCall(http.MethodGet, "/api/admin/holidays", userAuth, nil, http.StatusUnauthorized, "", nil)
	h.mustCall(http.MethodDelete, path, admin, nil, http.StatusOK, "", nil)
	h.mustCall(http.MethodDelete, path, admin, nil, http.StatusNotFound, "not_found", nil)

	// 每个写操作都有审计记录，目标是活动编号。
	target := fmt.Sprint(c.ID)
	for action, want := range map[string]int{"holiday.campaign_create": 1, "holiday.campaign_update": 1, "holiday.campaign_delete": 2} {
		waitFor(t, action+" 审计记录", func() bool {
			return h.count(`SELECT COUNT(*) FROM admin_audit_logs WHERE action=$1 AND target_type='holiday_campaign' AND target_id=$2`, action, target) == want
		})
	}
}

func TestIntegrationHolidayAutoApprovalAndSummary(t *testing.T) {
	h := newHolidayIntegration(t)
	ctx := context.Background()
	first, second := h.server, NewServer(h.server.cfg, h.store) // 共用一个数据库的两个控制器
	admin := wsAuth{bearer: wsIntegrationAdminToken}
	alice, aliceAuth := h.platformUser("itha", "爱丽丝")
	bob, bobAuth := h.platformUser("ithb", "")
	if _, err := h.store.db.Exec(`INSERT INTO users(username, balance, carryover_balance, topup_balance) VALUES ($1, 20, 3, 7)`, alice); err != nil {
		t.Fatal(err)
	}
	delivered := h.adminChannel(NotifyEventPointsRequestCreated, NotifyEventHolidaySummary)
	now := time.Now().Truncate(time.Second)
	c := h.mustSave(0, now, func(req *holidayCampaignReq) {
		holidayReqWindow(req, now.Add(-time.Hour), now.Add(time.Hour))
		req.AutoApprovePointsRequests, req.AutoApproveMaxAmount = boolPtr(true), floatPtr(200)
	})

	var got wsPointsResp
	h.mustCall(http.MethodPost, "/api/user/points-requests", aliceAuth, map[string]any{"requested_amount": 150, "category": "课程实验", "reason": "跑实验"}, http.StatusOK, "", &got)
	if got.Item.Status != "approved" || got.Item.ApprovedAmount == nil || *got.Item.ApprovedAmount != 150 {
		t.Fatalf("应直接通过：%+v", got.Item)
	}
	var balance, carryover, topup float64
	if err := h.store.db.QueryRow(`SELECT balance, carryover_balance, topup_balance FROM users WHERE username=$1`, alice).Scan(&balance, &carryover, &topup); err != nil || balance != 170 || carryover != 3 || topup != 7 {
		t.Fatalf("只应增加通用积分：%.4f %.4f %.4f %v", balance, carryover, topup, err)
	}
	var amount float64
	var method, scope, reason string
	if err := h.store.db.QueryRow(`SELECT amount, method, points_scope, reason FROM recharge_records WHERE username=$1`, alice).Scan(&amount, &method, &scope, &reason); err != nil {
		t.Fatal(err)
	}
	if amount != 150 || method != holidayTempPointsMethod || scope != "general" || reason != fmt.Sprintf("临时假期积分：%s（积分申请 #%d）", c.Name, got.Item.RequestID) {
		t.Fatalf("积分记录：%.4f %s %s %q", amount, method, scope, reason)
	}
	var reviewedBy, note string
	if err := h.store.db.QueryRow(`SELECT reviewed_by, review_note FROM points_requests WHERE request_id=$1`, got.Item.RequestID).Scan(&reviewedBy, &note); err != nil || reviewedBy != holidayAutoReviewer || note != holidayAutoApproveNote(c) {
		t.Fatalf("数据库里应保留完整的审批信息：%q %q %v", reviewedBy, note, err)
	}

	// 超过上限的申请走原流程，并照常通知管理员；它的通知到了，前面若有多余的也已入队。
	h.mustCall(http.MethodPost, "/api/user/points-requests", bobAuth, map[string]any{"requested_amount": 200.5, "reason": "跑大模型"}, http.StatusOK, "", &got)
	if got.Item.Status != "pending" {
		t.Fatalf("超过上限应保持待审批：%+v", got.Item)
	}
	waitFor(t, "待审批通知", func() bool { return delivered(NotifyEventPointsRequestCreated) >= 1 })
	waitFor(t, "申请人的个人消息", func() bool {
		return h.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1 AND event_type=$2`, alice, NotifyEventUserPointsRequestReviewed) == 1
	})
	time.Sleep(50 * time.Millisecond)
	if n := delivered(NotifyEventPointsRequestCreated); n != 1 {
		t.Fatalf("自动通过的申请不应通知管理员审批：%d 条", n)
	}

	// 用户能读到的每个接口都不出现自动审批的痕迹。
	for _, path := range []string{
		"/api/user/points-requests", "/api/user/me/points-increments", "/api/user/me/balance",
		"/api/user/notifications/inbox", "/api/user/notifications/meta", "/api/user/holiday-active",
	} {
		code, raw := h.call(http.MethodGet, path, aliceAuth, nil)
		if code != http.StatusOK {
			t.Fatalf("%s：%d %s", path, code, raw)
		}
		wsAssertNoLeak(t, path, string(raw), "自动审批", "自动通过", "秒批", "auto_appr", holidayAutoReviewer, "(#", "holiday.summary")
	}
	h.mustCall(http.MethodGet, "/api/admin/points-requests?status=approved", admin, nil, http.StatusOK, "", nil)

	var audit struct {
		Summary  HolidayAuditSummary   `json:"summary"`
		Requests []HolidayAuditRequest `json:"requests"`
	}
	h.mustCall(http.MethodGet, fmt.Sprintf("/api/admin/holidays/campaigns/%d/audit", c.ID), admin, nil, http.StatusOK, "", &audit)
	if s := audit.Summary; s.RequestCount != 1 || s.UniqueUsers != 1 || s.ApprovedPoints != 150 || len(audit.Requests) != 1 || audit.Requests[0].RealName != "爱丽丝" || audit.Requests[0].ReviewedBy != holidayAutoReviewer {
		t.Fatalf("审计明细：%+v", audit)
	}
	// 编号 5 与 95 这类后缀相同的活动互不混淆。
	setNote := func(note string) {
		t.Helper()
		if _, err := h.store.db.Exec(`UPDATE points_requests SET review_note=$1 WHERE request_id=$2`, note, audit.Requests[0].RequestID); err != nil {
			t.Fatal(err)
		}
	}
	setNote(fmt.Sprintf("%s%s (#9%d)", holidayAutoApproveNotePrefix, c.Name, c.ID))
	if rows, err := h.store.ListHolidayApprovedRequests(ctx, c.ID); err != nil || len(rows) != 0 {
		t.Fatalf("混入了其他活动的申请：%v %v", rows, err)
	}
	setNote(note)

	// 活动结束后发送一次总结；重复执行或换一个控制器执行都不会再发。
	first.holidayClock = func() time.Time { return now.Add(time.Hour) }
	second.holidayClock = first.holidayClock
	if n, err := first.sendDueHolidaySummaries(ctx); err != nil || n != 1 {
		t.Fatalf("发送总结：%d %v", n, err)
	}
	waitFor(t, "活动总结", func() bool { return delivered(NotifyEventHolidaySummary) == 1 })
	for _, s := range []*Server{first, second} {
		if n, err := s.sendDueHolidaySummaries(ctx); err != nil || n != 0 {
			t.Fatalf("重复发送：%d %v", n, err)
		}
	}
	var title, body, link string
	if err := h.store.db.QueryRow(`SELECT title, body, payload_json->>'link_path' FROM admin_notification_deliveries WHERE event_type=$1 AND dedupe_key=$2`, NotifyEventHolidaySummary, fmt.Sprintf("holiday_summary:%d", c.ID)).Scan(&title, &body, &link); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(title, c.Name) || !strings.Contains(body, "自动审批：1 笔，1 人，共 150.00 临时假期积分") || !strings.Contains(body, "爱丽丝（"+alice+"）") || !strings.Contains(link, "/admin/fun?tab=holidays") {
		t.Fatalf("总结内容：%q %q %q", title, body, link)
	}
	if h.count(`SELECT COUNT(*) FROM points_requests WHERE username=$1 AND status='pending'`, bob) != 1 {
		t.Fatal("待审批的申请不应受活动结束影响")
	}
}
