package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type NodeMonitorStatus struct {
	NodeID                  string            `json:"node_id"`
	ReportTS                time.Time         `json:"monitor_report_ts"`
	MonitorMetricsAvailable bool              `json:"monitor_metrics_available"`
	HostCPUPercent          float64           `json:"host_cpu_percent"`
	HostMemoryTotalMB       float64           `json:"host_memory_total_mb"`
	HostMemoryUsedMB        float64           `json:"host_memory_used_mb"`
	HostLoad1               float64           `json:"host_load_1"`
	HostLoad5               float64           `json:"host_load_5"`
	HostLoad15              float64           `json:"host_load_15"`
	HostUptimeSeconds       uint64            `json:"host_uptime_seconds"`
	AgentMemoryMB           float64           `json:"agent_memory_mb"`
	GPUDevices              []GPUDeviceStatus `json:"gpu_devices"`
}

type NodeMonitorView struct {
	NodeStatus
	MonitorReportTS         *time.Time        `json:"monitor_report_ts,omitempty"`
	MonitorMetricsAvailable bool              `json:"monitor_metrics_available"`
	HostCPUPercent          float64           `json:"host_cpu_percent"`
	HostMemoryTotalMB       float64           `json:"host_memory_total_mb"`
	HostMemoryUsedMB        float64           `json:"host_memory_used_mb"`
	HostLoad1               float64           `json:"host_load_1"`
	HostLoad5               float64           `json:"host_load_5"`
	HostLoad15              float64           `json:"host_load_15"`
	HostUptimeSeconds       uint64            `json:"host_uptime_seconds"`
	AgentMemoryMB           float64           `json:"agent_memory_mb"`
	GPUDevices              []GPUDeviceStatus `json:"gpu_devices"`
}

func finiteNonNegative(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func monitorPercent(v float64) float64 {
	v = finiteNonNegative(v)
	if v > 100 {
		return 100
	}
	return v
}

func normalizeMonitorGPUDevices(in []GPUDeviceStatus) []GPUDeviceStatus {
	if len(in) == 0 {
		return []GPUDeviceStatus{}
	}
	seen := make(map[int32]struct{}, len(in))
	out := make([]GPUDeviceStatus, 0, len(in))
	for _, item := range in {
		if item.Index < 0 || item.Index > 255 {
			continue
		}
		if _, ok := seen[item.Index]; ok {
			continue
		}
		seen[item.Index] = struct{}{}
		item.UUID = monitorText(item.UUID, 160)
		item.Name = monitorText(item.Name, 160)
		item.BusID = monitorText(item.BusID, 80)
		item.UtilizationPct = monitorPercent(item.UtilizationPct)
		item.MemoryUsedMB = finiteNonNegative(item.MemoryUsedMB)
		item.MemoryTotalMB = finiteNonNegative(item.MemoryTotalMB)
		if item.MemoryTotalMB > 0 && item.MemoryUsedMB > item.MemoryTotalMB {
			item.MemoryUsedMB = item.MemoryTotalMB
		}
		item.TemperatureC = finiteNonNegative(item.TemperatureC)
		item.PowerDrawW = finiteNonNegative(item.PowerDrawW)
		item.PowerLimitW = finiteNonNegative(item.PowerLimitW)
		if item.ComputeProcesses < 0 {
			item.ComputeProcesses = 0
		}
		if item.ECCUncorrected < 0 {
			item.ECCUncorrected = 0
		}
		item.PCIeLinkGen = clampInt(item.PCIeLinkGen, 0, 64)
		item.PCIeLinkGenMax = clampInt(item.PCIeLinkGenMax, 0, 64)
		item.PCIeLinkWidth = clampInt(item.PCIeLinkWidth, 0, 64)
		item.PCIeLinkWidthMax = clampInt(item.PCIeLinkWidthMax, 0, 64)
		out = append(out, item)
		if len(out) >= 64 {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out
}

func monitorText(raw string, maxLen int) string {
	value := strings.TrimSpace(raw)
	if maxLen > 0 && len(value) > maxLen {
		return value[:maxLen]
	}
	return value
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}

// UpsertNodeMonitorStatusTx 写入节点实时监控状态，返回该节点的应有 GPU 数（历史最大值）。
// 旧版 Agent 不上报 health 时保留上一份诊断快照；只有带逐卡指标的上报才会抬高应有 GPU 数。
func (s *Store) UpsertNodeMonitorStatusTx(ctx context.Context, tx *sql.Tx, data MetricsData, reportTS time.Time) (int, error) {
	if tx == nil {
		return 0, errors.New("tx 不能为空")
	}
	nodeID := strings.TrimSpace(data.NodeID)
	if nodeID == "" {
		return 0, errors.New("node_id 不能为空")
	}
	devices := normalizeMonitorGPUDevices(data.GPUDevices)
	devicesJSON, err := json.Marshal(devices)
	if err != nil {
		return 0, err
	}
	var healthJSON any
	var healthTS any
	if health := normalizeNodeHealth(data.Health); health != nil {
		raw, err := json.Marshal(health)
		if err != nil {
			return 0, err
		}
		healthJSON = string(raw)
		healthTS = reportTS
	}
	observedGPUs := 0
	if data.MonitorMetricsAvailable {
		observedGPUs = len(devices)
	}
	var expected int
	err = tx.QueryRowContext(ctx, `
INSERT INTO node_monitor_status(
  node_id, report_ts, metrics_available, host_cpu_percent,
  host_memory_total_mb, host_memory_used_mb,
  host_load_1, host_load_5, host_load_15, host_uptime_seconds,
  agent_memory_mb, gpu_devices, health_json, health_report_ts, gpu_expected_count, updated_at
)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13::jsonb,$14,$15,NOW())
ON CONFLICT (node_id) DO UPDATE SET
  report_ts=EXCLUDED.report_ts,
  metrics_available=EXCLUDED.metrics_available,
  host_cpu_percent=EXCLUDED.host_cpu_percent,
  host_memory_total_mb=EXCLUDED.host_memory_total_mb,
  host_memory_used_mb=EXCLUDED.host_memory_used_mb,
  host_load_1=EXCLUDED.host_load_1,
  host_load_5=EXCLUDED.host_load_5,
  host_load_15=EXCLUDED.host_load_15,
  host_uptime_seconds=EXCLUDED.host_uptime_seconds,
  agent_memory_mb=EXCLUDED.agent_memory_mb,
  gpu_devices=EXCLUDED.gpu_devices,
  health_json=COALESCE(EXCLUDED.health_json, node_monitor_status.health_json),
  health_report_ts=COALESCE(EXCLUDED.health_report_ts, node_monitor_status.health_report_ts),
  gpu_expected_count=GREATEST(node_monitor_status.gpu_expected_count, EXCLUDED.gpu_expected_count),
  updated_at=NOW()
RETURNING gpu_expected_count`,
		nodeID,
		reportTS,
		data.MonitorMetricsAvailable,
		monitorPercent(data.HostCPUPercent),
		finiteNonNegative(data.HostMemoryTotalMB),
		finiteNonNegative(data.HostMemoryUsedMB),
		finiteNonNegative(data.HostLoad1),
		finiteNonNegative(data.HostLoad5),
		finiteNonNegative(data.HostLoad15),
		int64(data.HostUptimeSeconds),
		finiteNonNegative(data.AgentMemoryMB),
		string(devicesJSON),
		healthJSON,
		healthTS,
		observedGPUs,
	).Scan(&expected)
	return expected, err
}

// normalizeNodeHealth 清洗 Agent 上报的诊断快照：去掉非有限数、截断文本、限制列表长度。nil 原样返回。
func normalizeNodeHealth(in *NodeHealthDiagnostics) *NodeHealthDiagnostics {
	if in == nil {
		return nil
	}
	out := NodeHealthDiagnostics{
		CollectedAt:         monitorText(in.CollectedAt, 40),
		Hostname:            monitorText(in.Hostname, 128),
		KernelVersion:       monitorText(in.KernelVersion, 128),
		NvidiaDriverVersion: monitorText(in.NvidiaDriverVersion, 40),
		NTPSource:           monitorText(in.NTPSource, 128),
		DStateProcesses:     max(in.DStateProcesses, 0),
		PendingReportsCount: max(in.PendingReportsCount, 0),
	}
	if in.NTPSynced != nil {
		v := *in.NTPSynced
		out.NTPSynced = &v
	}
	if in.ClockOffsetMS != nil && !math.IsNaN(*in.ClockOffsetMS) && !math.IsInf(*in.ClockOffsetMS, 0) {
		v := *in.ClockOffsetMS
		out.ClockOffsetMS = &v
	}
	if in.XidCount != nil {
		v := max(*in.XidCount, 0)
		out.XidCount = &v
	}
	for _, m := range in.NFSMounts {
		if len(out.NFSMounts) >= 16 {
			break
		}
		mp := monitorText(m.Mountpoint, 256)
		if mp == "" {
			continue
		}
		item := NFSMountHealth{
			Mountpoint: mp,
			Source:     monitorText(m.Source, 256),
			Mounted:    m.Mounted,
			Reachable:  m.Reachable,
			Error:      monitorText(m.Error, 120),
		}
		if m.LatencyMS != nil {
			v := finiteNonNegative(*m.LatencyMS)
			item.LatencyMS = &v
		}
		out.NFSMounts = append(out.NFSMounts, item)
	}
	for _, m := range in.Mounts {
		if len(out.Mounts) >= 64 {
			break
		}
		mp := monitorText(m.Mountpoint, 256)
		if mp == "" {
			continue
		}
		out.Mounts = append(out.Mounts, NodeMountUsage{
			Mountpoint:    mp,
			Device:        monitorText(m.Device, 256),
			FSType:        monitorText(m.FSType, 32),
			TotalGB:       finiteNonNegative(m.TotalGB),
			UsedGB:        finiteNonNegative(m.UsedGB),
			AvailGB:       finiteNonNegative(m.AvailGB),
			UsedPct:       monitorPercent(m.UsedPct),
			InodesUsedPct: monitorPercent(m.InodesUsedPct),
		})
	}
	return &out
}

// NodeHealthSnapshot 是巡检、存储总览读取的逐节点快照（node_monitor_status 中的一行）。
type NodeHealthSnapshot struct {
	NodeID                  string
	ReportTS                time.Time
	MonitorMetricsAvailable bool
	GPUDevices              []GPUDeviceStatus
	Health                  *NodeHealthDiagnostics
	HealthReportTS          *time.Time
	GPUExpectedCount        int
}

func (s *Store) ListNodeHealthSnapshots(ctx context.Context) ([]NodeHealthSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT node_id, report_ts, metrics_available, COALESCE(gpu_devices, '[]'::jsonb),
       health_json, health_report_ts, gpu_expected_count
FROM node_monitor_status
ORDER BY node_id
LIMIT 2000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]NodeHealthSnapshot, 0)
	for rows.Next() {
		var item NodeHealthSnapshot
		var devicesRaw []byte
		var healthRaw []byte
		var healthTS sql.NullTime
		if err := rows.Scan(
			&item.NodeID,
			&item.ReportTS,
			&item.MonitorMetricsAvailable,
			&devicesRaw,
			&healthRaw,
			&healthTS,
			&item.GPUExpectedCount,
		); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(devicesRaw, &item.GPUDevices); err != nil {
			return nil, err
		}
		item.GPUDevices = normalizeMonitorGPUDevices(item.GPUDevices)
		if len(healthRaw) > 0 {
			var health NodeHealthDiagnostics
			// 损坏的快照按“未上报”处理，不让一行脏数据拖垮整个巡检页。
			if err := json.Unmarshal(healthRaw, &health); err == nil {
				item.Health = normalizeNodeHealth(&health)
			}
		}
		if healthTS.Valid {
			ts := asBeijingWallTime(healthTS.Time)
			item.HealthReportTS = &ts
		}
		item.ReportTS = asBeijingWallTime(item.ReportTS)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ResetNodeGPUExpectedCount 把节点的应有 GPU 数重置为当前上报的卡数（确认卡被永久移除后使用）。
func (s *Store) ResetNodeGPUExpectedCount(ctx context.Context, nodeID string) (int, bool, error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return 0, false, errors.New("node_id 不能为空")
	}
	var expected int
	err := s.db.QueryRowContext(ctx, `
UPDATE node_monitor_status
SET gpu_expected_count = CASE WHEN jsonb_typeof(gpu_devices) = 'array' THEN jsonb_array_length(gpu_devices) ELSE 0 END,
    updated_at = NOW()
WHERE node_id = $1
RETURNING gpu_expected_count`, nodeID).Scan(&expected)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return expected, true, nil
}

func (s *Store) ListNodeMonitorStatuses(ctx context.Context, limit int) ([]NodeMonitorStatus, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT node_id, report_ts, metrics_available, host_cpu_percent,
       host_memory_total_mb, host_memory_used_mb,
       host_load_1, host_load_5, host_load_15, host_uptime_seconds,
       agent_memory_mb, COALESCE(gpu_devices, '[]'::jsonb)
FROM node_monitor_status
ORDER BY report_ts DESC
LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]NodeMonitorStatus, 0)
	for rows.Next() {
		var item NodeMonitorStatus
		var uptime int64
		var devicesRaw []byte
		if err := rows.Scan(
			&item.NodeID,
			&item.ReportTS,
			&item.MonitorMetricsAvailable,
			&item.HostCPUPercent,
			&item.HostMemoryTotalMB,
			&item.HostMemoryUsedMB,
			&item.HostLoad1,
			&item.HostLoad5,
			&item.HostLoad15,
			&uptime,
			&item.AgentMemoryMB,
			&devicesRaw,
		); err != nil {
			return nil, err
		}
		if uptime > 0 {
			item.HostUptimeSeconds = uint64(uptime)
		}
		if err := json.Unmarshal(devicesRaw, &item.GPUDevices); err != nil {
			return nil, err
		}
		item.GPUDevices = normalizeMonitorGPUDevices(item.GPUDevices)
		item.ReportTS = asBeijingWallTime(item.ReportTS)
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Server) handleAdminNodeMonitor(c *gin.Context) {
	limit := 200
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	nodes, err := s.store.ListNodes(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if getAuthRole(c) == "power_user" {
		username := strings.TrimSpace(c.GetString("auth_user"))
		visible, err := s.store.ListVisibleNodeIDsForPowerUser(c.Request.Context(), username)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		visibleSet := make(map[string]struct{}, len(visible))
		for _, id := range visible {
			visibleSet[strings.TrimSpace(id)] = struct{}{}
		}
		filtered := make([]NodeStatus, 0, len(nodes))
		for _, node := range nodes {
			if _, ok := visibleSet[strings.TrimSpace(node.NodeID)]; ok {
				filtered = append(filtered, node)
			}
		}
		nodes = filtered
	}
	monitorRows, err := s.store.ListNodeMonitorStatuses(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	monitorByNode := make(map[string]NodeMonitorStatus, len(monitorRows))
	for _, item := range monitorRows {
		monitorByNode[item.NodeID] = item
	}
	views := make([]NodeMonitorView, 0, len(nodes))
	for _, node := range nodes {
		view := NodeMonitorView{NodeStatus: node, GPUDevices: []GPUDeviceStatus{}}
		if item, ok := monitorByNode[node.NodeID]; ok {
			ts := item.ReportTS
			view.MonitorReportTS = &ts
			view.MonitorMetricsAvailable = item.MonitorMetricsAvailable
			view.HostCPUPercent = item.HostCPUPercent
			view.HostMemoryTotalMB = item.HostMemoryTotalMB
			view.HostMemoryUsedMB = item.HostMemoryUsedMB
			view.HostLoad1 = item.HostLoad1
			view.HostLoad5 = item.HostLoad5
			view.HostLoad15 = item.HostLoad15
			view.HostUptimeSeconds = item.HostUptimeSeconds
			view.AgentMemoryMB = item.AgentMemoryMB
			view.GPUDevices = item.GPUDevices
		}
		views = append(views, view)
	}
	c.JSON(http.StatusOK, gin.H{"nodes": views, "generated_at": formatRFC3339InBeijing(nowInBeijing())})
}
