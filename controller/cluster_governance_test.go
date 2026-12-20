package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

var governanceTestNow = time.Date(2026, 12, 18, 10, 0, 0, 0, beijingLocation)

type fakeGovernanceBackend struct {
	mu          sync.Mutex
	nodes       []NodeStatus
	snapshots   []NodeHealthSnapshot
	homes       []StorageHomeUsage
	quotas      []StorageQuotaUsage
	billing     map[nodeLocalKey]string
	resolveErr  error
	resetCalls  []string
	resetResult map[string]int
}

func (f *fakeGovernanceBackend) ListNodes(_ context.Context, _ int) ([]NodeStatus, error) {
	return append([]NodeStatus(nil), f.nodes...), nil
}

func (f *fakeGovernanceBackend) ListNodeHealthSnapshots(_ context.Context) ([]NodeHealthSnapshot, error) {
	return append([]NodeHealthSnapshot(nil), f.snapshots...), nil
}

func (f *fakeGovernanceBackend) ListStorageUserUsage(_ context.Context) ([]StorageHomeUsage, []StorageQuotaUsage, error) {
	return f.homes, f.quotas, nil
}

func (f *fakeGovernanceBackend) ResolveBillingUsernames(_ context.Context, keys []nodeLocalKey) (map[nodeLocalKey]string, error) {
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	out := map[nodeLocalKey]string{}
	for _, k := range keys {
		if v, ok := f.billing[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func (f *fakeGovernanceBackend) ResetNodeGPUExpectedCount(_ context.Context, nodeID string) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetCalls = append(f.resetCalls, nodeID)
	n, ok := f.resetResult[nodeID]
	return n, ok, nil
}

type notifyRecorder struct {
	mu     sync.Mutex
	events []AdminNotificationEvent
}

func (r *notifyRecorder) record(ev AdminNotificationEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *notifyRecorder) all() []AdminNotificationEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AdminNotificationEvent(nil), r.events...)
}

func newGovernanceTestServer(t *testing.T, cfg Config, backend *fakeGovernanceBackend) (*Server, *notifyRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if cfg.AdminToken == "" {
		cfg.AdminToken = "admin-token"
	}
	if cfg.SampleIntervalSeconds == 0 {
		cfg.SampleIntervalSeconds = 60
	}
	s := NewServer(cfg, nil)
	if backend != nil {
		s.governanceStore = backend
	}
	s.governanceClock = func() time.Time { return governanceTestNow }
	rec := &notifyRecorder{}
	s.governanceNotify = rec.record
	return s, rec
}

func boolPtr(v bool) *bool           { return &v }
func floatPtr(v float64) *float64    { return &v }
func timePtr(v time.Time) *time.Time { return &v }

func gpu(index int32, util, temp float64) GPUDeviceStatus {
	return GPUDeviceStatus{Index: index, Name: "NVIDIA A800", UtilizationPct: util, MemoryUsedMB: 1000, MemoryTotalMB: 81920, TemperatureC: temp}
}

// ---------- 全集群巡检 ----------

func governanceDoctorFixture() ([]NodeStatus, []NodeHealthSnapshot) {
	now := governanceTestNow
	nodes := []NodeStatus{
		{NodeID: "60006", LastSeenAt: now.Add(-40 * time.Second), IntervalSeconds: 60, AgentVersion: "v3", KernelVersion: "5.15.0", DiskTotalGB: 100, DiskUsedGB: 10},
		{NodeID: "60004", LastSeenAt: now.Add(-2 * time.Hour), IntervalSeconds: 60, AgentVersion: "v1", KernelVersion: "5.4.0",
			DiskTotalGB: 200, DiskUsedGB: 150, HomeTotalGB: 200, HomeUsedGB: 150, MntTotalGB: 1000, MntUsedGB: 900},
		{NodeID: "node-x", LastSeenAt: now.Add(-10 * time.Second), IntervalSeconds: 60, AgentVersion: "v3"},
	}
	degraded := gpu(1, 0, 70)
	degraded.PCIeLinkWidth, degraded.PCIeLinkWidthMax = 8, 16
	idleGen := gpu(2, 0, 50)
	idleGen.PCIeLinkGen, idleGen.PCIeLinkGenMax, idleGen.PCIeLinkWidth, idleGen.PCIeLinkWidthMax = 1, 4, 16, 16
	eccGPU := gpu(0, 90, 93)
	eccGPU.ECCUncorrected = 3
	snapshots := []NodeHealthSnapshot{
		{
			NodeID:                  "60006",
			ReportTS:                now.Add(-40 * time.Second),
			MonitorMetricsAvailable: true,
			GPUDevices:              []GPUDeviceStatus{eccGPU, degraded, idleGen},
			GPUExpectedCount:        4,
			HealthReportTS:          timePtr(now.Add(-100 * time.Second)),
			Health: &NodeHealthDiagnostics{
				Hostname:            "gpu-60006",
				KernelVersion:       "5.15.0-91-generic",
				NvidiaDriverVersion: "535.129.03",
				NTPSynced:           boolPtr(true),
				NTPSource:           "192.0.2.10",
				ClockOffsetMS:       floatPtr(-0.42),
				DStateProcesses:     3,
				PendingReportsCount: 7,
				XidCount:            intPtr(2),
				NFSMounts: []NFSMountHealth{
					{Mountpoint: "/shared/cluster", Mounted: true, Reachable: true, LatencyMS: floatPtr(1.5)},
					{Mountpoint: "/shared/node", Mounted: true, Error: "timeout"},
				},
				Mounts: []NodeMountUsage{
					{Mountpoint: "/", TotalGB: 100, UsedGB: 40, AvailGB: 60, UsedPct: 40},
					{Mountpoint: "/home", TotalGB: 1000, UsedGB: 870, AvailGB: 130, UsedPct: 87},
				},
			},
		},
		{
			// 旧版 Agent：没有逐卡指标，也没有诊断快照。
			NodeID:           "60004",
			ReportTS:         now.Add(-2 * time.Hour),
			GPUExpectedCount: 8,
		},
	}
	return nodes, snapshots
}

func TestBuildClusterDoctorReportsFactsPerNode(t *testing.T) {
	nodes, snapshots := governanceDoctorFixture()
	cfg := Config{GPUExpectedCounts: map[string]int{"node-x": 8}}
	rows := buildClusterDoctor(cfg, nodes, snapshots, governanceTestNow)
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	// 数字节点按数值排序，非数字排在后面。
	if rows[0].NodeID != "60004" || rows[1].NodeID != "60006" || rows[2].NodeID != "node-x" {
		t.Fatalf("order=%s,%s,%s", rows[0].NodeID, rows[1].NodeID, rows[2].NodeID)
	}

	n := rows[1]
	if !n.Online || n.ReportAgeSec == nil || *n.ReportAgeSec != 40 || n.HealthAgeSec == nil || *n.HealthAgeSec != 100 {
		t.Fatalf("liveness: online=%v report_age=%v health_age=%v", n.Online, n.ReportAgeSec, n.HealthAgeSec)
	}
	if !n.HealthReported || n.Hostname != "gpu-60006" || n.KernelVersion != "5.15.0-91-generic" || n.NvidiaDriverVersion != "535.129.03" {
		t.Fatalf("identity: %+v", n)
	}
	if n.GPUExpected != 4 || n.GPUExpectedSource != gpuExpectedSourceObserved || n.GPUReported == nil || *n.GPUReported != 3 {
		t.Fatalf("gpu counts: expected=%d source=%s reported=%v", n.GPUExpected, n.GPUExpectedSource, n.GPUReported)
	}
	issues := n.GPUHWIssues
	if issues.ECCUncorrectedTotal != 3 || issues.MaxTempC != 93 || issues.PCIeDegradedCount != 1 || issues.XidCount == nil || *issues.XidCount != 2 {
		t.Fatalf("gpu issues (idle gen downshift must not count as degraded): %+v xid=%v", issues, issues.XidCount)
	}
	if n.NTPSynced == nil || !*n.NTPSynced || n.NTPSource != "192.0.2.10" || n.ClockOffsetMS == nil || *n.ClockOffsetMS != -0.42 {
		t.Fatalf("time sync: %+v", n)
	}
	if len(n.NFSMounts) != 2 || n.NFSUnreachable != 1 || n.NFSMaxLatencyMS == nil || *n.NFSMaxLatencyMS != 1.5 {
		t.Fatalf("nfs: %+v unreachable=%d max=%v", n.NFSMounts, n.NFSUnreachable, n.NFSMaxLatencyMS)
	}
	if n.DStateProcesses == nil || *n.DStateProcesses != 3 || n.PendingReportsCount == nil || *n.PendingReportsCount != 7 {
		t.Fatalf("d-state/pending: %v %v", n.DStateProcesses, n.PendingReportsCount)
	}
	if n.RootDiskUsedPct == nil || *n.RootDiskUsedPct != 40 || n.MaxMountUsedPct == nil || *n.MaxMountUsedPct != 87 || n.MaxMountpoint != "/home" {
		t.Fatalf("disk: root=%v max=%v at %s", n.RootDiskUsedPct, n.MaxMountUsedPct, n.MaxMountpoint)
	}

	legacy := rows[0]
	if legacy.Online || legacy.HealthReported || legacy.HealthAgeSec != nil || legacy.NTPSynced != nil || legacy.DStateProcesses != nil || legacy.GPUHWIssues.XidCount != nil {
		t.Fatalf("legacy node must report unknowns as null: %+v", legacy)
	}
	if legacy.GPUReported != nil || legacy.GPUExpected != 8 {
		t.Fatalf("legacy gpu reported must be unknown: reported=%v expected=%d", legacy.GPUReported, legacy.GPUExpected)
	}
	if legacy.KernelVersion != "5.4.0" || legacy.NFSMounts == nil || len(legacy.NFSMounts) != 0 {
		t.Fatalf("legacy fallbacks: kernel=%q nfs=%v", legacy.KernelVersion, legacy.NFSMounts)
	}
	// 旧字段回退：/home 与根分区相同被去重，/mnt 单独列出。
	if legacy.RootDiskUsedPct == nil || *legacy.RootDiskUsedPct != 75 || legacy.MaxMountUsedPct == nil || *legacy.MaxMountUsedPct != 90 || legacy.MaxMountpoint != "/mnt" {
		t.Fatalf("legacy disk: root=%v max=%v at %s", legacy.RootDiskUsedPct, legacy.MaxMountUsedPct, legacy.MaxMountpoint)
	}

	pinned := rows[2]
	if pinned.GPUExpected != 8 || pinned.GPUExpectedSource != gpuExpectedSourceConfig || pinned.GPUReported != nil {
		t.Fatalf("config override: %+v", pinned)
	}
	raw, err := json.Marshal(pinned)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"ntp_synced":null`, `"clock_offset_ms":null`, `"nfs_mounts":[]`, `"gpu_reported":null`, `"xid_count":null`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("missing %s in %s", key, raw)
		}
	}
}

// ---------- 存储总览 ----------

func TestBuildStorageMountsSortsByUsageWithLegacyFallback(t *testing.T) {
	nodes, snapshots := governanceDoctorFixture()
	rows := buildStorageMounts(nodes, snapshots, governanceTestNow)
	got := make([]string, 0, len(rows))
	for _, r := range rows {
		got = append(got, r.NodeID+":"+r.Mountpoint+":"+strconv.FormatFloat(r.UsedPct, 'f', -1, 64))
	}
	want := []string{"60004:/mnt:90", "60006:/home:87", "60004:/:75", "60006:/:40"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mounts=%v want %v", got, want)
	}
	if !rows[0].Legacy || rows[0].InodesUsedPct != nil || rows[0].ReportAgeSec == nil || *rows[0].ReportAgeSec != 7200 {
		t.Fatalf("legacy row: %+v", rows[0])
	}
	if rows[1].Legacy || rows[1].Hostname != "gpu-60006" || rows[1].ReportAgeSec == nil || *rows[1].ReportAgeSec != 100 {
		t.Fatalf("health row must use the health snapshot age: %+v", rows[1])
	}
}

func TestBuildStorageUserRankingGroupsByPlatformUser(t *testing.T) {
	homes := []StorageHomeUsage{
		{NodeID: "60006", LocalUsername: "alice", PlatformUsername: "alice2024", HomeUsedGB: 120},
		{NodeID: "60007", LocalUsername: "alice_a", PlatformUsername: "alice2024", HomeUsedGB: 30},
		{NodeID: "60006", LocalUsername: "legacy", HomeUsedGB: 400},
		{NodeID: "60006", LocalUsername: "bob", PlatformUsername: "bob2025", HomeUsedGB: 1},
	}
	quotas := []StorageQuotaUsage{
		{NodeID: "60006", LocalUsername: "alice", PlatformUsername: "alice2024", Mountpoint: "/home", UsedMB: 150 * 1024},
		{NodeID: "60006", LocalUsername: "alice", PlatformUsername: "alice2024", Mountpoint: "/mnt/data", UsedMB: 50 * 1024},
		{NodeID: "60008", LocalUsername: "bob", PlatformUsername: "bob2025", Mountpoint: "/home", UsedMB: 10 * 1024},
	}
	rows := buildStorageUserRanking(homes, quotas)
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0].Key != "local:legacy" || rows[0].PlatformUsername != "" || rows[0].HomeUsedGB != 400 {
		t.Fatalf("unmapped local account must form its own row first: %+v", rows[0])
	}
	alice := rows[1]
	if alice.Key != "alice2024" || alice.NodeCount != 2 || alice.HomeUsedGB != 150 || alice.QuotaUsedGB != 200 {
		t.Fatalf("alice: %+v", alice)
	}
	if !reflect.DeepEqual(alice.LocalUsernames, []string{"alice", "alice_a"}) {
		t.Fatalf("alice locals: %v", alice.LocalUsernames)
	}
	if alice.Nodes[0].NodeID != "60006" || alice.Nodes[0].QuotaUsedGB != 200 || !reflect.DeepEqual(alice.Nodes[0].QuotaMounts, []string{"/home", "/mnt/data"}) {
		t.Fatalf("alice node detail: %+v", alice.Nodes[0])
	}
	bob := rows[2]
	if bob.Key != "bob2025" || bob.NodeCount != 2 || bob.HomeUsedGB != 1 || bob.QuotaUsedGB != 10 {
		t.Fatalf("bob: %+v", bob)
	}
}

func TestLegacyMountUsagesDedupesSameFilesystem(t *testing.T) {
	got := legacyMountUsages(100, 50, 100, 50, 0, 0)
	if len(got) != 1 || got[0].Mountpoint != "/" || got[0].UsedPct != 50 || got[0].AvailGB != 50 {
		t.Fatalf("same fs must collapse to /: %+v", got)
	}
	got = legacyMountUsages(100, 120, 500, 100, 0, 0)
	if len(got) != 2 || got[0].UsedPct != 100 || got[0].UsedGB != 100 || got[1].Mountpoint != "/home" || got[1].UsedPct != 20 {
		t.Fatalf("separate /home: %+v", got)
	}
	if got := legacyMountUsages(0, 0, 0, 0, 0, 0); len(got) != 0 {
		t.Fatalf("no data must yield no mounts: %+v", got)
	}
}

// ---------- GPU 硬件告警 ----------

func TestGPUHardwareConditions(t *testing.T) {
	devices := []GPUDeviceStatus{gpu(0, 10, 89.9), gpu(1, 10, 90), gpu(3, 10, 40)}
	devices[2].ECCUncorrected = 1
	conds := gpuHardwareConditions(devices, true, 4, 90)
	kinds := make([]string, 0, len(conds))
	for _, c := range conds {
		kinds = append(kinds, c.stateKey())
	}
	if want := []string{"dropped:3/4", "ecc:3", "thermal:1"}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("conditions=%v want %v", kinds, want)
	}
	if got := gpuHardwareConditions(devices[:2], false, 4, 90); len(got) != 1 || got[0].Kind != gpuConditionThermal {
		t.Fatalf("legacy agents (no per-GPU metrics) must never count as dropped: %+v", got)
	}
	if got := gpuHardwareConditions(nil, true, 0, 90); len(got) != 0 {
		t.Fatalf("CPU-only node must have no conditions: %+v", got)
	}
}

func TestGPUHardwareAlertDebounceAndDedupe(t *testing.T) {
	var e gpuHardwareAlertEvaluator
	hot := []gpuHardwareCondition{{Kind: gpuConditionThermal, GPUIndex: 2, Value: 92}}
	if fired := e.observe("60006", hot, 2); len(fired) != 0 {
		t.Fatalf("a single report must not alert: %+v", fired)
	}
	if fired := e.observe("60006", hot, 2); len(fired) != 1 {
		t.Fatalf("second consecutive report must alert once: %+v", fired)
	}
	if fired := e.observe("60006", hot, 2); len(fired) != 0 {
		t.Fatalf("an ongoing condition must not re-alert: %+v", fired)
	}
	// 其他节点互不影响。
	if fired := e.observe("60007", nil, 2); len(fired) != 0 {
		t.Fatal("unexpected alert for another node")
	}
	// 一次正常上报清零后，需要重新连续命中才再次告警。
	e.observe("60006", nil, 2)
	if fired := e.observe("60006", hot, 2); len(fired) != 0 {
		t.Fatalf("first hit after recovery must not alert: %+v", fired)
	}
	if fired := e.observe("60006", hot, 2); len(fired) != 1 {
		t.Fatalf("re-armed condition must alert again: %+v", fired)
	}

	// 掉卡数变化（7/8 → 6/8）是新条件。
	dropped := func(reported int) []gpuHardwareCondition {
		return []gpuHardwareCondition{{Kind: gpuConditionDropped, GPUIndex: -1, Reported: reported, Expected: 8}}
	}
	e.observe("60008", dropped(7), 2)
	if fired := e.observe("60008", dropped(7), 2); len(fired) != 1 {
		t.Fatalf("7/8: %+v", fired)
	}
	e.observe("60008", dropped(6), 2)
	if fired := e.observe("60008", dropped(6), 2); len(fired) != 1 || fired[0].Reported != 6 {
		t.Fatalf("6/8 must alert as a new condition: %+v", fired)
	}
	e.forgetNode("60008")
	if fired := e.observe("60008", dropped(6), 2); len(fired) != 0 {
		t.Fatalf("forgetNode must reset the debounce: %+v", fired)
	}
}

func TestGPUHardwareAlertEventsGroupPerKind(t *testing.T) {
	fired := []gpuHardwareCondition{
		{Kind: gpuConditionThermal, GPUIndex: 5, GPUName: "A800", Value: 95},
		{Kind: gpuConditionThermal, GPUIndex: 2, GPUName: "A800", Value: 91},
		{Kind: gpuConditionDropped, GPUIndex: -1, Reported: 7, Expected: 8, Indices: []int32{0, 1, 2, 4, 5, 6, 7}},
	}
	events := gpuHardwareAlertEvents("60006", fired, 90, governanceTestNow)
	if len(events) != 2 {
		t.Fatalf("events=%d", len(events))
	}
	drop, hot := events[0], events[1]
	if drop.EventType != NotifyEventGPUHardwareAlert || drop.DedupeKey != "gpu_hw:60006:dropped:7/8:2026-12-18" || !strings.Contains(drop.Body, "0,1,2,4,5,6,7") {
		t.Fatalf("dropped event: %+v", drop)
	}
	if hot.DedupeKey != "gpu_hw:60006:thermal:2,5:2026-12-18" || !strings.Contains(hot.Title, "GPU 2,5") || !strings.Contains(hot.Body, "95℃") {
		t.Fatalf("thermal event: %+v", hot)
	}
	if hot.LinkPath != "/admin/status?tab=doctor" || hot.Priority != "" {
		t.Fatalf("thermal event must use the event default priority: %+v", hot)
	}
}

// ---------- 磁盘容量预警 ----------

func TestDiskUsageAlertThresholdsAndDailyDedupe(t *testing.T) {
	var e diskUsageAlertEvaluator
	mounts := func(pcts ...float64) []NodeMountUsage {
		out := make([]NodeMountUsage, 0, len(pcts))
		for i, p := range pcts {
			out = append(out, NodeMountUsage{Mountpoint: []string{"/", "/home", "/mnt/data"}[i], TotalGB: 100, UsedPct: p})
		}
		return out
	}
	now := governanceTestNow
	got := e.observe("60006", mounts(84.99, 85, 95), 85, 95, now)
	if len(got) != 2 || got[0].Mount.Mountpoint != "/home" || got[0].Level != diskUsageLevelWarning || got[1].Level != diskUsageLevelCritical {
		t.Fatalf("thresholds: %+v", got)
	}
	if again := e.observe("60006", mounts(84.99, 86, 99), 85, 95, now.Add(time.Hour)); len(again) != 0 {
		t.Fatalf("same level must alert once per day: %+v", again)
	}
	// 同一天升级到严重级别仍然通知。
	if up := e.observe("60006", mounts(50, 96, 99), 85, 95, now.Add(2*time.Hour)); len(up) != 1 || up[0].Mount.Mountpoint != "/home" || up[0].Level != diskUsageLevelCritical {
		t.Fatalf("escalation to critical: %+v", up)
	}
	// 其他节点独立计数；第二天重新通知。
	if other := e.observe("60007", mounts(90), 85, 95, now); len(other) != 1 {
		t.Fatalf("other node: %+v", other)
	}
	nextDay := now.Add(24 * time.Hour)
	if next := e.observe("60006", mounts(50, 96, 99), 85, 95, nextDay); len(next) != 2 {
		t.Fatalf("next day must alert again: %+v", next)
	}
	ev := diskUsageAlertEvent("60006", diskUsageAlert{Mount: NodeMountUsage{Mountpoint: "/home", TotalGB: 100, UsedGB: 96, AvailGB: 4, UsedPct: 96}, Level: diskUsageLevelCritical}, 85, 95, nextDay)
	if ev.Priority != NotifyPriorityHigh || ev.DedupeKey != "disk_usage:60006:/home:critical:2026-12-19" || !strings.Contains(ev.Title, "/home") {
		t.Fatalf("critical event: %+v", ev)
	}
	warn := diskUsageAlertEvent("60006", diskUsageAlert{Mount: NodeMountUsage{Mountpoint: "/", TotalGB: 100, UsedPct: 86}, Level: diskUsageLevelWarning}, 85, 95, nextDay)
	if warn.Priority != NotifyPriorityNormal || warn.EventType != NotifyEventDiskUsageAlert {
		t.Fatalf("warning event: %+v", warn)
	}
}

func TestReportMountUsagesPrefersHealthMounts(t *testing.T) {
	legacy := MetricsData{DiskTotalGB: 100, DiskUsedGB: 90}
	got, isLegacy := reportMountUsages(legacy)
	if !isLegacy || len(got) != 1 || got[0].UsedPct != 90 {
		t.Fatalf("legacy: %+v %v", got, isLegacy)
	}
	withHealth := legacy
	withHealth.Health = &NodeHealthDiagnostics{Mounts: []NodeMountUsage{{Mountpoint: "/data", TotalGB: 10, UsedGB: 1, UsedPct: 10}}}
	got, isLegacy = reportMountUsages(withHealth)
	if isLegacy || len(got) != 1 || got[0].Mountpoint != "/data" {
		t.Fatalf("health mounts: %+v %v", got, isLegacy)
	}
	// 新版 Agent 但挂载列表为空（例如 statfs 全部失败）时回退到旧字段。
	withHealth.Health = &NodeHealthDiagnostics{Hostname: "x"}
	if got, isLegacy = reportMountUsages(withHealth); !isLegacy || len(got) != 1 {
		t.Fatalf("empty health mounts must fall back: %+v %v", got, isLegacy)
	}
}

// ---------- 上报钩子 ----------

func governanceReport(nodeID string, devices []GPUDeviceStatus, procs ...UserProcess) MetricsData {
	return MetricsData{
		NodeID:                  nodeID,
		ReportID:                "r",
		MonitorMetricsAvailable: true,
		GPUDevices:              devices,
		DiskTotalGB:             100,
		DiskUsedGB:              10,
		Users:                   procs,
	}
}

func TestEvaluateClusterGovernanceDebouncesGPUAndAlertsDisk(t *testing.T) {
	s, _ := newGovernanceTestServer(t, Config{GPUIdleMinutes: -1}, &fakeGovernanceBackend{})
	devices := []GPUDeviceStatus{gpu(0, 50, 60), gpu(1, 50, 60), gpu(2, 50, 60)}
	report := governanceReport("60006", devices)
	report.Health = &NodeHealthDiagnostics{Mounts: []NodeMountUsage{{Mountpoint: "/home", TotalGB: 100, UsedGB: 96, AvailGB: 4, UsedPct: 96}}}

	events, idle := s.evaluateClusterGovernance(report, 4, governanceTestNow)
	if len(idle) != 0 || len(events) != 1 || events[0].EventType != NotifyEventDiskUsageAlert || events[0].Priority != NotifyPriorityHigh {
		t.Fatalf("first report: disk alert only, got %+v idle=%+v", events, idle)
	}
	events, _ = s.evaluateClusterGovernance(report, 4, governanceTestNow.Add(time.Minute))
	if len(events) != 1 || events[0].EventType != NotifyEventGPUHardwareAlert || !strings.Contains(events[0].Title, "3/4") {
		t.Fatalf("second report: dropped GPU alert, got %+v", events)
	}
	// 配置固定应有卡数时以配置为准：3 张即视为正常。
	s.cfg.GPUExpectedCounts = map[string]int{"60006": 3}
	s.gpuHWAlerts.forgetNode("60006")
	for i := range 3 {
		if events, _ := s.evaluateClusterGovernance(report, 4, governanceTestNow.Add(time.Duration(2+i)*time.Minute)); len(events) != 0 {
			t.Fatalf("pinned expected count: unexpected %+v", events)
		}
	}
}

func TestObserveClusterGovernanceSkipsNotificationsOnStandby(t *testing.T) {
	s, rec := newGovernanceTestServer(t, Config{HAEnabled: true, HARole: "standby", GPUIdleMinutes: -1}, &fakeGovernanceBackend{})
	report := governanceReport("60006", []GPUDeviceStatus{gpu(0, 10, 95)})
	s.observeClusterGovernance(report, 1, governanceTestNow)
	s.observeClusterGovernance(report, 1, governanceTestNow.Add(time.Minute))
	time.Sleep(50 * time.Millisecond)
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("standby must not send notifications: %+v", got)
	}
	// 状态仍随上报推进：已经越过去抖，切成主控后不会对同一持续条件重复告警。
	if fired := s.gpuHWAlerts.observe("60006", gpuHardwareConditions([]GPUDeviceStatus{gpu(0, 10, 95)}, true, 1, 90), 2); len(fired) != 0 {
		t.Fatalf("standby must still advance alert state: %+v", fired)
	}
}

func TestObserveClusterGovernanceDeliversOnPrimary(t *testing.T) {
	s, rec := newGovernanceTestServer(t, Config{GPUIdleMinutes: -1}, &fakeGovernanceBackend{})
	report := governanceReport("60006", []GPUDeviceStatus{gpu(0, 10, 95)})
	s.observeClusterGovernance(report, 1, governanceTestNow)
	s.observeClusterGovernance(report, 1, governanceTestNow.Add(time.Minute))
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := rec.all()
	if len(got) != 1 || got[0].EventType != NotifyEventGPUHardwareAlert || !strings.Contains(got[0].Title, "过热") {
		t.Fatalf("primary must notify thermal alert: %+v", got)
	}
}

// ---------- HTTP 接口与鉴权 ----------

func doGovernanceRequest(t *testing.T, h http.Handler, method, path, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func governanceRoleRouter(s *Server) *gin.Engine {
	r := gin.New()
	admin := r.Group("/api/admin")
	admin.Use(func(c *gin.Context) {
		role := strings.TrimSpace(c.GetHeader("X-Test-Role"))
		if role == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Set("auth_user", "tester")
		c.Set("auth_role", role)
		c.Set("auth_perms", uint32(permViewBoard|permViewNodes|permManageNodes|permReviewRequests))
		c.Next()
	})
	s.registerClusterGovernanceRoutes(admin)
	return r
}

var governancePaths = []struct{ method, path string }{
	{http.MethodGet, "/api/admin/cluster/doctor"},
	{http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline"},
	{http.MethodGet, "/api/admin/storage/overview"},
	{http.MethodGet, "/api/admin/gpu/idle-processes"},
}

func TestClusterGovernanceAuthBoundaries(t *testing.T) {
	backend := &fakeGovernanceBackend{resetResult: map[string]int{"60006": 7}}
	s, _ := newGovernanceTestServer(t, Config{}, backend)
	router := s.RouterWeb()
	for _, p := range governancePaths {
		for _, auth := range []string{"", "Bearer wrong", "Basic YWRtaW46YWRtaW4="} {
			if w := doGovernanceRequest(t, router, p.method, p.path, auth); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with %q: want 401, got %d", p.method, p.path, auth, w.Code)
			}
		}
	}
	// 高级用户（即使有节点管理权限）与普通用户都不能访问。
	roleRouter := governanceRoleRouter(s)
	for _, p := range governancePaths {
		for _, role := range []string{"power_user", "user"} {
			req := httptest.NewRequest(p.method, p.path, nil)
			req.Header.Set("X-Test-Role", role)
			w := httptest.NewRecorder()
			roleRouter.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %s as %s: want 403, got %d", p.method, p.path, role, w.Code)
			}
		}
	}
	if len(backend.resetCalls) != 0 {
		t.Fatalf("rejected requests reached the backend: %v", backend.resetCalls)
	}
	for _, p := range governancePaths {
		req := httptest.NewRequest(p.method, p.path, nil)
		req.Header.Set("X-Test-Role", "admin")
		w := httptest.NewRecorder()
		roleRouter.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s as admin: want 200, got %d %s", p.method, p.path, w.Code, w.Body.String())
		}
	}
}

func TestClusterGovernanceEndpointsWithAdminToken(t *testing.T) {
	nodes, snapshots := governanceDoctorFixture()
	backend := &fakeGovernanceBackend{
		nodes:       nodes,
		snapshots:   snapshots,
		homes:       []StorageHomeUsage{{NodeID: "60006", LocalUsername: "alice", PlatformUsername: "alice2024", HomeUsedGB: 12}},
		resetResult: map[string]int{"60006": 3},
	}
	s, _ := newGovernanceTestServer(t, Config{DiskUsageWarnPercent: 80, GPUExpectedCounts: map[string]int{"node-x": 8}}, backend)
	router := s.RouterWeb()
	const auth = "Bearer admin-token"

	w := doGovernanceRequest(t, router, http.MethodGet, "/api/admin/cluster/doctor", auth)
	if w.Code != http.StatusOK {
		t.Fatalf("doctor: %d %s", w.Code, w.Body.String())
	}
	var doctor struct {
		Nodes       []ClusterDoctorNode `json:"nodes"`
		GeneratedAt string              `json:"generated_at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doctor); err != nil || len(doctor.Nodes) != 3 || doctor.GeneratedAt == "" {
		t.Fatalf("doctor payload: err=%v %s", err, w.Body.String())
	}

	w = doGovernanceRequest(t, router, http.MethodGet, "/api/admin/storage/overview", auth)
	var storage struct {
		Mounts          []StorageMountRow `json:"mounts"`
		Users           []StorageUserRow  `json:"users"`
		WarnPercent     float64           `json:"warn_percent"`
		CriticalPercent float64           `json:"critical_percent"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &storage); err != nil || w.Code != http.StatusOK {
		t.Fatalf("storage: %d %s", w.Code, w.Body.String())
	}
	if len(storage.Mounts) != 4 || len(storage.Users) != 1 || storage.WarnPercent != 80 || storage.CriticalPercent != 95 {
		t.Fatalf("storage payload: %s", w.Body.String())
	}

	if w = doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", auth); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"gpu_expected":3`) {
		t.Fatalf("baseline reset: %d %s", w.Code, w.Body.String())
	}
	if w = doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/node-x/gpu-baseline", auth); w.Code != http.StatusConflict {
		t.Fatalf("config-pinned node must refuse reset: %d", w.Code)
	}
	if w = doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/99999/gpu-baseline", auth); w.Code != http.StatusNotFound {
		t.Fatalf("unknown node: %d", w.Code)
	}
	if !reflect.DeepEqual(backend.resetCalls, []string{"60006", "99999"}) {
		t.Fatalf("reset calls: %v", backend.resetCalls)
	}
}

func TestClusterGovernanceWithoutDatabase(t *testing.T) {
	s, _ := newGovernanceTestServer(t, Config{}, nil)
	router := s.RouterWeb()
	for _, path := range []string{"/api/admin/cluster/doctor", "/api/admin/storage/overview"} {
		if w := doGovernanceRequest(t, router, http.MethodGet, path, "Bearer admin-token"); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s without database: %d", path, w.Code)
		}
	}
	// 空转列表只读内存，没有数据库时也能返回（平台账号留空）。
	if w := doGovernanceRequest(t, router, http.MethodGet, "/api/admin/gpu/idle-processes", "Bearer admin-token"); w.Code != http.StatusOK {
		t.Fatalf("idle list without database: %d", w.Code)
	}
}

// ---------- 配置与数据兼容 ----------

func TestClusterGovernanceConfigDefaultsAndValidation(t *testing.T) {
	var cfg Config
	if err := cfg.validateClusterGovernance(); err != nil {
		t.Fatalf("zero config must be valid: %v", err)
	}
	idle := cfg.gpuIdleSettings()
	if !idle.Enabled || idle.MinMemoryMB != 2048 || idle.MaxUtilPercent != 5 || idle.IdleFor != 120*time.Minute ||
		idle.ReminderCooldown != 12*time.Hour || idle.EscalationCooldown != 24*time.Hour {
		t.Fatalf("idle defaults: %+v", idle)
	}
	if warn, crit := cfg.diskUsageThresholds(); warn != 85 || crit != 95 {
		t.Fatalf("disk defaults: %v %v", warn, crit)
	}
	if cfg.gpuAlertConsecutiveReports() != 2 || cfg.gpuAlertTemperatureC() != 90 {
		t.Fatal("gpu alert defaults")
	}
	zeroUtil := 0.0
	custom := Config{GPUIdleMinutes: 30, GPUIdleMaxUtilPercent: &zeroUtil, GPUIdleMinMemoryMB: 512}
	if got := custom.gpuIdleSettings(); got.IdleFor != 30*time.Minute || got.MaxUtilPercent != 0 || got.MinMemoryMB != 512 {
		t.Fatalf("custom idle settings: %+v", got)
	}
	if disabled := (Config{GPUIdleMinutes: -1}).gpuIdleSettings(); disabled.Enabled {
		t.Fatal("negative gpu_idle_minutes must disable idle tracking")
	}
	tooHigh := 101.0
	for name, bad := range map[string]Config{
		"util":     {GPUIdleMaxUtilPercent: &tooHigh},
		"order":    {DiskUsageWarnPercent: 96},
		"range":    {DiskUsageCriticalPercent: 120},
		"memory":   {GPUIdleMinMemoryMB: -1},
		"reports":  {GPUAlertConsecutiveReports: 61},
		"temp":     {GPUAlertTemperatureC: 200},
		"expected": {GPUExpectedCounts: map[string]int{"60006": 65}},
		"minutes":  {GPUIdleMinutes: 20000},
	} {
		if err := bad.validateClusterGovernance(); err == nil {
			t.Fatalf("%s: expected a validation error", name)
		}
	}
}

func TestMetricsDataHealthBackwardCompatible(t *testing.T) {
	var legacy MetricsData
	if err := json.Unmarshal([]byte(`{"node_id":"60006","report_id":"a","gpu_devices":[{"index":0,"utilization_percent":5}],"users":[]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Health != nil || legacy.GPUDevices[0].ECCUncorrected != 0 || legacy.GPUDevices[0].PCIeLinkWidth != 0 {
		t.Fatalf("legacy payload: %+v", legacy)
	}
	var current MetricsData
	payload := `{"node_id":"60006","report_id":"b","users":[],
	  "gpu_devices":[{"index":0,"ecc_uncorrected":2,"pcie_link_width":8,"pcie_link_width_max":16}],
	  "health":{"hostname":"h","ntp_synced":false,"clock_offset_ms":1.5,"d_state_processes":4,
	    "nfs_mounts":[{"mountpoint":"/shared/node","error":"timeout"}],
	    "mounts":[{"mountpoint":"/","total_gb":10,"used_gb":5,"used_pct":50}]}}`
	if err := json.Unmarshal([]byte(payload), &current); err != nil {
		t.Fatal(err)
	}
	h := normalizeNodeHealth(current.Health)
	if h == nil || h.NTPSynced == nil || *h.NTPSynced || h.DStateProcesses != 4 || len(h.NFSMounts) != 1 || h.NFSMounts[0].Reachable || len(h.Mounts) != 1 {
		t.Fatalf("health: %+v", h)
	}
	if current.GPUDevices[0].ECCUncorrected != 2 || !gpuPCIeDegraded(current.GPUDevices[0]) {
		t.Fatalf("gpu fields: %+v", current.GPUDevices[0])
	}
	if normalizeNodeHealth(nil) != nil {
		t.Fatal("nil health must stay nil so the stored snapshot is preserved")
	}
}

func TestNormalizeNodeHealthClampsGarbage(t *testing.T) {
	nan := math.NaN()
	h := normalizeNodeHealth(&NodeHealthDiagnostics{
		Hostname:        strings.Repeat("h", 500),
		ClockOffsetMS:   &nan,
		DStateProcesses: -3,
		XidCount:        intPtr(-1),
		NFSMounts:       []NFSMountHealth{{Mountpoint: ""}, {Mountpoint: "/a", LatencyMS: floatPtr(-5)}},
		Mounts:          []NodeMountUsage{{Mountpoint: "/", UsedPct: 250, TotalGB: -1}},
	})
	if len(h.Hostname) != 128 || h.ClockOffsetMS != nil || h.DStateProcesses != 0 || *h.XidCount != 0 {
		t.Fatalf("scalars: %+v", h)
	}
	if len(h.NFSMounts) != 1 || *h.NFSMounts[0].LatencyMS != 0 || h.Mounts[0].UsedPct != 100 || h.Mounts[0].TotalGB != 0 {
		t.Fatalf("lists: %+v %+v", h.NFSMounts, h.Mounts)
	}
}

// ---------- 通知事件 ----------

func TestGovernanceNotificationEventsAndPermissions(t *testing.T) {
	for _, key := range []string{NotifyEventGPUHardwareAlert, NotifyEventDiskUsageAlert, NotifyEventGPUIdleEscalated} {
		def, ok := findNotificationEventDef(key)
		if !ok || def.Category != "admin" || !def.AdminOnly {
			t.Fatalf("%s: %+v", key, def)
		}
		if !canReceiveNotificationEvent("admin", 0, key) {
			t.Fatalf("admin must receive %s", key)
		}
		if canReceiveNotificationEvent("power_user", ^uint32(0), key) {
			t.Fatalf("power users must not receive admin-only %s", key)
		}
		if canReceiveNotificationEvent("user", 0, key) {
			t.Fatalf("users must not receive %s", key)
		}
	}
	def, ok := findNotificationEventDef(NotifyEventUserGPUIdleReminder)
	if !ok || def.Category != "user" || def.DefaultPriority != NotifyPriorityNormal {
		t.Fatalf("idle reminder def: %+v", def)
	}
	if !canReceiveNotificationEvent("user", 0, NotifyEventUserGPUIdleReminder) || !canReceiveNotificationEvent("power_user", 0, NotifyEventUserGPUIdleReminder) {
		t.Fatal("users and power users must receive their own idle reminders")
	}
	if p := defaultPriorityForEvent(NotifyEventGPUHardwareAlert); p != NotifyPriorityHigh {
		t.Fatalf("gpu hardware default priority=%s", p)
	}
}

func TestResolveEffectivePriorityWithBase(t *testing.T) {
	daytime := time.Date(2026, 12, 18, 14, 0, 0, 0, beijingLocation)
	night := time.Date(2026, 12, 18, 23, 30, 0, 0, beijingLocation)
	ch := AdminNotificationChannel{QuietHoursEnabled: true, QuietStartHour: 23, QuietEndHour: 8}
	if p := resolveEffectivePriorityWithBase(ch, NotifyEventDiskUsageAlert, NotifyPriorityHigh, daytime); p != NotifyPriorityHigh {
		t.Fatalf("base priority: %s", p)
	}
	if p := resolveEffectivePriorityWithBase(ch, NotifyEventDiskUsageAlert, "", daytime); p != NotifyPriorityNormal {
		t.Fatalf("event default: %s", p)
	}
	if p := resolveEffectivePriorityWithBase(ch, NotifyEventDiskUsageAlert, NotifyPriorityHigh, night); p != NotifyPriorityLow {
		t.Fatalf("quiet hours must still demote: %s", p)
	}
	ch.EventPriorities = map[string]string{NotifyEventDiskUsageAlert: NotifyPriorityCritical}
	if p := resolveEffectivePriorityWithBase(ch, NotifyEventDiskUsageAlert, NotifyPriorityNormal, night); p != NotifyPriorityCritical {
		t.Fatalf("channel override wins: %s", p)
	}
	if p := resolveEffectivePriority(AdminNotificationChannel{}, NotifyEventGPUHardwareAlert, daytime); p != NotifyPriorityHigh {
		t.Fatalf("legacy resolver: %s", p)
	}
}
