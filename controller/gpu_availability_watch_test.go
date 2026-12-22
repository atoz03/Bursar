package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 测试替身 ----------

// fakeGPUWatchBackend 与 SQL 实现的约定一致：check 返回错误时不插入，Claim 只对进行中的订阅成功一次。
type fakeGPUWatchBackend struct {
	mu       sync.Mutex
	ws       *wsFakeBackend
	watches  []UserGPUWatch
	channels map[string]int
	nextID   int64
	listErr  error
	released int
}

var _ gpuWatchBackend = (*fakeGPUWatchBackend)(nil)

func (f *fakeGPUWatchBackend) ListUserGPUWatches(_ context.Context, username string, since time.Time, limit int) ([]UserGPUWatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []UserGPUWatch{}
	for _, w := range f.watches {
		if w.BillingUsername == username && (w.Status == gpuWatchStatusActive || (w.Status == gpuWatchStatusTriggered && !w.TriggeredAt.Before(since))) {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Status == gpuWatchStatusActive && out[j].Status != gpuWatchStatusActive
	})
	return out[:min(len(out), limit)], nil
}

func (f *fakeGPUWatchBackend) CreateUserGPUWatch(_ context.Context, in UserGPUWatch, now time.Time, check func(int, bool) error) (UserGPUWatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	active, duplicate := 0, false
	for _, w := range f.watches {
		if w.BillingUsername == in.BillingUsername && w.Status == gpuWatchStatusActive {
			active++
			duplicate = duplicate || (w.TargetType == in.TargetType && w.TargetValue == in.TargetValue && w.MinFreeGPUs == in.MinFreeGPUs)
		}
	}
	if err := check(active, duplicate); err != nil {
		return UserGPUWatch{}, err
	}
	f.nextID++
	in.ID, in.Status, in.CreatedAt, in.UpdatedAt = f.nextID, gpuWatchStatusActive, now, now
	f.watches = append(f.watches, in)
	return in, nil
}

func (f *fakeGPUWatchBackend) RemoveUserGPUWatch(_ context.Context, username string, id int64, now time.Time) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.watches {
		w := &f.watches[i]
		if w.ID != id || w.BillingUsername != username {
			continue
		}
		switch w.Status {
		case gpuWatchStatusActive:
			w.Status, w.UpdatedAt = gpuWatchStatusCancelled, now
			return gpuWatchStatusCancelled, nil
		case gpuWatchStatusTriggered:
			f.watches = append(f.watches[:i], f.watches[i+1:]...)
			return "removed", nil
		}
	}
	return "", sql.ErrNoRows
}

func (f *fakeGPUWatchBackend) ListActiveGPUWatchesForNode(ctx context.Context, nodeID string, models []string) ([]gpuWatchCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := []gpuWatchCandidate{}
	for _, w := range f.watches {
		match := w.Status == gpuWatchStatusActive && ((w.TargetType == gpuWatchTargetNode && w.TargetValue == nodeID) ||
			(w.TargetType == gpuWatchTargetGPUModel && wsStringSet(models)[strings.ToLower(w.TargetValue)]))
		if !match {
			continue
		}
		rows, _ := f.ws.ListUserNodeMappings(ctx, w.BillingUsername)
		if locals := indexUserNodeMappings(rows).Locals[nodeID]; len(locals) > 0 {
			out = append(out, gpuWatchCandidate{Watch: w, LocalUsernames: locals})
		}
	}
	return out, nil
}

func (f *fakeGPUWatchBackend) ClaimUserGPUWatch(_ context.Context, id int64, nodeID string, free int, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.watches {
		if w := &f.watches[i]; w.ID == id && w.Status == gpuWatchStatusActive {
			w.Status, w.TriggeredNodeID, w.TriggeredFreeGPUs, w.TriggeredAt, w.UpdatedAt = gpuWatchStatusTriggered, nodeID, free, &now, now
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeGPUWatchBackend) ReleaseUserGPUWatch(_ context.Context, id int64, claimedAt time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.watches {
		if w := &f.watches[i]; w.ID == id && w.Status == gpuWatchStatusTriggered && w.TriggeredAt.Equal(claimedAt) {
			w.Status, w.TriggeredNodeID, w.TriggeredFreeGPUs, w.TriggeredAt = gpuWatchStatusActive, "", 0, nil
			f.released++
			return nil
		}
	}
	return errors.New("没有可撤销的触发")
}

func (f *fakeGPUWatchBackend) CountPersonalEventChannels(_ context.Context, username string, eventType string) (int, error) {
	if eventType != NotifyEventUserGPUAvailable {
		return 0, fmt.Errorf("意外的事件 %s", eventType)
	}
	return f.channels[username], nil
}

func (f *fakeGPUWatchBackend) get(id int64) UserGPUWatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.watches {
		if w.ID == id {
			return w
		}
	}
	return UserGPUWatch{}
}

type gpuWatchEnv struct {
	*wsEnv
	b      *fakeGPUWatchBackend
	events []AdminNotificationEvent
	// notifyErr 非空时模拟入队失败。
	notifyErr error
}

func newGPUWatchEnv(t *testing.T) *gpuWatchEnv {
	t.Helper()
	e := &gpuWatchEnv{wsEnv: newWSEnv(t)}
	e.b = &fakeGPUWatchBackend{ws: e.fb, channels: map[string]int{}}
	e.s.gpuWatchStore = e.b
	e.s.gpuWatchNotify = func(ev AdminNotificationEvent) error {
		if e.notifyErr != nil {
			return e.notifyErr
		}
		e.events = append(e.events, ev)
		return nil
	}
	return e
}

func (e *gpuWatchEnv) watch(user, targetType, targetValue string, minFree int) int64 {
	e.t.Helper()
	w := e.do(wsCall{method: http.MethodPost, path: "/api/user/gpu-watches", user: user,
		body: map[string]any{"target_type": targetType, "target_value": targetValue, "min_free_gpus": minFree}})
	wsExpect(e.t, w, http.StatusOK, "")
	return wsDecode[struct {
		Watch UserGPUWatch `json:"watch"`
	}](e.t, w).Watch.ID
}

// report 模拟节点的一次实时上报：busy 中的卡有计算进程，其余空闲。每次上报时钟前进 1 分钟。
func (e *gpuWatchEnv) report(nodeID string, gpus int, busy ...int) int {
	e.t.Helper()
	e.clock.Advance(time.Minute)
	n, err := e.s.evaluateGPUWatches(context.Background(), watchReport(nodeID, "A100", gpus, busy...), e.clock.Now())
	if err != nil {
		e.t.Fatalf("评估失败：%v", err)
	}
	return n
}

func watchReport(nodeID, model string, gpus int, busy ...int) MetricsData {
	data := MetricsData{NodeID: nodeID, MonitorMetricsAvailable: true, GPUModel: model, GPUCount: gpus}
	for i := range gpus {
		d := GPUDeviceStatus{Index: int32(i), Name: model, MemoryUsedMB: 10, MemoryTotalMB: 81920}
		for _, b := range busy {
			if b == i {
				d.ComputeProcesses, d.MemoryUsedMB = 1, 40000
			}
		}
		data.GPUDevices = append(data.GPUDevices, d)
	}
	return data
}

// ---------- 空闲口径 ----------

func TestFreeGPUsFromReport(t *testing.T) {
	dev := func(idx int32, procs int, used, total float64) GPUDeviceStatus {
		return GPUDeviceStatus{Index: idx, Name: "A100", ComputeProcesses: procs, MemoryUsedMB: used, MemoryTotalMB: total}
	}
	data := MetricsData{
		MonitorMetricsAvailable: true,
		GPUModel:                "A100",
		GPUDevices: []GPUDeviceStatus{
			dev(5, 0, 0, 0),        // 显存总量未知：只看进程
			dev(0, 0, 10, 81920),   // 空闲
			dev(1, 1, 10, 81920),   // 有计算进程
			dev(2, 0, 4096, 81920), // 显存正好 5%：不算空闲
			dev(3, 0, 4095, 81920), // 略低于 5%
			dev(4, 0, 10, 81920),   // 上报里有归属进程
			{Index: 6, Name: "", MemoryTotalMB: 81920},
		},
		Users: []UserProcess{
			{Username: "alice", PID: 1, GPUUsage: []GPUUsage{{GPUID: 4}, {GPUID: -1}}},
			{Username: " ", PID: 2, GPUUsage: []GPUUsage{{GPUID: 0}}},
		},
	}
	want := []watchedGPU{{0, "A100"}, {3, "A100"}, {5, "A100"}, {6, "A100"}}
	if got := freeGPUsFromReport(data); !reflect.DeepEqual(got, want) {
		t.Fatalf("空闲卡=%v，期望 %v", got, want)
	}
	data.MonitorMetricsAvailable = false
	if got := freeGPUsFromReport(data); len(got) != 0 {
		t.Fatalf("没有逐卡指标时不能认为有空卡：%v", got)
	}
}

// 同一份逐卡指标，“我的节点”看板与空卡提醒必须得到相同的空闲卡。
func TestFreeGPUsMatchUserNodesBoard(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, beijingLocation)
	devices := []GPUDeviceStatus{}
	for i, used := range []float64{0, 10, 4095.94, 4095.96, 4096, 4100, 40000} {
		devices = append(devices, GPUDeviceStatus{Index: int32(i), Name: "A100", MemoryUsedMB: used, MemoryTotalMB: 81920, ComputeProcesses: i % 2})
		devices = append(devices, GPUDeviceStatus{Index: int32(i + 10), Name: "A100", MemoryUsedMB: used, MemoryTotalMB: 81920})
	}
	node := buildUserLiveNode(userLiveNodeInput{NodeID: "60009", LocalUsernames: []string{"a"}, Me: "alice", Now: now, Runtime: userNodeRuntime{
		StatusKnown: true, Status: NodeStatus{NodeID: "60009", LastSeenAt: now, IntervalSeconds: 60, GPUCount: len(devices)},
		MonitorKnown: true, Monitor: NodeMonitorStatus{NodeID: "60009", ReportTS: now, MonitorMetricsAvailable: true, GPUDevices: devices},
	}})
	board := []int{}
	for _, g := range node.GPUs {
		if g.Idle {
			board = append(board, g.Index)
		}
	}
	watched := []int{}
	for _, g := range freeGPUsFromReport(MetricsData{MonitorMetricsAvailable: true, GPUDevices: devices}) {
		watched = append(watched, g.Index)
	}
	if len(board) == 0 || len(board) == len(devices) || !reflect.DeepEqual(board, watched) {
		t.Fatalf("看板空闲=%v，空卡提醒=%v", board, watched)
	}
}

// ---------- 连续次数 ----------

func TestGPUWatchTrackerRequiresConsecutiveReports(t *testing.T) {
	var tr gpuWatchTracker
	start := time.Date(2026, 12, 20, 10, 0, 0, 0, beijingLocation)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	observe := func(node string, m int, ids ...int64) map[int64]bool {
		return tr.observe(node, ids, at(m), 10*time.Minute, 2)
	}

	if got := observe("n1", 0, 1, 2, 2); len(got) != 0 {
		t.Fatalf("第一次满足不能触发（重复 ID 也只算一次）：%v", got)
	}
	if got := observe("n1", 1, 1); !got[1] || len(got) != 1 {
		t.Fatalf("连续第二次应触发：%v", got)
	}
	if got := observe("n1", 2, 1, 2); !got[1] || got[2] {
		t.Fatalf("中断过的订阅重新计数，未被处理的订阅继续就绪：%v", got)
	}
	if got := observe("n2", 3, 2); len(got) != 0 {
		t.Fatalf("不同节点分别计数：%v", got)
	}
	if got := observe("n1", 14, 2); len(got) != 0 {
		t.Fatalf("间隔超过 10 分钟后重新计数：%v", got)
	}
	if got := observe("n1", 13); len(got) != 0 {
		t.Fatalf("乱序到达的旧上报：%v", got)
	}
	if got := observe("n1", 15, 2); !got[2] {
		t.Fatalf("旧上报不能清掉较新的计数：%v", got)
	}
	observe("n1", 16)
	observe("n2", 16)
	if len(tr.streaks) != 0 {
		t.Fatalf("不再满足的条目应清除：%v", tr.streaks)
	}
}

// ---------- 评估 ----------

func TestGPUWatchTriggersOnceAfterTwoReports(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 4)
	e.fb.mapUser("60009", "la", "alice")
	id := e.watch("alice", "node", "60009", 2)

	if e.report("60009", 4, 0, 1, 2) != 0 || e.report("60009", 4, 0, 1) != 0 {
		t.Fatal("空闲不足或只满足一次时不能触发")
	}
	if e.report("60009", 4, 0, 1, 2) != 0 || e.report("60009", 4, 0, 1) != 0 {
		t.Fatal("中间不满足一次后要重新计数")
	}
	if e.report("60009", 4, 0) != 1 {
		t.Fatal("连续两次满足应触发")
	}
	w := e.b.get(id)
	if w.Status != gpuWatchStatusTriggered || w.TriggeredNodeID != "60009" || w.TriggeredFreeGPUs != 3 || w.TriggeredAt == nil {
		t.Fatalf("触发后的订阅：%+v", w)
	}
	for range 3 {
		e.report("60009", 4)
	}
	if len(e.events) != 1 {
		t.Fatalf("每条订阅只能通知一次，实际 %d 次", len(e.events))
	}
	ev := e.events[0]
	if ev.EventType != NotifyEventUserGPUAvailable || ev.TargetUsername != "alice" || ev.DedupeKey != fmt.Sprintf("user_gpu_watch:%d", id) || ev.LinkPath != "/user/nodes" {
		t.Fatalf("通知：%+v", ev)
	}
	if ev.Title != "空卡提醒：60009 有 3 张空闲 GPU" || !strings.Contains(ev.Body, "空闲卡 1, 2, 3（A100）") || !strings.Contains(ev.Body, "已满足「节点 60009 ≥ 2 张」") {
		t.Fatalf("通知内容：%s\n%s", ev.Title, ev.Body)
	}
	if got, _ := ev.Data["gpu_indices"].([]int); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("通知数据：%v", ev.Data)
	}
}

func TestGPUWatchByModelFiresForOneNodeOnly(t *testing.T) {
	e := newGPUWatchEnv(t)
	for _, node := range []string{"60009", "60010", "60011"} {
		e.seedNode(node, 4)
	}
	e.fb.mapUser("60009", "la", "alice")
	e.fb.mapUser("60010", "la", "alice")
	id := e.watch("alice", "gpu_model", "a100", 3)
	if w := e.b.get(id); w.TargetValue != "A100" {
		t.Fatalf("型号应保存为节点上报的写法：%+v", w)
	}

	// 未绑定的节点即使满足条件也不参与匹配。
	e.report("60011", 4)
	if e.report("60011", 4) != 0 {
		t.Fatal("未绑定的节点不能触发")
	}
	// 每台节点各自连续两次才算；60010 先满足。
	e.report("60009", 4)
	e.report("60010", 4)
	e.report("60009", 4, 0, 1)
	if e.report("60010", 4) != 1 || e.report("60009", 4) != 0 || e.report("60009", 4) != 0 {
		t.Fatal("应只由最先连续满足的节点触发一次")
	}
	if w := e.b.get(id); w.TriggeredNodeID != "60010" || len(e.events) != 1 || !strings.Contains(e.events[0].Body, "已满足「A100 ≥ 3 张」") {
		t.Fatalf("触发节点：%+v %+v", w, e.events)
	}
}

func TestGPUWatchModelIgnoresOtherModelsOnMixedNode(t *testing.T) {
	w := UserGPUWatch{TargetType: gpuWatchTargetGPUModel, TargetValue: "RTX 4090"}
	free := []watchedGPU{{0, "RTX 4090"}, {1, "A100"}, {2, " rtx 4090 "}}
	if got := matchWatchedGPUs(w, free); len(got) != 2 || got[0].Index != 0 || got[1].Index != 2 {
		t.Fatalf("混插节点只统计订阅的型号：%v", got)
	}
	w.TargetType = gpuWatchTargetNode
	if got := matchWatchedGPUs(w, free); len(got) != 3 {
		t.Fatalf("按节点订阅统计全部型号：%v", got)
	}
}

func TestGPUWatchCountsOnlyGPUsUsableBySubscriber(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 4)
	e.fb.mapUser("60009", "la", "alice")
	e.fb.mapUser("60009", "lb", "bob")
	alice := e.watch("alice", "node", "60009", 2)
	bob := e.watch("bob", "node", "60009", 2)
	// GPU 3 忙。alice 看不到 GPU 3，GPU 1 只独享分配给 bob，GPU 2 同时分给两人，GPU 0 没有分配。
	e.fb.visibility["60009|la"] = &NodeUserGPUVisibility{NodeID: "60009", LocalUsername: "la", GPUIndices: []int{0, 1, 2}}
	st := e.fb.statuses["60009"]
	st.SSHExclusiveEnabled = true
	e.fb.statuses["60009"] = st
	e.fb.exclusive["60009"] = []NodeExclusiveGPUAssignment{
		{LocalUsername: "lb", GPUIndices: []int{1, 2}},
		{LocalUsername: "la", GPUIndices: []int{2}},
	}
	e.report("60009", 4, 3)
	if e.report("60009", 4, 3) != 2 {
		t.Fatalf("两人都应触发：%+v", e.events)
	}
	if a, b := e.b.get(alice), e.b.get(bob); a.TriggeredFreeGPUs != 2 || b.TriggeredFreeGPUs != 3 {
		t.Fatalf("alice 应有 GPU 0、2 可用，实际 %d 张；bob 应有 GPU 0、1、2 可用，实际 %d 张", a.TriggeredFreeGPUs, b.TriggeredFreeGPUs)
	}
	if got := e.events[0].Data["gpu_indices"]; !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("alice 的通知只能包含她可用的卡：%v", got)
	}

	// 解绑后订阅不再生效。
	e2 := newGPUWatchEnv(t)
	e2.seedNode("60009", 4)
	e2.fb.mapUser("60009", "la", "alice")
	e2.watch("alice", "node", "60009", 1)
	e2.report("60009", 4)
	e2.fb.unmapUser("60009", "alice")
	if e2.report("60009", 4) != 0 {
		t.Fatal("解绑后不能触发")
	}
}

func TestGPUWatchRetriesWhenEnqueueFails(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 4)
	e.fb.mapUser("60009", "la", "alice")
	id := e.watch("alice", "node", "60009", 1)
	e.report("60009", 4)
	e.notifyErr = errors.New("db down")
	e.clock.Advance(time.Minute)
	if _, err := e.s.evaluateGPUWatches(context.Background(), watchReport("60009", "A100", 4), e.clock.Now()); err == nil {
		t.Fatal("入队失败应返回错误")
	}
	if w := e.b.get(id); w.Status != gpuWatchStatusActive || e.b.released != 1 {
		t.Fatalf("入队失败后订阅应恢复为进行中：%+v", w)
	}
	e.notifyErr = nil
	if e.report("60009", 4) != 1 || len(e.events) != 1 {
		t.Fatalf("下一次上报应重试成功：%+v", e.events)
	}

	// 读取订阅失败时不改变连续次数，也不触发。
	e.b.listErr = errors.New("db down")
	if _, err := e.s.evaluateGPUWatches(context.Background(), watchReport("60009", "A100", 4), e.clock.Now()); err == nil {
		t.Fatal("读取失败应返回错误")
	}
}

func TestGPUWatchSkippedOnHAStandby(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 4)
	e.fb.mapUser("60009", "la", "alice")
	id := e.watch("alice", "node", "60009", 1)
	e.s.cfg.HAEnabled, e.s.cfg.HARole = true, "standby"
	// 备机若评估就会调用后端；用会报错的后端证明它根本没有被调用。
	e.b.listErr = errors.New("备机不应读取订阅")
	for range 3 {
		e.clock.Advance(time.Minute)
		e.s.observeGPUAvailability(watchReport("60009", "A100", 4), e.clock.Now())
	}
	time.Sleep(20 * time.Millisecond)
	if w := e.b.get(id); w.Status != gpuWatchStatusActive || len(e.events) != 0 || len(e.s.gpuWatches.lastSeen) != 0 {
		t.Fatalf("备机不能改变订阅或发送通知：%+v %v", w, e.events)
	}
}

// 主控在后台评估；并发上报时每条订阅也只触发一次。
func TestGPUWatchConcurrentReportsTriggerOnce(t *testing.T) {
	e := newGPUWatchEnv(t)
	for _, node := range []string{"n1", "n2", "n3"} {
		e.seedNode(node, 2)
		e.fb.mapUser(node, "la", "alice")
	}
	id := e.watch("alice", "gpu_model", "A100", 1)
	var mu sync.Mutex
	count := 0
	e.s.gpuWatchNotify = func(AdminNotificationEvent) error {
		mu.Lock()
		defer mu.Unlock()
		count++
		return nil
	}
	now := e.clock.Now()
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = e.s.evaluateGPUWatches(context.Background(), watchReport(fmt.Sprintf("n%d", i%3+1), "A100", 2), now)
		}()
	}
	wg.Wait()
	if w := e.b.get(id); count != 1 || w.Status != gpuWatchStatusTriggered {
		t.Fatalf("通知 %d 次，订阅 %+v", count, w)
	}
}

// ---------- 接口 ----------

func TestGPUWatchCreateValidation(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 4)
	e.seedNode("60010", 8)
	e.seedNode("60099", 8)
	e.fb.mapUser("60009", "la", "alice")
	e.fb.mapUser("60010", "la", "alice")
	e.fb.mapUser("cpu-only", "la", "alice")
	e.fb.visibility["60010|la"] = &NodeUserGPUVisibility{GPUIndices: []int{0, 1, 2, 3, 4, 5}}
	post := func(user string, body any) int {
		return e.do(wsCall{method: http.MethodPost, path: "/api/user/gpu-watches", user: user, body: body}).Code
	}
	for _, tc := range []struct {
		name, targetType, value string
		min                     int
		code                    int
		reason                  string
	}{
		{"未绑定的节点", "node", "60099", 1, http.StatusForbidden, "node_not_mapped"},
		{"节点为空", "node", "", 1, http.StatusForbidden, "node_not_mapped"},
		{"没有 GPU 的节点", "node", "cpu-only", 1, http.StatusBadRequest, "node_gpu_unknown"},
		{"数量为 0", "node", "60009", 0, http.StatusBadRequest, "invalid_min_free_gpus"},
		{"超过节点卡数", "node", "60009", 5, http.StatusBadRequest, "invalid_min_free_gpus"},
		{"超过可见卡数", "node", "60010", 7, http.StatusBadRequest, "invalid_min_free_gpus"},
		{"型号不存在", "gpu_model", "H100", 1, http.StatusBadRequest, "gpu_model_not_found"},
		{"型号为空", "gpu_model", " ", 1, http.StatusBadRequest, "gpu_model_not_found"},
		{"超过单台节点的型号卡数", "gpu_model", "A100", 7, http.StatusBadRequest, "invalid_min_free_gpus"},
		{"目标类型不合法", "rack", "60009", 1, http.StatusBadRequest, "invalid_target_type"},
	} {
		w := e.do(wsCall{method: http.MethodPost, path: "/api/user/gpu-watches", user: "alice",
			body: map[string]any{"target_type": tc.targetType, "target_value": tc.value, "min_free_gpus": tc.min}})
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.reason) {
			t.Errorf("%s：%d %s", tc.name, w.Code, w.Body.String())
		}
	}
	if code := post("alice", "{"); code != http.StatusBadRequest {
		t.Errorf("非法 JSON：%d", code)
	}
	admin := e.do(wsCall{method: http.MethodPost, path: "/api/user/gpu-watches", user: "alice", role: "admin",
		body: map[string]any{"target_type": "node", "target_value": "60009", "min_free_gpus": 1}})
	wsExpect(t, admin, http.StatusForbidden, "gpu_watch_role_unsupported")
	if len(e.b.watches) != 0 {
		t.Fatalf("校验失败时不能写入：%+v", e.b.watches)
	}
}

func TestGPUWatchListCapDuplicateAndRemove(t *testing.T) {
	e := newGPUWatchEnv(t)
	e.seedNode("60009", 8)
	e.fb.mapUser("60009", "la", "alice")
	e.fb.mapUser("60009", "lb", "bob")
	e.b.channels["alice"] = 2

	first := e.watch("alice", "node", "60009", 1)
	body := func(n int) map[string]any {
		return map[string]any{"target_type": "node", "target_value": "60009", "min_free_gpus": n}
	}
	create := func(n int) wsCall {
		return wsCall{method: http.MethodPost, path: "/api/user/gpu-watches", user: "alice", body: body(n)}
	}
	wsExpect(t, e.do(create(1)), http.StatusConflict, "gpu_watch_duplicate")
	for n := 2; n <= gpuWatchMaxActivePerUser; n++ {
		wsExpect(t, e.do(create(n)), http.StatusOK, "")
	}
	wsExpect(t, e.do(create(6)), http.StatusConflict, "gpu_watch_limit_reached")
	e.watch("bob", "node", "60009", 1) // 上限按用户计算

	type listResp struct {
		Watches            []UserGPUWatch `json:"watches"`
		ActiveCount        int            `json:"active_count"`
		MaxActive          int            `json:"max_active"`
		NotifyChannelCount int            `json:"notify_channel_count"`
	}
	list := func(user string) listResp {
		w := e.do(wsCall{method: http.MethodGet, path: "/api/user/gpu-watches", user: user})
		wsExpect(t, w, http.StatusOK, "")
		if strings.Contains(w.Body.String(), "billing_username") {
			t.Fatalf("响应不应包含内部字段：%s", w.Body.String())
		}
		return wsDecode[listResp](t, w)
	}
	if got := list("alice"); got.ActiveCount != 5 || got.MaxActive != 5 || got.NotifyChannelCount != 2 || len(got.Watches) != 5 {
		t.Fatalf("列表：%+v", got)
	}

	remove := func(user string, id int64) wsCall {
		return wsCall{method: http.MethodDelete, path: fmt.Sprintf("/api/user/gpu-watches/%d", id), user: user}
	}
	wsExpect(t, e.do(remove("bob", first)), http.StatusNotFound, "not_found")
	wsExpect(t, e.do(remove("alice", first)), http.StatusOK, "")
	wsExpect(t, e.do(remove("alice", first)), http.StatusNotFound, "not_found")
	wsExpect(t, e.do(wsCall{method: http.MethodDelete, path: "/api/user/gpu-watches/x", user: "alice"}), http.StatusBadRequest, "")
	wsExpect(t, e.do(create(1)), http.StatusOK, "") // 取消后可以重新订阅

	// 已触发的记录保留 7 天，也可以直接移除。
	e.report("60009", 8)
	if n := e.report("60009", 8); n != 6 {
		t.Fatalf("全部 6 条订阅都应触发，实际 %d", n)
	}
	got := list("alice")
	if got.ActiveCount != 0 || len(got.Watches) != 5 || got.Watches[0].TriggeredAt == nil {
		t.Fatalf("触发后的列表：%+v", got)
	}
	wsExpect(t, e.do(remove("alice", got.Watches[0].ID)), http.StatusOK, "")
	if got := list("alice"); len(got.Watches) != 4 {
		t.Fatalf("移除后的列表：%+v", got)
	}
	e.clock.Advance(gpuWatchRecentWindow + time.Hour)
	if got := list("alice"); len(got.Watches) != 0 {
		t.Fatalf("7 天前触发的记录不再列出：%+v", got)
	}
}

func TestGPUAvailableEventIsPersonalAndNormalPriority(t *testing.T) {
	def, ok := findNotificationEventDef(NotifyEventUserGPUAvailable)
	if !ok || def.Category != "user" || def.DefaultPriority != NotifyPriorityNormal || def.AdminOnly {
		t.Fatalf("事件定义：%+v", def)
	}
	if !canReceiveNotificationEvent("user", 0, NotifyEventUserGPUAvailable) || !canReceiveNotificationEvent("power_user", 0, NotifyEventUserGPUAvailable) ||
		canReceiveNotificationEvent("admin", ^uint32(0), NotifyEventUserGPUAvailable) {
		t.Fatal("空卡提醒只面向普通用户与高级用户")
	}
}
