package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// 空卡提醒（0098）、SSH 公钥自助同步（0098）与容量趋势（0099）的数据库集成测试：真实 PostgreSQL、真实 RouterWeb。
// 需要 GPUOPS_TEST_DATABASE_URL。

func TestIntegrationMigrations0098And0099AreIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0098_gpu_watch_and_ssh_keys.sql", "0099_node_gpu_daily_usage.sql"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		for pass := range 2 {
			if _, err := store.db.Exec(string(raw)); err != nil {
				t.Fatalf("重复执行 %s（第 %d 次）失败：%v", name, pass+1, err)
			}
		}
	}
	var n int
	if err := store.db.QueryRow(`
SELECT COUNT(*) FROM pg_indexes
WHERE indexname IN ('idx_user_gpu_watches_user', 'idx_user_gpu_watches_active_target', 'uq_user_gpu_watches_active',
                    'uq_user_ssh_public_keys_fingerprint', 'uq_node_action_jobs_active_ssh_keys', 'node_gpu_daily_usage_pkey')`).Scan(&n); err != nil || n != 6 {
		t.Fatalf("索引：n=%d err=%v", n, err)
	}
}

func (w *wsIntegration) cleanupSelfService(username string) {
	w.t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM user_gpu_watches WHERE billing_username=$1`,
			`DELETE FROM user_ssh_public_keys WHERE billing_username=$1`,
			`DELETE FROM node_action_jobs WHERE billing_username=$1`,
			`DELETE FROM admin_notification_channels WHERE owner_username=$1`,
		} {
			_, _ = w.store.db.Exec(q, username)
		}
	})
}

// gpuReport 上报一次逐卡指标：busy 中的卡被 occupant 占用，其余空闲。
func (w *wsIntegration) gpuReport(nodeID string, seq int, occupant string, busy ...int) {
	w.t.Helper()
	data := w.report(nodeID, fmt.Sprintf("ss-%s-%d", nodeID, seq), "ss-sess-"+nodeID, time.Now())
	data.MonitorMetricsAvailable, data.GPUModel, data.GPUCount = true, "A100", 4
	for i := range 4 {
		d := GPUDeviceStatus{Index: int32(i), Name: "A100", MemoryUsedMB: 10, MemoryTotalMB: 81920}
		for _, b := range busy {
			if b == i {
				d.ComputeProcesses, d.MemoryUsedMB = 1, 40000
				data.Users = append(data.Users, UserProcess{Username: occupant, PID: int32(1000 + i), Command: "python train.py", GPUUsage: []GPUUsage{{GPUID: int32(i), GPUModel: "A100", MemoryMB: 40000}}})
			}
		}
		data.GPUDevices = append(data.GPUDevices, d)
	}
	if code, body := w.post(data); code != http.StatusOK {
		w.t.Fatalf("上报失败：%d %s", code, body)
	}
}

// waitFor 等待后台评估写库；上报响应不等待它。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("等待超时：%s", what)
}

func TestIntegrationGPUWatchFromReportToDelivery(t *testing.T) {
	w := newWSIntegration(t)
	node, other := "it-gw-"+w.suffix, "it-gx-"+w.suffix
	alice, aliceAuth := w.platformUser("itgwa", "")
	bob, bobAuth := w.platformUser("itgwb", "")
	w.cleanupSelfService(alice)
	w.cleanupSelfService(bob)
	t.Cleanup(func() {
		for _, id := range []string{node, other} {
			_, _ = w.store.db.Exec(`DELETE FROM usage_records WHERE node_id=$1`, id)
			_, _ = w.store.db.Exec(`DELETE FROM usage_daily_summaries WHERE node_id=$1`, id)
		}
	})
	w.mapNode(node, "la"+w.suffix, alice)
	w.mapNode(node, "lb"+w.suffix, bob)
	seq := 0
	report := func(nodeID string, busy ...int) {
		seq++
		w.gpuReport(nodeID, seq, "lb"+w.suffix, busy...)
	}
	// 评估在上报响应之后进行：等它推进到本次上报再发下一次，保证“连续两次”的含义明确。
	evaluated := func(nodeID string) time.Time {
		w.server.gpuWatches.mu.Lock()
		defer w.server.gpuWatches.mu.Unlock()
		return w.server.gpuWatches.lastSeen[nodeID]
	}
	step := func(nodeID string, busy ...int) {
		t.Helper()
		before := evaluated(nodeID)
		report(nodeID, busy...)
		waitFor(t, "评估完成", func() bool { return evaluated(nodeID).After(before) })
	}
	step(node, 0, 1, 2, 3)
	report(other)

	// alice 有一条订阅了该事件的个人通道，bob 的通道没有订阅。
	var channelID int64
	if err := w.store.db.QueryRow(`
INSERT INTO admin_notification_channels(name, channel_type, scope, owner_role, owner_username, subscribed_events, config_json)
VALUES ('it', 'webhook', 'personal', 'user', $1, ARRAY['user.gpu.available'], '{"url":"https://hooks.example.invalid/x"}') RETURNING channel_id`, alice).Scan(&channelID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.db.Exec(`
INSERT INTO admin_notification_channels(name, channel_type, scope, owner_role, owner_username, subscribed_events, config_json)
VALUES ('it', 'webhook', 'personal', 'user', $1, ARRAY['user.process.killed'], '{"url":"https://hooks.example.invalid/y"}')`, bob); err != nil {
		t.Fatal(err)
	}

	type watchResp struct {
		Watch UserGPUWatch `json:"watch"`
	}
	body := func(targetType, value string, n int) map[string]any {
		return map[string]any{"target_type": targetType, "target_value": value, "min_free_gpus": n}
	}
	var byNode, byModel, bobWatch watchResp
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", aliceAuth, body("node", node, 2), http.StatusOK, "", &byNode)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", aliceAuth, body("gpu_model", "a100", 4), http.StatusOK, "", &byModel)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", bobAuth, body("node", node, 1), http.StatusOK, "", &bobWatch)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", aliceAuth, body("node", node, 2), http.StatusConflict, "gpu_watch_duplicate", nil)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", aliceAuth, body("node", other, 1), http.StatusForbidden, "node_not_mapped", nil)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", wsAuth{cookie: aliceAuth.cookie}, body("node", node, 3), http.StatusForbidden, "", nil) // 缺 CSRF

	deliveries := func() int {
		return w.count(`SELECT COUNT(*) FROM admin_notification_deliveries WHERE channel_id=$1`, channelID)
	}
	status := func(id int64) string {
		var v string
		if err := w.store.db.QueryRow(`SELECT status FROM user_gpu_watches WHERE id=$1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	step(node, 0)       // 空闲 3 张：第一次满足
	step(node, 0, 1, 2) // 空闲 1 张：alice 的节点订阅中断，bob 的继续（第二次）
	waitFor(t, "bob 触发", func() bool { return status(bobWatch.Watch.ID) == "triggered" })
	if status(byNode.Watch.ID) != "active" || deliveries() != 0 {
		t.Fatalf("alice 的订阅不应触发：%s", status(byNode.Watch.ID))
	}
	step(node, 0)
	step(node, 0)
	waitFor(t, "alice 触发", func() bool { return deliveries() == 1 })
	step(node, 0)
	step(node, 0)
	if deliveries() != 1 || status(byModel.Watch.ID) != "active" {
		t.Fatalf("每条订阅只通知一次、型号订阅需要 4 张：%d 条 %s", deliveries(), status(byModel.Watch.ID))
	}
	var dedupe, priority, title, payload string
	if err := w.store.db.QueryRow(`SELECT dedupe_key, priority, title, payload_json::text FROM admin_notification_deliveries WHERE channel_id=$1`, channelID).Scan(&dedupe, &priority, &title, &payload); err != nil {
		t.Fatal(err)
	}
	if dedupe != fmt.Sprintf("user_gpu_watch:%d", byNode.Watch.ID) || priority != "normal" || !strings.Contains(title, "有 3 张空闲 GPU") || !strings.Contains(payload, `"link_path": "/user/nodes"`) {
		t.Fatalf("投递内容：%s %s %s %s", dedupe, priority, title, payload)
	}

	var list struct {
		Watches            []UserGPUWatch `json:"watches"`
		ActiveCount        int            `json:"active_count"`
		NotifyChannelCount int            `json:"notify_channel_count"`
	}
	w.mustCall(http.MethodGet, "/api/user/gpu-watches", aliceAuth, nil, http.StatusOK, "", &list)
	if len(list.Watches) != 2 || list.ActiveCount != 1 || list.NotifyChannelCount != 1 || list.Watches[0].ID != byModel.Watch.ID ||
		list.Watches[1].TriggeredNodeID != node || list.Watches[1].TriggeredFreeGPUs != 3 || list.Watches[1].TriggeredAt == nil || time.Since(*list.Watches[1].TriggeredAt).Abs() > time.Minute {
		t.Fatalf("列表：%+v", list)
	}
	w.mustCall(http.MethodGet, "/api/user/gpu-watches", bobAuth, nil, http.StatusOK, "", &list)
	if len(list.Watches) != 1 || list.NotifyChannelCount != 0 {
		t.Fatalf("bob 的通道没有订阅该事件：%+v", list)
	}

	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/gpu-watches/%d", byModel.Watch.ID), bobAuth, nil, http.StatusNotFound, "not_found", nil)
	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/gpu-watches/%d", byModel.Watch.ID), aliceAuth, nil, http.StatusOK, "", nil)
	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/gpu-watches/%d", byNode.Watch.ID), aliceAuth, nil, http.StatusOK, "", nil)
	if status(byModel.Watch.ID) != "cancelled" || w.count(`SELECT COUNT(*) FROM user_gpu_watches WHERE id=$1`, byNode.Watch.ID) != 0 {
		t.Fatal("取消保留记录，移除已触发的记录则删除")
	}
	step(node)
	step(node)
	if deliveries() != 1 {
		t.Fatal("已取消的订阅不能再触发")
	}
}

func TestIntegrationGPUWatchStoreConcurrencyAndRelease(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	user := fmt.Sprintf("itgwc%x", time.Now().UnixNano()&0xffffffffff)
	t.Cleanup(func() { _, _ = store.db.Exec(`DELETE FROM user_gpu_watches WHERE billing_username=$1`, user) })
	now := time.Now()
	in := func(n int) UserGPUWatch {
		return UserGPUWatch{BillingUsername: user, TargetType: "node", TargetValue: "n1", MinFreeGPUs: n}
	}
	// 早已结束的订阅在新建时清理。
	if _, err := store.db.Exec(`INSERT INTO user_gpu_watches(billing_username, target_type, target_value, min_free_gpus, status, updated_at) VALUES ($1, 'node', 'n0', 1, 'cancelled', NOW() - INTERVAL '31 days'), ($1, 'node', 'n0', 1, 'cancelled', NOW() - INTERVAL '29 days')`, user); err != nil {
		t.Fatal(err)
	}

	// 20 个并发请求：同一条件只成功一次，总数不越过上限。
	var wg sync.WaitGroup
	var mu sync.Mutex
	var created []UserGPUWatch
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w, err := store.CreateUserGPUWatch(ctx, in(i%10+1), now, checkGPUWatchQuota); err == nil {
				mu.Lock()
				created = append(created, w)
				mu.Unlock()
			} else if !errors.Is(err, errGPUWatchDuplicate) && !errors.Is(err, errGPUWatchLimitReached) {
				t.Errorf("意外错误：%v", err)
			}
		}()
	}
	wg.Wait()
	var rows, active int
	if err := store.db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE status='active') FROM user_gpu_watches WHERE billing_username=$1`, user).Scan(&rows, &active); err != nil || active != gpuWatchMaxActivePerUser || rows != active+1 || len(created) != active {
		t.Fatalf("active=%d rows=%d created=%d err=%v", active, rows, len(created), err)
	}

	id := created[0].ID
	claimedAt := now.Truncate(time.Microsecond)
	results := make(chan bool, 10)
	for range 10 {
		go func() {
			ok, err := store.ClaimUserGPUWatch(ctx, id, "n1", 3, claimedAt)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	wins := 0
	for range 10 {
		if <-results {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("并发触发只能成功一次：%d", wins)
	}
	if err := store.ReleaseUserGPUWatch(ctx, id, claimedAt.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.ClaimUserGPUWatch(ctx, id, "n1", 3, claimedAt); ok {
		t.Fatal("触发时间不符时不能撤销")
	}
	if err := store.ReleaseUserGPUWatch(ctx, id, claimedAt); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimUserGPUWatch(ctx, id, "n2", 4, claimedAt); !ok || err != nil {
		t.Fatalf("撤销后可以再次触发：%v %v", ok, err)
	}
}

// ---------- SSH 公钥 ----------

type sshKeysResp struct {
	Keys    []UserSSHKey           `json:"keys"`
	Targets []UserSSHKeySyncTarget `json:"targets"`
}

func (w *wsIntegration) sshKeys(auth wsAuth) sshKeysResp {
	w.t.Helper()
	var out sshKeysResp
	w.mustCall(http.MethodGet, "/api/user/ssh-keys", auth, nil, http.StatusOK, "", &out)
	return out
}

func (w *wsIntegration) addSSHKey(auth wsAuth, line string, sync bool) UserSSHKey {
	w.t.Helper()
	var out struct {
		Key UserSSHKey `json:"key"`
	}
	w.mustCall(http.MethodPost, "/api/user/ssh-keys", auth, map[string]any{"public_key": line, "sync": sync}, http.StatusOK, "", &out)
	return out.Key
}

// lease 以节点身份拉取动作，经由真实的 /api/node/actions。
func (w *wsIntegration) lease(nodeID string) []Action {
	w.t.Helper()
	rec := serve(w.web, http.MethodGet, "/api/node/actions?node_id="+nodeID, nil, map[string]string{"X-Agent-Token": integrationAgentToken})
	if rec.Code != http.StatusOK {
		w.t.Fatalf("拉取动作失败：%d %s", rec.Code, rec.Body.String())
	}
	var resp ControllerResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		w.t.Fatal(err)
	}
	return resp.Actions
}

func (w *wsIntegration) ack(nodeID string, act Action, actionErr string) string {
	w.t.Helper()
	raw, _ := json.Marshal(map[string]any{"node_id": nodeID, "action_token": act.ActionToken, "success": actionErr == "", "error": actionErr})
	rec := serve(w.web, http.MethodPost, fmt.Sprintf("/api/node/actions/%d/result", act.ActionID), raw, map[string]string{"X-Agent-Token": integrationAgentToken})
	if rec.Code != http.StatusOK {
		w.t.Fatalf("回执失败：%d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func (w *wsIntegration) expireLeases(nodeID string) {
	w.t.Helper()
	if _, err := w.store.db.Exec(`UPDATE node_action_jobs SET lease_until=NOW()-INTERVAL '1 second', next_attempt_at=NOW()-INTERVAL '1 second' WHERE node_id=$1 AND status IN ('pending','leased')`, nodeID); err != nil {
		w.t.Fatal(err)
	}
}

func TestIntegrationSSHKeySyncLifecycle(t *testing.T) {
	w := newWSIntegration(t)
	nodeA, nodeB := "it-ska-"+w.suffix, "it-skb-"+w.suffix
	alice, aliceAuth := w.platformUser("itska", "")
	bob, bobAuth := w.platformUser("itskb", "")
	w.cleanupSelfService(alice)
	w.cleanupSelfService(bob)
	local := "la" + w.suffix
	w.mapNode(nodeA, local, alice)
	w.mapNode(nodeB, local, alice)
	w.mapNode(nodeA, "lb"+w.suffix, bob)
	w.seedNodeMetrics(nodeA)
	k1, k2 := testEd25519AuthorizedKey(t), testEd25519AuthorizedKey(t)

	states := func() map[string]string {
		out := map[string]string{}
		for _, target := range w.sshKeys(aliceAuth).Targets {
			out[target.NodeID] = target.State
		}
		return out
	}
	expectStates := func(what, a, b string) {
		t.Helper()
		if got := states(); got[nodeA] != a || got[nodeB] != b {
			t.Fatalf("%s：%v，期望 %s / %s", what, got, a, b)
		}
	}

	first := w.addSSHKey(aliceAuth, k1+" laptop", false)
	if first.Label != "laptop" || first.PublicKey != k1 {
		t.Fatalf("添加：%+v", first)
	}
	expectStates("只保存不同步", "never", "never")
	if got := w.sshKeys(aliceAuth).Targets[0]; !got.NodeOnline {
		t.Fatalf("刚上报过的节点应在线：%+v", got)
	}
	w.mustCall(http.MethodPost, "/api/user/ssh-keys", aliceAuth, map[string]any{"public_key": k1}, http.StatusConflict, "ssh_key_duplicate", nil)
	if len(w.lease(nodeA)) != 0 {
		t.Fatal("没有同步时不应有动作")
	}

	// 只同步一个节点；任务只发给 alice 的本地账号。
	w.mustCall(http.MethodPost, "/api/user/ssh-keys/sync", aliceAuth, map[string]any{"node_ids": []string{nodeA}}, http.StatusOK, "", nil)
	expectStates("排入后", "queued", "never")
	acts := w.lease(nodeA)
	if len(acts) != 1 || acts[0].Type != "sync_ssh_keys" || acts[0].Username != local || !reflect.DeepEqual(acts[0].SSHPublicKeys, []string{k1}) || acts[0].ActionID <= 0 || acts[0].ActionToken == "" {
		t.Fatalf("下发的动作：%+v", acts)
	}
	if len(w.lease(nodeA)) != 0 {
		t.Fatal("租约期内不能重复投递")
	}
	if body := w.ack(nodeA, acts[0], ""); !strings.Contains(body, `"accepted":true`) {
		t.Fatal(body)
	}
	expectStates("回执成功", "synced", "never")
	// 公钥同步成功不触发 force_sync：额外上报会让该节点的用户多计一分钟费用。
	if extra := w.lease(nodeA); len(extra) != 0 {
		t.Fatalf("不应追加 force_sync：%+v", extra)
	}

	// 执行期间又改了公钥：旧回执作废，租约到期后投递最新内容；同一账号始终只有一个活动任务。
	w.mustCall(http.MethodPost, "/api/user/ssh-keys/sync", aliceAuth, map[string]any{"node_ids": []string{nodeA}}, http.StatusOK, "", nil)
	stale := w.lease(nodeA)[0]
	second := w.addSSHKey(aliceAuth, k2, true)
	if n := w.count(`SELECT COUNT(*) FROM node_action_jobs WHERE node_id=$1 AND billing_username=$2 AND action_type='sync_ssh_keys' AND status IN ('pending','leased')`, nodeA, alice); n != 1 {
		t.Fatalf("活动任务应合并为 1 个：%d", n)
	}
	if body := w.ack(nodeA, stale, ""); !strings.Contains(body, `"accepted":false`) {
		t.Fatalf("旧令牌的回执不能完成新任务：%s", body)
	}
	if len(w.lease(nodeA)) != 0 {
		t.Fatal("旧租约到期前不能投递新内容，避免两次写入交错")
	}
	w.expireLeases(nodeA)
	acts = w.lease(nodeA)
	if len(acts) != 1 || !reflect.DeepEqual(acts[0].SSHPublicKeys, []string{k1, k2}) {
		t.Fatalf("应投递最新的两把公钥：%+v", acts)
	}
	w.ack(nodeA, acts[0], "")
	expectStates("两把公钥", "synced", "queued")

	// 失败重试到上限后标记失败，错误原样可见。
	for range durableNodeActionAttempts[sshKeySyncActionType] {
		w.expireLeases(nodeB)
		acts = w.lease(nodeB)
		if len(acts) != 1 {
			t.Fatalf("nodeB 应有动作：%+v", acts)
		}
		w.ack(nodeB, acts[0], ".ssh 是符号链接或不是目录，已拒绝写入")
	}
	expectStates("nodeB 失败", "synced", "failed")
	if targets := w.sshKeys(aliceAuth).Targets; !strings.Contains(targets[1].LastError, "符号链接") || targets[1].SyncedAt != nil {
		t.Fatalf("失败原因：%+v", targets[1])
	}

	// 删除公钥但不同步：节点上仍是旧列表。
	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/ssh-keys/%d", second.ID), bobAuth, nil, http.StatusNotFound, "not_found", nil)
	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/ssh-keys/%d", second.ID), aliceAuth, nil, http.StatusOK, "", nil)
	expectStates("删除后未同步", "outdated", "failed")
	w.mustCall(http.MethodDelete, fmt.Sprintf("/api/user/ssh-keys/%d?sync=1", first.ID), aliceAuth, nil, http.StatusOK, "", nil)
	acts = w.lease(nodeA)
	if len(acts) != 1 || acts[0].SSHPublicKeys == nil || len(acts[0].SSHPublicKeys) != 0 {
		t.Fatalf("清空时必须下发空列表而不是缺失字段：%#v", acts)
	}
	w.ack(nodeA, acts[0], "")
	expectStates("清空后", "synced", "queued")

	// 解绑后任务取消，目标不再列出。
	if err := w.store.DeleteUserNodeAccountWithAudit(context.Background(), nodeB, local, alice, "it", "it", "it"); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT COUNT(*) FROM node_action_jobs WHERE node_id=$1 AND status='cancelled'`, nodeB); n != 1 || len(w.sshKeys(aliceAuth).Targets) != 1 || len(w.lease(nodeB)) != 0 {
		t.Fatalf("解绑后的任务：cancelled=%d", n)
	}
}

// 开通任务会整份重写 authorized_keys：公钥同步排在它之后；已同步过的账号被重新开通后显示为待同步。
func TestIntegrationSSHKeySyncWaitsForProvisioning(t *testing.T) {
	w := newWSIntegration(t)
	ctx := context.Background()
	node := "it-skp-" + w.suffix
	alice, aliceAuth := w.platformUser("itskp", "")
	w.cleanupSelfService(alice)
	local := "la" + w.suffix
	w.mapNode(node, local, alice)
	w.addSSHKey(aliceAuth, testEd25519AuthorizedKey(t), false)
	provision := func() {
		t.Helper()
		if _, err := w.store.QueueNodeAccountAction(ctx, node, local, alice, Action{Type: "create_local_account", Username: local, PublicKey: "ssh-ed25519 AAAAprovision"}); err != nil {
			t.Fatal(err)
		}
	}
	state := func() UserSSHKeySyncTarget { return w.sshKeys(aliceAuth).Targets[0] }

	provision()
	w.mustCall(http.MethodPost, "/api/user/ssh-keys/sync", aliceAuth, nil, http.StatusOK, "", nil)
	acts := w.lease(node)
	if len(acts) != 1 || acts[0].Type != "create_local_account" {
		t.Fatalf("开通未完成前不投递公钥同步：%+v", acts)
	}
	if len(w.lease(node)) != 0 {
		t.Fatal("开通任务租出期间也不投递公钥同步")
	}
	w.ack(node, acts[0], "")
	acts = w.lease(node)
	types := map[string]Action{}
	for _, a := range acts {
		types[a.Type] = a
	}
	sync, ok := types["sync_ssh_keys"]
	if _, forced := types["force_sync"]; !ok || !forced || len(acts) != 2 {
		t.Fatalf("开通完成后应投递公钥同步，并照旧刷新快照：%+v", acts)
	}
	w.ack(node, sync, "")
	if got := state(); got.State != "synced" || got.KeyCount != 1 {
		t.Fatalf("同步后：%+v", got)
	}

	provision()
	w.ack(node, w.lease(node)[0], "")
	if got := state(); got.State != "outdated" || got.KeyCount != 0 {
		t.Fatalf("重新开通会清掉托管公钥，状态应为待同步：%+v", got)
	}

	// 改名前留下的旧开通任务永远不会投递，不能因此卡住新用户名的公钥同步。
	if _, err := w.store.db.Exec(`
INSERT INTO node_action_jobs(node_id, local_username, billing_username, action_type, payload, status)
VALUES ($1, $2, 'someone-else', 'create_local_account', '{"type":"create_local_account"}', 'pending')`, node, local); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = w.store.db.Exec(`DELETE FROM node_action_jobs WHERE node_id=$1`, node) })
	w.mustCall(http.MethodPost, "/api/user/ssh-keys/sync", aliceAuth, nil, http.StatusOK, "", nil)
	found := false
	for _, a := range w.lease(node) {
		found = found || a.Type == "sync_ssh_keys"
	}
	if !found {
		t.Fatal("其他用户名下的旧任务不应阻塞公钥同步")
	}
}

func TestIntegrationSelfServiceFollowsRenameAndDeletion(t *testing.T) {
	w := newWSIntegration(t)
	ctx := context.Background()
	node := "it-ssr-" + w.suffix
	old, oldAuth := w.platformUser("itssr", "")
	renamed := "itssz" + w.suffix
	for _, u := range []string{old, renamed} {
		w.cleanupSelfService(u)
	}
	t.Cleanup(func() {
		wsIntegrationCleanup(w.store, renamed)
		_, _ = w.store.db.Exec(`DELETE FROM deleted_user_accounts WHERE username=$1`, renamed)
	})
	w.mapNode(node, "la"+w.suffix, old)
	w.seedNodeMetrics(node)
	w.mustCall(http.MethodPost, "/api/user/gpu-watches", oldAuth, map[string]any{"target_type": "node", "target_value": node, "min_free_gpus": 4}, http.StatusOK, "", nil)
	w.addSSHKey(oldAuth, testEd25519AuthorizedKey(t), true)

	if err := w.store.CreateProfileChangeRequest(ctx, old, renamed, renamed+"@example.com", "SID-"+renamed, "改用户名"); err != nil {
		t.Fatal(err)
	}
	var requestID int
	if err := w.store.db.QueryRow(`SELECT request_id FROM profile_change_requests WHERE old_username=$1`, old).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	if err := w.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := w.store.ReviewProfileChangeRequestTx(ctx, tx, requestID, "approved", "it-admin", time.Now())
		return err
	}); err != nil {
		t.Fatalf("改名失败：%v", err)
	}
	renamedAuth := w.sessionFor(renamed, "user")
	var watches struct {
		ActiveCount int `json:"active_count"`
	}
	w.mustCall(http.MethodGet, "/api/user/gpu-watches", renamedAuth, nil, http.StatusOK, "", &watches)
	got := w.sshKeys(renamedAuth)
	if watches.ActiveCount != 1 || len(got.Keys) != 1 || len(got.Targets) != 1 || got.Targets[0].State != "queued" {
		t.Fatalf("改名后订阅、公钥与未投递的任务应随账号保留：%+v %+v", watches, got)
	}
	if acts := w.lease(node); len(acts) != 1 || acts[0].Type != "sync_ssh_keys" {
		t.Fatalf("改名前排入的同步仍应投递：%+v", acts)
	}

	if err := w.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := w.store.ArchiveUserAccountTx(ctx, tx, renamed, "it-admin", "集成测试")
		return err
	}); err != nil {
		t.Fatalf("删除账号失败：%v", err)
	}
	for _, table := range []string{"user_gpu_watches", "user_ssh_public_keys"} {
		if n := w.count(`SELECT COUNT(*) FROM `+table+` WHERE billing_username IN ($1, $2)`, old, renamed); n != 0 {
			t.Errorf("删除账号后 %s 仍有 %d 行：同名新账号会继承旧凭证", table, n)
		}
	}
}

// ---------- 容量趋势 ----------

func TestIntegrationCapacityRollupCountsCardsNotProcesses(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff)
	gpuNode, idleNode, cpuNode := "it-cg-"+suffix, "it-ci-"+suffix, "it-cc-"+suffix
	alice, bob := "itca"+suffix, "itcb"+suffix
	// 用 2001 年的日期，避免与其他测试写入的数据重叠。
	day := func(d int, clock string) string { return fmt.Sprintf("2001-01-%02d %s", d, clock) }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.Exec(q, args...); err != nil {
			t.Fatalf("%s：%v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM usage_records WHERE node_id=$1`, `DELETE FROM metric_reports WHERE node_id=$1`, `DELETE FROM usage_daily_summaries WHERE node_id=$1`, `DELETE FROM node_monitor_status WHERE node_id=$1`, `DELETE FROM nodes WHERE node_id=$1`} {
			for _, id := range []string{gpuNode, idleNode, cpuNode} {
				_, _ = store.db.Exec(q, id)
			}
		}
		_, _ = store.db.Exec(`DELETE FROM node_gpu_daily_usage WHERE usage_date < '2002-01-01'`)
	})
	for _, n := range []struct {
		id    string
		model string
		gpus  int
	}{{gpuNode, "A100", 4}, {idleNode, "A100", 2}, {cpuNode, "", 0}} {
		exec(`INSERT INTO nodes(node_id, last_seen_at, last_report_id, last_report_ts, interval_seconds, gpu_model, gpu_count) VALUES ($1, NOW(), 'r', NOW(), 60, $2, $3)`, n.id, n.model, n.gpus)
	}
	exec(`INSERT INTO node_monitor_status(node_id, report_ts, health_json) VALUES ($1, NOW(), '{"hostname":"host-a"}')`, gpuNode)

	usage := func(node, user, ts string, pid int, gpus string, count int) {
		exec(`INSERT INTO usage_records(node_id, local_username, username, timestamp, pid, cpu_percent, memory_mb, gpu_count, gpu_usage, cost) VALUES ($1, $2, $2, $3::timestamp, $4, 10, 10, $5, $6::jsonb, 0)`, node, user, ts, pid, count, gpus)
	}
	g := func(ids ...int) string {
		parts := []string{}
		for _, id := range ids {
			parts = append(parts, fmt.Sprintf(`{"gpu_id":%d,"gpu_bus_id":"00:%02d","memory_mb":1}`, id, id))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	usage(gpuNode, alice, day(1, "12:00:00"), 1, g(0), 1) // 最早一条：当天不完整，不汇总
	// 01-02 10:00：GPU 0 上三个进程（两个用户）只算一张卡；一个进程占 GPU 1、2 算两张 → 3 卡。
	usage(gpuNode, alice, day(2, "10:00:05"), 1, g(0), 1)
	usage(gpuNode, alice, day(2, "10:00:05"), 2, g(0), 1)
	usage(gpuNode, bob, day(2, "10:00:05"), 3, g(0), 1)
	usage(gpuNode, bob, day(2, "10:00:05"), 4, g(1, 2), 2)
	// 同一分钟内的额外上报（force_sync / 补报）不重复计入；无 GPU 的进程不计。
	usage(gpuNode, alice, day(2, "10:00:40"), 1, g(0), 1)
	usage(gpuNode, alice, day(2, "10:00:40"), 9, "[]", 0)
	// 无法映射序号的卡按总线号识别：两个进程同一总线号算一张 → 1 卡。
	usage(gpuNode, alice, day(2, "10:01:05"), 5, `[{"gpu_id":-1,"gpu_bus_id":"0A"}]`, 1)
	usage(gpuNode, bob, day(2, "10:01:05"), 6, `[{"gpu_id":-1,"gpu_bus_id":"0A"}]`, 1)
	// 跨日边界：23:59 属于 01-02，00:00 属于 01-03。
	usage(gpuNode, alice, day(2, "23:59:30"), 1, g(3), 1)
	usage(gpuNode, alice, day(3, "00:00:00"), 1, g(3), 1)

	now := time.Date(2001, 1, 5, 0, 30, 0, 0, beijingLocation)
	days, err := store.listCapacityRollupDays(ctx, now)
	if err != nil || !reflect.DeepEqual(capDays(days), []string{"2001-01-04", "2001-01-03", "2001-01-02"}) {
		t.Fatalf("待汇总日期：%v %v", capDays(days), err)
	}
	rollup := func() {
		t.Helper()
		for _, d := range days {
			if err := store.RollupNodeGPUDay(ctx, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	busy := func(node, date string) int {
		t.Helper()
		var v sql.NullInt64
		if err := store.db.QueryRow(`SELECT busy_gpu_seconds FROM node_gpu_daily_usage WHERE node_id=$1 AND usage_date=$2`, node, date).Scan(&v); errors.Is(err, sql.ErrNoRows) {
			return -1
		} else if err != nil {
			t.Fatal(err)
		}
		return int(v.Int64)
	}
	for pass := range 2 { // 重复汇总结果不变
		rollup()
		if a, b := busy(gpuNode, "2001-01-02"), busy(gpuNode, "2001-01-03"); a != 5*60 || b != 60 {
			t.Fatalf("第 %d 次：01-02=%d（期望 300） 01-03=%d（期望 60）", pass+1, a, b)
		}
		if a, b, c := busy(idleNode, "2001-01-02"), busy(cpuNode, "2001-01-02"), busy(gpuNode, "2001-01-01"); a != 0 || b != -1 || c != -1 {
			t.Fatalf("空闲节点记 0、无 GPU 节点不写、不完整的一天不汇总：%d %d %d", a, b, c)
		}
	}

	for _, u := range []struct {
		date, node, user string
		cost             float64
	}{{"2001-01-02", gpuNode, alice, 1.5}, {"2001-01-02", gpuNode, bob, 2}, {"2001-01-03", gpuNode, alice, 1}, {"2001-01-03", cpuNode, alice, 0.25}} {
		exec(`INSERT INTO usage_daily_summaries(usage_date, node_id, username, usage_records, total_cost, last_usage_at) VALUES ($1, $2, $3, 1, $4, NOW())`, u.date, u.node, u.user, u.cost)
	}
	data, err := store.LoadCapacityTrendData(ctx, capDay("2001-01-02"), capDay("2001-01-04"))
	if err != nil {
		t.Fatal(err)
	}
	report := buildCapacityTrend(data, capDay("2001-01-02"), capDay("2001-01-04"), 3)
	rows := map[string]CapacityNodeRow{}
	for _, r := range report.ByNode {
		rows[r.NodeID] = r
	}
	a := rows[gpuNode]
	if a.NodeName != "host-a" || a.CapacityGPUHours != 4*24*3 || a.ActiveGPUHours != 0.1 || a.ActiveUsers != 2 || a.PointsConsumed != 4.5 || a.PeakDay != "2001-01-02" || a.PeakGPUHours != 0.08 {
		t.Fatalf("节点行：%+v", a)
	}
	if r := rows[idleNode]; r.NodeName != idleNode || pctValue(r.UtilizationPct) != 0 || rows[cpuNode].PointsConsumed != 0.25 {
		t.Fatalf("空闲 / 无 GPU 节点：%+v %+v", r, rows[cpuNode])
	}
	first, last, ok, err := store.CapacityRollupRange(ctx)
	if err != nil || !ok || first.Format(dateLayout) != "2001-01-02" || last.Before(first) {
		t.Fatalf("汇总范围：%v %v %v %v", first, last, ok, err)
	}

	// 上报间隔后来从 60 秒改为 30 秒：每次上报按它自带的间隔计算，重算历史时不会减半；当天中途切换也各算各的。
	exec(`INSERT INTO metric_reports(report_id, node_id, timestamp, interval_seconds)
SELECT 'it-' || node_id || timestamp, node_id, timestamp, 60 FROM usage_records WHERE node_id = $1 GROUP BY node_id, timestamp`, gpuNode)
	exec(`UPDATE nodes SET interval_seconds = 30 WHERE node_id = $1`, gpuNode)
	for _, r := range []struct {
		clock    string
		interval int
	}{{"09:59:00", 60}, {"10:00:00", 30}, {"10:00:30", 30}} {
		usage(gpuNode, alice, day(4, r.clock), 1, g(0), 1)
		exec(`INSERT INTO metric_reports(report_id, node_id, timestamp, interval_seconds) VALUES ($1::text || $2::text, $1, $2::timestamp, $3)`, gpuNode, day(4, r.clock), r.interval)
	}
	rollup()
	if a, b, c := busy(gpuNode, "2001-01-02"), busy(gpuNode, "2001-01-03"), busy(gpuNode, "2001-01-04"); a != 5*60 || b != 60 || c != 60+30+30 {
		t.Fatalf("改变上报间隔后：01-02=%d（期望 300） 01-03=%d（期望 60） 01-04=%d（期望 120）", a, b, c)
	}
}

func serve(h http.Handler, method, path string, body []byte, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
