package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// GPU 空转跟踪：进程在某张卡上占用显存 ≥ MinMemoryMB，且这张卡的利用率 ≤ MaxUtilPercent，
// 连续观测达到 IdleFor 时提醒绑定的平台用户（同一进程 12 小时内只提醒一次），达到 2 × IdleFor 时
// 通知管理员（24 小时内一次）。卡的利用率超过阈值、进程不再出现在上报里或显存降到阈值以下时立即清零。
// 只观察和通知，从不结束进程。状态在内存里，控制器重启后重新计时。

type gpuIdleKey struct {
	NodeID   string
	GPUIndex int32
	PID      int32
	Username string
}

type gpuIdleProcKey struct {
	NodeID string
	PID    int32
}

type gpuIdleObservation struct {
	GPUIndex   int32
	GPUName    string
	PID        int32
	Username   string
	MemoryMB   float64
	GPUUtilPct float64
	Command    string
}

type gpuIdleEntry struct {
	Key        gpuIdleKey
	GPUName    string
	MemoryMB   float64
	GPUUtilPct float64
	Command    string
	IdleSince  time.Time
	LastSeen   time.Time
}

func (e *gpuIdleEntry) idleFor() time.Duration {
	if e.LastSeen.Before(e.IdleSince) {
		return 0
	}
	return e.LastSeen.Sub(e.IdleSince)
}

// gpuIdleNotice 是一次需要发送的提醒或升级通知（同一进程的多张空转卡合并在一起）。
type gpuIdleNotice struct {
	Kind        string // reminder | escalation
	NodeID      string
	PID         int32
	Username    string
	Command     string
	IdleMinutes int
	Threshold   int
	GPUs        []gpuIdleEntry
	At          time.Time
}

const (
	gpuIdleNoticeReminder   = "reminder"
	gpuIdleNoticeEscalation = "escalation"
)

// gpuIdleTracker 的零值可直接使用。
type gpuIdleTracker struct {
	mu        sync.Mutex
	entries   map[gpuIdleKey]*gpuIdleEntry
	reminded  map[gpuIdleProcKey]time.Time
	escalated map[gpuIdleProcKey]time.Time
}

// gpuIdleObservationsFromReport 从一次上报中挑出“占显存且所在卡空闲”的 (进程, 卡)。
// 卡的利用率是整卡指标：同卡上有别的进程在算时，这张卡上的所有进程都不算空转。
func gpuIdleObservationsFromReport(data MetricsData, cfg gpuIdleConfig) []gpuIdleObservation {
	type deviceInfo struct {
		util float64
		name string
	}
	devices := make(map[int32]deviceInfo, len(data.GPUDevices))
	for _, d := range normalizeMonitorGPUDevices(data.GPUDevices) {
		devices[d.Index] = deviceInfo{util: d.UtilizationPct, name: d.Name}
	}
	if len(devices) == 0 {
		return nil
	}
	type procGPU struct {
		pid int32
		idx int32
	}
	merged := make(map[procGPU]*gpuIdleObservation)
	order := make([]procGPU, 0)
	for _, proc := range data.Users {
		username := strings.TrimSpace(proc.Username)
		if username == "" || proc.PID <= 0 {
			continue
		}
		for _, usage := range proc.GPUUsage {
			if usage.GPUID < 0 {
				continue
			}
			dev, ok := devices[usage.GPUID]
			if !ok {
				continue
			}
			key := procGPU{pid: proc.PID, idx: usage.GPUID}
			obs, ok := merged[key]
			if !ok {
				obs = &gpuIdleObservation{
					GPUIndex:   usage.GPUID,
					GPUName:    dev.name,
					PID:        proc.PID,
					Username:   username,
					GPUUtilPct: dev.util,
					Command:    proc.Command,
				}
				merged[key] = obs
				order = append(order, key)
			}
			obs.MemoryMB += finiteNonNegative(usage.MemoryMB)
		}
	}
	out := make([]gpuIdleObservation, 0, len(order))
	for _, key := range order {
		obs := merged[key]
		if obs.MemoryMB >= cfg.MinMemoryMB && obs.GPUUtilPct <= cfg.MaxUtilPercent {
			out = append(out, *obs)
		}
	}
	return out
}

// observe 用一个节点的最新候选集替换该节点的跟踪状态，并返回到期的提醒/升级通知。
func (t *gpuIdleTracker) observe(nodeID string, obs []gpuIdleObservation, at time.Time, cfg gpuIdleConfig) []gpuIdleNotice {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[gpuIdleKey]*gpuIdleEntry)
		t.reminded = make(map[gpuIdleProcKey]time.Time)
		t.escalated = make(map[gpuIdleProcKey]time.Time)
	}
	present := make(map[gpuIdleKey]struct{}, len(obs))
	for _, o := range obs {
		key := gpuIdleKey{NodeID: nodeID, GPUIndex: o.GPUIndex, PID: o.PID, Username: o.Username}
		present[key] = struct{}{}
		entry, ok := t.entries[key]
		if !ok || (cfg.MaxGap > 0 && at.Sub(entry.LastSeen) > cfg.MaxGap) || at.Before(entry.LastSeen) {
			entry = &gpuIdleEntry{Key: key, IdleSince: at}
			t.entries[key] = entry
		}
		entry.GPUName = o.GPUName
		entry.MemoryMB = o.MemoryMB
		entry.GPUUtilPct = o.GPUUtilPct
		entry.Command = o.Command
		entry.LastSeen = at
	}
	for key := range t.entries {
		if key.NodeID != nodeID {
			continue
		}
		if _, ok := present[key]; !ok {
			delete(t.entries, key)
		}
	}
	t.pruneLocked(at, cfg)
	if cfg.IdleFor <= 0 {
		return nil
	}

	type procAgg struct {
		username string
		command  string
		idle     time.Duration
		gpus     []gpuIdleEntry
	}
	procs := make(map[gpuIdleProcKey]*procAgg)
	for key, entry := range t.entries {
		if key.NodeID != nodeID {
			continue
		}
		pk := gpuIdleProcKey{NodeID: nodeID, PID: key.PID}
		agg := procs[pk]
		if agg == nil {
			agg = &procAgg{username: key.Username, command: entry.Command}
			procs[pk] = agg
		}
		if d := entry.idleFor(); d > agg.idle {
			agg.idle = d
		}
		agg.gpus = append(agg.gpus, *entry)
	}
	pids := make([]gpuIdleProcKey, 0, len(procs))
	for pk := range procs {
		pids = append(pids, pk)
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i].PID < pids[j].PID })

	notices := make([]gpuIdleNotice, 0)
	for _, pk := range pids {
		agg := procs[pk]
		sort.Slice(agg.gpus, func(i, j int) bool { return agg.gpus[i].Key.GPUIndex < agg.gpus[j].Key.GPUIndex })
		base := gpuIdleNotice{
			NodeID:      nodeID,
			PID:         pk.PID,
			Username:    agg.username,
			Command:     agg.command,
			IdleMinutes: int(agg.idle / time.Minute),
			GPUs:        agg.gpus,
			At:          at,
		}
		if agg.idle >= cfg.IdleFor {
			if last, ok := t.reminded[pk]; !ok || at.Sub(last) >= cfg.ReminderCooldown {
				t.reminded[pk] = at
				n := base
				n.Kind = gpuIdleNoticeReminder
				n.Threshold = int(cfg.IdleFor / time.Minute)
				notices = append(notices, n)
			}
		}
		if agg.idle >= 2*cfg.IdleFor {
			if last, ok := t.escalated[pk]; !ok || at.Sub(last) >= cfg.EscalationCooldown {
				t.escalated[pk] = at
				n := base
				n.Kind = gpuIdleNoticeEscalation
				n.Threshold = int(2 * cfg.IdleFor / time.Minute)
				notices = append(notices, n)
			}
		}
	}
	return notices
}

// pruneLocked 丢弃长时间没有新观测的条目（节点离线或停止上报）和已过冷却期的通知记录。
func (t *gpuIdleTracker) pruneLocked(now time.Time, cfg gpuIdleConfig) {
	staleAfter := cfg.MaxGap
	if staleAfter <= 0 {
		staleAfter = 10 * time.Minute
	}
	for key, entry := range t.entries {
		if now.Sub(entry.LastSeen) > staleAfter {
			delete(t.entries, key)
		}
	}
	for pk, ts := range t.reminded {
		if now.Sub(ts) >= cfg.ReminderCooldown {
			delete(t.reminded, pk)
		}
	}
	for pk, ts := range t.escalated {
		if now.Sub(ts) >= cfg.EscalationCooldown {
			delete(t.escalated, pk)
		}
	}
}

func (t *gpuIdleTracker) forgetNode(nodeID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.entries {
		if key.NodeID == nodeID {
			delete(t.entries, key)
		}
	}
}

type gpuIdleSnapshotRow struct {
	Entry       gpuIdleEntry
	RemindedAt  *time.Time
	EscalatedAt *time.Time
}

// snapshot 返回仍在跟踪的条目（按空转时长降序），过期条目先被清理。
func (t *gpuIdleTracker) snapshot(now time.Time, cfg gpuIdleConfig) []gpuIdleSnapshotRow {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		return nil
	}
	t.pruneLocked(now, cfg)
	out := make([]gpuIdleSnapshotRow, 0, len(t.entries))
	for _, entry := range t.entries {
		row := gpuIdleSnapshotRow{Entry: *entry}
		pk := gpuIdleProcKey{NodeID: entry.Key.NodeID, PID: entry.Key.PID}
		if ts, ok := t.reminded[pk]; ok {
			v := ts
			row.RemindedAt = &v
		}
		if ts, ok := t.escalated[pk]; ok {
			v := ts
			row.EscalatedAt = &v
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Entry, out[j].Entry
		if a.idleFor() != b.idleFor() {
			return a.idleFor() > b.idleFor()
		}
		if a.Key.NodeID != b.Key.NodeID {
			return naturalLess(a.Key.NodeID, b.Key.NodeID)
		}
		if a.Key.GPUIndex != b.Key.GPUIndex {
			return a.Key.GPUIndex < b.Key.GPUIndex
		}
		return a.Key.PID < b.Key.PID
	})
	return out
}

func idleGPUList(gpus []gpuIdleEntry) string {
	parts := make([]string, 0, len(gpus))
	for _, g := range gpus {
		parts = append(parts, fmt.Sprintf("GPU %d（%s，显存 %.0f MiB，利用率 %.0f%%）", g.Key.GPUIndex, g.GPUName, g.MemoryMB, g.GPUUtilPct))
	}
	return strings.Join(parts, "\n")
}

func idleGPUIndices(gpus []gpuIdleEntry) string {
	parts := make([]string, 0, len(gpus))
	for _, g := range gpus {
		parts = append(parts, fmt.Sprintf("%d", g.Key.GPUIndex))
	}
	return strings.Join(parts, ",")
}

func truncateWithEllipsis(s string, limit int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}

// gpuIdleNotificationEvent 生成通知；提醒发给绑定的平台用户（未绑定时不发），升级通知发给管理员。
// 去重键按冷却期分桶，控制器重启后同一桶内不会重复发送。
func gpuIdleNotificationEvent(n gpuIdleNotice, platformUser string) (AdminNotificationEvent, bool) {
	idleSince := n.At
	for _, g := range n.GPUs {
		if g.IdleSince.Before(idleSince) {
			idleSince = g.IdleSince
		}
	}
	command := truncateWithEllipsis(n.Command, 160)
	if command == "" {
		command = "-"
	}
	data := map[string]any{
		"node_id":           n.NodeID,
		"pid":               n.PID,
		"local_username":    n.Username,
		"platform_username": platformUser,
		"idle_minutes":      n.IdleMinutes,
		"gpu_indices":       idleGPUIndices(n.GPUs),
		"idle_since":        formatRFC3339InBeijing(inBeijing(idleSince)),
	}
	details := fmt.Sprintf(
		"节点：%s\n账号：%s\nPID：%d\n命令：%s\n%s\n空转开始：%s（已 %d 分钟）",
		n.NodeID, n.Username, n.PID, command, idleGPUList(n.GPUs), formatRFC3339InBeijing(inBeijing(idleSince)), n.IdleMinutes,
	)
	switch n.Kind {
	case gpuIdleNoticeReminder:
		platformUser = strings.TrimSpace(platformUser)
		if platformUser == "" {
			return AdminNotificationEvent{}, false
		}
		bucket := n.At.Unix() / int64((12 * time.Hour).Seconds())
		return AdminNotificationEvent{
			EventType:      NotifyEventUserGPUIdleReminder,
			TargetUsername: platformUser,
			DedupeKey:      fmt.Sprintf("gpu_idle_reminder:%s:%d:%d", n.NodeID, n.PID, bucket),
			Title:          fmt.Sprintf("GPU 空转提醒：%s 卡 %s 已空转 %d 分钟", n.NodeID, idleGPUIndices(n.GPUs), n.IdleMinutes),
			Body: fmt.Sprintf(
				"PID %d（%s）占显存无计算。平台不杀进程，用完请释放显存；详情见网页「我的节点」。",
				n.PID, truncateWithEllipsis(command, 48),
			),
			LinkPath: "/user/nodes",
			Data:     data,
		}, true
	case gpuIdleNoticeEscalation:
		bucket := n.At.Unix() / int64((24 * time.Hour).Seconds())
		owner := n.Username
		if platformUser != "" {
			owner = fmt.Sprintf("%s / %s", n.Username, platformUser)
		}
		return AdminNotificationEvent{
			EventType: NotifyEventGPUIdleEscalated,
			DedupeKey: fmt.Sprintf("gpu_idle_escalated:%s:%d:%d", n.NodeID, n.PID, bucket),
			Title:     fmt.Sprintf("[GPU 空转] %s PID %d（%s）已空转 %d 分钟", n.NodeID, n.PID, owner, n.IdleMinutes),
			Body:      details,
			LinkPath:  "/admin/status?tab=idle",
			Data:      data,
		}, true
	}
	return AdminNotificationEvent{}, false
}

type GPUIdleProcessRow struct {
	NodeID           string     `json:"node_id"`
	GPUIndex         int32      `json:"gpu_index"`
	GPUName          string     `json:"gpu_name"`
	Username         string     `json:"username"`
	PlatformUsername string     `json:"platform_username"`
	PID              int32      `json:"pid"`
	MemoryMB         float64    `json:"memory_mb"`
	GPUUtilPct       float64    `json:"gpu_util_pct"`
	IdleMinutes      int        `json:"idle_minutes"`
	IdleSince        time.Time  `json:"idle_since"`
	LastSeenAt       time.Time  `json:"last_seen_at"`
	Command          string     `json:"command"`
	RemindedAt       *time.Time `json:"reminded_at"`
	EscalatedAt      *time.Time `json:"escalated_at"`
}

func beijingPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := inBeijing(*t)
	return &v
}

// buildGPUIdleProcesses 生成空转列表的响应。内容对所有超级管理员相同，由 handleAdminGPUIdleProcesses 短时缓存。
func (s *Server) buildGPUIdleProcesses(ctx context.Context) (gin.H, error) {
	settings := s.cfg.gpuIdleSettings()
	now := s.governanceNow()
	rows := s.gpuIdle.snapshot(now, settings)
	platform := map[nodeLocalKey]string{}
	if len(rows) > 0 {
		if backend := s.governanceBackend(); backend != nil {
			keys := make([]nodeLocalKey, 0, len(rows))
			for _, r := range rows {
				keys = append(keys, nodeLocalKey{NodeID: r.Entry.Key.NodeID, LocalUsername: r.Entry.Key.Username})
			}
			resolved, err := backend.ResolveBillingUsernames(ctx, keys)
			if err != nil {
				return nil, err
			}
			platform = resolved
		}
	}
	out := make([]GPUIdleProcessRow, 0, len(rows))
	for _, r := range rows {
		e := r.Entry
		out = append(out, GPUIdleProcessRow{
			NodeID:           e.Key.NodeID,
			GPUIndex:         e.Key.GPUIndex,
			GPUName:          e.GPUName,
			Username:         e.Key.Username,
			PlatformUsername: platform[nodeLocalKey{NodeID: e.Key.NodeID, LocalUsername: e.Key.Username}],
			PID:              e.Key.PID,
			MemoryMB:         math.Round(e.MemoryMB),
			GPUUtilPct:       e.GPUUtilPct,
			IdleMinutes:      int(e.idleFor() / time.Minute),
			IdleSince:        inBeijing(e.IdleSince),
			LastSeenAt:       inBeijing(e.LastSeen),
			Command:          truncateWithEllipsis(e.Command, 512),
			RemindedAt:       beijingPtr(r.RemindedAt),
			EscalatedAt:      beijingPtr(r.EscalatedAt),
		})
	}
	return gin.H{
		"processes": out,
		"config": gin.H{
			"enabled":          settings.Enabled,
			"min_memory_mb":    settings.MinMemoryMB,
			"max_util_percent": settings.MaxUtilPercent,
			"idle_minutes":     int(settings.IdleFor / time.Minute),
			"escalate_minutes": int(2 * settings.IdleFor / time.Minute),
		},
		"generated_at": formatRFC3339InBeijing(inBeijing(now)),
	}, nil
}

// handleAdminGPUIdleProcesses：GET /api/admin/gpu/idle-processes（超级管理员）。
func (s *Server) handleAdminGPUIdleProcesses(c *gin.Context) {
	body, err := readThrough(c.Request.Context(), &s.readCache, "gpu-idle", clusterSnapshotTTL, s.buildGPUIdleProcesses)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, body)
}
