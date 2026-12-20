package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 集群健康与资源治理（第一期）：
//   - 全集群巡检 GET /api/admin/cluster/doctor：逐节点列出事实（上报时延、版本、GPU 实际/应有、
//     ECC/温度/PCIe/Xid、时间同步、NFS、D 状态进程、待补报、磁盘使用率），不给结论。
//   - 存储总览 GET /api/admin/storage/overview：全部节点本地挂载按使用率排序 + 按用户汇总的家目录/配额用量。
//   - GPU 硬件告警（gpu.hardware.alert）与磁盘容量预警（disk.usage.alert）：随实时上报评估。
//   - GPU 空转跟踪见 gpu_idle_watch.go。
// 告警状态都在内存里；数据库层面靠通知去重键兜底（同一事件每天每通道最多一条）。HA 备机只更新状态、不发通知。

const (
	defaultGPUIdleMinMemoryMB         = 2048.0
	defaultGPUIdleMaxUtilPercent      = 5.0
	defaultGPUIdleMinutes             = 120
	defaultDiskUsageWarnPercent       = 85.0
	defaultDiskUsageCriticalPercent   = 95.0
	defaultGPUAlertConsecutiveReports = 2
	defaultGPUAlertTemperatureC       = 90.0

	gpuExpectedSourceObserved = "observed"
	gpuExpectedSourceConfig   = "config"
)

// ---------- 配置 ----------

func (c *Config) validateClusterGovernance() error {
	if c.GPUIdleMinMemoryMB < 0 {
		return errors.New("gpu_idle_min_memory_mb 不能为负数（0 表示默认 2048）")
	}
	if v := c.GPUIdleMaxUtilPercent; v != nil && (*v < 0 || *v > 100) {
		return errors.New("gpu_idle_max_util_percent 必须在 [0, 100]")
	}
	if c.GPUIdleMinutes > 7*24*60 {
		return errors.New("gpu_idle_minutes 不能超过 10080（负数表示关闭空转跟踪）")
	}
	warn, crit := c.DiskUsageWarnPercent, c.DiskUsageCriticalPercent
	if warn < 0 || warn > 100 || crit < 0 || crit > 100 {
		return errors.New("disk_usage_warn_percent / disk_usage_critical_percent 必须在 [0, 100]（0 表示默认）")
	}
	if w, cr := c.diskUsageThresholds(); w >= cr {
		return fmt.Errorf("disk_usage_warn_percent（%.1f）必须小于 disk_usage_critical_percent（%.1f）", w, cr)
	}
	if c.GPUAlertConsecutiveReports < 0 || c.GPUAlertConsecutiveReports > 60 {
		return errors.New("gpu_alert_consecutive_reports 必须在 [0, 60]（0 表示默认 2）")
	}
	if c.GPUAlertTemperatureC < 0 || c.GPUAlertTemperatureC > 150 {
		return errors.New("gpu_alert_temperature_c 必须在 [0, 150]（0 表示默认 90）")
	}
	for nodeID, n := range c.GPUExpectedCounts {
		if strings.TrimSpace(nodeID) == "" || n < 0 || n > 64 {
			return errors.New("gpu_expected_counts 的节点不能为空，卡数必须在 [0, 64]")
		}
	}
	return nil
}

type gpuIdleConfig struct {
	Enabled            bool
	MinMemoryMB        float64
	MaxUtilPercent     float64
	IdleFor            time.Duration
	ReminderCooldown   time.Duration
	EscalationCooldown time.Duration
	// MaxGap：同一进程两次观测间隔超过该值时重新计时（中间可能活跃过）。
	MaxGap time.Duration
}

func (c Config) gpuIdleSettings() gpuIdleConfig {
	out := gpuIdleConfig{
		Enabled:            c.GPUIdleMinutes >= 0,
		MinMemoryMB:        c.GPUIdleMinMemoryMB,
		MaxUtilPercent:     defaultGPUIdleMaxUtilPercent,
		IdleFor:            time.Duration(c.GPUIdleMinutes) * time.Minute,
		ReminderCooldown:   12 * time.Hour,
		EscalationCooldown: 24 * time.Hour,
		MaxGap:             10 * time.Minute,
	}
	if out.MinMemoryMB <= 0 {
		out.MinMemoryMB = defaultGPUIdleMinMemoryMB
	}
	if c.GPUIdleMaxUtilPercent != nil {
		out.MaxUtilPercent = *c.GPUIdleMaxUtilPercent
	}
	if c.GPUIdleMinutes == 0 {
		out.IdleFor = defaultGPUIdleMinutes * time.Minute
	}
	if interval := time.Duration(c.SampleIntervalSeconds) * time.Second; 3*interval > out.MaxGap {
		out.MaxGap = 3 * interval
	}
	return out
}

func (c Config) diskUsageThresholds() (float64, float64) {
	warn, crit := c.DiskUsageWarnPercent, c.DiskUsageCriticalPercent
	if warn <= 0 {
		warn = defaultDiskUsageWarnPercent
	}
	if crit <= 0 {
		crit = defaultDiskUsageCriticalPercent
	}
	return warn, crit
}

func (c Config) gpuAlertConsecutiveReports() int {
	if c.GPUAlertConsecutiveReports <= 0 {
		return defaultGPUAlertConsecutiveReports
	}
	return c.GPUAlertConsecutiveReports
}

func (c Config) gpuAlertTemperatureC() float64 {
	if c.GPUAlertTemperatureC <= 0 {
		return defaultGPUAlertTemperatureC
	}
	return c.GPUAlertTemperatureC
}

// effectiveGPUExpected 返回节点应有 GPU 数及其来源：配置覆盖优先，否则取观测到的历史最大卡数。
func (c Config) effectiveGPUExpected(nodeID string, observed int) (int, string) {
	if n, ok := c.GPUExpectedCounts[strings.TrimSpace(nodeID)]; ok {
		return n, gpuExpectedSourceConfig
	}
	return max(observed, 0), gpuExpectedSourceObserved
}

// ---------- 数据访问 ----------

type nodeLocalKey struct {
	NodeID        string
	LocalUsername string
}

// StorageHomeUsage / StorageQuotaUsage 是存储总览按用户汇总的原始行（已带平台账号映射）。
type StorageHomeUsage struct {
	NodeID           string
	LocalUsername    string
	PlatformUsername string
	HomeUsedGB       float64
	UpdatedAt        time.Time
}

type StorageQuotaUsage struct {
	NodeID           string
	LocalUsername    string
	PlatformUsername string
	Mountpoint       string
	UsedMB           float64
	HardMB           float64
	UpdatedAt        time.Time
}

type clusterGovernanceBackend interface {
	ListNodes(ctx context.Context, limit int) ([]NodeStatus, error)
	ListNodeHealthSnapshots(ctx context.Context) ([]NodeHealthSnapshot, error)
	ListStorageUserUsage(ctx context.Context) ([]StorageHomeUsage, []StorageQuotaUsage, error)
	ResolveBillingUsernames(ctx context.Context, keys []nodeLocalKey) (map[nodeLocalKey]string, error)
	ResetNodeGPUExpectedCount(ctx context.Context, nodeID string) (int, bool, error)
}

func (s *Server) governanceBackend() clusterGovernanceBackend {
	if s.governanceStore != nil {
		return s.governanceStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

func (s *Server) governanceNow() time.Time {
	if s.governanceClock != nil {
		return s.governanceClock()
	}
	return time.Now()
}

func (s *Store) ListStorageUserUsage(ctx context.Context) ([]StorageHomeUsage, []StorageQuotaUsage, error) {
	homes := make([]StorageHomeUsage, 0)
	rows, err := s.db.QueryContext(ctx, `
SELECT l.node_id, l.local_username, COALESCE(TRIM(a.billing_username), ''), l.home_used_gb, l.updated_at
FROM node_local_users l
LEFT JOIN user_node_accounts a ON a.node_id = l.node_id AND a.local_username = l.local_username
LIMIT 100000`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var h StorageHomeUsage
		if err := rows.Scan(&h.NodeID, &h.LocalUsername, &h.PlatformUsername, &h.HomeUsedGB, &h.UpdatedAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		h.UpdatedAt = asBeijingWallTime(h.UpdatedAt)
		homes = append(homes, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()

	quotas := make([]StorageQuotaUsage, 0)
	rows, err = s.db.QueryContext(ctx, `
SELECT q.node_id, q.local_username, COALESCE(TRIM(a.billing_username), ''), q.mountpoint, q.used_mb, q.hard_mb, q.updated_at
FROM node_user_disk_quotas q
LEFT JOIN user_node_accounts a ON a.node_id = q.node_id AND a.local_username = q.local_username
LIMIT 200000`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var q StorageQuotaUsage
		if err := rows.Scan(&q.NodeID, &q.LocalUsername, &q.PlatformUsername, &q.Mountpoint, &q.UsedMB, &q.HardMB, &q.UpdatedAt); err != nil {
			return nil, nil, err
		}
		q.UpdatedAt = asBeijingWallTime(q.UpdatedAt)
		quotas = append(quotas, q)
	}
	return homes, quotas, rows.Err()
}

// ResolveBillingUsernames 批量查询 (节点, 本地账号) 绑定的平台账号；未绑定的不出现在结果中。
func (s *Store) ResolveBillingUsernames(ctx context.Context, keys []nodeLocalKey) (map[nodeLocalKey]string, error) {
	out := make(map[nodeLocalKey]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	nodes := make([]string, 0, len(keys))
	locals := make([]string, 0, len(keys))
	for _, k := range keys {
		nodes = append(nodes, strings.TrimSpace(k.NodeID))
		locals = append(locals, strings.TrimSpace(k.LocalUsername))
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT a.node_id, a.local_username, TRIM(a.billing_username)
FROM user_node_accounts a
JOIN unnest($1::text[], $2::text[]) AS k(node_id, local_username)
  ON a.node_id = k.node_id AND a.local_username = k.local_username
WHERE TRIM(a.billing_username) <> ''`, pq.Array(nodes), pq.Array(locals))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k nodeLocalKey
		var billing string
		if err := rows.Scan(&k.NodeID, &k.LocalUsername, &billing); err != nil {
			return nil, err
		}
		out[k] = billing
	}
	return out, rows.Err()
}

// ---------- 挂载点 ----------

// legacyMountUsages 由旧字段（disk/home/mnt 合计）还原挂载用量，供未升级的 Agent 使用。
// /home、/mnt 与根分区容量完全相同时视为同一文件系统，不重复列出。
func legacyMountUsages(diskTotal, diskUsed, homeTotal, homeUsed, mntTotal, mntUsed float64) []NodeMountUsage {
	type part struct {
		name        string
		total, used float64
	}
	sameAsRoot := func(total, used float64) bool {
		return diskTotal > 0 && math.Abs(total-diskTotal) < 0.01 && math.Abs(used-diskUsed) < 0.01
	}
	parts := []part{{"/", diskTotal, diskUsed}}
	if !sameAsRoot(homeTotal, homeUsed) {
		parts = append(parts, part{"/home", homeTotal, homeUsed})
	}
	if !sameAsRoot(mntTotal, mntUsed) {
		parts = append(parts, part{"/mnt", mntTotal, mntUsed})
	}
	out := make([]NodeMountUsage, 0, len(parts))
	for _, p := range parts {
		total := finiteNonNegative(p.total)
		if total <= 0 {
			continue
		}
		used := math.Min(finiteNonNegative(p.used), total)
		out = append(out, NodeMountUsage{
			Mountpoint: p.name,
			TotalGB:    round4(total),
			UsedGB:     round4(used),
			AvailGB:    round4(total - used),
			UsedPct:    round4(used / total * 100),
		})
	}
	return out
}

// reportMountUsages 返回一次上报的本地挂载用量：新版 Agent 用逐挂载点数据，旧版回退到合计字段。
func reportMountUsages(data MetricsData) ([]NodeMountUsage, bool) {
	if h := normalizeNodeHealth(data.Health); h != nil && len(h.Mounts) > 0 {
		return h.Mounts, false
	}
	return legacyMountUsages(data.DiskTotalGB, data.DiskUsedGB, data.HomeTotalGB, data.HomeUsedGB, data.MntTotalGB, data.MntUsedGB), true
}

func snapshotMountUsages(node NodeStatus, snap *NodeHealthSnapshot) ([]NodeMountUsage, bool) {
	if snap != nil && snap.Health != nil && len(snap.Health.Mounts) > 0 {
		return snap.Health.Mounts, false
	}
	return legacyMountUsages(node.DiskTotalGB, node.DiskUsedGB, node.HomeTotalGB, node.HomeUsedGB, node.MntTotalGB, node.MntUsedGB), true
}

// ---------- 全集群巡检 ----------

type ClusterDoctorGPUIssues struct {
	ECCUncorrectedTotal int64   `json:"ecc_uncorrected_total"`
	MaxTempC            float64 `json:"max_temp_c"`
	PCIeDegradedCount   int     `json:"pcie_degraded_count"`
	XidCount            *int    `json:"xid_count"`
}

type ClusterDoctorNode struct {
	NodeID              string                 `json:"node_id"`
	Hostname            string                 `json:"hostname"`
	Online              bool                   `json:"online"`
	ReportAgeSec        *int64                 `json:"report_age_sec"`
	HealthReported      bool                   `json:"health_reported"`
	HealthAgeSec        *int64                 `json:"health_age_sec"`
	AgentVersion        string                 `json:"agent_version"`
	KernelVersion       string                 `json:"kernel_version"`
	NvidiaDriverVersion string                 `json:"nvidia_driver_version"`
	GPUExpected         int                    `json:"gpu_expected"`
	GPUExpectedSource   string                 `json:"gpu_expected_source"`
	GPUReported         *int                   `json:"gpu_reported"`
	GPUHWIssues         ClusterDoctorGPUIssues `json:"gpu_hw_issues"`
	NTPSynced           *bool                  `json:"ntp_synced"`
	NTPSource           string                 `json:"ntp_source"`
	ClockOffsetMS       *float64               `json:"clock_offset_ms"`
	NFSMounts           []NFSMountHealth       `json:"nfs_mounts"`
	NFSUnreachable      int                    `json:"nfs_unreachable"`
	NFSMaxLatencyMS     *float64               `json:"nfs_max_latency_ms"`
	DStateProcesses     *int                   `json:"d_state_processes"`
	PendingReportsCount *int                   `json:"pending_reports_count"`
	RootDiskUsedPct     *float64               `json:"root_disk_used_pct"`
	MaxMountUsedPct     *float64               `json:"max_mount_used_pct"`
	MaxMountpoint       string                 `json:"max_mountpoint"`
}

func ageSeconds(now time.Time, ts time.Time) *int64 {
	if ts.IsZero() {
		return nil
	}
	v := int64(now.Sub(ts) / time.Second)
	if v < 0 {
		v = 0
	}
	return &v
}

func gpuPCIeDegraded(d GPUDeviceStatus) bool {
	// 只看链路宽度：空闲时 GPU 会主动降低 PCIe 代数省电，代数低于上限不代表故障。
	return d.PCIeLinkWidth > 0 && d.PCIeLinkWidthMax > 0 && d.PCIeLinkWidth < d.PCIeLinkWidthMax
}

func summarizeGPUIssues(devices []GPUDeviceStatus, health *NodeHealthDiagnostics) ClusterDoctorGPUIssues {
	out := ClusterDoctorGPUIssues{}
	for _, d := range devices {
		if d.ECCUncorrected > 0 {
			out.ECCUncorrectedTotal += d.ECCUncorrected
		}
		out.MaxTempC = math.Max(out.MaxTempC, finiteNonNegative(d.TemperatureC))
		if gpuPCIeDegraded(d) {
			out.PCIeDegradedCount++
		}
	}
	if health != nil && health.XidCount != nil {
		v := *health.XidCount
		out.XidCount = &v
	}
	return out
}

func buildClusterDoctor(cfg Config, nodes []NodeStatus, snapshots []NodeHealthSnapshot, now time.Time) []ClusterDoctorNode {
	snapByNode := make(map[string]*NodeHealthSnapshot, len(snapshots))
	for i := range snapshots {
		snapByNode[strings.TrimSpace(snapshots[i].NodeID)] = &snapshots[i]
	}
	out := make([]ClusterDoctorNode, 0, len(nodes))
	for _, node := range nodes {
		nodeID := strings.TrimSpace(node.NodeID)
		if nodeID == "" {
			continue
		}
		snap := snapByNode[nodeID]
		row := ClusterDoctorNode{
			NodeID:        nodeID,
			Online:        powerRackNodeOnline(node, now),
			ReportAgeSec:  ageSeconds(now, node.LastSeenAt),
			AgentVersion:  strings.TrimSpace(node.AgentVersion),
			KernelVersion: strings.TrimSpace(node.KernelVersion),
			NFSMounts:     []NFSMountHealth{},
		}
		observedExpected := 0
		var devices []GPUDeviceStatus
		var health *NodeHealthDiagnostics
		if snap != nil {
			observedExpected = snap.GPUExpectedCount
			devices = snap.GPUDevices
			health = snap.Health
			if snap.MonitorMetricsAvailable {
				// 只有带逐卡指标的 Agent 上报的卡数才是事实；旧版 Agent 留空。
				reported := len(snap.GPUDevices)
				row.GPUReported = &reported
			}
			if snap.HealthReportTS != nil {
				row.HealthAgeSec = ageSeconds(now, *snap.HealthReportTS)
			}
		}
		row.GPUExpected, row.GPUExpectedSource = cfg.effectiveGPUExpected(nodeID, observedExpected)
		row.GPUHWIssues = summarizeGPUIssues(devices, health)
		if health != nil {
			row.HealthReported = true
			row.Hostname = health.Hostname
			if health.KernelVersion != "" {
				row.KernelVersion = health.KernelVersion
			}
			row.NvidiaDriverVersion = health.NvidiaDriverVersion
			row.NTPSynced = health.NTPSynced
			row.NTPSource = health.NTPSource
			row.ClockOffsetMS = health.ClockOffsetMS
			if len(health.NFSMounts) > 0 {
				row.NFSMounts = health.NFSMounts
			}
			for _, m := range health.NFSMounts {
				if !m.Reachable {
					row.NFSUnreachable++
				}
				if m.LatencyMS != nil && (row.NFSMaxLatencyMS == nil || *m.LatencyMS > *row.NFSMaxLatencyMS) {
					v := *m.LatencyMS
					row.NFSMaxLatencyMS = &v
				}
			}
			dState := health.DStateProcesses
			row.DStateProcesses = &dState
			pending := health.PendingReportsCount
			row.PendingReportsCount = &pending
		}
		mounts, _ := snapshotMountUsages(node, snap)
		for _, m := range mounts {
			pct := m.UsedPct
			if m.Mountpoint == "/" {
				v := pct
				row.RootDiskUsedPct = &v
			}
			if row.MaxMountUsedPct == nil || pct > *row.MaxMountUsedPct {
				v := pct
				row.MaxMountUsedPct = &v
				row.MaxMountpoint = m.Mountpoint
			}
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool { return naturalLess(out[i].NodeID, out[j].NodeID) })
	return out
}

// naturalLess 比较节点名：纯数字名按数值比较（9 < 10）并排在其他名称之前，其余按字符串比较。
func naturalLess(a, b string) bool {
	ai, aErr := strconv.ParseInt(a, 10, 64)
	bi, bErr := strconv.ParseInt(b, 10, 64)
	if aErr == nil && bErr == nil {
		return ai < bi
	}
	if aErr == nil {
		return true
	}
	if bErr == nil {
		return false
	}
	return a < b
}

func (s *Server) handleAdminClusterDoctor(c *gin.Context) {
	backend := s.governanceBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	ctx := c.Request.Context()
	nodes, err := backend.ListNodes(ctx, 2000)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	snapshots, err := backend.ListNodeHealthSnapshots(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := s.governanceNow()
	c.JSON(http.StatusOK, gin.H{
		"nodes": buildClusterDoctor(s.cfg, nodes, snapshots, now),
		"gpu_alert": gin.H{
			"consecutive_reports": s.cfg.gpuAlertConsecutiveReports(),
			"temperature_c":       s.cfg.gpuAlertTemperatureC(),
		},
		"generated_at": formatRFC3339InBeijing(inBeijing(now)),
	})
}

// handleAdminClusterDoctorGPUBaseline 把节点应有 GPU 数改为当前上报卡数（确认卡被永久移除后使用）。
func (s *Server) handleAdminClusterDoctorGPUBaseline(c *gin.Context) {
	backend := s.governanceBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" || len(nodeID) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id 不合法"})
		return
	}
	if _, pinned := s.cfg.GPUExpectedCounts[nodeID]; pinned {
		c.JSON(http.StatusConflict, gin.H{"error": "该节点的应有 GPU 数由 controller.yaml 的 gpu_expected_counts 固定"})
		return
	}
	expected, found, err := backend.ResetNodeGPUExpectedCount(c.Request.Context(), nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "节点尚无监控数据"})
		return
	}
	s.gpuHWAlerts.forgetNode(nodeID)
	if e := adminAuditFrom(c); e != nil {
		e.After = gin.H{"gpu_expected": expected}
	}
	log.Printf("管理员重置节点应有 GPU 数：node=%s expected=%d operator=%s", nodeID, expected, strings.TrimSpace(c.GetString("auth_user")))
	c.JSON(http.StatusOK, gin.H{"ok": true, "node_id": nodeID, "gpu_expected": expected})
}

// ---------- 存储总览 ----------

type StorageMountRow struct {
	NodeID        string   `json:"node_id"`
	Hostname      string   `json:"hostname"`
	Online        bool     `json:"online"`
	Mountpoint    string   `json:"mountpoint"`
	FSType        string   `json:"fstype"`
	Device        string   `json:"device"`
	TotalGB       float64  `json:"total_gb"`
	UsedGB        float64  `json:"used_gb"`
	AvailGB       float64  `json:"avail_gb"`
	UsedPct       float64  `json:"used_pct"`
	InodesUsedPct *float64 `json:"inodes_used_pct"`
	ReportAgeSec  *int64   `json:"report_age_sec"`
	Legacy        bool     `json:"legacy"`
}

type StorageUserNode struct {
	NodeID        string   `json:"node_id"`
	LocalUsername string   `json:"local_username"`
	HomeUsedGB    float64  `json:"home_used_gb"`
	QuotaUsedGB   float64  `json:"quota_used_gb"`
	QuotaMounts   []string `json:"quota_mounts"`
}

type StorageUserRow struct {
	Key              string            `json:"key"`
	PlatformUsername string            `json:"platform_username"`
	LocalUsernames   []string          `json:"local_usernames"`
	NodeCount        int               `json:"node_count"`
	HomeUsedGB       float64           `json:"home_used_gb"`
	QuotaUsedGB      float64           `json:"quota_used_gb"`
	Nodes            []StorageUserNode `json:"nodes"`
}

func buildStorageMounts(nodes []NodeStatus, snapshots []NodeHealthSnapshot, now time.Time) []StorageMountRow {
	snapByNode := make(map[string]*NodeHealthSnapshot, len(snapshots))
	for i := range snapshots {
		snapByNode[strings.TrimSpace(snapshots[i].NodeID)] = &snapshots[i]
	}
	out := make([]StorageMountRow, 0, len(nodes)*3)
	for _, node := range nodes {
		nodeID := strings.TrimSpace(node.NodeID)
		if nodeID == "" {
			continue
		}
		snap := snapByNode[nodeID]
		mounts, legacy := snapshotMountUsages(node, snap)
		hostname := ""
		reportAge := ageSeconds(now, node.LastSeenAt)
		if snap != nil && snap.Health != nil {
			hostname = snap.Health.Hostname
			if !legacy && snap.HealthReportTS != nil {
				reportAge = ageSeconds(now, *snap.HealthReportTS)
			}
		}
		online := powerRackNodeOnline(node, now)
		for _, m := range mounts {
			row := StorageMountRow{
				NodeID:       nodeID,
				Hostname:     hostname,
				Online:       online,
				Mountpoint:   m.Mountpoint,
				FSType:       m.FSType,
				Device:       m.Device,
				TotalGB:      m.TotalGB,
				UsedGB:       m.UsedGB,
				AvailGB:      m.AvailGB,
				UsedPct:      m.UsedPct,
				ReportAgeSec: reportAge,
				Legacy:       legacy,
			}
			if !legacy {
				v := m.InodesUsedPct
				row.InodesUsedPct = &v
			}
			out = append(out, row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].UsedPct != out[j].UsedPct {
			return out[i].UsedPct > out[j].UsedPct
		}
		if out[i].NodeID != out[j].NodeID {
			return naturalLess(out[i].NodeID, out[j].NodeID)
		}
		return out[i].Mountpoint < out[j].Mountpoint
	})
	return out
}

// buildStorageUserRanking 按平台账号汇总各节点家目录（du）与磁盘配额用量；未绑定平台账号的本地账号
// 按本地用户名单独成行。两列口径不同（配额可能覆盖同一批文件），分别列出、不相加。
func buildStorageUserRanking(homes []StorageHomeUsage, quotas []StorageQuotaUsage) []StorageUserRow {
	type nodeAgg struct {
		home   float64
		quota  float64
		mounts map[string]struct{}
	}
	type userAgg struct {
		platform string
		locals   map[string]struct{}
		nodes    map[nodeLocalKey]*nodeAgg
	}
	users := make(map[string]*userAgg)
	groupOf := func(platform, local string) (string, *userAgg) {
		platform = strings.TrimSpace(platform)
		key := platform
		if key == "" {
			key = "local:" + local
		}
		u, ok := users[key]
		if !ok {
			u = &userAgg{platform: platform, locals: map[string]struct{}{}, nodes: map[nodeLocalKey]*nodeAgg{}}
			users[key] = u
		}
		return key, u
	}
	nodeOf := func(u *userAgg, nodeID, local string) *nodeAgg {
		k := nodeLocalKey{NodeID: nodeID, LocalUsername: local}
		n, ok := u.nodes[k]
		if !ok {
			n = &nodeAgg{mounts: map[string]struct{}{}}
			u.nodes[k] = n
		}
		u.locals[local] = struct{}{}
		return n
	}
	for _, h := range homes {
		nodeID, local := strings.TrimSpace(h.NodeID), strings.TrimSpace(h.LocalUsername)
		if nodeID == "" || local == "" {
			continue
		}
		_, u := groupOf(h.PlatformUsername, local)
		nodeOf(u, nodeID, local).home += finiteNonNegative(h.HomeUsedGB)
	}
	for _, q := range quotas {
		nodeID, local := strings.TrimSpace(q.NodeID), strings.TrimSpace(q.LocalUsername)
		if nodeID == "" || local == "" {
			continue
		}
		_, u := groupOf(q.PlatformUsername, local)
		n := nodeOf(u, nodeID, local)
		n.quota += finiteNonNegative(q.UsedMB) / 1024.0
		if mp := strings.TrimSpace(q.Mountpoint); mp != "" {
			n.mounts[mp] = struct{}{}
		}
	}
	out := make([]StorageUserRow, 0, len(users))
	for key, u := range users {
		row := StorageUserRow{Key: key, PlatformUsername: u.platform, Nodes: make([]StorageUserNode, 0, len(u.nodes))}
		nodeSet := map[string]struct{}{}
		for k, n := range u.nodes {
			mounts := make([]string, 0, len(n.mounts))
			for mp := range n.mounts {
				mounts = append(mounts, mp)
			}
			sort.Strings(mounts)
			row.Nodes = append(row.Nodes, StorageUserNode{
				NodeID:        k.NodeID,
				LocalUsername: k.LocalUsername,
				HomeUsedGB:    round4(n.home),
				QuotaUsedGB:   round4(n.quota),
				QuotaMounts:   mounts,
			})
			row.HomeUsedGB += n.home
			row.QuotaUsedGB += n.quota
			nodeSet[k.NodeID] = struct{}{}
		}
		row.HomeUsedGB = round4(row.HomeUsedGB)
		row.QuotaUsedGB = round4(row.QuotaUsedGB)
		row.NodeCount = len(nodeSet)
		for local := range u.locals {
			row.LocalUsernames = append(row.LocalUsernames, local)
		}
		sort.Strings(row.LocalUsernames)
		sort.Slice(row.Nodes, func(i, j int) bool {
			a, b := row.Nodes[i], row.Nodes[j]
			if math.Max(a.HomeUsedGB, a.QuotaUsedGB) != math.Max(b.HomeUsedGB, b.QuotaUsedGB) {
				return math.Max(a.HomeUsedGB, a.QuotaUsedGB) > math.Max(b.HomeUsedGB, b.QuotaUsedGB)
			}
			if a.NodeID != b.NodeID {
				return naturalLess(a.NodeID, b.NodeID)
			}
			return a.LocalUsername < b.LocalUsername
		})
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := math.Max(out[i].HomeUsedGB, out[i].QuotaUsedGB), math.Max(out[j].HomeUsedGB, out[j].QuotaUsedGB)
		if a != b {
			return a > b
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (s *Server) handleAdminStorageOverview(c *gin.Context) {
	backend := s.governanceBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	ctx := c.Request.Context()
	nodes, err := backend.ListNodes(ctx, 2000)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	snapshots, err := backend.ListNodeHealthSnapshots(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	homes, quotas, err := backend.ListStorageUserUsage(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := s.governanceNow()
	warn, crit := s.cfg.diskUsageThresholds()
	c.JSON(http.StatusOK, gin.H{
		"mounts":           buildStorageMounts(nodes, snapshots, now),
		"users":            buildStorageUserRanking(homes, quotas),
		"warn_percent":     warn,
		"critical_percent": crit,
		"generated_at":     formatRFC3339InBeijing(inBeijing(now)),
	})
}

// ---------- GPU 硬件告警 ----------

const (
	gpuConditionDropped = "dropped"
	gpuConditionECC     = "ecc"
	gpuConditionThermal = "thermal"
)

type gpuHardwareCondition struct {
	Kind     string
	GPUIndex int32 // 掉卡为节点级条件，取 -1
	GPUName  string
	Value    float64 // ECC 次数或温度
	Reported int
	Expected int
	Indices  []int32 // 掉卡时本次上报的卡号
}

func (c gpuHardwareCondition) stateKey() string {
	if c.Kind == gpuConditionDropped {
		return fmt.Sprintf("%s:%d/%d", c.Kind, c.Reported, c.Expected)
	}
	return fmt.Sprintf("%s:%d", c.Kind, c.GPUIndex)
}

// gpuHardwareConditions 列出一次上报中的硬件异常事实：掉卡（实际 < 应有，仅限带逐卡指标的上报）、
// ECC 不可纠正错误 > 0、温度 ≥ 阈值。
func gpuHardwareConditions(devices []GPUDeviceStatus, monitorAvailable bool, expected int, tempThreshold float64) []gpuHardwareCondition {
	out := make([]gpuHardwareCondition, 0, 2)
	if monitorAvailable && expected > 0 && len(devices) < expected {
		indices := make([]int32, 0, len(devices))
		for _, d := range devices {
			indices = append(indices, d.Index)
		}
		out = append(out, gpuHardwareCondition{Kind: gpuConditionDropped, GPUIndex: -1, Reported: len(devices), Expected: expected, Indices: indices})
	}
	for _, d := range devices {
		if d.ECCUncorrected > 0 {
			out = append(out, gpuHardwareCondition{Kind: gpuConditionECC, GPUIndex: d.Index, GPUName: d.Name, Value: float64(d.ECCUncorrected)})
		}
	}
	for _, d := range devices {
		if temp := finiteNonNegative(d.TemperatureC); tempThreshold > 0 && temp >= tempThreshold {
			out = append(out, gpuHardwareCondition{Kind: gpuConditionThermal, GPUIndex: d.Index, GPUName: d.Name, Value: temp})
		}
	}
	return out
}

type gpuHardwareAlertState struct {
	hits    int
	alerted bool
}

// gpuHardwareAlertEvaluator 对每个 (节点, 条件) 计连续命中次数：达到要求次数时告警一次，
// 条件消失后清零重新布防。零值可直接使用。
type gpuHardwareAlertEvaluator struct {
	mu     sync.Mutex
	states map[string]map[string]*gpuHardwareAlertState
}

func (e *gpuHardwareAlertEvaluator) observe(nodeID string, conds []gpuHardwareCondition, required int) []gpuHardwareCondition {
	if required <= 0 {
		required = 1
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.states == nil {
		e.states = make(map[string]map[string]*gpuHardwareAlertState)
	}
	nodeStates := e.states[nodeID]
	if nodeStates == nil {
		nodeStates = make(map[string]*gpuHardwareAlertState)
	}
	present := make(map[string]struct{}, len(conds))
	fired := make([]gpuHardwareCondition, 0)
	for _, cond := range conds {
		key := cond.stateKey()
		if _, dup := present[key]; dup {
			continue
		}
		present[key] = struct{}{}
		st := nodeStates[key]
		if st == nil {
			st = &gpuHardwareAlertState{}
			nodeStates[key] = st
		}
		st.hits++
		if st.hits >= required && !st.alerted {
			st.alerted = true
			fired = append(fired, cond)
		}
	}
	for key := range nodeStates {
		if _, ok := present[key]; !ok {
			delete(nodeStates, key)
		}
	}
	if len(nodeStates) == 0 {
		delete(e.states, nodeID)
	} else {
		e.states[nodeID] = nodeStates
	}
	return fired
}

func (e *gpuHardwareAlertEvaluator) forgetNode(nodeID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.states, nodeID)
}

func joinGPUIndices(conds []gpuHardwareCondition) string {
	parts := make([]string, 0, len(conds))
	for _, c := range conds {
		parts = append(parts, strconv.Itoa(int(c.GPUIndex)))
	}
	return strings.Join(parts, ",")
}

func beijingDay(t time.Time) string {
	return inBeijing(t).Format("2006-01-02")
}

type gpuAlertProcess struct {
	Username string  `json:"username"`
	PID      int32   `json:"pid"`
	MemoryMB float64 `json:"memory_mb"`
	Command  string  `json:"command,omitempty"`
}

func gpuAlertProcessesByIndex(procs []UserProcess) map[int32][]gpuAlertProcess {
	out := make(map[int32][]gpuAlertProcess)
	for _, proc := range procs {
		user := strings.TrimSpace(proc.Username)
		if user == "" || len(proc.GPUUsage) == 0 {
			continue
		}
		cmd := strings.TrimSpace(proc.Command)
		if len(cmd) > 120 {
			cmd = cmd[:120]
		}
		for _, g := range proc.GPUUsage {
			if g.GPUID < 0 {
				continue
			}
			out[g.GPUID] = append(out[g.GPUID], gpuAlertProcess{
				Username: user,
				PID:      proc.PID,
				MemoryMB: round4(g.MemoryMB),
				Command:  cmd,
			})
		}
	}
	for idx := range out {
		sort.Slice(out[idx], func(i, j int) bool {
			if out[idx][i].MemoryMB == out[idx][j].MemoryMB {
				return out[idx][i].PID < out[idx][j].PID
			}
			return out[idx][i].MemoryMB > out[idx][j].MemoryMB
		})
		if len(out[idx]) > 5 {
			out[idx] = out[idx][:5]
		}
	}
	return out
}

func formatGPUAlertOwners(procs []gpuAlertProcess) string {
	if len(procs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		parts = append(parts, fmt.Sprintf("%s(pid=%d, %.0fMiB)", p.Username, p.PID, p.MemoryMB))
	}
	return "；进程：" + strings.Join(parts, ", ")
}

// gpuHardwareAlertEvents 把同一节点同类条件合并成一条通知（例如多张卡同时过热）。
func gpuHardwareAlertEvents(nodeID string, fired []gpuHardwareCondition, tempThreshold float64, now time.Time) []AdminNotificationEvent {
	return gpuHardwareAlertEventsWithProcesses(nodeID, fired, tempThreshold, nil, now)
}

func gpuHardwareAlertEventsWithProcesses(nodeID string, fired []gpuHardwareCondition, tempThreshold float64, procs []UserProcess, now time.Time) []AdminNotificationEvent {
	procsByGPU := gpuAlertProcessesByIndex(procs)
	byKind := map[string][]gpuHardwareCondition{}
	for _, c := range fired {
		byKind[c.Kind] = append(byKind[c.Kind], c)
	}
	day := beijingDay(now)
	reportAt := formatRFC3339InBeijing(inBeijing(now))
	out := make([]AdminNotificationEvent, 0, len(byKind))
	for _, kind := range []string{gpuConditionDropped, gpuConditionECC, gpuConditionThermal} {
		conds := byKind[kind]
		if len(conds) == 0 {
			continue
		}
		sort.Slice(conds, func(i, j int) bool { return conds[i].GPUIndex < conds[j].GPUIndex })
		ev := AdminNotificationEvent{
			EventType: NotifyEventGPUHardwareAlert,
			LinkPath:  "/admin/status?tab=doctor",
		}
		data := map[string]any{"node_id": nodeID, "kind": kind, "observed_at": reportAt}
		switch kind {
		case gpuConditionDropped:
			c := conds[0]
			indices := make([]string, 0, len(c.Indices))
			for _, idx := range c.Indices {
				indices = append(indices, strconv.Itoa(int(idx)))
			}
			current := strings.Join(indices, ",")
			if current == "" {
				current = "无"
			}
			ev.Title = fmt.Sprintf("[GPU 掉卡] %s 上报 %d/%d 张", nodeID, c.Reported, c.Expected)
			ev.Body = fmt.Sprintf("节点：%s\n上报 GPU：%d 张（应有 %d 张）\n当前卡号：%s\n时间：%s", nodeID, c.Reported, c.Expected, current, reportAt)
			ev.DedupeKey = fmt.Sprintf("gpu_hw:%s:dropped:%d/%d:%s", nodeID, c.Reported, c.Expected, day)
			data["reported"], data["expected"], data["gpu_indices"] = c.Reported, c.Expected, c.Indices
		case gpuConditionECC:
			lines := make([]string, 0, len(conds))
			for _, c := range conds {
				lines = append(lines, fmt.Sprintf("GPU %d（%s）：%d 次%s", c.GPUIndex, c.GPUName, int64(c.Value), formatGPUAlertOwners(procsByGPU[c.GPUIndex])))
			}
			ev.Title = fmt.Sprintf("[GPU ECC] %s GPU %s 出现不可纠正错误", nodeID, joinGPUIndices(conds))
			ev.Body = fmt.Sprintf("节点：%s\nECC 不可纠正错误（本次开机以来）：\n%s\n时间：%s", nodeID, strings.Join(lines, "\n"), reportAt)
			ev.DedupeKey = fmt.Sprintf("gpu_hw:%s:ecc:%s:%s", nodeID, joinGPUIndices(conds), day)
		case gpuConditionThermal:
			lines := make([]string, 0, len(conds))
			for _, c := range conds {
				lines = append(lines, fmt.Sprintf("GPU %d（%s）：%.0f℃%s", c.GPUIndex, c.GPUName, c.Value, formatGPUAlertOwners(procsByGPU[c.GPUIndex])))
			}
			ev.Title = fmt.Sprintf("[GPU 过热] %s GPU %s ≥%.0f℃", nodeID, joinGPUIndices(conds), tempThreshold)
			ev.Body = fmt.Sprintf("节点：%s\n温度：\n%s\n阈值：%.0f℃\n时间：%s", nodeID, strings.Join(lines, "\n"), tempThreshold, reportAt)
			ev.DedupeKey = fmt.Sprintf("gpu_hw:%s:thermal:%s:%s", nodeID, joinGPUIndices(conds), day)
		}
		if kind != gpuConditionDropped {
			gpus := make([]map[string]any, 0, len(conds))
			relatedSet := make(map[string]struct{})
			relatedUsers := make([]string, 0)
			for _, c := range conds {
				gpuProcs := procsByGPU[c.GPUIndex]
				entry := map[string]any{"index": c.GPUIndex, "name": c.GPUName, "value": c.Value}
				if len(gpuProcs) > 0 {
					entry["processes"] = gpuProcs
					for _, p := range gpuProcs {
						if _, dup := relatedSet[p.Username]; !dup {
							relatedSet[p.Username] = struct{}{}
							relatedUsers = append(relatedUsers, p.Username)
						}
					}
				}
				gpus = append(gpus, entry)
			}
			sort.Strings(relatedUsers)
			data["gpus"] = gpus
			if len(relatedUsers) > 0 {
				data["related_usernames"] = relatedUsers
			}
		}
		ev.Data = data
		out = append(out, ev)
	}
	return out
}

// ---------- 磁盘容量预警 ----------

const (
	diskUsageLevelWarning  = "warning"
	diskUsageLevelCritical = "critical"
)

type diskUsageAlert struct {
	Mount NodeMountUsage
	Level string
}

// diskUsageAlertEvaluator 记录 (节点, 挂载点, 级别) 当天是否已经通知过；零值可直接使用。
type diskUsageAlertEvaluator struct {
	mu   sync.Mutex
	sent map[string]string // node|mount|level -> 北京日期
}

func diskUsageLevel(usedPct, warn, crit float64) string {
	switch {
	case usedPct >= crit:
		return diskUsageLevelCritical
	case usedPct >= warn:
		return diskUsageLevelWarning
	default:
		return ""
	}
}

func (e *diskUsageAlertEvaluator) observe(nodeID string, mounts []NodeMountUsage, warn, crit float64, now time.Time) []diskUsageAlert {
	day := beijingDay(now)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sent == nil {
		e.sent = make(map[string]string)
	}
	for key, sentDay := range e.sent {
		if sentDay != day {
			delete(e.sent, key)
		}
	}
	out := make([]diskUsageAlert, 0)
	seen := map[string]struct{}{}
	for _, m := range mounts {
		mp := strings.TrimSpace(m.Mountpoint)
		if mp == "" || m.TotalGB <= 0 {
			continue
		}
		if _, dup := seen[mp]; dup {
			continue
		}
		seen[mp] = struct{}{}
		level := diskUsageLevel(m.UsedPct, warn, crit)
		if level == "" {
			continue
		}
		key := nodeID + "|" + mp + "|" + level
		if e.sent[key] == day {
			continue
		}
		e.sent[key] = day
		out = append(out, diskUsageAlert{Mount: m, Level: level})
	}
	return out
}

func diskUsageAlertEvent(nodeID string, alert diskUsageAlert, warn, crit float64, now time.Time) AdminNotificationEvent {
	m := alert.Mount
	tag, priority, threshold := "磁盘预警", NotifyPriorityNormal, warn
	if alert.Level == diskUsageLevelCritical {
		tag, priority, threshold = "磁盘严重", NotifyPriorityHigh, crit
	}
	reportAt := formatRFC3339InBeijing(inBeijing(now))
	return AdminNotificationEvent{
		EventType: NotifyEventDiskUsageAlert,
		Priority:  priority,
		DedupeKey: fmt.Sprintf("disk_usage:%s:%s:%s:%s", nodeID, m.Mountpoint, alert.Level, beijingDay(now)),
		Title:     fmt.Sprintf("[%s] %s %s 使用率 %.1f%%", tag, nodeID, m.Mountpoint, m.UsedPct),
		Body: fmt.Sprintf(
			"节点：%s\n挂载点：%s\n使用率：%.1f%%（阈值 %.0f%%）\n已用 / 总量：%.1f / %.1f GB\n可用：%.1f GB\n时间：%s",
			nodeID, m.Mountpoint, m.UsedPct, threshold, m.UsedGB, m.TotalGB, m.AvailGB, reportAt,
		),
		LinkPath: "/admin/status?tab=storage",
		Data: map[string]any{
			"node_id":    nodeID,
			"mountpoint": m.Mountpoint,
			"level":      alert.Level,
			"used_pct":   round4(m.UsedPct),
			"used_gb":    round4(m.UsedGB),
			"total_gb":   round4(m.TotalGB),
			"avail_gb":   round4(m.AvailGB),
			"threshold":  threshold,
		},
	}
}

// ---------- 上报钩子 ----------

// evaluateClusterGovernance 用一次实时上报推进 GPU 硬件告警、磁盘预警与 GPU 空转跟踪，返回需要发送的通知。
// 只改内存状态，不访问数据库。
func (s *Server) evaluateClusterGovernance(data MetricsData, gpuExpectedObserved int, now time.Time) ([]AdminNotificationEvent, []gpuIdleNotice) {
	nodeID := strings.TrimSpace(data.NodeID)
	if nodeID == "" {
		return nil, nil
	}
	events := make([]AdminNotificationEvent, 0)

	expected, _ := s.cfg.effectiveGPUExpected(nodeID, gpuExpectedObserved)
	tempThreshold := s.cfg.gpuAlertTemperatureC()
	devices := normalizeMonitorGPUDevices(data.GPUDevices)
	conds := gpuHardwareConditions(devices, data.MonitorMetricsAvailable, expected, tempThreshold)
	if fired := s.gpuHWAlerts.observe(nodeID, conds, s.cfg.gpuAlertConsecutiveReports()); len(fired) > 0 {
		events = append(events, gpuHardwareAlertEventsWithProcesses(nodeID, fired, tempThreshold, data.Users, now)...)
	}

	warn, crit := s.cfg.diskUsageThresholds()
	mounts, _ := reportMountUsages(data)
	for _, alert := range s.diskUsageAlerts.observe(nodeID, mounts, warn, crit, now) {
		events = append(events, diskUsageAlertEvent(nodeID, alert, warn, crit, now))
	}

	var idle []gpuIdleNotice
	if settings := s.cfg.gpuIdleSettings(); settings.Enabled {
		idle = s.gpuIdle.observe(nodeID, gpuIdleObservationsFromReport(data, settings), now, settings)
	} else {
		s.gpuIdle.forgetNode(nodeID)
	}
	return events, idle
}

func (s *Server) observeClusterGovernance(data MetricsData, gpuExpectedObserved int, now time.Time) {
	events, idle := s.evaluateClusterGovernance(data, gpuExpectedObserved, now)
	if len(events) == 0 && len(idle) == 0 {
		return
	}
	if s.isHAStandbyController() {
		// 备机数据库是主控副本，告警状态仍随上报推进，但通知由主控发送，避免重复。
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.deliverGovernanceNotifications(ctx, events, idle)
	}()
}

func (s *Server) emitGovernanceNotification(ev AdminNotificationEvent) {
	if s.governanceNotify != nil {
		s.governanceNotify(ev)
		return
	}
	s.notifyAdminsAsync(ev)
}

// deliverGovernanceNotifications 发送告警；空转提醒需要先把本地账号解析为平台账号，未绑定的只通知管理员。
func (s *Server) deliverGovernanceNotifications(ctx context.Context, events []AdminNotificationEvent, idle []gpuIdleNotice) {
	for _, ev := range events {
		s.emitGovernanceNotification(ev)
	}
	if len(idle) == 0 {
		return
	}
	platform := map[nodeLocalKey]string{}
	if backend := s.governanceBackend(); backend != nil {
		keys := make([]nodeLocalKey, 0, len(idle))
		for _, n := range idle {
			keys = append(keys, nodeLocalKey{NodeID: n.NodeID, LocalUsername: n.Username})
		}
		resolved, err := backend.ResolveBillingUsernames(ctx, keys)
		if err != nil {
			log.Printf("[warn] GPU 空转提醒解析平台账号失败：%v", err)
		} else {
			platform = resolved
		}
	}
	for _, n := range idle {
		platformUser := platform[nodeLocalKey{NodeID: n.NodeID, LocalUsername: n.Username}]
		if ev, ok := gpuIdleNotificationEvent(n, platformUser); ok {
			s.emitGovernanceNotification(ev)
		}
	}
}

// ---------- 路由 ----------

func (s *Server) registerClusterGovernanceRoutes(admin *gin.RouterGroup) {
	admin.GET("/cluster/doctor", s.requireSuperAdmin(), s.handleAdminClusterDoctor)
	admin.POST("/cluster/doctor/:node_id/gpu-baseline", s.requireSuperAdmin(), s.handleAdminClusterDoctorGPUBaseline)
	admin.GET("/storage/overview", s.requireSuperAdmin(), s.handleAdminStorageOverview)
	admin.GET("/gpu/idle-processes", s.requireSuperAdmin(), s.handleAdminGPUIdleProcesses)
}
