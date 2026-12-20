package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 需要 GPUOPS_TEST_DATABASE_URL（库名以 _test 结尾），否则跳过。

func TestIntegrationMigration0096IsIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0096_node_health_and_governance.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := store.db.Exec(string(raw)); err != nil {
			t.Fatalf("re-running 0096 (pass %d) failed: %v", i+1, err)
		}
	}
}

func TestIntegrationNodeHealthSnapshotAndGPUBaseline(t *testing.T) {
	e := newIntegrationEnv(t)
	rec := &notifyRecorder{}
	e.server.governanceNotify = rec.record
	nodeID := "it-health-" + e.suffix
	ctx := context.Background()

	devices := func(n int) []GPUDeviceStatus {
		out := make([]GPUDeviceStatus, 0, n)
		for i := range n {
			out = append(out, GPUDeviceStatus{Index: int32(i), Name: "NVIDIA A800", UtilizationPct: 50, MemoryTotalMB: 81920, TemperatureC: 50})
		}
		return out
	}
	post := func(reportID string, data MetricsData) {
		t.Helper()
		if code, body := e.post(data); code != http.StatusOK {
			t.Fatalf("POST %s = %d %s", reportID, code, body)
		}
	}

	// 1) 新版 Agent：4 张卡 + 诊断快照。
	first := e.report(nodeID, "h1-"+e.suffix, "sess-h", time.Now())
	first.MonitorMetricsAvailable = true
	first.GPUDevices = devices(4)
	first.GPUDevices[1].ECCUncorrected = 2
	first.Health = &NodeHealthDiagnostics{
		Hostname:  "host-" + e.suffix,
		NTPSynced: boolPtr(true),
		Mounts:    []NodeMountUsage{{Mountpoint: "/", TotalGB: 100, UsedGB: 30, AvailGB: 70, UsedPct: 30}},
		NFSMounts: []NFSMountHealth{{Mountpoint: "/shared/node", Error: "timeout"}},
	}
	post("h1", first)

	snap := findHealthSnapshot(t, e.store, nodeID)
	if snap.Health == nil || snap.Health.Hostname != "host-"+e.suffix || snap.HealthReportTS == nil || snap.GPUExpectedCount != 4 || len(snap.GPUDevices) != 4 {
		t.Fatalf("after first report: %+v health=%+v", snap, snap.Health)
	}
	if snap.GPUDevices[1].ECCUncorrected != 2 {
		t.Fatalf("ECC count must round-trip through gpu_devices JSON: %+v", snap.GPUDevices[1])
	}
	firstHealthTS := *snap.HealthReportTS

	// 2) 旧版 Agent（不带 health），且少了一张卡：快照保留，应有卡数只升不降。
	second := e.report(nodeID, "h2-"+e.suffix, "sess-h", time.Now().Add(time.Second))
	second.MonitorMetricsAvailable = true
	second.GPUDevices = devices(3)
	post("h2", second)
	third := e.report(nodeID, "h3-"+e.suffix, "sess-h", time.Now().Add(2*time.Second))
	third.MonitorMetricsAvailable = true
	third.GPUDevices = devices(3)
	post("h3", third)

	snap = findHealthSnapshot(t, e.store, nodeID)
	if snap.Health == nil || snap.Health.Hostname != "host-"+e.suffix || !snap.HealthReportTS.Equal(firstHealthTS) {
		t.Fatalf("legacy report must keep the previous health snapshot: %+v", snap)
	}
	if snap.GPUExpectedCount != 4 || len(snap.GPUDevices) != 3 {
		t.Fatalf("expected=%d reported=%d", snap.GPUExpectedCount, len(snap.GPUDevices))
	}

	// 连续两次 3/4：上报钩子发出掉卡告警（异步发送）。
	deadline := time.Now().Add(3 * time.Second)
	var dropped []AdminNotificationEvent
	for time.Now().Before(deadline) {
		dropped = dropped[:0]
		for _, ev := range rec.all() {
			if ev.EventType == NotifyEventGPUHardwareAlert && strings.Contains(ev.Title, "3/4") {
				dropped = append(dropped, ev)
			}
		}
		if len(dropped) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(dropped) != 1 {
		t.Fatalf("dropped GPU alert: %+v", rec.all())
	}

	// 3) 管理员确认卡已移除：基准改为当前卡数；没有逐卡指标的上报不会改动它。
	expected, found, err := e.store.ResetNodeGPUExpectedCount(ctx, nodeID)
	if err != nil || !found || expected != 3 {
		t.Fatalf("reset: expected=%d found=%v err=%v", expected, found, err)
	}
	fourth := e.report(nodeID, "h4-"+e.suffix, "sess-h", time.Now().Add(3*time.Second))
	post("h4", fourth)
	if snap = findHealthSnapshot(t, e.store, nodeID); snap.GPUExpectedCount != 3 || snap.MonitorMetricsAvailable {
		t.Fatalf("after legacy report without devices: %+v", snap)
	}
	if _, found, err := e.store.ResetNodeGPUExpectedCount(ctx, "missing-"+e.suffix); err != nil || found {
		t.Fatalf("reset unknown node: found=%v err=%v", found, err)
	}
}

func findHealthSnapshot(t *testing.T, store *Store, nodeID string) NodeHealthSnapshot {
	t.Helper()
	snaps, err := store.ListNodeHealthSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snaps {
		if s.NodeID == nodeID {
			return s
		}
	}
	t.Fatalf("no snapshot for %s", nodeID)
	return NodeHealthSnapshot{}
}

func TestIntegrationStorageUsageAndBillingResolution(t *testing.T) {
	store := openIntegrationStore(t)
	ctx := context.Background()
	suffix := time.Now().Format("150405.000000")
	nodeA, nodeB := "it-st-a-"+suffix, "it-st-b-"+suffix
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO node_local_users(node_id, local_username, home_used_gb, updated_at) VALUES ($1,'alice',12.5,NOW()), ($2,'alice2',3,NOW()), ($1,'orphan',40,NOW())`, nodeA, nodeB)
	exec(`INSERT INTO node_user_disk_quotas(node_id, local_username, mountpoint, used_mb, soft_mb, hard_mb, updated_at)
	      VALUES ($1,'alice','/home',2048,0,0,NOW()), ($1,'alice','/mnt/data',1024,0,4096,NOW())`, nodeA)
	exec(`INSERT INTO user_node_accounts(node_id, local_username, billing_username) VALUES ($1,'alice','alice-p'), ($2,'alice2','alice-p')`, nodeA, nodeB)
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM node_local_users WHERE node_id IN ($1,$2)`,
			`DELETE FROM node_user_disk_quotas WHERE node_id IN ($1,$2)`,
			`DELETE FROM user_node_accounts WHERE node_id IN ($1,$2)`,
		} {
			_, _ = store.db.Exec(q, nodeA, nodeB)
		}
	})

	homes, quotas, err := store.ListStorageUserUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mine := func(nodeID string) bool { return nodeID == nodeA || nodeID == nodeB }
	var myHomes []StorageHomeUsage
	for _, h := range homes {
		if mine(h.NodeID) {
			myHomes = append(myHomes, h)
		}
	}
	var myQuotas []StorageQuotaUsage
	for _, q := range quotas {
		if mine(q.NodeID) {
			myQuotas = append(myQuotas, q)
		}
	}
	rows := buildStorageUserRanking(myHomes, myQuotas)
	if len(rows) != 2 || rows[0].Key != "local:orphan" || rows[1].Key != "alice-p" {
		t.Fatalf("ranking: %+v", rows)
	}
	if rows[1].NodeCount != 2 || rows[1].HomeUsedGB != 15.5 || rows[1].QuotaUsedGB != 3 {
		t.Fatalf("alice-p totals: %+v", rows[1])
	}

	resolved, err := store.ResolveBillingUsernames(ctx, []nodeLocalKey{
		{NodeID: nodeA, LocalUsername: "alice"},
		{NodeID: nodeB, LocalUsername: "alice2"},
		{NodeID: nodeA, LocalUsername: "orphan"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 2 || resolved[nodeLocalKey{NodeID: nodeA, LocalUsername: "alice"}] != "alice-p" {
		t.Fatalf("resolved: %+v", resolved)
	}
	if empty, err := store.ResolveBillingUsernames(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty resolve: %v %v", empty, err)
	}
}
