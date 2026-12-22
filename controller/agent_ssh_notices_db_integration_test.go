package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// SSH 登录提醒接口的数据库集成测试：真实 PostgreSQL、真实 RouterWeb。需要 GPUOPS_TEST_DATABASE_URL。

// sshNotices 以节点 Agent 的身份请求接口；etag 非空时带上 If-None-Match。
func (n *notifyIntegration) sshNotices(nodeID string, etag string) (AgentSSHNoticesResponse, int, string) {
	n.t.Helper()
	res := getSSHNotices(n.t, n.web, nodeID, integrationAgentToken, "If-None-Match", etag)
	var out AgentSSHNoticesResponse
	if res.StatusCode == http.StatusOK {
		if err := json.Unmarshal([]byte(readTestBody(n.t, res)), &out); err != nil {
			n.t.Fatal(err)
		}
	}
	return out, res.StatusCode, res.Header.Get("ETag")
}

// localUsers 返回响应里的本地用户名，顺序不变。
func (r AgentSSHNoticesResponse) localUsers() []string {
	out := make([]string, 0, len(r.Users))
	for _, u := range r.Users {
		out = append(out, u.LocalUsername)
	}
	return out
}

// addMessage 直接写一条个人消息，age 为距今多久。
func (n *notifyIntegration) addMessage(username string, priority string, title string, age time.Duration, read bool) {
	n.t.Helper()
	now := time.Now()
	n.exec(`
INSERT INTO user_notifications(username, event_type, priority, title, body, link_path, created_at, read_at)
VALUES ($1, $2, $3, $4, $5, '/user/nodes', $6, CASE WHEN $7 THEN $8::timestamptz END)`,
		username, NotifyEventUserGPUAvailable, priority, title, "正文 "+title, now.Add(-age), read, now)
}

func TestIntegrationSSHNoticesMappingAndOrder(t *testing.T) {
	n := newNotifyIntegration(t)
	node, otherNode := "it-ssn1-"+n.suffix, "it-ssn2-"+n.suffix
	alice, _ := n.platformUser("itsna", "")
	bob, _ := n.platformUser("itsnb", "")
	carol, _ := n.platformUser("itsnc", "")
	erin, _ := n.platformUser("itsne", "")
	dave, _ := n.powerUser("itsnd", false, false)
	admin, ghost := "itsnx"+n.suffix, "itsng"+n.suffix
	n.exec(`INSERT INTO admin_accounts(username, password_hash) VALUES ($1, 'x')`, admin)
	t.Cleanup(func() {
		_, _ = n.store.db.Exec(`DELETE FROM admin_accounts WHERE username=$1`, admin)
		wsIntegrationCleanup(n.store, admin)
		wsIntegrationCleanup(n.store, ghost)
	})

	// alice 在本节点有两个本地账号，在另一节点用不同的本地用户名；dave 是高级用户。
	n.mapNode(node, "zz_alice", alice)
	n.mapNode(node, "alice_l", alice)
	n.mapNode(otherNode, "al2", alice)
	n.mapNode(node, "bob_l", bob) // 没有未读
	n.mapNode(otherNode, "carol_l", carol)
	n.mapNode(node, "dave_l", dave)
	n.mapNode(node, "admin_l", admin)
	n.mapNode(node, "ghost_l", ghost)

	n.addMessage(alice, NotifyPriorityLow, "低", time.Minute, false)
	n.addMessage(alice, NotifyPriorityNormal, "普通-旧", 9*time.Hour, false)
	n.addMessage(alice, NotifyPriorityNormal, "普通-新", 2*time.Minute, false)
	n.addMessage(alice, NotifyPriorityHigh, "重要", 48*time.Hour, false)
	n.addMessage(alice, NotifyPriorityCritical, "紧急-旧", 72*time.Hour, false)
	n.addMessage(alice, NotifyPriorityCritical, "紧急-新", 24*time.Hour, false)
	n.addMessage(alice, NotifyPriorityCritical, "紧急-已读", time.Second, true)
	n.addMessage(alice, NotifyPriorityNormal, "普通-最旧", 99*time.Hour, false)
	n.addMessage(bob, NotifyPriorityCritical, "bob 已读", time.Hour, true)
	n.addMessage(carol, NotifyPriorityHigh, "carol 的消息", time.Hour, false)
	n.addMessage(dave, NotifyPriorityNormal, "dave 的消息", time.Hour, false)
	n.addMessage(erin, NotifyPriorityHigh, "没有绑定节点", time.Hour, false)
	n.addMessage(admin, NotifyPriorityHigh, "超级管理员没有个人消息页", time.Hour, false)
	n.addMessage(ghost, NotifyPriorityHigh, "没有平台账号", time.Hour, false)

	got, code, _ := n.sshNotices(node, "")
	if code != http.StatusOK || got.NodeID != node || time.Since(got.GeneratedAt) > time.Minute {
		t.Fatalf("状态码 %d，响应 %+v", code, got)
	}
	if locals := got.localUsers(); !slices.Equal(locals, []string{"alice_l", "dave_l", "zz_alice"}) {
		t.Fatalf("账号 %v：应只含本节点已绑定、有未读且能在网页上读到消息的账号", locals)
	}
	for _, u := range []AgentSSHNoticeUser{got.Users[0], got.Users[2]} {
		titles := make([]string, 0)
		for _, m := range u.Notices {
			titles = append(titles, m.Title)
		}
		if want := []string{"紧急-新", "紧急-旧", "重要", "普通-新", "普通-旧"}; !slices.Equal(titles, want) || u.UnreadCount != 7 {
			t.Fatalf("%s：未读 %d（期望 7），消息 %v，期望 %v", u.LocalUsername, u.UnreadCount, titles, want)
		}
	}
	first := got.Users[0].Notices[0]
	if first.ID == 0 || first.Priority != NotifyPriorityCritical || first.EventType != NotifyEventUserGPUAvailable || first.Body != "正文 紧急-新" ||
		first.LinkPath != "/user/nodes" || (time.Since(first.CreatedAt)-24*time.Hour).Abs() > time.Minute {
		t.Fatalf("消息内容：%+v", first)
	}

	// 另一节点只看到绑定在那里的账号；没有任何绑定的节点得到空列表。
	other, _, _ := n.sshNotices(otherNode, "")
	if locals := other.localUsers(); !slices.Equal(locals, []string{"al2", "carol_l"}) {
		t.Fatalf("另一节点的账号 %v", locals)
	}
	if empty, code, _ := n.sshNotices("it-ssn3-"+n.suffix, ""); code != http.StatusOK || empty.Users == nil || len(empty.Users) != 0 {
		t.Fatalf("没有绑定的节点：状态码 %d，%+v", code, empty)
	}
}

func TestIntegrationSSHNoticesFollowInbox(t *testing.T) {
	n := newNotifyIntegration(t)
	node := "it-ssn4-" + n.suffix
	alice, auth := n.platformUser("itsnf", "")
	n.mapNode(node, "alice_l", alice)

	empty, _, emptyTag := n.sshNotices(node, "")
	if len(empty.Users) != 0 {
		t.Fatalf("没有消息时：%+v", empty)
	}

	n.enqueue(AdminNotificationEvent{
		EventType: NotifyEventUserProcessKilled, TargetUsername: alice, Title: "进程已终止", Body: strings.Repeat("长", 5000), LinkPath: "/user/balance",
	})
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserGPUAvailable, TargetUsername: alice, Title: "有空闲 GPU"})
	got, code, tag := n.sshNotices(node, emptyTag)
	if code != http.StatusOK || len(got.Users) != 1 || got.Users[0].UnreadCount != 2 || got.Users[0].Notices[0].Priority != NotifyPriorityCritical {
		t.Fatalf("新消息：状态码 %d，%+v", code, got)
	}
	if runes := utf8.RuneCountInString(got.Users[0].Notices[0].Body); runes != agentSSHNoticeBodyMaxRunes {
		t.Fatalf("正文应截到 %d 字，得到 %d", agentSSHNoticeBodyMaxRunes, runes)
	}

	// 接口只读：反复读取不改变已读状态，内容不变时为 304。
	if _, code, again := n.sshNotices(node, tag); code != http.StatusNotModified || again != tag {
		t.Fatalf("内容不变：状态码 %d，ETag %q → %q", code, tag, again)
	}
	if inbox := n.inbox(auth, ""); inbox.UnreadCount != 2 {
		t.Fatalf("读取横幅后网页未读数为 %d", inbox.UnreadCount)
	}

	// 网页上读掉一条，再全部读完。
	n.mark(auth, "read", map[string]any{"ids": []int64{got.Users[0].Notices[0].ID}})
	got, _, _ = n.sshNotices(node, tag)
	if len(got.Users) != 1 || got.Users[0].UnreadCount != 1 || len(got.Users[0].Notices) != 1 || got.Users[0].Notices[0].Title != "有空闲 GPU" {
		t.Fatalf("读掉一条之后：%+v", got)
	}
	n.mark(auth, "read", map[string]any{"all": true})
	if got, code, tag := n.sshNotices(node, tag); code != http.StatusOK || len(got.Users) != 0 || tag != emptyTag {
		t.Fatalf("全部已读之后：状态码 %d，%+v", code, got)
	}

	// 解绑后不再出现。
	n.addMessage(alice, NotifyPriorityHigh, "解绑之前", time.Minute, false)
	if got, _, _ := n.sshNotices(node, ""); len(got.Users) != 1 {
		t.Fatalf("解绑之前：%+v", got)
	}
	n.exec(`DELETE FROM user_node_accounts WHERE node_id=$1`, node)
	if got, _, _ := n.sshNotices(node, ""); len(got.Users) != 0 {
		t.Fatalf("解绑之后：%+v", got)
	}
}

func TestIntegrationSSHNoticesRealtimeChannel(t *testing.T) {
	n := newNotifyIntegration(t)
	node := "it-ssn5-" + n.suffix
	alice, auth := n.platformUser("itsnh", "")
	bob, bobAuth := n.platformUser("itsni", "")
	n.mapNode(node, "alice_l", alice)
	n.addMessage(alice, NotifyPriorityHigh, "未读", time.Minute, false)

	// 每一步都与网页收件箱给出的判断一致。
	expect := func(when string, want bool) {
		t.Helper()
		got, _, _ := n.sshNotices(node, "")
		if len(got.Users) != 1 || got.Users[0].HasRealtimeChannel != want {
			t.Fatalf("%s：%+v，期望 has_realtime_channel=%v", when, got.Users, want)
		}
		if web := n.inbox(auth, "").HasRealtimeChannel; web != want {
			t.Fatalf("%s：网页收件箱给出 %v，期望 %v", when, web, want)
		}
	}
	expect("没有通道", false)

	n.addChannel(bob, true, NotifyEventUserGPUAvailable)
	n.subscribe(bobAuth, fmt.Sprintf("https://8.8.8.8/push/bob-%s", n.suffix))
	expect("只有别人绑定了通道", false)

	ch := n.addChannel(alice, false, NotifyEventUserGPUAvailable)
	expect("通道已停用", false)
	n.exec(`UPDATE admin_notification_channels SET enabled = TRUE WHERE channel_id = $1`, ch.ChannelID)
	expect("通道已启用", true)
	n.exec(`UPDATE admin_notification_channels SET owner_role = 'power_user' WHERE channel_id = $1`, ch.ChannelID)
	expect("通道属于同名的另一角色", false)
	n.exec(`DELETE FROM admin_notification_channels WHERE channel_id = $1`, ch.ChannelID)

	_, sub := n.subscribe(auth, fmt.Sprintf("https://8.8.8.8/push/alice-%s", n.suffix))
	expect("已订阅浏览器推送", true)
	n.exec(`UPDATE user_web_push_subscriptions SET enabled = FALSE WHERE id = $1`, sub.ID)
	expect("浏览器推送已停用", false)
}
