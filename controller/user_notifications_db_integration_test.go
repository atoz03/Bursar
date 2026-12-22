package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// 个人消息收件箱、邮件兜底、国内 IM 通道与浏览器推送的数据库集成测试：真实 PostgreSQL、真实 RouterWeb，
// 只有发往外部的 HTTP 请求与邮件由测试接住。需要 GPUOPS_TEST_DATABASE_URL。

type testMail struct{ to, subject, body string }

type testOutbound struct {
	url    string
	header http.Header
	body   []byte
}

type notifyIntegration struct {
	*wsIntegration
	srv *Server // web 背后的同一个 Server，投递由测试直接调用

	mu       sync.Mutex
	mails    []testMail
	mailErr  error // 非空时发信失败
	outbound []testOutbound
	respond  func(r *http.Request) (int, string) // 外部服务的应答，默认 200
}

func newNotifyIntegration(t *testing.T) *notifyIntegration {
	t.Helper()
	e := newIntegrationEnv(t)
	cfg := e.server.cfg
	cfg.AuthSecret, cfg.SessionHours, cfg.AdminToken = wsIntegrationAuthSecret, 1, wsIntegrationAdminToken
	cfg.SMTPHost, cfg.SMTPPort, cfg.FromEmail = "smtp.invalid", 2525, "ops@example.com"
	srv := NewServer(cfg, e.store)
	n := &notifyIntegration{wsIntegration: &wsIntegration{integrationEnv: e, web: srv.RouterWeb()}, srv: srv}
	srv.notificationMailer = func(_ MailSettings, to, subject, body string) error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.mailErr == nil {
			n.mails = append(n.mails, testMail{to, subject, body})
		}
		return n.mailErr
	}
	// 外部请求都由这里应答，不连接网络；用例里的 1.1.1.1 与 8.8.8.8 只是能通过地址校验、又不必解析域名的公网 IP。
	srv.notifyHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.outbound = append(n.outbound, testOutbound{url: r.URL.String(), header: r.Header, body: raw})
		status, reply := http.StatusOK, `{"ok":true}`
		if n.respond != nil {
			status, reply = n.respond(r)
		}
		return stubResponse(status, reply), nil
	})}
	return n
}

func (n *notifyIntegration) setResponse(respond func(r *http.Request) (int, string)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.respond = respond
}

func (n *notifyIntegration) setMailError(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mailErr = err
}

// takeMails 取出发到该用户注册邮箱的邮件并清空记录。
func (n *notifyIntegration) takeMails(username string) []testMail {
	return n.takeMailsTo(username + "@example.com")
}

// takeMailsTo 取出发到该地址的邮件并清空记录。测试库由全部用例共用，其他用例留下的邮件不计入。
func (n *notifyIntegration) takeMailsTo(email string) []testMail {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]testMail, 0)
	for _, m := range n.mails {
		if m.to == email {
			out = append(out, m)
		}
	}
	n.mails = nil
	return out
}

func (n *notifyIntegration) takeOutbound(prefix string) []testOutbound {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]testOutbound, 0)
	for _, o := range n.outbound {
		if strings.HasPrefix(o.url, prefix) {
			out = append(out, o)
		}
	}
	n.outbound = nil
	return out
}

func (n *notifyIntegration) exec(query string, args ...any) {
	n.t.Helper()
	if _, err := n.store.db.Exec(query, args...); err != nil {
		n.t.Fatalf("%s：%v", query, err)
	}
}

func (n *notifyIntegration) enqueue(ev AdminNotificationEvent) int {
	n.t.Helper()
	if ev.Title == "" {
		ev.Title = "测试消息"
	}
	queued, err := n.store.EnqueueAdminNotification(context.Background(), ev)
	if err != nil {
		n.t.Fatalf("入队失败：%v", err)
	}
	return queued
}

// settle 让该用户所有待发的投递立即到期，再把三类投递各跑到空。
func (n *notifyIntegration) settle(username string) {
	n.t.Helper()
	ctx := context.Background()
	n.exec(`
UPDATE admin_notification_deliveries SET next_retry_at = NOW() - INTERVAL '1 minute'
WHERE status = 'pending' AND channel_id IN (SELECT channel_id FROM admin_notification_channels WHERE owner_username = $1)`, username)
	n.exec(`
UPDATE user_notification_deliveries d SET next_attempt_at = NOW() - INTERVAL '1 minute'
FROM user_notifications n
WHERE n.id = d.notification_id AND n.username = $1 AND d.status = 'pending'`, username)
	for n.srv.processPendingAdminNotifications(ctx, 100) > 0 {
	}
	for n.srv.processPendingWebPushes(ctx) > 0 {
	}
	for n.srv.processPendingEmailFallbacks(ctx) > 0 {
	}
}

// deliveries 按入队顺序返回该用户全部投递的“类型:状态”，外部通道在前。
func (n *notifyIntegration) deliveries(username string) []string {
	n.t.Helper()
	rows, err := n.store.db.Query(`
SELECT kind || ':' || status FROM (
  SELECT 0 AS source, d.delivery_id, c.channel_type AS kind, d.status
  FROM admin_notification_deliveries d JOIN admin_notification_channels c ON c.channel_id = d.channel_id
  WHERE c.owner_username = $1
  UNION ALL
  SELECT 1, d.delivery_id, d.kind, d.status
  FROM user_notification_deliveries d JOIN user_notifications n ON n.id = d.notification_id
  WHERE n.username = $1
) all_deliveries ORDER BY source, delivery_id`, username)
	if err != nil {
		n.t.Fatal(err)
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			n.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (n *notifyIntegration) expectDeliveries(username string, when string, want ...string) {
	n.t.Helper()
	if got := n.deliveries(username); !slices.Equal(got, want) {
		n.t.Fatalf("%s：投递 %v，期望 %v", when, got, want)
	}
}

func (n *notifyIntegration) addChannel(username string, enabled bool, events ...string) AdminNotificationChannel {
	n.t.Helper()
	ch, err := n.store.CreateAdminNotificationChannel(context.Background(), AdminNotificationChannel{
		Name: "it", ChannelType: notifyChannelTypeWebhook, Scope: notifyScopePersonal, OwnerRole: "user", OwnerUsername: username,
		Enabled: enabled, SubscribedEvents: events, QuietStartHour: 23, QuietEndHour: 8,
		Config: AdminNotificationChannelConfig{URL: "https://1.1.1.1/hook/" + username},
	})
	if err != nil {
		n.t.Fatalf("创建通道失败：%v", err)
	}
	return ch
}

// subscribe 经接口登记一个浏览器，返回浏览器一侧的密钥与订阅。
func (n *notifyIntegration) subscribe(auth wsAuth, endpoint string) (testBrowserSubscription, UserWebPushSubscription) {
	n.t.Helper()
	browser := newTestBrowserSubscription(n.t)
	var resp struct {
		Subscription UserWebPushSubscription `json:"subscription"`
	}
	n.mustCall(http.MethodPost, "/api/user/notifications/web-push/subscriptions", auth, browser.request(endpoint), http.StatusOK, "", &resp)
	return browser, resp.Subscription
}

func (b testBrowserSubscription) request(endpoint string) map[string]any {
	return map[string]any{"endpoint": endpoint, "expirationTime": nil, "keys": map[string]string{"p256dh": b.p256dh(), "auth": b.authKey()}}
}

type testInbox struct {
	Items              []UserNotification `json:"items"`
	Total              int                `json:"total"`
	Limit              int                `json:"limit"`
	Offset             int                `json:"offset"`
	UnreadCount        int                `json:"unread_count"`
	UnreadCritical     []UserNotification `json:"unread_critical"`
	HasRealtimeChannel bool               `json:"has_realtime_channel"`
	EmailFallback      string             `json:"email_fallback"`

	HasNotificationEmail        bool       `json:"has_notification_email"`
	NotificationEmail           string     `json:"notification_email"`
	NotificationEmailVerifiedAt *time.Time `json:"notification_email_verified_at"`
	NotificationSenderEmail     string     `json:"notification_sender_email"`
}

func (n *notifyIntegration) inbox(auth wsAuth, query string) testInbox {
	n.t.Helper()
	var out testInbox
	n.mustCall(http.MethodGet, "/api/user/notifications/inbox"+query, auth, nil, http.StatusOK, "", &out)
	return out
}

type testMarkResult struct {
	Updated     int64 `json:"updated"`
	UnreadCount int   `json:"unread_count"`
}

func (n *notifyIntegration) mark(auth wsAuth, action string, body map[string]any) testMarkResult {
	n.t.Helper()
	var out testMarkResult
	n.mustCall(http.MethodPost, "/api/user/notifications/inbox/"+action, auth, body, http.StatusOK, "", &out)
	return out
}

func TestIntegrationMigration0101IsIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0101_notification_inbox_fallback_and_channels.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		if _, err := store.db.Exec(string(raw)); err != nil {
			t.Fatalf("第 %d 次重复执行失败：%v", pass+1, err)
		}
	}
	var indexes, checks int
	if err := store.db.QueryRow(`
SELECT
  (SELECT COUNT(*) FROM pg_indexes WHERE indexname IN (
    'idx_user_notifications_user_created', 'idx_user_notifications_unread', 'uq_user_notifications_dedupe',
    'idx_admin_notification_deliveries_user_notification', 'idx_user_web_push_subscriptions_user',
    'uq_user_notification_deliveries_target', 'idx_user_notification_deliveries_due', 'idx_user_notification_deliveries_subscription')),
  (SELECT COUNT(*) FROM pg_constraint
   WHERE contype = 'c' AND conrelid = 'admin_notification_channels'::regclass AND pg_get_constraintdef(oid) LIKE '%channel_type%')`).Scan(&indexes, &checks); err != nil {
		t.Fatal(err)
	}
	if indexes != 8 || checks != 1 {
		t.Fatalf("索引 %d 个（期望 8），channel_type 约束 %d 个（期望 1）", indexes, checks)
	}
}

func TestIntegrationInboxWithoutChannels(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, aliceAuth := n.platformUser("itnia", "")
	bob, bobAuth := n.platformUser("itnib", "")

	if got := n.inbox(aliceAuth, ""); got.Total != 0 || got.Items == nil || got.UnreadCritical == nil || got.HasRealtimeChannel || got.EmailFallback != "high" || got.Limit != 20 {
		t.Fatalf("新账号的收件箱：%+v", got)
	}

	// 没有任何通道也要写入收件箱；返回值只计外部通道。
	killed := AdminNotificationEvent{
		EventType: NotifyEventUserProcessKilled, TargetUsername: alice, DedupeKey: "kill:1",
		Title: "进程已终止", Body: "节点：n1", LinkPath: "/user/balance", Data: map[string]any{"node_id": "n1"},
	}
	if queued := n.enqueue(killed); queued != 0 {
		t.Fatalf("没有通道时外部投递数应为 0，得到 %d", queued)
	}
	killed.Title = "重复下发"
	n.enqueue(killed) // 去重键相同
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "积分申请已通过"})
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "积分申请已通过"}) // 没有去重键，各写一条
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: bob, DedupeKey: "kill:1", Title: "bob 的进程"})

	got := n.inbox(aliceAuth, "")
	if got.Total != 3 || len(got.Items) != 3 || got.UnreadCount != 3 || len(got.UnreadCritical) != 1 {
		t.Fatalf("收件箱：%+v", got)
	}
	first := got.Items[2] // 最新的在前
	if first.ID != got.UnreadCritical[0].ID || first.EventType != NotifyEventUserProcessKilled || first.EventLabel != "进程被系统终止告警" ||
		first.Priority != NotifyPriorityCritical || first.Title != "进程已终止" || first.Body != "节点：n1" || first.LinkPath != "/user/balance" ||
		string(first.Data) != `{"node_id":"n1"}` || first.ReadAt != nil || first.DismissedAt != nil || time.Since(first.CreatedAt) > time.Minute {
		t.Fatalf("消息内容：%+v", first)
	}

	// 分页。
	if page := n.inbox(aliceAuth, "?limit=2&offset=2"); len(page.Items) != 1 || page.Items[0].ID != first.ID || page.Total != 3 || page.Offset != 2 {
		t.Fatalf("第二页：%+v", page)
	}
	if page := n.inbox(aliceAuth, "?limit=9999"); page.Limit != userInboxMaxLimit {
		t.Fatalf("limit 应有上限：%d", page.Limit)
	}

	// 只能处理自己的消息。
	bobMessage := n.inbox(bobAuth, "").Items[0]
	if res := n.mark(aliceAuth, "read", map[string]any{"ids": []int64{bobMessage.ID}}); res.Updated != 0 || res.UnreadCount != 3 {
		t.Fatalf("不能标记他人的消息：%+v", res)
	}
	if got := n.inbox(bobAuth, ""); got.UnreadCount != 1 {
		t.Fatalf("bob 的消息被改动：%+v", got)
	}

	// 关闭横幅不算已读；再次关闭没有变化。
	if res := n.mark(aliceAuth, "dismiss-banner", map[string]any{"ids": []int64{first.ID}}); res.Updated != 1 || res.UnreadCount != 3 {
		t.Fatalf("关闭横幅：%+v", res)
	}
	if res := n.mark(aliceAuth, "dismiss-banner", map[string]any{"all": true}); res.Updated != 0 {
		t.Fatalf("重复关闭横幅：%+v", res)
	}
	if got := n.inbox(aliceAuth, ""); len(got.UnreadCritical) != 0 || got.Items[2].DismissedAt == nil || got.Items[2].ReadAt != nil {
		t.Fatalf("关闭横幅后：%+v", got)
	}

	if res := n.mark(aliceAuth, "read", map[string]any{"ids": []int64{first.ID}}); res.Updated != 1 || res.UnreadCount != 2 {
		t.Fatalf("标记单条已读：%+v", res)
	}
	// “全部已读”只到页面已取回的最新一条为止，之后到达的消息仍为未读。
	newest := got.Items[0].ID
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUIdleReminder, TargetUsername: alice, Title: "刚到的消息"})
	if res := n.mark(aliceAuth, "read", map[string]any{"all": true, "up_to_id": newest}); res.Updated != 2 || res.UnreadCount != 1 {
		t.Fatalf("全部已读（限定范围）：%+v", res)
	}
	if res := n.mark(aliceAuth, "read", map[string]any{"all": true}); res.Updated != 1 || res.UnreadCount != 0 {
		t.Fatalf("全部已读：%+v", res)
	}

	for _, action := range []string{"read", "dismiss-banner"} {
		path := "/api/user/notifications/inbox/" + action
		n.mustCall(http.MethodPost, path, aliceAuth, map[string]any{}, http.StatusBadRequest, "", nil)
		n.mustCall(http.MethodPost, path, aliceAuth, map[string]any{"ids": "x"}, http.StatusBadRequest, "", nil)
		n.mustCall(http.MethodPost, path, aliceAuth, map[string]any{"ids": make([]int64, userInboxMarkMaxIDs+1)}, http.StatusBadRequest, "", nil)
		n.mustCall(http.MethodPost, path, wsAuth{cookie: aliceAuth.cookie}, map[string]any{"all": true}, http.StatusForbidden, "", nil) // 缺 CSRF
	}
	if code, _ := n.call(http.MethodGet, "/api/user/notifications/inbox", wsAuth{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("未登录访问收件箱：%d", code)
	}
}

func TestIntegrationInboxScopeOfEvents(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, _ := n.platformUser("itnsa", "")
	stranger := "itnsx" + n.suffix // 没有平台账号的本地用户名
	t.Cleanup(func() { wsIntegrationCleanup(n.store, stranger) })
	total := func(username string) int {
		return n.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1`, username)
	}

	// 管理事件、没有收件人的个人事件和公告广播都不写个人收件箱。
	before := n.count(`SELECT COUNT(*) FROM user_notifications`)
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventNodeAlert, TargetUsername: alice})
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled})
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserAnnouncementPublished, Title: "公告"})
	n.enqueue(AdminNotificationEvent{EventType: "no.such.event", TargetUsername: alice})
	if after := n.count(`SELECT COUNT(*) FROM user_notifications`); after != before {
		t.Fatalf("不应写入收件箱：%d → %d", before, after)
	}

	// 没有平台账号时只留收件箱记录，没有投递。
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: stranger})
	if total(stranger) != 1 {
		t.Fatal("没有平台账号的用户名也应写入收件箱")
	}
	n.expectDeliveries(stranger, "没有平台账号")

	// 合并键：外部通道仍逐条投递，收件箱与邮件只有一条。
	n.addChannel(alice, true, NotifyEventUserProcessKilled)
	for i := range 3 {
		n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: alice, CoalesceKey: "kill:n1:bucket", Title: fmt.Sprintf("第 %d 次", i+1)})
	}
	if total(alice) != 1 {
		t.Fatalf("合并键相同的消息写了 %d 条", total(alice))
	}
	n.expectDeliveries(alice, "合并键", "webhook:pending", "webhook:pending", "webhook:pending")
}

func TestIntegrationProcessKillNotifications(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, aliceAuth := n.platformUser("itnka", "")
	node, local := "it-nk-"+n.suffix, "la"+n.suffix
	n.mapNode(node, local, alice)
	t.Cleanup(func() {
		_, _ = n.store.db.Exec(`DELETE FROM process_kill_records WHERE node_id=$1`, node)
		_, _ = n.store.db.Exec(`DELETE FROM node_monitor_status WHERE node_id=$1`, node)
		_, _ = n.store.db.Exec(`DELETE FROM nodes WHERE node_id=$1`, node)
	})
	records := func() int {
		return n.count(`SELECT COUNT(*) FROM process_kill_records WHERE node_id=$1`, node)
	}

	// 欠费拦截每次上报都可能重复下发：收件箱、横幅和邮件只提醒一次。
	for i := range 3 {
		n.srv.recordProcessKillAction(node, Action{Type: "kill_process", Username: local, PIDs: []int32{int32(i)}, Reason: "积分余额不足"})
	}
	waitFor(t, "紧急消息写入收件箱", func() bool { return n.inbox(aliceAuth, "").Total >= 1 })
	if records() != 3 {
		t.Fatalf("终止记录应逐条保留，得到 %d", records())
	}

	// 对齐 UID/GID 与解绑时的清理是维护步骤：普通优先级，不弹横幅，默认不发邮件。
	n.srv.recordProcessKillAction(node, Action{Type: "kill_all_processes", Username: local, Reason: "对齐 UID/GID", Maintenance: true})
	n.srv.recordProcessKillAction(node, Action{Type: "kill_all_processes", Username: local, Reason: "对齐 UID/GID", Maintenance: true})
	waitFor(t, "维护消息写入收件箱", func() bool { return n.inbox(aliceAuth, "").Total >= 2 })
	time.Sleep(100 * time.Millisecond) // 等其余异步入队结束，确认没有多出消息

	got := n.inbox(aliceAuth, "")
	if got.Total != 2 || len(got.UnreadCritical) != 1 || got.Items[0].Priority != NotifyPriorityNormal || got.Items[1].Priority != NotifyPriorityCritical {
		t.Fatalf("收件箱：%+v", got)
	}
	n.expectDeliveries(alice, "只有紧急消息排了邮件", "email:pending")
}

// 扣费越过欠费上限时，终止动作直接随上报应答下发：同样要留下终止记录、按紧急消息通知用户，并且节点只收到一次。
func TestIntegrationOverdraftKillIsRecordedAndNotified(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itnko", "")
	node, local := "it-nko-"+n.suffix, "lo"+n.suffix
	n.mapNode(node, local, alice)
	t.Cleanup(func() {
		_, _ = n.store.db.Exec(`DELETE FROM process_kill_records WHERE node_id=$1`, node)
		_, _ = n.store.db.Exec(`DELETE FROM node_monitor_status WHERE node_id=$1`, node)
		_, _ = n.store.db.Exec(`DELETE FROM nodes WHERE node_id=$1`, node)
	})
	cfg, err := n.store.GetMonthlyPointsConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	limit := killAllProcessBalanceThreshold(cfg.MaxOverdraftLimit)
	n.exec(`INSERT INTO users(username, balance) VALUES ($1, $2)`, alice, limit+0.05) // 再扣一次就越过上限
	// report 上报一次，返回应答里终止该账号进程的动作。
	report := func(reportID string) []string {
		t.Helper()
		code, body := n.post(n.report(node, reportID+n.suffix, "sess-"+node, time.Now(),
			UserProcess{Username: local, PID: 4242, CPUPercent: 6400, MemoryMB: 512, Command: "python train.py"}))
		var resp ControllerResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil || code != http.StatusOK {
			t.Fatalf("POST /api/metrics = %d %s", code, body)
		}
		kills := make([]string, 0)
		for _, a := range resp.Actions {
			if isProcessKillActionType(a.Type) && a.Username == local {
				kills = append(kills, a.Type)
			}
		}
		return kills
	}
	records := func(where string) int {
		return n.count(`SELECT COUNT(*) FROM process_kill_records WHERE node_id=$1 `+where, node)
	}

	if kills := report("r1-"); !slices.Equal(kills, []string{"kill_all_processes"}) || n.balance(alice) >= limit {
		t.Fatalf("越过上限时应下发一次清理：%v，余额 %v，上限 %v", kills, n.balance(alice), limit)
	}
	waitFor(t, "紧急消息写入收件箱", func() bool { return n.inbox(auth, "").Total >= 1 })
	if records("") != 1 || n.count(`
SELECT COUNT(*) FROM process_kill_records
WHERE node_id=$1 AND local_username=$2 AND billing_username=$3 AND action_type='kill_all_processes' AND reason LIKE '%超过每月欠费上限%'`, node, local, alice) != 1 {
		t.Fatal("没有留下终止记录")
	}
	got := n.inbox(auth, "")
	if len(got.UnreadCritical) != 1 || got.UnreadCritical[0].EventType != NotifyEventUserProcessKilled || got.UnreadCritical[0].Priority != NotifyPriorityCritical ||
		!strings.Contains(got.UnreadCritical[0].Body, "超过每月欠费上限") || strings.Contains(got.UnreadCritical[0].Body, "PID 数量") {
		t.Fatalf("应有一条紧急消息，且不写成终止了 0 个进程：%+v", got)
	}
	n.expectDeliveries(alice, "没有实时通道时改发邮件", "email:pending")
	if banner, _, _ := n.sshNotices(node, ""); len(banner.Users) != 1 || banner.Users[0].LocalUsername != local || banner.Users[0].Notices[0].Priority != NotifyPriorityCritical {
		t.Fatalf("SSH 登录提醒应显示这条紧急消息：%+v", banner)
	}

	// 重复的上报与之后仍在欠费的上报都不再清理；经队列下发的终止动作只由入队时记录一次。
	if kills := report("r1-"); len(kills) != 0 {
		t.Fatalf("重复的上报不应再次下发：%v", kills)
	}
	n.server.enqueueNodeAction(node, Action{Type: "kill_process", Username: local, PIDs: []int32{4242}, Reason: "管理员终止"})
	if kills := report("r2-"); !slices.Equal(kills, []string{"kill_process"}) {
		t.Fatalf("仍在欠费时不应重复清理，只应取到队列里的动作：%v", kills)
	}
	waitFor(t, "队列里的动作也有记录", func() bool { return records(`AND action_type='kill_process'`) >= 1 })
	time.Sleep(200 * time.Millisecond) // 等其余异步记录结束，确认没有多出来的
	if records("") != 2 || records(`AND action_type='kill_all_processes'`) != 1 || n.inbox(auth, "").Total != 2 {
		t.Fatalf("终止记录 %d 条，收件箱 %d 条，期望各 2 条", records(""), n.inbox(auth, "").Total)
	}
}

// 英文标题由附加数据拼成：里面的换行与超长内容要重新清理，否则写库失败，整条通知都会丢掉。
func TestIntegrationEnglishNoticeIsNormalized(t *testing.T) {
	n := newNotifyIntegration(t)
	username, auth := n.platformUser("itnen", "Alex Morgan")
	n.enqueue(AdminNotificationEvent{
		EventType: NotifyEventUserProcessKilled, TargetUsername: username, Title: "中文标题", Body: "中文正文",
		Data: map[string]any{"node_id": "gpu\nnode " + strings.Repeat("n", notificationTitleMaxRunes), "maintenance": true},
	})
	got := n.inbox(auth, "")
	if got.Total != 1 {
		t.Fatalf("消息没有写入：%+v", got)
	}
	title, body := got.Items[0].Title, got.Items[0].Body
	if !strings.HasPrefix(title, "Process Terminated on gpu node nnn") || utf8.RuneCountInString(title) != notificationTitleMaxRunes || containsHan(body) || strings.Contains(body, "My Points") {
		t.Fatalf("标题 %q\n正文 %q", title, body)
	}
}

func TestIntegrationEmailFallbackRules(t *testing.T) {
	n := newNotifyIntegration(t)
	high := NotifyEventUserPointsRequestReviewed // 默认优先级 high
	setPreference := func(username string, enabled bool, minPriority string) {
		n.exec(`INSERT INTO user_notification_preferences(username, email_fallback_enabled, email_fallback_min_priority) VALUES ($1, $2, $3)`, username, enabled, minPriority)
	}
	for i, tc := range []struct {
		name  string
		setup func(username string, auth wsAuth)
		event AdminNotificationEvent
		want  []string
	}{
		{"没有通道，高优先级", nil, AdminNotificationEvent{EventType: high}, []string{"email:pending"}},
		{"没有通道，紧急", nil, AdminNotificationEvent{EventType: NotifyEventUserProcessKilled}, []string{"email:pending"}},
		{"没有通道，普通优先级", nil, AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable}, nil},
		{"事件自带更低的优先级", nil, AdminNotificationEvent{EventType: high, Priority: NotifyPriorityNormal}, nil},
		{"有订阅了该事件的通道", func(u string, _ wsAuth) { n.addChannel(u, true, high) }, AdminNotificationEvent{EventType: high}, []string{"webhook:pending"}},
		{"通道没有订阅该事件", func(u string, _ wsAuth) { n.addChannel(u, true, NotifyEventUserGPUAvailable) }, AdminNotificationEvent{EventType: high}, []string{"email:pending"}},
		{"通道已停用", func(u string, _ wsAuth) { n.addChannel(u, false, high) }, AdminNotificationEvent{EventType: high}, []string{"email:pending"}},
		{"开启了浏览器通知", func(u string, a wsAuth) { n.subscribe(a, "https://8.8.8.8/push/rules-"+u) }, AdminNotificationEvent{EventType: high}, []string{"web_push:pending"}},
		{"浏览器订阅已失效", func(u string, a wsAuth) {
			n.subscribe(a, "https://8.8.8.8/push/rules-"+u)
			n.exec(`UPDATE user_web_push_subscriptions SET enabled = FALSE WHERE username = $1`, u)
		}, AdminNotificationEvent{EventType: high}, []string{"email:pending"}},
		{"关闭邮件兜底", func(u string, _ wsAuth) { setPreference(u, false, "normal") }, AdminNotificationEvent{EventType: NotifyEventUserProcessKilled}, nil},
		{"最低优先级 off", func(u string, _ wsAuth) { setPreference(u, true, "off") }, AdminNotificationEvent{EventType: NotifyEventUserProcessKilled}, nil},
		{"只收紧急", func(u string, _ wsAuth) { setPreference(u, true, "critical") }, AdminNotificationEvent{EventType: high}, nil},
		{"放宽到普通", func(u string, _ wsAuth) { setPreference(u, true, "normal") }, AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable}, []string{"email:pending"}},
		{"业务已单独发过邮件", nil, AdminNotificationEvent{EventType: high, EmailSent: true}, []string{"email:skipped"}},
	} {
		username, auth := n.platformUser(fmt.Sprintf("itnr%c", 'a'+i), "")
		if tc.setup != nil {
			tc.setup(username, auth)
		}
		tc.event.TargetUsername = username
		n.enqueue(tc.event)
		n.expectDeliveries(username, tc.name, tc.want...)
		if got := n.inbox(auth, ""); got.Total != 1 {
			t.Fatalf("%s：收件箱应始终有记录，得到 %d 条", tc.name, got.Total)
		}
	}
}

func TestIntegrationEmailFallbackDelivery(t *testing.T) {
	n := newNotifyIntegration(t)
	event := func(username, title string) AdminNotificationEvent {
		return AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: username, Title: title, Body: "正文：" + title}
	}

	// 合并等待期内不发；到期后同一用户的多条合并成一封，已读的不再发。
	alice, aliceAuth := n.platformUser("itnda", "")
	n.enqueue(event(alice, "第一条"))
	n.enqueue(event(alice, "已读的一条"))
	n.enqueue(event(alice, "第三条"))
	n.srv.processPendingEmailFallbacks(context.Background())
	if mails := n.takeMails(alice); len(mails) != 0 {
		t.Fatalf("合并等待期内不应发信：%+v", mails)
	}
	n.mark(aliceAuth, "read", map[string]any{"ids": []int64{n.inbox(aliceAuth, "").Items[1].ID}})
	n.settle(alice)
	mails := n.takeMails(alice)
	if len(mails) != 1 || mails[0].subject != "Bursar 你有 2 条新消息" || !strings.Contains(mails[0].body, "1. 第一条") ||
		!strings.Contains(mails[0].body, "2. 第三条") || strings.Contains(mails[0].body, "已读的一条") {
		t.Fatalf("合并邮件：%+v", mails)
	}
	n.expectDeliveries(alice, "发出后", "email:sent", "email:skipped", "email:sent")
	n.settle(alice)
	if mails := n.takeMails(alice); len(mails) != 0 {
		t.Fatalf("已发出的消息不应重复发信：%+v", mails)
	}

	// SMTP 暂时失败时按退避重试，恢复后只发出一封。
	bob, _ := n.platformUser("itndb", "")
	n.setMailError(errors.New("smtp unavailable"))
	n.enqueue(event(bob, "重试"))
	n.settle(bob)
	n.expectDeliveries(bob, "发信失败后", "email:pending")
	if due := n.count(`SELECT COUNT(*) FROM user_notification_deliveries d JOIN user_notifications n ON n.id=d.notification_id WHERE n.username=$1 AND d.next_attempt_at > NOW() AND d.attempts=1 AND d.last_error='smtp unavailable'`, bob); due != 1 {
		t.Fatal("失败后应记录原因并推迟到稍后重试")
	}
	n.setMailError(nil)
	n.settle(bob)
	if mails := n.takeMails(bob); len(mails) != 1 || mails[0].subject != "Bursar 重试" {
		t.Fatalf("恢复后：%+v", mails)
	}

	// 一直失败时最终放弃。
	carol, _ := n.platformUser("itndc", "")
	n.setMailError(errors.New("smtp unavailable"))
	n.enqueue(event(carol, "放弃"))
	for range emailFallbackMaxAttempts {
		n.settle(carol)
	}
	n.expectDeliveries(carol, "重试用尽", "email:failed")
	n.setMailError(nil)

	// 每人每 24 小时有封数上限；合并在同一封里的多条只算一封。
	dave, _ := n.platformUser("itndd", "")
	for i := range emailFallbackMailsPerDay + 2 {
		n.enqueue(event(dave, fmt.Sprintf("第 %d 封 a", i)))
		n.enqueue(event(dave, fmt.Sprintf("第 %d 封 b", i)))
		n.settle(dave)
	}
	if mails := n.takeMails(dave); len(mails) != emailFallbackMailsPerDay {
		t.Fatalf("24 小时内发出 %d 封，上限 %d", len(mails), emailFallbackMailsPerDay)
	}

	// 没有邮箱、超过 24 小时、排队后关闭兜底：都直接跳过，不报错。
	power, _ := n.powerUser("itndp", false, false)
	n.enqueue(event(power, "没有邮箱"))
	n.settle(power)
	n.expectDeliveries(power, "没有邮箱", "email:skipped")

	erin, erinAuth := n.platformUser("itnde", "")
	n.enqueue(event(erin, "过期"))
	n.exec(`UPDATE user_notifications SET created_at = NOW() - INTERVAL '25 hours' WHERE username=$1`, erin)
	n.settle(erin)
	n.enqueue(event(erin, "排队后关闭兜底"))
	n.mustCall(http.MethodPut, "/api/user/notifications/preferences", erinAuth, map[string]any{"email_fallback_enabled": false}, http.StatusOK, "", nil)
	n.settle(erin)
	n.expectDeliveries(erin, "过期与关闭兜底", "email:skipped", "email:skipped")
	if mails := n.takeMails(erin); len(mails) != 0 {
		t.Fatalf("不应发信：%+v", mails)
	}

	// 平台没有配置 SMTP。
	frank, frankAuth := n.platformUser("itndf", "")
	n.srv.cfg.FromEmail = ""
	n.enqueue(event(frank, "没有 SMTP"))
	n.settle(frank)
	n.expectDeliveries(frank, "未配置 SMTP", "email:skipped")
	if got := n.inbox(frankAuth, ""); got.EmailFallback != "off" {
		t.Fatalf("未配置 SMTP 时邮件兜底实际不可用，应返回 off：%s", got.EmailFallback)
	}
}

// TestIntegrationEmailFallbackMergesBurst：多个节点相隔几秒各产生一条消息时只发一封邮件。
func TestIntegrationEmailFallbackMergesBurst(t *testing.T) {
	n := newNotifyIntegration(t)
	// queue 让一条消息在 due 之后到期（负数为已到期）。
	queue := func(username string, title string, due time.Duration) {
		t.Helper()
		n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: username, Title: title})
		n.exec(`
UPDATE user_notification_deliveries d SET next_attempt_at = $3
FROM user_notifications n
WHERE n.id = d.notification_id AND n.username = $1 AND n.title = $2`, username, title, time.Now().Add(due))
	}

	// 第一条到期时，5 秒后才到期的第二条一并发出；还要等更久的（例如正在退避重试的）不提前取出。
	alice, _ := n.platformUser("itnma", "")
	bob, _ := n.platformUser("itnmb", "")
	queue(alice, "60001 的进程被终止", -time.Second)
	queue(alice, "60002 的进程被终止", 4*time.Second)
	queue(alice, "稍后重试的一条", emailFallbackMergeDelay+time.Minute)
	queue(bob, "其他用户未到期的一条", 4*time.Second)
	n.srv.processPendingEmailFallbacks(context.Background())
	mails := n.takeMails(alice)
	if len(mails) != 1 || mails[0].subject != "Bursar 你有 2 条新消息" ||
		!strings.Contains(mails[0].body, "1. 60001 的进程被终止") || !strings.Contains(mails[0].body, "2. 60002 的进程被终止") {
		t.Fatalf("相隔 5 秒的两条消息应合并成一封：%+v", mails)
	}
	n.expectDeliveries(alice, "合并发出后", "email:sent", "email:sent", "email:pending")
	n.expectDeliveries(bob, "没有任何消息到期", "email:pending")

	// 超过一封的上限时，已到期的一定在这一封里，其余的等到自己到期。
	carol, _ := n.platformUser("itnmc", "")
	for i := range emailFallbackMaxMerged {
		queue(carol, fmt.Sprintf("未到期 %02d", i), 10*time.Second)
	}
	queue(carol, "已到期", -time.Second)
	n.srv.processPendingEmailFallbacks(context.Background())
	mails = n.takeMails(carol)
	if len(mails) != 1 || mails[0].subject != fmt.Sprintf("Bursar 你有 %d 条新消息", emailFallbackMaxMerged) || !strings.Contains(mails[0].body, "已到期\n") {
		t.Fatalf("应只发一封且包含已到期的消息：%+v", mails)
	}
	if left := n.count(`SELECT COUNT(*) FROM user_notification_deliveries d JOIN user_notifications n ON n.id=d.notification_id WHERE n.username=$1 AND d.status='pending' AND d.attempts=0`, carol); left != 1 {
		t.Fatalf("超出上限的一条应留待下次，剩余 %d 条", left)
	}
}

func TestIntegrationRealtimeFailureFallsBackToOneEmail(t *testing.T) {
	n := newNotifyIntegration(t)
	event := NotifyEventUserAccountRequestReviewed
	exhaust := func(username string) {
		for range notifyMaxAttempts {
			n.settle(username)
		}
	}
	const hookHost, pushHost = "1.1.1.1", "8.8.8.8"
	respondBy := func(hook, push int) func(*http.Request) (int, string) {
		return func(r *http.Request) (int, string) {
			if r.URL.Hostname() == hookHost {
				return hook, "hook"
			}
			return push, "push"
		}
	}

	// 两个通道都最终失败：只补发一封邮件。
	alice, _ := n.platformUser("itnfa", "")
	n.addChannel(alice, true, event)
	n.addChannel(alice, true, event)
	n.setResponse(respondBy(http.StatusInternalServerError, 0))
	if queued := n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: alice, Title: "两个通道"}); queued != 2 {
		t.Fatalf("应排队两个外部投递，得到 %d", queued)
	}
	n.settle(alice)
	n.expectDeliveries(alice, "还会重试时不发邮件", "webhook:pending", "webhook:pending")
	exhaust(alice)
	n.settle(alice)
	n.expectDeliveries(alice, "通道重试用尽", "webhook:failed", "webhook:failed", "email:sent")
	if mails := n.takeMails(alice); len(mails) != 1 || mails[0].subject != "Bursar 两个通道" {
		t.Fatalf("补发的邮件：%+v", mails)
	}

	// 有一个实时通道送达就不补发。
	bob, bobAuth := n.platformUser("itnfb", "")
	n.addChannel(bob, true, event)
	n.subscribe(bobAuth, "https://"+pushHost+"/push/fb-"+n.suffix)
	n.setResponse(respondBy(http.StatusInternalServerError, http.StatusCreated))
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: bob, Title: "推送成功"})
	exhaust(bob)
	n.settle(bob)
	n.expectDeliveries(bob, "浏览器推送已送达", "webhook:failed", "web_push:sent")

	// 通道与推送都失败，推送被订阅失效（410）终止。
	carol, carolAuth := n.platformUser("itnfc", "")
	n.addChannel(carol, true, event)
	n.subscribe(carolAuth, "https://"+pushHost+"/push/fc-"+n.suffix)
	n.setResponse(respondBy(http.StatusInternalServerError, http.StatusGone))
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: carol, Title: "全部失败"})
	exhaust(carol)
	n.settle(carol)
	n.expectDeliveries(carol, "通道与推送都失败", "webhook:failed", "web_push:failed", "email:sent")

	// 失败时用户已在站内读过，或优先级达不到设置：不补发。
	dave, daveAuth := n.platformUser("itnfd", "")
	n.addChannel(dave, true, event, NotifyEventUserGPUAvailable)
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: dave, Title: "已读"})
	n.mark(daveAuth, "read", map[string]any{"all": true})
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable, TargetUsername: dave, Title: "普通优先级"})
	exhaust(dave)
	n.settle(dave)
	n.expectDeliveries(dave, "已读或优先级不足", "webhook:failed", "webhook:failed")

	// 通道在投递前被停用：投递跳过，改发邮件。
	erin, _ := n.platformUser("itnfe", "")
	n.addChannel(erin, true, event)
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: erin, Title: "停用通道"})
	n.exec(`UPDATE admin_notification_channels SET enabled = FALSE WHERE owner_username = $1`, erin)
	n.settle(erin)
	n.settle(erin)
	n.expectDeliveries(erin, "通道已停用", "webhook:skipped", "email:sent")

	// 已有业务邮件的事件，通道失败后也不再发第二封。
	frank, _ := n.platformUser("itnff", "")
	n.addChannel(frank, true, event)
	n.takeMails("") // 清空前面的记录
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: frank, Title: "已有业务邮件", EmailSent: true})
	exhaust(frank)
	n.settle(frank)
	n.expectDeliveries(frank, "已有业务邮件", "webhook:failed", "email:skipped")
	if mails := n.takeMails(frank); len(mails) != 0 {
		t.Fatalf("不应发第二封：%+v", mails)
	}
}

// TestIntegrationConcurrentRealtimeFailures：外部通道与浏览器推送由不同的后台任务处理，可能同时写入失败。
// 各自只看到对方“还在投递”时会漏发邮件，都看到对方已失败时会重复发，必须恰好补一封。
func TestIntegrationConcurrentRealtimeFailures(t *testing.T) {
	n := newNotifyIntegration(t)
	ctx := context.Background()
	event := NotifyEventUserPointsRequestReviewed
	alice, auth := n.platformUser("itnga", "")
	n.addChannel(alice, true, event)
	n.subscribe(auth, "https://8.8.8.8/push/race-"+n.suffix)
	const rounds = 40
	for i := range rounds {
		n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: alice, DedupeKey: fmt.Sprintf("race:%d", i)})
		var notificationID, channelDelivery, pushDelivery int64
		if err := n.store.db.QueryRow(`
SELECT m.id,
       (SELECT delivery_id FROM admin_notification_deliveries WHERE user_notification_id = m.id),
       (SELECT delivery_id FROM user_notification_deliveries WHERE notification_id = m.id AND kind = 'web_push')
FROM user_notifications m WHERE m.username = $1 AND m.dedupe_key = $2`, alice, fmt.Sprintf("race:%d", i)).Scan(&notificationID, &channelDelivery, &pushDelivery); err != nil {
			t.Fatal(err)
		}
		n.exec(`UPDATE user_notification_deliveries SET status='sending', locked_at=NOW() WHERE delivery_id=$1`, pushDelivery)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			errs[0] = n.store.finishChannelDelivery(ctx, channelDelivery, notificationID, "failed", notifyMaxAttempts, 500, "hook")
		})
		wg.Go(func() {
			<-start
			errs[1] = n.store.finishRealtimeDelivery(ctx, notificationID, time.Now(), func(tx *sql.Tx) error {
				return updateWebPushDelivery(ctx, tx, pushDelivery, "failed", 500, "push", time.Now(), time.Now())
			})
		})
		close(start)
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	if got := n.count(`
SELECT COUNT(*) FROM user_notification_deliveries d JOIN user_notifications m ON m.id = d.notification_id
WHERE m.username = $1 AND d.kind = 'email'`, alice); got != rounds {
		t.Fatalf("%d 条消息全部投递失败，应各补一封邮件，得到 %d", rounds, got)
	}
}

// TestIntegrationUserNotificationWorkers 运行真实的投递循环：入队即唤醒，不等轮询间隔；HA 备机不发送。
func TestIntegrationUserNotificationWorkers(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itnva", "")
	endpoint := "https://8.8.8.8/push/worker-" + n.suffix
	n.subscribe(auth, endpoint)
	n.setResponse(func(*http.Request) (int, string) { return http.StatusCreated, "" })
	pushed := func() bool { return len(n.takeOutbound(endpoint)) > 0 }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	standby := NewServer(n.srv.cfg, n.store)
	standby.cfg.HAEnabled, standby.cfg.HARole = true, "standby"
	standby.notifyHTTPClient, standby.notificationMailer = n.srv.notifyHTTPClient, n.srv.notificationMailer
	standby.StartUserNotificationWorkers(ctx)
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable, TargetUsername: alice, Title: "空卡"})
	time.Sleep(300 * time.Millisecond)
	if pushed() {
		t.Fatal("备机不应发送浏览器推送")
	}

	n.store.notificationQueued = n.srv.wakeAdminNotificationWorker
	n.srv.StartUserNotificationWorkers(ctx)
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable, TargetUsername: alice, Title: "空卡"})
	waitFor(t, "入队后立即推送", pushed)

	// 邮件要等合并时间；到期后同样由循环发出。
	n.exec(`UPDATE user_web_push_subscriptions SET enabled = FALSE WHERE username = $1`, alice)
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: alice, Title: "进程已终止"})
	if due := n.store.pendingUserDeliveryDueIn(context.Background(), userDeliveryKindEmail); due <= 0 || due > emailFallbackMergeDelay {
		t.Fatalf("邮件应在合并等待期内到期：%s", due)
	}
	n.exec(`UPDATE user_notification_deliveries SET next_attempt_at = NOW() WHERE kind = 'email' AND status = 'pending'`)
	n.srv.wakeAdminNotificationWorker()
	waitFor(t, "到期的邮件由循环发出", func() bool { return len(n.takeMails(alice)) == 1 })
}

func TestIntegrationWebPushLifecycle(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, aliceAuth := n.platformUser("itnwa", "")
	bob, bobAuth := n.platformUser("itnwb", "")
	const subscriptions = "/api/user/notifications/web-push/subscriptions"
	endpoint := "https://8.8.8.8/push/" + n.suffix + "-secret-token"

	var key struct {
		PublicKey string `json:"public_key"`
	}
	n.mustCall(http.MethodGet, "/api/user/notifications/web-push/vapid-key", aliceAuth, nil, http.StatusOK, "", &key)
	browser, sub := n.subscribe(aliceAuth, endpoint)
	if !sub.Enabled || sub.Service != "8.8.8.8" || len(sub.EndpointHash) != 64 {
		t.Fatalf("登记结果：%+v", sub)
	}
	// 推送地址与密钥相当于凭证，读取时不返回。
	_, raw := n.call(http.MethodGet, subscriptions, aliceAuth, nil)
	for _, secret := range []string{"secret-token", browser.p256dh(), browser.authKey()} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("订阅列表泄露了 %q：%s", secret, raw)
		}
	}
	if !n.inbox(aliceAuth, "").HasRealtimeChannel {
		t.Fatal("浏览器推送应算作实时通道")
	}
	if c, err := n.store.CountPersonalEventChannels(context.Background(), alice, NotifyEventUserGPUAvailable); err != nil || c != 1 {
		t.Fatalf("空卡提醒的通道数 %d err=%v", c, err)
	}

	// 推送内容由浏览器解密后与消息一致，VAPID 公钥就是页面拿到的那一个。
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserProcessKilled, TargetUsername: alice, Title: "进程已终止", Body: "节点：n1", LinkPath: "/user/balance"})
	n.settle(alice)
	sent := n.takeOutbound(endpoint)
	if len(sent) != 1 {
		t.Fatalf("应发出 1 个推送请求，得到 %d", len(sent))
	}
	claims, public, err := verifyTestVAPID(sent[0].header.Get("Authorization"))
	if err != nil || public != key.PublicKey || claims.Aud != "https://8.8.8.8" {
		t.Fatalf("VAPID：claims=%+v public 一致=%v err=%v", claims, public == key.PublicKey, err)
	}
	plain, err := browser.decrypt(sent[0].body)
	if err != nil {
		t.Fatal(err)
	}
	var msg webPushMessage
	if err := json.Unmarshal(plain, &msg); err != nil || msg.Title != "进程已终止" || msg.Body != "节点：n1" || msg.URL != "/user/balance" || msg.Silent || msg.Priority != NotifyPriorityCritical {
		t.Fatalf("推送内容 %s err=%v", plain, err)
	}
	if want := "gpuops-" + strconv.FormatInt(n.inbox(aliceAuth, "").Items[0].ID, 10); msg.Tag != want {
		t.Fatalf("tag=%s，期望 %s", msg.Tag, want)
	}

	// 429 / 5xx 会重试；重试前用户已在站内读过就不再推送。
	n.setResponse(func(*http.Request) (int, string) { return http.StatusTooManyRequests, "slow down" })
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUIdleReminder, TargetUsername: alice})
	n.settle(alice)
	n.expectDeliveries(alice, "推送服务限流", "web_push:sent", "web_push:pending")
	n.mark(aliceAuth, "read", map[string]any{"all": true})
	n.settle(alice)
	n.expectDeliveries(alice, "已在站内读过", "web_push:sent", "web_push:skipped")
	if got := len(n.takeOutbound(endpoint)); got != 1 {
		t.Fatalf("应只请求过一次，得到 %d", got)
	}

	// 推送服务答复 410：停用该订阅，不再算作实时通道，消息改发邮件。
	n.setResponse(func(*http.Request) (int, string) { return http.StatusGone, "" })
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "订阅失效"})
	n.settle(alice)
	n.settle(alice)
	n.expectDeliveries(alice, "订阅失效", "web_push:sent", "web_push:skipped", "web_push:failed", "email:sent")
	var list struct {
		Subscriptions []UserWebPushSubscription `json:"subscriptions"`
		Max           int                       `json:"max_subscriptions"`
	}
	n.mustCall(http.MethodGet, subscriptions, aliceAuth, nil, http.StatusOK, "", &list)
	if len(list.Subscriptions) != 1 || list.Subscriptions[0].Enabled || !strings.Contains(list.Subscriptions[0].LastError, "410") || list.Subscriptions[0].LastSuccessAt == nil || list.Max != webPushMaxPerUser {
		t.Fatalf("失效的订阅：%+v", list)
	}
	if n.inbox(aliceAuth, "").HasRealtimeChannel {
		t.Fatal("失效的订阅不应算作实时通道")
	}

	// 在同一浏览器重新开启会恢复原来的行；换账号登录后开启则归新账号，原账号不再收到。
	n.setResponse(func(*http.Request) (int, string) { return http.StatusCreated, "" })
	if _, again := n.subscribe(aliceAuth, endpoint); again.ID != sub.ID || !again.Enabled || again.LastError != "" {
		t.Fatalf("重新开启：%+v", again)
	}
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "转移前排队"})
	if _, taken := n.subscribe(bobAuth, endpoint); taken.ID != sub.ID {
		t.Fatalf("同一推送地址应只有一行：%+v", taken)
	}
	n.takeOutbound("")
	n.settle(alice)
	if sent := n.takeOutbound(endpoint); len(sent) != 0 {
		t.Fatal("alice 排队的消息不应发到已归 bob 的浏览器")
	}
	n.mustCall(http.MethodGet, subscriptions, aliceAuth, nil, http.StatusOK, "", &list)
	if len(list.Subscriptions) != 0 {
		t.Fatalf("alice 名下应没有订阅：%+v", list)
	}

	// 测试推送：逐个浏览器返回结果，15 秒内不能重复。
	var test struct {
		OK      bool                `json:"ok"`
		Sent    int                 `json:"sent"`
		Results []webPushTestResult `json:"results"`
		Error   string              `json:"error"`
	}
	const testPath = "/api/user/notifications/web-push/test"
	n.mustCall(http.MethodPost, testPath, aliceAuth, nil, http.StatusBadRequest, "", &test) // 没有订阅
	n.mustCall(http.MethodPost, testPath, bobAuth, map[string]any{"id": sub.ID}, http.StatusOK, "", &test)
	if !test.OK || test.Sent != 1 || len(test.Results) != 1 || test.Results[0].ID != sub.ID || test.Results[0].HTTPStatus != http.StatusCreated {
		t.Fatalf("测试推送：%+v", test)
	}
	n.mustCall(http.MethodPost, testPath, bobAuth, nil, http.StatusTooManyRequests, "", nil)

	// 数量上限只计启用的浏览器；已登记的浏览器再次开启不受影响。
	for i := 1; i < webPushMaxPerUser; i++ {
		n.subscribe(bobAuth, fmt.Sprintf("https://8.8.8.8/push/%s-%d", n.suffix, i))
	}
	extra := newTestBrowserSubscription(t).request("https://8.8.8.8/push/" + n.suffix + "-extra")
	n.mustCall(http.MethodPost, subscriptions, bobAuth, extra, http.StatusBadRequest, "", nil)
	n.subscribe(bobAuth, endpoint)
	n.exec(`UPDATE user_web_push_subscriptions SET enabled = FALSE WHERE username = $1 AND endpoint LIKE '%-1'`, bob)
	n.mustCall(http.MethodPost, subscriptions, bobAuth, extra, http.StatusOK, "", nil)

	// 只能移除自己的浏览器。
	path := fmt.Sprintf("%s/%d", subscriptions, sub.ID)
	n.mustCall(http.MethodDelete, path, aliceAuth, nil, http.StatusNotFound, "", nil)
	n.mustCall(http.MethodDelete, path, bobAuth, nil, http.StatusOK, "", nil)
	n.mustCall(http.MethodDelete, path, bobAuth, nil, http.StatusNotFound, "", nil)

	bad := newTestBrowserSubscription(t)
	for name, body := range map[string]any{
		"内网地址": bad.request("https://10.0.0.8/push"),
		"明文地址": bad.request("http://8.8.8.8/push"),
		"缺少密钥": map[string]any{"endpoint": endpoint},
	} {
		if code, raw := n.call(http.MethodPost, subscriptions, bobAuth, body); code != http.StatusBadRequest {
			t.Fatalf("%s：%d %s", name, code, raw)
		}
	}

	// 超级管理员不接收个人消息。
	admin := "itnwz" + n.suffix
	n.exec(`INSERT INTO admin_accounts(username, password_hash) VALUES ($1, 'x')`, admin)
	t.Cleanup(func() { _, _ = n.store.db.Exec(`DELETE FROM admin_accounts WHERE username=$1`, admin) })
	n.mustCall(http.MethodPost, subscriptions, n.sessionFor(admin, "admin"), bad.request("https://8.8.8.8/push/admin"), http.StatusForbidden, "", nil)
}

func TestIntegrationWebPushKeysGeneratedOnce(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	reset := func() {
		if _, err := store.db.Exec(`DELETE FROM app_settings WHERE key LIKE 'web_push_vapid_%'`); err != nil {
			t.Fatal(err)
		}
	}
	reset()
	if _, err := store.db.Exec(`INSERT INTO app_settings(key, value) VALUES ($1, 'mailto:real@example.com')`, appSettingWebPushSubject); err != nil {
		t.Fatal(err)
	}

	// 多个请求同时首次使用，相当于多个控制器共用一个数据库。
	const callers = 12
	results := make([]webPushKeys, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Go(func() {
			<-start
			results[i], errs[i] = store.EnsureWebPushKeys(ctx)
		})
	}
	close(start)
	wg.Wait()
	for i := range callers {
		if errs[i] != nil || results[i].Public != results[0].Public || results[i].Subject != "mailto:real@example.com" {
			t.Fatalf("第 %d 个：public=%s subject=%s err=%v", i, results[i].Public, results[i].Subject, errs[i])
		}
	}
	var public, private string
	if err := store.db.QueryRow(`SELECT (SELECT value FROM app_settings WHERE key=$1), (SELECT value FROM app_settings WHERE key=$2)`,
		appSettingWebPushPublicKey, appSettingWebPushPrivateKey).Scan(&public, &private); err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(private); err != nil || len(raw) != 32 || public != results[0].Public {
		t.Fatalf("保存的密钥：私钥 %d 字节 err=%v，公钥一致=%v", len(raw), err, public == results[0].Public)
	}

	// 已保存的私钥损坏时报错：悄悄换一把会让所有浏览器的订阅失效。
	if _, err := store.db.Exec(`UPDATE app_settings SET value='broken!' WHERE key=$1`, appSettingWebPushPrivateKey); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureWebPushKeys(ctx); err == nil {
		t.Fatal("私钥损坏应报错")
	}
	if got := store.db.QueryRow(`SELECT value FROM app_settings WHERE key=$1`, appSettingWebPushPrivateKey).Scan(&private); got != nil || private != "broken!" {
		t.Fatalf("不应覆盖已有的私钥：%q err=%v", private, got)
	}
	reset()
	if keys, err := store.EnsureWebPushKeys(ctx); err != nil || keys.Subject != defaultWebPushSubject {
		t.Fatalf("默认联系地址：%+v err=%v", keys.Subject, err)
	}
}

func TestIntegrationLowBalancePersonalNotification(t *testing.T) {
	n := newNotifyIntegration(t)
	ctx := context.Background()
	change := func(username string, prev, next float64) {
		t.Helper()
		if err := n.store.WithTx(ctx, func(tx *sql.Tx) error {
			return n.store.queueUserPointsLowBalanceNotificationTx(ctx, tx, username, prev, next)
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 没有绑定通道也会提醒；余额恢复之前不重复，恢复后重新布防。
	alice, aliceAuth := n.platformUser("itnla", "")
	change(alice, 300, 200)
	if got := n.inbox(aliceAuth, ""); got.Total != 0 || n.count(`SELECT COUNT(*) FROM user_notification_preferences WHERE username=$1`, alice) != 0 {
		t.Fatalf("没有跌破阈值时不应写入任何内容：%+v", got)
	}
	change(alice, 120, 90)
	change(alice, 90, 50)
	got := n.inbox(aliceAuth, "")
	if got.Total != 1 || got.Items[0].Title != "积分不足预警：当前余额 90.00 分（阈值 100）" || got.Items[0].LinkPath != "/user/balance" {
		t.Fatalf("低余额消息：%+v", got)
	}
	n.expectDeliveries(alice, "低余额", "email:pending")
	change(alice, 50, 500)
	change(alice, 500, 80)
	if got := n.inbox(aliceAuth, ""); got.Total != 2 {
		t.Fatalf("余额恢复后再次跌破应重新提醒：%+v", got)
	}

	// 同一次扣费已经排了积分余额预警邮件：收件箱照写，不发第二封。
	bob, bobAuth := n.platformUser("itnlb", "")
	t.Cleanup(func() { _, _ = n.store.db.Exec(`DELETE FROM points_balance_email_alerts WHERE username=$1`, bob) })
	n.exec(`INSERT INTO points_balance_email_alerts(username, threshold, balance) VALUES ($1, 100, 90)`, bob)
	change(bob, 120, 90)
	n.expectDeliveries(bob, "已有预警邮件", "email:skipped")
	if got := n.inbox(bobAuth, ""); got.Total != 1 {
		t.Fatalf("收件箱：%+v", got)
	}

	// 通知写入失败不影响扣费事务。
	tooLong := strings.Repeat("x", 60) // 超过 username 列宽
	if err := n.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := n.store.queueUserPointsLowBalanceNotificationTx(ctx, tx, tooLong, 120, 90); err == nil {
			return errors.New("超长用户名应写入失败")
		}
		_, err := tx.ExecContext(ctx, `UPDATE user_accounts SET real_name='扣费仍然提交' WHERE username=$1`, bob)
		return err
	}); err != nil {
		t.Fatalf("外层事务应仍可用：%v", err)
	}
	if n.count(`SELECT COUNT(*) FROM user_accounts WHERE username=$1 AND real_name='扣费仍然提交'`, bob) != 1 {
		t.Fatal("外层事务没有提交")
	}
}

func TestIntegrationNodeAccountMailSent(t *testing.T) {
	store := openIntegrationStore(t)
	username := "itnm" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { _, _ = store.db.Exec(`DELETE FROM account_provision_logs WHERE billing_username=$1`, username) })
	for _, row := range []struct {
		node string
		sent bool
		age  string
	}{{"sent", true, "1 hour"}, {"failed", false, "1 hour"}, {"old", true, "8 days"}} {
		if _, err := store.db.Exec(`
INSERT INTO account_provision_logs(billing_username, node_id, local_username, email, mail_sent, created_at)
VALUES ($1, $2, 'local', 'a@example.com', $3, NOW() - $4::interval)`, username, row.node, row.sent, row.age); err != nil {
			t.Fatal(err)
		}
	}
	for node, want := range map[string]bool{"sent": true, "failed": false, "old": false, "other": false} {
		if got, err := store.nodeAccountMailSent(context.Background(), username, node); err != nil || got != want {
			t.Fatalf("节点 %s：%v，期望 %v，err=%v", node, got, want, err)
		}
	}
}

func TestIntegrationNotificationPreferences(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itnpa", "")
	const path = "/api/user/notifications/preferences"
	var got struct {
		Preferences   UserNotificationPreferences `json:"preferences"`
		EmailFallback emailFallbackStatus         `json:"email_fallback"`
	}
	n.mustCall(http.MethodGet, path, auth, nil, http.StatusOK, "", &got)
	if p := got.Preferences; p.PointsLowThreshold != defaultUserPointsLowThresh || !p.EmailFallbackEnabled || p.EmailFallbackMinPriority != "high" ||
		got.EmailFallback != (emailFallbackStatus{Email: alice + "@example.com", SMTPConfigured: true, Effective: "high"}) {
		t.Fatalf("默认设置：%+v", got)
	}

	n.mustCall(http.MethodPut, path, auth, map[string]any{"points_low_threshold": 250}, http.StatusOK, "", &got)
	n.exec(`UPDATE user_notification_preferences SET points_low_armed = FALSE WHERE username = $1`, alice) // 已经提醒过
	n.mustCall(http.MethodPut, path, auth, map[string]any{"email_fallback_min_priority": "critical"}, http.StatusOK, "", &got)
	if p := got.Preferences; p.PointsLowThreshold != 250 || p.PointsLowArmed || p.EmailFallbackMinPriority != "critical" || !p.EmailFallbackEnabled || got.EmailFallback.Effective != "critical" {
		t.Fatalf("只改邮件设置时，阈值不变、已触发的预警不重新布防：%+v", got)
	}
	n.mustCall(http.MethodPut, path, auth, map[string]any{"email_fallback_enabled": false}, http.StatusOK, "", &got)
	if p := got.Preferences; p.EmailFallbackEnabled || p.EmailFallbackMinPriority != "critical" || got.EmailFallback.Effective != "off" {
		t.Fatalf("关闭邮件兜底：%+v", got)
	}
	n.mustCall(http.MethodPut, path, auth, map[string]any{"points_low_threshold": 0}, http.StatusOK, "", &got)
	if p := got.Preferences; p.PointsLowThreshold != 0 || !p.PointsLowArmed || p.EmailFallbackEnabled {
		t.Fatalf("改阈值会重新布防，其他设置不变：%+v", got)
	}
	for _, bad := range []map[string]any{{}, {"email_fallback_min_priority": "low"}, {"points_low_threshold": -1}, {"email_fallback_enabled": "yes"}} {
		n.mustCall(http.MethodPut, path, auth, bad, http.StatusBadRequest, "", nil)
	}
}

// 顶栏角标把未读公告数与未读个人消息数相加，公告状态接口因此要给出条数。
func TestIntegrationAnnouncementUnreadCount(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itnan", "")
	var ids []int
	t.Cleanup(func() {
		n.exec(`DELETE FROM announcements WHERE title LIKE $1`, alice+"%")
		n.exec(`DELETE FROM account_announcement_reads WHERE username = $1`, alice)
	})
	expect := func(when string, unread int) {
		t.Helper()
		var got AnnouncementReadStatus
		n.mustCall(http.MethodGet, "/api/announcements/status", auth, nil, http.StatusOK, "", &got)
		if got.UnreadCount != unread || got.HasUnread != (unread > 0) {
			t.Fatalf("%s：未读 %d（has_unread=%v），期望 %d", when, got.UnreadCount, got.HasUnread, unread)
		}
	}
	seen := func(body map[string]any) {
		t.Helper()
		n.mustCall(http.MethodPost, "/api/announcements/seen", auth, body, http.StatusOK, "", nil)
	}

	for i := range 3 {
		var id int
		if err := n.store.db.QueryRow(`INSERT INTO announcements(title, content) VALUES ($1, '正文') RETURNING announcement_id`,
			fmt.Sprintf("%s-%d", alice, i)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	var total int
	if err := n.store.db.QueryRow(`SELECT COUNT(*) FROM announcements`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	expect("从未看过公告", total)
	seen(map[string]any{"announcement_id": ids[0]})
	expect("看过第一条", 2)
	seen(map[string]any{})
	expect("全部看过", 0)
}

func TestIntegrationIMChannelAPI(t *testing.T) {
	n := newNotifyIntegration(t)
	const path = "/api/user/notifications/channels"
	event := NotifyEventUserPointsRequestReviewed
	type channelResp struct {
		Channel AdminNotificationChannelView `json:"channel"`
	}
	for i, tc := range []struct {
		channelType string
		config      map[string]any
		update      map[string]any // 编辑时密钥留空
		secret      string
		okReply     string
		badReply    string
	}{
		{"wecom", map[string]any{"webhook_url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-secret-1111"}, map[string]any{}, "wecom-secret", `{"errcode":0}`, `{"errcode":93000,"errmsg":"invalid"}`},
		{"feishu", map[string]any{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/feishu-secret-2222", "secret": "sign-3333"}, map[string]any{}, "feishu-secret", `{"code":0}`, `{"code":19001,"msg":"invalid"}`},
		{"dingtalk", map[string]any{"webhook_url": "https://oapi.dingtalk.com/robot/send?access_token=ding-secret-4444", "secret": "SEC5555"}, map[string]any{}, "ding-secret", `{"errcode":0}`, `{"errcode":300005,"errmsg":"invalid"}`},
		{"pushplus", map[string]any{"token": "pushplus-secret-6666"}, map[string]any{"topic": "lab"}, "pushplus-secret", `{"code":200}`, `{"code":903,"msg":"invalid"}`},
		{"serverchan", map[string]any{"send_key": "SCTsecret7777"}, map[string]any{}, "SCTsecret", `{"code":0}`, `{"code":40001,"message":"invalid"}`},
		{"ntfy", map[string]any{"server_url": "https://1.1.1.1", "topic": "ops", "token": "tk_secret8888"}, map[string]any{"server_url": "https://1.1.1.1", "topic": "ops2"}, "tk_secret", `{}`, ""},
	} {
		username, auth := n.platformUser(fmt.Sprintf("itnc%c", 'a'+i), "")
		body := func(config map[string]any) map[string]any {
			return map[string]any{"name": "我的通道", "channel_type": tc.channelType, "enabled": true, "subscribed_events": []string{event}, "config": config}
		}
		var created channelResp
		code, raw := n.call(http.MethodPost, path, auth, body(tc.config))
		if code != http.StatusOK || strings.Contains(string(raw), tc.secret) || json.Unmarshal(raw, &created) != nil {
			t.Fatalf("%s 创建：%d %s", tc.channelType, code, raw)
		}
		id := created.Channel.ChannelID
		saved, err := n.store.GetAdminNotificationChannelByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}

		// 只改主题等普通字段、密钥留空：原密钥保留，返回内容仍只有掩码。
		code, raw = n.call(http.MethodPut, fmt.Sprintf("%s/%d", path, id), auth, body(tc.update))
		if code != http.StatusOK || strings.Contains(string(raw), tc.secret) {
			t.Fatalf("%s 编辑：%d %s", tc.channelType, code, raw)
		}
		edited, err := n.store.GetAdminNotificationChannelByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if edited.Config.WebhookURL != saved.Config.WebhookURL || edited.Config.Secret != saved.Config.Secret ||
			edited.Config.Token != saved.Config.Token || edited.Config.SendKey != saved.Config.SendKey {
			t.Fatalf("%s 编辑后密钥没有保留", tc.channelType)
		}

		// 真实事件经后台投递送达；测试发送失败时返回平台给出的原因。
		n.setResponse(func(*http.Request) (int, string) { return http.StatusOK, tc.okReply })
		n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: username, Title: "积分申请已通过"})
		n.settle(username)
		n.expectDeliveries(username, tc.channelType+" 投递", tc.channelType+":sent")

		if tc.badReply != "" {
			n.setResponse(func(*http.Request) (int, string) { return http.StatusOK, tc.badReply })
		} else {
			n.setResponse(func(*http.Request) (int, string) { return http.StatusForbidden, `{"error":"invalid"}` })
		}
		code, raw = n.call(http.MethodPost, fmt.Sprintf("%s/%d/test", path, id), auth, map[string]any{"priority": "high"})
		if code != http.StatusBadRequest || !strings.Contains(string(raw), "invalid") || strings.Contains(string(raw), tc.secret) {
			t.Fatalf("%s 测试发送：%d %s", tc.channelType, code, raw)
		}
	}

	_, auth := n.platformUser("itncz", "")
	for name, config := range map[string]map[string]any{
		"wecom":    {"webhook_url": "https://10.0.0.8/send?key=a"},
		"dingtalk": {"webhook_url": "https://1.1.1.1/robot/send?access_token=a"},
		"ntfy":     {"server_url": "http://100.64.0.7", "topic": "ops"},
		"feishu":   {},
		"qq":       {"token": "x"},
	} {
		n.mustCall(http.MethodPost, path, auth, map[string]any{"name": "x", "channel_type": name, "subscribed_events": []string{event}, "config": config}, http.StatusBadRequest, "", nil)
	}
}

func TestIntegrationPruneUserNotifications(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, _ := n.platformUser("itnqa", "")
	bob, _ := n.platformUser("itnqb", "")
	insert := func(username, title, readAt, createdAt string) {
		n.exec(`
INSERT INTO user_notifications(username, event_type, title, read_at, created_at)
VALUES ($1, 'user.gpu.available', $2, NOW() - $3::interval, NOW() - $4::interval)`, username, title, sql.NullString{String: readAt, Valid: readAt != ""}, createdAt)
	}
	insert(alice, "很久以前已读", "95 days", "100 days")
	insert(alice, "很久以前未读", "", "100 days")
	insert(alice, "最近已读", "1 day", "2 days")
	n.exec(`
INSERT INTO user_notifications(username, event_type, title, created_at)
SELECT $1, 'user.gpu.available', 'm' || i, NOW() - i * INTERVAL '1 minute'
FROM generate_series(1, $2::int) i`, bob, userInboxKeepPerUser+7)
	n.exec(`
INSERT INTO user_web_push_subscriptions(username, endpoint, p256dh, auth, enabled, updated_at)
SELECT $1::text, 'https://8.8.8.8/' || $1::text || '/' || state, 'k', 'a', enabled, NOW() - age
FROM (VALUES ('dead', FALSE, INTERVAL '91 days'), ('recent', FALSE, INTERVAL '1 day'), ('live', TRUE, INTERVAL '200 days')) v(state, enabled, age)`, alice)

	n.exec(`
INSERT INTO user_notification_email_verifications(username, email, code_hash, expires_at, created_at)
SELECT $1::text, 'student@qq.com', state, NOW() - age, NOW() - age
FROM (VALUES ('old', INTERVAL '25 hours'), ('recent', INTERVAL '1 hour')) v(state, age)`, alice)

	if _, _, err := n.store.PruneUserNotifications(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1 AND code_hash='recent'`, alice); got != 1 ||
		n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1`, alice) != 1 {
		t.Fatal("只应删除一天前的验证码记录")
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1`, alice); got != 2 {
		t.Fatalf("只应删除 90 天前的已读消息，剩 %d 条", got)
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1 AND title='很久以前已读'`, alice); got != 0 {
		t.Fatal("90 天前的已读消息没有删除")
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1`, bob); got != userInboxKeepPerUser {
		t.Fatalf("每人保留最近 %d 条，得到 %d", userInboxKeepPerUser, got)
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notifications WHERE username=$1 AND title='m1'`, bob); got != 1 {
		t.Fatal("超出上限时应删除最旧的，而不是最新的")
	}
	if got := n.count(`SELECT COUNT(*) FROM user_web_push_subscriptions WHERE username=$1`, alice); got != 2 {
		t.Fatalf("只应删除失效超过 90 天的订阅，剩 %d 个", got)
	}
}

func TestIntegrationNotificationsFollowRenameAndDeletion(t *testing.T) {
	n := newNotifyIntegration(t)
	ctx := context.Background()
	old, oldAuth := n.platformUser("itnxa", "")
	renamed := "itnxz" + n.suffix
	t.Cleanup(func() {
		wsIntegrationCleanup(n.store, renamed)
		_, _ = n.store.db.Exec(`DELETE FROM deleted_user_accounts WHERE username=$1`, renamed)
	})
	event := NotifyEventUserPointsRequestReviewed
	n.addChannel(old, true, event)
	n.subscribe(oldAuth, "https://8.8.8.8/push/rename-"+n.suffix)
	n.mustCall(http.MethodPut, "/api/user/notifications/preferences", oldAuth, map[string]any{"points_low_threshold": 321, "email_fallback_min_priority": "normal"}, http.StatusOK, "", nil)
	boundEmail := "renamed-" + n.suffix + "@qq.com"
	n.bindEmail(oldAuth, boundEmail)
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: old, DedupeKey: "same-key", Title: "账号自己的消息"})
	// 新用户名恰好与某个本地账号同名，此前已有写给它的消息，且去重键相同。
	n.enqueue(AdminNotificationEvent{EventType: event, TargetUsername: renamed, DedupeKey: "same-key", Title: "同名本地账号的消息"})

	if err := n.store.WithTx(ctx, func(tx *sql.Tx) error { return renameUserWorkspaceRowsTx(ctx, tx, old, renamed) }); err != nil {
		t.Fatalf("改名失败：%v", err)
	}
	n.exec(`UPDATE user_accounts SET username=$2 WHERE username=$1`, old, renamed)
	auth := n.sessionFor(renamed, "user")
	got := n.inbox(auth, "")
	if got.Total != 1 || got.Items[0].Title != "账号自己的消息" || !got.HasRealtimeChannel || got.EmailFallback != "normal" {
		t.Fatalf("改名后的收件箱：%+v", got)
	}
	prefs, err := n.store.GetUserNotificationPreferences(ctx, renamed)
	if err != nil || prefs.PointsLowThreshold != 321 || prefs.verifiedNotificationEmail() != boundEmail {
		t.Fatalf("改名后的偏好：%+v err=%v", prefs, err)
	}
	n.settle(renamed)
	n.expectDeliveries(renamed, "改名前排队的投递仍应送达", "webhook:sent", "web_push:sent")

	tables := map[string]string{
		"user_notifications": "username", "user_web_push_subscriptions": "username",
		"user_notification_preferences": "username", "admin_notification_channels": "owner_username",
		"user_notification_email_verifications": "username",
	}
	for table, column := range tables {
		if got := n.count(`SELECT COUNT(*) FROM `+table+` WHERE `+column+`=$1`, old); got != 0 {
			t.Errorf("改名后 %s 仍有 %d 行旧用户名", table, got)
		}
	}
	if err := n.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := n.store.ArchiveUserAccountTx(ctx, tx, renamed, "it-admin", "集成测试")
		return err
	}); err != nil {
		t.Fatalf("删除账号失败：%v", err)
	}
	for table, column := range tables {
		if got := n.count(`SELECT COUNT(*) FROM `+table+` WHERE `+column+`=$1`, renamed); got != 0 {
			t.Errorf("删除账号后 %s 仍有 %d 行：同名新账号会收到旧账号的消息", table, got)
		}
	}
}
