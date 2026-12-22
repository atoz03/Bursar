package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func idleTestConfig() gpuIdleConfig {
	return Config{SampleIntervalSeconds: 60}.gpuIdleSettings()
}

func idleProc(user string, pid int32, usage ...GPUUsage) UserProcess {
	return UserProcess{Username: user, PID: pid, Command: "python train.py --epochs 100", GPUUsage: usage}
}

func onGPU(idx int32, memMB float64) GPUUsage {
	return GPUUsage{GPUID: idx, GPUModel: "NVIDIA A800", MemoryMB: memMB}
}

func TestGPUIdleObservationsFromReport(t *testing.T) {
	cfg := idleTestConfig()
	data := MetricsData{
		NodeID:     "60006",
		GPUDevices: []GPUDeviceStatus{gpu(0, 0, 40), gpu(1, 5, 40), gpu(2, 6, 40), gpu(3, 0, 40)},
		Users: []UserProcess{
			idleProc("alice", 100, onGPU(0, 4096)),                      // 空闲卡 + 大显存
			idleProc("bob", 101, onGPU(1, 1024), onGPU(1, 1024)),        // 同一卡的多条记录合并为 2048
			idleProc("carol", 102, onGPU(2, 30000)),                     // 卡利用率 6% > 5%
			idleProc("dave", 103, onGPU(3, 2047)),                       // 显存不足阈值
			idleProc("erin", 104, onGPU(7, 8192)),                       // 上报里没有这张卡
			idleProc("frank", 105, GPUUsage{GPUID: -1, MemoryMB: 9000}), // 无法映射到卡号
			idleProc("", 106, onGPU(0, 9000)),
		},
	}
	got := gpuIdleObservationsFromReport(data, cfg)
	keys := make([]string, 0, len(got))
	for _, o := range got {
		keys = append(keys, o.Username)
	}
	if !reflect.DeepEqual(keys, []string{"alice", "bob"}) {
		t.Fatalf("candidates=%v", keys)
	}
	if got[1].MemoryMB != 2048 || got[1].GPUUtilPct != 5 || got[0].GPUName != "NVIDIA A800" {
		t.Fatalf("candidate detail: %+v", got)
	}
	if out := gpuIdleObservationsFromReport(MetricsData{Users: data.Users}, cfg); len(out) != 0 {
		t.Fatalf("no per-GPU metrics must yield no candidates: %+v", out)
	}
}

// idleRun 模拟逐分钟上报：observe 前 n 分钟都处于空转，返回全部通知。
func idleRun(tr *gpuIdleTracker, nodeID string, obs []gpuIdleObservation, start time.Time, minutes int, cfg gpuIdleConfig) []gpuIdleNotice {
	var out []gpuIdleNotice
	for m := 0; m <= minutes; m++ {
		out = append(out, tr.observe(nodeID, obs, start.Add(time.Duration(m)*time.Minute), cfg)...)
	}
	return out
}

func noticeKinds(ns []gpuIdleNotice) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.Kind)
	}
	return out
}

func TestGPUIdleTrackerReminderAndEscalation(t *testing.T) {
	cfg := idleTestConfig()
	var tr gpuIdleTracker
	start := governanceTestNow
	alice := []gpuIdleObservation{{GPUIndex: 0, GPUName: "A800", PID: 100, Username: "alice", MemoryMB: 4096, Command: "python a.py"}}

	if got := idleRun(&tr, "60006", alice, start, 119, cfg); len(got) != 0 {
		t.Fatalf("no notice before 120 minutes: %v", noticeKinds(got))
	}
	got := tr.observe("60006", alice, start.Add(120*time.Minute), cfg)
	if len(got) != 1 || got[0].Kind != gpuIdleNoticeReminder || got[0].IdleMinutes != 120 || got[0].Threshold != 120 || got[0].Username != "alice" {
		t.Fatalf("reminder at 120 minutes: %+v", got)
	}
	if got := idleRun(&tr, "60006", alice, start.Add(121*time.Minute), 118, cfg); len(got) != 0 {
		t.Fatalf("reminder must not repeat inside the cooldown: %v", noticeKinds(got))
	}
	got = tr.observe("60006", alice, start.Add(240*time.Minute), cfg)
	if len(got) != 1 || got[0].Kind != gpuIdleNoticeEscalation || got[0].IdleMinutes != 240 || got[0].Threshold != 240 {
		t.Fatalf("escalation at 240 minutes: %+v", got)
	}
	// 12 小时后（仍空转）再次提醒；24 小时后再次升级。
	got = idleRun(&tr, "60006", alice, start.Add(241*time.Minute), 12*60-1, cfg)
	if kinds := noticeKinds(got); !reflect.DeepEqual(kinds, []string{gpuIdleNoticeReminder}) {
		t.Fatalf("second reminder after 12h cooldown: %v", kinds)
	}
	if got[0].At != start.Add(120*time.Minute+12*time.Hour) {
		t.Fatalf("second reminder at %s", got[0].At)
	}
	got = idleRun(&tr, "60006", alice, start.Add(241*time.Minute+12*time.Hour), 12*60, cfg)
	if kinds := noticeKinds(got); !reflect.DeepEqual(kinds, []string{gpuIdleNoticeReminder, gpuIdleNoticeEscalation}) {
		t.Fatalf("after 24h: %v", kinds)
	}
}

func TestGPUIdleTrackerResetsOnActivityAndExit(t *testing.T) {
	cfg := idleTestConfig()
	var tr gpuIdleTracker
	start := governanceTestNow
	alice := []gpuIdleObservation{{GPUIndex: 0, PID: 100, Username: "alice", MemoryMB: 4096}}

	idleRun(&tr, "60006", alice, start, 100, cfg)
	// 卡利用率回升：该 (进程, 卡) 不再是候选，状态立即清除。
	tr.observe("60006", nil, start.Add(101*time.Minute), cfg)
	if rows := tr.snapshot(start.Add(101*time.Minute), cfg); len(rows) != 0 {
		t.Fatalf("activity must clear the entry: %+v", rows)
	}
	if got := idleRun(&tr, "60006", alice, start.Add(102*time.Minute), 119, cfg); len(got) != 0 {
		t.Fatalf("idle window must restart after activity: %v", noticeKinds(got))
	}
	if got := tr.observe("60006", alice, start.Add(222*time.Minute), cfg); len(got) != 1 || got[0].Kind != gpuIdleNoticeReminder {
		t.Fatalf("reminder 120 minutes after the restart: %+v", got)
	}

	// 进程退出（PID 不再出现）同样立即清除；新 PID 从零计时。
	bob := []gpuIdleObservation{{GPUIndex: 1, PID: 200, Username: "bob", MemoryMB: 8192}}
	idleRun(&tr, "60007", bob, start, 110, cfg)
	bobRestarted := []gpuIdleObservation{{GPUIndex: 1, PID: 201, Username: "bob", MemoryMB: 8192}}
	if got := idleRun(&tr, "60007", bobRestarted, start.Add(111*time.Minute), 60, cfg); len(got) != 0 {
		t.Fatalf("a new PID must start from zero: %v", noticeKinds(got))
	}
	for _, row := range tr.snapshot(start.Add(171*time.Minute), cfg) {
		if row.Entry.Key.PID == 200 {
			t.Fatal("exited PID must be removed")
		}
	}

	// 一个节点的上报不影响其他节点的条目。
	var iso gpuIdleTracker
	iso.observe("60006", alice, start, cfg)
	iso.observe("60007", bob, start.Add(time.Minute), cfg)
	iso.observe("60007", nil, start.Add(2*time.Minute), cfg)
	if rows := iso.snapshot(start.Add(2*time.Minute), cfg); len(rows) != 1 || rows[0].Entry.Key.NodeID != "60006" {
		t.Fatalf("a report from 60007 must not touch 60006: %+v", rows)
	}
}

func TestGPUIdleTrackerGapRestartsWindowAndPrunesStaleNodes(t *testing.T) {
	cfg := idleTestConfig()
	var tr gpuIdleTracker
	start := governanceTestNow
	alice := []gpuIdleObservation{{GPUIndex: 0, PID: 100, Username: "alice", MemoryMB: 4096}}

	idleRun(&tr, "60006", alice, start, 90, cfg)
	// 中间 15 分钟没有上报（超过 10 分钟间隔上限）：无法确认期间一直空转，重新计时。
	if got := idleRun(&tr, "60006", alice, start.Add(105*time.Minute), 100, cfg); len(got) != 0 {
		t.Fatalf("gap must restart the idle window: %v", noticeKinds(got))
	}
	rows := tr.snapshot(start.Add(205*time.Minute), cfg)
	if len(rows) != 1 || rows[0].Entry.idleFor() != 100*time.Minute {
		t.Fatalf("idle duration after gap: %+v", rows)
	}
	// 节点停止上报后，条目在间隔上限后从列表消失。
	if rows := tr.snapshot(start.Add(216*time.Minute), cfg); len(rows) != 0 {
		t.Fatalf("stale entries must be pruned: %+v", rows)
	}
}

func TestGPUIdleTrackerReminderCooldownSurvivesActivity(t *testing.T) {
	cfg := idleTestConfig()
	var tr gpuIdleTracker
	start := governanceTestNow
	alice := []gpuIdleObservation{{GPUIndex: 0, PID: 100, Username: "alice", MemoryMB: 4096}}
	if got := idleRun(&tr, "60006", alice, start, 120, cfg); len(got) != 1 {
		t.Fatalf("first reminder: %v", noticeKinds(got))
	}
	// 进程短暂活跃后再次空转满 120 分钟：仍在 12 小时冷却期内，不再提醒。
	tr.observe("60006", nil, start.Add(121*time.Minute), cfg)
	if got := idleRun(&tr, "60006", alice, start.Add(122*time.Minute), 130, cfg); len(got) != 0 {
		t.Fatalf("reminder cooldown is per (node, pid): %v", noticeKinds(got))
	}
}

func TestGPUIdleTrackerMergesGPUsPerProcess(t *testing.T) {
	cfg := idleTestConfig()
	var tr gpuIdleTracker
	start := governanceTestNow
	obs := []gpuIdleObservation{
		{GPUIndex: 3, PID: 100, Username: "alice", MemoryMB: 4096},
		{GPUIndex: 1, PID: 100, Username: "alice", MemoryMB: 4096},
	}
	got := idleRun(&tr, "60006", obs, start, 120, cfg)
	if len(got) != 1 || len(got[0].GPUs) != 2 || got[0].GPUs[0].Key.GPUIndex != 1 || got[0].GPUs[1].Key.GPUIndex != 3 {
		t.Fatalf("one reminder per process listing both GPUs: %+v", got)
	}
}

func TestGPUIdleNotificationEvents(t *testing.T) {
	at := governanceTestNow
	n := gpuIdleNotice{
		Kind: gpuIdleNoticeReminder, NodeID: "60006", PID: 4242, Username: "alice", Command: strings.Repeat("x", 300),
		IdleMinutes: 120, Threshold: 120, At: at,
		GPUs: []gpuIdleEntry{{Key: gpuIdleKey{NodeID: "60006", GPUIndex: 2, PID: 4242, Username: "alice"}, GPUName: "A800", MemoryMB: 30000, IdleSince: at.Add(-120 * time.Minute)}},
	}
	if _, ok := gpuIdleNotificationEvent(n, ""); ok {
		t.Fatal("reminders for unmapped local accounts must not be sent")
	}
	ev, ok := gpuIdleNotificationEvent(n, "alice2024")
	if !ok || ev.EventType != NotifyEventUserGPUIdleReminder || ev.TargetUsername != "alice2024" || ev.LinkPath != "/user/nodes" {
		t.Fatalf("reminder: %+v", ev)
	}
	bucket := at.Unix() / int64((12 * time.Hour).Seconds())
	if ev.DedupeKey != "gpu_idle_reminder:60006:4242:"+itoa64(bucket) || !strings.Contains(ev.Body, "PID 4242") || !strings.Contains(ev.Body, "平台不杀进程") || !strings.Contains(ev.Title, "60006 卡 2 已空转 120 分钟") {
		t.Fatalf("reminder content: %+v", ev)
	}
	if got := strings.Count(ev.Body, "x"); got != 48 {
		t.Fatalf("command must be truncated to 48 characters in reminders, got %d", got)
	}
	n.Kind = gpuIdleNoticeEscalation
	n.IdleMinutes = 240
	esc, ok := gpuIdleNotificationEvent(n, "")
	if !ok || esc.EventType != NotifyEventGPUIdleEscalated || esc.TargetUsername != "" || !strings.Contains(esc.Title, "PID 4242（alice）") {
		t.Fatalf("escalation without platform user: %+v", esc)
	}
	if got := strings.Count(esc.Body, "x"); got != 160 {
		t.Fatalf("command must be truncated to 160 characters in escalations, got %d", got)
	}
	esc, _ = gpuIdleNotificationEvent(n, "alice2024")
	if !strings.Contains(esc.Title, "alice / alice2024") || esc.LinkPath != "/admin/status?tab=idle" {
		t.Fatalf("escalation with platform user: %+v", esc)
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestDeliverGovernanceNotificationsResolvesPlatformUsers(t *testing.T) {
	backend := &fakeGovernanceBackend{billing: map[nodeLocalKey]string{{NodeID: "60006", LocalUsername: "alice"}: "alice2024"}}
	s, rec := newGovernanceTestServer(t, Config{}, backend)
	at := governanceTestNow
	entry := gpuIdleEntry{Key: gpuIdleKey{NodeID: "60006", GPUIndex: 0, PID: 1, Username: "alice"}, IdleSince: at.Add(-2 * time.Hour)}
	notices := []gpuIdleNotice{
		{Kind: gpuIdleNoticeReminder, NodeID: "60006", PID: 1, Username: "alice", IdleMinutes: 120, At: at, GPUs: []gpuIdleEntry{entry}},
		{Kind: gpuIdleNoticeReminder, NodeID: "60006", PID: 2, Username: "ghost", IdleMinutes: 120, At: at, GPUs: []gpuIdleEntry{entry}},
		{Kind: gpuIdleNoticeEscalation, NodeID: "60006", PID: 2, Username: "ghost", IdleMinutes: 240, At: at, GPUs: []gpuIdleEntry{entry}},
	}
	s.deliverGovernanceNotifications(context.Background(), []AdminNotificationEvent{{EventType: NotifyEventDiskUsageAlert, Title: "disk"}}, notices)
	got := rec.all()
	types := make([]string, 0, len(got))
	for _, ev := range got {
		types = append(types, ev.EventType+"→"+ev.TargetUsername)
	}
	want := []string{NotifyEventDiskUsageAlert + "→", NotifyEventUserGPUIdleReminder + "→alice2024", NotifyEventGPUIdleEscalated + "→"}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("delivered=%v want %v", types, want)
	}

	// 解析失败时仍发送管理员升级通知，用户提醒因找不到平台账号而跳过。
	backend.resolveErr = errors.New("db down")
	rec.events = nil
	s.deliverGovernanceNotifications(context.Background(), nil, notices)
	if got := rec.all(); len(got) != 1 || got[0].EventType != NotifyEventGPUIdleEscalated {
		t.Fatalf("on resolve failure: %+v", got)
	}
}

func TestEvaluateClusterGovernanceFeedsIdleTracker(t *testing.T) {
	s, _ := newGovernanceTestServer(t, Config{GPUIdleMinutes: 2}, &fakeGovernanceBackend{})
	report := governanceReport("60006", []GPUDeviceStatus{gpu(0, 0, 40)}, idleProc("alice", 100, onGPU(0, 4096)))
	var reminders []gpuIdleNotice
	for m := 0; m <= 2; m++ {
		_, idle := s.evaluateClusterGovernance(report, 1, governanceTestNow.Add(time.Duration(m)*time.Minute))
		reminders = append(reminders, idle...)
	}
	if len(reminders) != 1 || reminders[0].Kind != gpuIdleNoticeReminder || reminders[0].IdleMinutes != 2 {
		t.Fatalf("configured 2-minute idle threshold: %+v", reminders)
	}
	// 卡开始计算：跟踪立即清除。
	busy := governanceReport("60006", []GPUDeviceStatus{gpu(0, 80, 60)}, idleProc("alice", 100, onGPU(0, 4096)))
	s.evaluateClusterGovernance(busy, 1, governanceTestNow.Add(3*time.Minute))
	if rows := s.gpuIdle.snapshot(governanceTestNow.Add(3*time.Minute), s.cfg.gpuIdleSettings()); len(rows) != 0 {
		t.Fatalf("busy GPU must clear tracking: %+v", rows)
	}

	// 关闭空转跟踪时清空节点状态，不产生通知。
	s.cfg.GPUIdleMinutes = -1
	for m := 0; m <= 5; m++ {
		if _, idle := s.evaluateClusterGovernance(report, 1, governanceTestNow.Add(time.Duration(10+m)*time.Minute)); len(idle) != 0 {
			t.Fatalf("disabled idle tracking must not notify: %+v", idle)
		}
	}
}

func TestGPUIdleProcessesEndpoint(t *testing.T) {
	backend := &fakeGovernanceBackend{billing: map[nodeLocalKey]string{{NodeID: "60006", LocalUsername: "alice"}: "alice2024"}}
	s, _ := newGovernanceTestServer(t, Config{}, backend)
	cfg := s.cfg.gpuIdleSettings()
	start := governanceTestNow.Add(-130 * time.Minute)
	obs := []gpuIdleObservation{
		{GPUIndex: 0, GPUName: "A800", PID: 100, Username: "alice", MemoryMB: 4096.4, GPUUtilPct: 1, Command: "python a.py"},
		{GPUIndex: 1, GPUName: "A800", PID: 300, Username: "nobody", MemoryMB: 8192},
	}
	idleRun(&s.gpuIdle, "60006", obs, start, 130, cfg)

	w := doGovernanceRequest(t, s.RouterWeb(), http.MethodGet, "/api/admin/gpu/idle-processes", "Bearer admin-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Processes []GPUIdleProcessRow `json:"processes"`
		Config    struct {
			Enabled         bool    `json:"enabled"`
			MinMemoryMB     float64 `json:"min_memory_mb"`
			MaxUtilPercent  float64 `json:"max_util_percent"`
			IdleMinutes     int     `json:"idle_minutes"`
			EscalateMinutes int     `json:"escalate_minutes"`
		} `json:"config"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Processes) != 2 || !resp.Config.Enabled || resp.Config.IdleMinutes != 120 || resp.Config.EscalateMinutes != 240 || resp.Config.MinMemoryMB != 2048 {
		t.Fatalf("payload: %s", w.Body.String())
	}
	var alice GPUIdleProcessRow
	for _, p := range resp.Processes {
		if p.PID == 100 {
			alice = p
		}
	}
	if alice.PlatformUsername != "alice2024" || alice.IdleMinutes != 130 || alice.MemoryMB != 4096 || alice.RemindedAt == nil || alice.EscalatedAt != nil || alice.Command != "python a.py" {
		t.Fatalf("alice row: %+v", alice)
	}
}
