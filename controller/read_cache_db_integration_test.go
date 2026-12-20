package main

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 共享快照缓存与 0100 索引的数据库集成测试：真实 PostgreSQL、真实 RouterWeb（会话、角色与 CSRF）。
// 重点是权限边界：缓存已被高权限用户填充后，其他人仍只能看到自己有权看到的节点，收回权限立即生效。
// 需要 GPUOPS_TEST_DATABASE_URL。

type cacheIntegration struct {
	*wsIntegration
	server *Server
	admin  wsAuth
}

// newCacheIntegration 的缓存时钟默认冻结，条目不会自然过期：能看到的变化只可能来自失效或不经缓存的读取。
func newCacheIntegration(t *testing.T) *cacheIntegration {
	t.Helper()
	e := newIntegrationEnv(t)
	cfg := e.server.cfg
	cfg.AuthSecret, cfg.SessionHours, cfg.AdminToken = wsIntegrationAuthSecret, 1, wsIntegrationAdminToken
	s := NewServer(cfg, e.store)
	frozen := time.Now()
	s.readCache.now = func() time.Time { return frozen }
	return &cacheIntegration{wsIntegration: &wsIntegration{integrationEnv: e, web: s.RouterWeb()}, server: s, admin: wsAuth{bearer: wsIntegrationAdminToken}}
}

func (w *cacheIntegration) nodes(path string, auth wsAuth) map[string]NodeStatus {
	w.t.Helper()
	var resp struct {
		Nodes []NodeStatus `json:"nodes"`
	}
	w.mustCall(http.MethodGet, path, auth, nil, http.StatusOK, "", &resp)
	out := map[string]NodeStatus{}
	for _, n := range resp.Nodes {
		out[n.NodeID] = n
	}
	return out
}

func TestReadCacheIntegrationPowerUserNodeACL(t *testing.T) {
	w := newCacheIntegration(t)
	open, restricted := "it-rc-open-"+w.suffix, "it-rc-acl-"+w.suffix
	w.seedNodeMetrics(open)
	w.seedNodeMetrics(restricted)
	t.Cleanup(func() { _, _ = w.store.db.Exec(`DELETE FROM node_view_acl WHERE node_id=$1`, restricted) })
	allowed, allowedAuth := w.powerUser("itrcp1", false, false)
	denied, deniedAuth := w.powerUser("itrcp2", false, false)
	_, userAuth := w.platformUser("itrcu", "")
	setACL := func(users ...string) {
		w.mustCall(http.MethodPost, "/api/admin/nodes/"+restricted+"/view-access", w.admin, map[string]any{"restricted": true, "allowed_power_users": users}, http.StatusOK, "", nil)
	}
	expect := func(when string, who string, auth wsAuth, want bool) {
		t.Helper()
		got := w.nodes("/api/admin/nodes?limit=2000", auth)
		if _, ok := got[open]; !ok {
			t.Errorf("%s：%s 看不到未设限的节点", when, who)
		}
		if _, ok := got[restricted]; ok != want {
			t.Errorf("%s：%s 能看到受限节点=%v，期望 %v", when, who, ok, want)
		}
	}

	setACL(allowed)
	// 管理员先填充缓存，再由两名高级用户读取；反过来管理员也不会拿到被过滤过的列表。
	for _, round := range []string{"首次", "命中缓存"} {
		expect(round, "管理员", w.admin, true)
		expect(round, "获授权的高级用户", allowedAuth, true)
		expect(round, "未授权的高级用户", deniedAuth, false)
		expect(round, "管理员（高级用户读取之后）", w.admin, true)
	}
	if code, body := w.call(http.MethodGet, "/api/admin/nodes", userAuth, nil); code != http.StatusUnauthorized || strings.Contains(string(body), restricted) {
		t.Errorf("普通用户：%d %s", code, body)
	}
	if code, body := w.call(http.MethodGet, "/api/admin/node-monitor", allowedAuth, nil); code != http.StatusForbidden || strings.Contains(string(body), restricted) {
		t.Errorf("集群总览仅限管理员：%d %s", code, body)
	}

	setACL(denied)
	expect("经接口调换授权后", "原获授权的高级用户", allowedAuth, false)
	expect("经接口调换授权后", "新获授权的高级用户", deniedAuth, true)

	// 绕过接口直接改库：缓存仍是热的，但可见性不进缓存，收回权限照样立即生效。
	expect("改库前", "管理员", w.admin, true)
	if _, err := w.store.db.Exec(`UPDATE node_view_acl SET power_username='someone-else' WHERE node_id=$1`, restricted); err != nil {
		t.Fatal(err)
	}
	expect("直接改库收回授权后", "高级用户", deniedAuth, false)
	expect("直接改库收回授权后", "管理员", w.admin, true)
}

// 管理员改完节点策略后立刻刷新列表，必须看到新值；用户看板也同步更新。
func TestReadCacheIntegrationReadYourWrites(t *testing.T) {
	w := newCacheIntegration(t)
	node := "it-rc-ryw-" + w.suffix
	w.seedNodeMetrics(node)
	alice, aliceAuth := w.platformUser("itrca", "")
	w.mapNode(node, "la"+w.suffix, alice)
	billing := func() bool {
		var live wsLiveResp
		w.mustCall(http.MethodGet, "/api/user/nodes/live", aliceAuth, nil, http.StatusOK, "", &live)
		if len(live.Nodes) != 1 {
			t.Fatalf("live=%+v", live)
		}
		return live.Nodes[0].BillingEnabled
	}
	if w.nodes("/api/admin/nodes", w.admin)[node].SSHGuardEnabled || !billing() {
		t.Fatal("初始状态不符合预期")
	}
	w.mustCall(http.MethodPost, "/api/admin/nodes/"+node+"/ssh-guard", w.admin, map[string]any{"enabled": true}, http.StatusOK, "", nil)
	for _, path := range []string{"/api/admin/nodes", "/api/admin/node-monitor"} {
		if !w.nodes(path, w.admin)[node].SSHGuardEnabled {
			t.Errorf("%s 在修改后仍返回旧的 SSH 拦截状态", path)
		}
	}
	w.mustCall(http.MethodPost, "/api/admin/nodes/"+node+"/points-intercept", w.admin, map[string]any{"enabled": false}, http.StatusOK, "", nil)
	if billing() {
		t.Error("关闭计费后用户看板仍显示旧状态")
	}
}

// 两名用户共用缓存时互不可见；绑定关系不经缓存；遥测变化最多延迟一个 TTL。
func TestReadCacheIntegrationLiveViewIsolationAndFreshness(t *testing.T) {
	w := newCacheIntegration(t)
	nodeA, nodeB := "it-rc-a-"+w.suffix, "it-rc-b-"+w.suffix
	w.seedNodeMetrics(nodeA)
	w.seedNodeMetrics(nodeB)
	alice, aliceAuth := w.platformUser("itrcia", "")
	bob, bobAuth := w.platformUser("itrcib", "")
	w.mapNode(nodeA, "la"+w.suffix, alice)
	w.mapNode(nodeB, "lb"+w.suffix, bob)
	live := func(auth wsAuth) ([]UserLiveNode, string) {
		var resp wsLiveResp
		_, raw := w.call(http.MethodGet, "/api/user/nodes/live", auth, nil)
		w.mustCall(http.MethodGet, "/api/user/nodes/live", auth, nil, http.StatusOK, "", &resp)
		return resp.Nodes, string(raw)
	}
	w.nodes("/api/admin/node-monitor", w.admin) // 管理员先把全部节点读进缓存
	for range 2 {
		for _, c := range []struct {
			auth       wsAuth
			own, other string
		}{{aliceAuth, nodeA, nodeB}, {bobAuth, nodeB, nodeA}} {
			nodes, raw := live(c.auth)
			if len(nodes) != 1 || nodes[0].NodeID != c.own || strings.Contains(raw, c.other) {
				t.Fatalf("应只看到 %s：%s", c.own, raw)
			}
			for _, secret := range []string{"10.20.30.40", "aa:bb:cc", "SECRET", "secret_ssh_user"} {
				if strings.Contains(raw, secret) {
					t.Fatalf("缓存的原始数据泄漏了 %q", secret)
				}
			}
		}
	}

	// 新的上报：TTL 内仍是旧值，过期后更新。
	data := w.report(nodeA, "rc-r2-"+w.suffix, "ws-sess-"+nodeA, time.Now().Add(time.Second))
	data.Users, data.MonitorMetricsAvailable, data.HostCPUPercent, data.HostMemoryTotalMB = []UserProcess{}, true, 77.5, 512000
	if code, body := w.post(data); code != http.StatusOK {
		t.Fatalf("上报失败：%d %s", code, body)
	}
	if nodes, _ := live(aliceAuth); nodes[0].HostCPUPercent != 12.5 {
		t.Fatalf("有效期内应返回缓存：%v", nodes[0].HostCPUPercent)
	}
	later := time.Now().Add(clusterSnapshotTTL + time.Second)
	w.server.readCache.now = func() time.Time { return later }
	if nodes, _ := live(aliceAuth); nodes[0].HostCPUPercent != 77.5 {
		t.Fatalf("过期后应返回新上报：%v", nodes[0].HostCPUPercent)
	}

	// 解绑直接改库，缓存仍是热的：看板立即不再显示该节点。
	if _, err := w.store.db.Exec(`DELETE FROM user_node_accounts WHERE node_id=$1 AND billing_username=$2`, nodeA, alice); err != nil {
		t.Fatal(err)
	}
	if nodes, raw := live(aliceAuth); len(nodes) != 0 {
		t.Fatalf("解绑后仍可见：%s", raw)
	}
}

func TestPendingNotificationDueInIntegration(t *testing.T) {
	w := newCacheIntegration(t)
	username, _ := w.platformUser("itrcn", "")
	var channelID, deliveryID int64
	if err := w.store.db.QueryRow(`
INSERT INTO admin_notification_channels(name, channel_type, scope, owner_role, owner_username, subscribed_events)
VALUES ('rc', 'webhook', 'personal', 'user', $1, ARRAY[$2]) RETURNING channel_id`, username, NotifyEventUserPointsLowBalance).Scan(&channelID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = w.store.db.Exec(`DELETE FROM admin_notification_channels WHERE channel_id=$1`, channelID)
		_, _ = w.store.db.Exec(`DELETE FROM user_notification_preferences WHERE username=$1`, username)
	})
	if err := w.store.db.QueryRow(`
INSERT INTO admin_notification_deliveries(channel_id, event_type, title, body, status, next_retry_at)
VALUES ($1, $2, 't', 'b', 'pending', NOW() + INTERVAL '4 seconds') RETURNING delivery_id`, channelID, NotifyEventUserPointsLowBalance).Scan(&deliveryID); err != nil {
		t.Fatal(err)
	}
	// 测试库里可能还有其他用例留下的待投递通知，因此只断言不晚于本条。
	if got := w.server.pendingNotificationDueIn(t.Context()); got <= 0 || got > 4*time.Second {
		t.Errorf("dueIn=%s，应在 (0, 4s] 内", got)
	}
	if _, err := w.store.db.Exec(`UPDATE admin_notification_deliveries SET next_retry_at = NOW() - INTERVAL '1 minute' WHERE delivery_id=$1`, deliveryID); err != nil {
		t.Fatal(err)
	}
	if got := w.server.pendingNotificationDueIn(t.Context()); got <= 0 || got > time.Second {
		t.Errorf("已到期的通知应尽快重试：%s", got)
	}
	if _, err := w.store.db.Exec(`DELETE FROM admin_notification_deliveries WHERE delivery_id=$1`, deliveryID); err != nil {
		t.Fatal(err)
	}

	// 低余额通知在扣费事务内入队：提交前就已唤醒投递，提交后可以取到。
	select {
	case <-w.server.notifyWakeCh:
	default:
	}
	if err := w.store.WithTx(t.Context(), func(tx *sql.Tx) error {
		return w.store.queueUserPointsLowBalanceNotificationTx(t.Context(), tx, username, 500, 10)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.server.notifyWakeCh:
	default:
		t.Error("事务内入队后没有唤醒通知投递")
	}
	var queued int
	if err := w.store.db.QueryRow(`SELECT COUNT(*) FROM admin_notification_deliveries WHERE channel_id=$1 AND status='pending' AND next_retry_at <= NOW()`, channelID).Scan(&queued); err != nil || queued != 1 {
		t.Errorf("入队条数=%d err=%v", queued, err)
	}
}

func TestPerformanceIndexesMigrationIntegration(t *testing.T) {
	store := openIntegrationStore(t)
	definition := func() string {
		var def string
		if err := store.db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE tablename='usage_records' AND indexname='idx_usage_username_timestamp'`).Scan(&def); err != nil {
			t.Fatalf("索引不存在：%v", err)
		}
		return def
	}
	before := definition()
	if !strings.Contains(before, `(username, "timestamp" DESC)`) {
		t.Fatalf("索引定义不符：%s", before)
	}
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0100_performance_indexes.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := store.db.Exec(string(raw)); err != nil {
			t.Fatalf("重复执行失败：%v", err)
		}
	}
	if after := definition(); after != before {
		t.Fatalf("重复执行改变了索引：%s → %s", before, after)
	}
}
