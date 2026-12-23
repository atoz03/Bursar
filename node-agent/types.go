package main

import "time"

// 注意：这些结构体与 controller/models.go 的 JSON 字段保持一致，便于直接通信。

type MetricsData struct {
	NodeID                  string                    `json:"node_id"`
	Timestamp               string                    `json:"timestamp"` // RFC3339
	ReportID                string                    `json:"report_id"`
	IntervalSeconds         int                       `json:"interval_seconds,omitempty"`
	CPUModel                string                    `json:"cpu_model,omitempty"`
	CPUCount                int                       `json:"cpu_count,omitempty"`
	HostCPUPercent          float64                   `json:"host_cpu_percent,omitempty"`
	HostMemoryTotalMB       float64                   `json:"host_memory_total_mb,omitempty"`
	HostMemoryUsedMB        float64                   `json:"host_memory_used_mb,omitempty"`
	HostLoad1               float64                   `json:"host_load_1,omitempty"`
	HostLoad5               float64                   `json:"host_load_5,omitempty"`
	HostLoad15              float64                   `json:"host_load_15,omitempty"`
	HostUptimeSeconds       uint64                    `json:"host_uptime_seconds,omitempty"`
	AgentMemoryMB           float64                   `json:"agent_memory_mb,omitempty"`
	MonitorMetricsAvailable bool                      `json:"monitor_metrics_available,omitempty"`
	GPUModel                string                    `json:"gpu_model,omitempty"`
	GPUCount                int                       `json:"gpu_count,omitempty"`
	GPUDevices              []GPUDeviceStatus         `json:"gpu_devices,omitempty"`
	DiskTotalGB             float64                   `json:"disk_total_gb,omitempty"`
	DiskUsedGB              float64                   `json:"disk_used_gb,omitempty"`
	HomeTotalGB             float64                   `json:"home_total_gb,omitempty"`
	HomeUsedGB              float64                   `json:"home_used_gb,omitempty"`
	MntTotalGB              float64                   `json:"mnt_total_gb,omitempty"`
	MntUsedGB               float64                   `json:"mnt_used_gb,omitempty"`
	OSVersion               string                    `json:"os_version,omitempty"`
	KernelVersion           string                    `json:"kernel_version,omitempty"`
	AgentVersion            string                    `json:"agent_version,omitempty"`
	AgentSessionID          string                    `json:"agent_session_id,omitempty"`
	NodeIP                  string                    `json:"node_ip,omitempty"`
	NodeMAC                 string                    `json:"node_mac,omitempty"`
	NetRxBytes              uint64                    `json:"net_rx_bytes,omitempty"`
	NetTxBytes              uint64                    `json:"net_tx_bytes,omitempty"`
	SecuritySignals         *SecuritySignals          `json:"security_signals,omitempty"`
	SSHUsers                []string                  `json:"ssh_users,omitempty"`
	DiskQuotaInstalled      bool                      `json:"disk_quota_installed,omitempty"`
	DiskQuotaMounts         []string                  `json:"disk_quota_mounts,omitempty"`
	SystemServicesCheckedAt string                    `json:"system_services_checked_at,omitempty"`
	SystemServices          []NodeSystemServiceStatus `json:"system_services,omitempty"`
	UserDiskQuotas          []NodeUserDiskQuota       `json:"user_disk_quotas,omitempty"`
	LocalUsers              []NodeLocalUser           `json:"local_users,omitempty"`
	// Health 为全集群巡检的轻量诊断（见 health.go）；旧控制器忽略该字段。
	Health *NodeHealthDiagnostics `json:"health,omitempty"`
	Users  []UserProcess          `json:"users"`

	// Replay 标记从 pending.jsonl 重放的补报：控制器只入账，不据此更新节点状态或下发动作。
	Replay bool `json:"replay,omitempty"`
	// ReplayAttempts 为该条补报的发送次数（含本次），写回 pending.jsonl 用于限制重试次数。
	ReplayAttempts int `json:"replay_attempts,omitempty"`
}

type NodeSystemServiceStatus struct {
	Name          string `json:"name"`
	Deployed      bool   `json:"deployed"`
	LoadState     string `json:"load_state,omitempty"`
	UnitFileState string `json:"unit_file_state,omitempty"`
	ActiveState   string `json:"active_state,omitempty"`
	SubState      string `json:"sub_state,omitempty"`
	Healthy       bool   `json:"healthy"`
}

type SecuritySignals struct {
	SSHFailedCount5m      int      `json:"ssh_failed_count_5m,omitempty"`
	SSHFailedUsernames    []string `json:"ssh_failed_usernames,omitempty"`
	SSHFailedSourceIPs    []string `json:"ssh_failed_source_ips,omitempty"`
	SSHBruteforceDetected bool     `json:"ssh_bruteforce_detected,omitempty"`
	SSHBruteforceSources  []string `json:"ssh_bruteforce_sources,omitempty"`
	PortScanDetected      bool     `json:"port_scan_detected,omitempty"`
	PortScanSources       []string `json:"port_scan_sources,omitempty"`
	PortScanTargetPorts   []int    `json:"port_scan_target_ports,omitempty"`
}

type UserProcess struct {
	Username   string     `json:"username"`
	PID        int32      `json:"pid"`
	CPUPercent float64    `json:"cpu_percent"`
	MemoryMB   float64    `json:"memory_mb"`
	GPUUsage   []GPUUsage `json:"gpu_usage"`
	Command    string     `json:"command,omitempty"`
}

type GPUUsage struct {
	GPUID    int32   `json:"gpu_id"`
	GPUModel string  `json:"gpu_model"`
	GPUBusID string  `json:"gpu_bus_id"`
	MemoryMB float64 `json:"memory_mb"`
}

// GPUDeviceStatus 为单张 GPU 的实时运行状态，用于总监控看板。
type GPUDeviceStatus struct {
	Index            int32   `json:"index"`
	UUID             string  `json:"uuid,omitempty"`
	Name             string  `json:"name,omitempty"`
	BusID            string  `json:"bus_id,omitempty"`
	UtilizationPct   float64 `json:"utilization_percent"`
	MemoryUsedMB     float64 `json:"memory_used_mb"`
	MemoryTotalMB    float64 `json:"memory_total_mb"`
	TemperatureC     float64 `json:"temperature_c,omitempty"`
	PowerDrawW       float64 `json:"power_draw_w,omitempty"`
	PowerLimitW      float64 `json:"power_limit_w,omitempty"`
	ComputeProcesses int     `json:"compute_processes"`
	// 以下硬件健康字段来自独立的 nvidia-smi 查询（驱动不支持时整组缺省）。
	ECCUncorrected   int64 `json:"ecc_uncorrected,omitempty"`
	PCIeLinkGen      int   `json:"pcie_link_gen,omitempty"`
	PCIeLinkGenMax   int   `json:"pcie_link_gen_max,omitempty"`
	PCIeLinkWidth    int   `json:"pcie_link_width,omitempty"`
	PCIeLinkWidthMax int   `json:"pcie_link_width_max,omitempty"`
}

// NodeHealthDiagnostics 为全集群巡检的诊断快照。每项采集都有超时，失败时对应字段留空。
type NodeHealthDiagnostics struct {
	CollectedAt         string           `json:"collected_at,omitempty"`
	Hostname            string           `json:"hostname,omitempty"`
	KernelVersion       string           `json:"kernel_version,omitempty"`
	NvidiaDriverVersion string           `json:"nvidia_driver_version,omitempty"`
	NTPSynced           *bool            `json:"ntp_synced,omitempty"`
	NTPSource           string           `json:"ntp_source,omitempty"`
	ClockOffsetMS       *float64         `json:"clock_offset_ms,omitempty"`
	NFSMounts           []NFSMountHealth `json:"nfs_mounts,omitempty"`
	DStateProcesses     int              `json:"d_state_processes,omitempty"`
	PendingReportsCount int              `json:"pending_reports_count,omitempty"`
	XidCount            *int             `json:"xid_count,omitempty"`
	Mounts              []NodeMountUsage `json:"mounts,omitempty"`
}

// NFSMountHealth 为一个 NFS 挂载点的可达性探测结果；LatencyMS 为 statfs 往返耗时，超时时为空。
type NFSMountHealth struct {
	Mountpoint string   `json:"mountpoint"`
	Source     string   `json:"source,omitempty"`
	Mounted    bool     `json:"mounted,omitempty"`
	Reachable  bool     `json:"reachable,omitempty"`
	LatencyMS  *float64 `json:"latency_ms,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// NodeMountUsage 为本地真实文件系统的容量；UsedPct 与 df 一致：used / (used + avail)。
type NodeMountUsage struct {
	Mountpoint    string  `json:"mountpoint"`
	Device        string  `json:"device,omitempty"`
	FSType        string  `json:"fstype,omitempty"`
	TotalGB       float64 `json:"total_gb,omitempty"`
	UsedGB        float64 `json:"used_gb,omitempty"`
	AvailGB       float64 `json:"avail_gb,omitempty"`
	UsedPct       float64 `json:"used_pct,omitempty"`
	InodesUsedPct float64 `json:"inodes_used_pct,omitempty"`
}

type ControllerResponse struct {
	Actions []Action `json:"actions"`
}

// SSHNoticesResponse 是控制器返回的本节点未读个人消息（ssh_notices.go），只列出有未读消息的账号。
// Banner 是集群级动态 SSH 登录横幅；旧版控制器不返回该字段。
type SSHNoticesResponse struct {
	NodeID        string          `json:"node_id"`
	PublicBaseURL string          `json:"public_base_url"`
	Users         []SSHNoticeUser `json:"users"`
	Banner        *SSHBanner      `json:"banner,omitempty"`
}

// SSHBanner 是控制器下发的集群横幅内容。
type SSHBanner struct {
	Enabled     bool              `json:"enabled"`
	Title       string            `json:"title"`
	Theme       string            `json:"theme"`
	Subtitle    string            `json:"subtitle"`
	ASCIIArt    string            `json:"ascii_art"`
	PolicyLines []string          `json:"policy_lines"`
	SkipUsers   []string          `json:"skip_users"`
	Holiday     *SSHBannerHoliday `json:"holiday,omitempty"`
}

// SSHBannerHoliday 是活动中的节假日公开信息。
type SSHBannerHoliday struct {
	Name             string    `json:"name"`
	DiscountEnabled  bool      `json:"discount_enabled"`
	DiscountRate     float64   `json:"discount_rate"`
	StartAt          time.Time `json:"start_at"`
	EndAt            time.Time `json:"end_at"`
	AtmosphereEffect string    `json:"atmosphere_effect,omitempty"`
}

type SSHNoticeUser struct {
	LocalUsername        string      `json:"local_username"`
	Lang                 string      `json:"lang,omitempty"`
	UnreadCount          int         `json:"unread_count"`
	HasRealtimeChannel   bool        `json:"has_realtime_channel"`
	HasNotificationEmail bool        `json:"has_notification_email"` // 绑定了常用通知邮箱；旧控制器不返回，视为没有
	Notices              []SSHNotice `json:"notices"`                // 最紧急、最新的几条
}

type SSHNotice struct {
	Priority  string    `json:"priority"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

type GPUExclusiveAssignment struct {
	Username   string `json:"username"`
	GPUIndices []int  `json:"gpu_indices"`
}

type Action struct {
	ActionID                int64                    `json:"action_id,omitempty"`
	ActionToken             string                   `json:"action_token,omitempty"`
	Type                    string                   `json:"type"`
	Username                string                   `json:"username"`
	PIDs                    []int32                  `json:"pids,omitempty"`
	Reason                  string                   `json:"reason,omitempty"`
	Message                 string                   `json:"message,omitempty"`
	DelaySeconds            int                      `json:"delay_seconds,omitempty"`
	PublicKey               string                   `json:"public_key,omitempty"`
	SSHPublicKeys           []string                 `json:"ssh_public_keys,omitzero"`
	SharedWorkspaceUsername string                   `json:"shared_workspace_username,omitempty"`
	TargetUID               int                      `json:"target_uid,omitempty"`
	TargetPrimaryGID        int                      `json:"target_primary_gid,omitempty"`
	CPUQuotaPercent         float64                  `json:"cpu_quota_percent,omitempty"`
	MemoryLimitGB           float64                  `json:"memory_limit_gb,omitempty"`
	DiskQuotaMountpoint     string                   `json:"disk_quota_mountpoint,omitempty"`
	DiskQuotaSoftMB         float64                  `json:"disk_quota_soft_mb,omitempty"`
	DiskQuotaHardMB         float64                  `json:"disk_quota_hard_mb,omitempty"`
	GPUExclusiveEnabled     bool                     `json:"gpu_exclusive_enabled,omitempty"`
	GPUExclusiveAssignments []GPUExclusiveAssignment `json:"gpu_exclusive_assignments,omitempty"`
	GPUIndices              []int                    `json:"gpu_indices,omitempty"`
	GPUDenyAll              bool                     `json:"gpu_deny_all,omitempty"`
}

type NodeLocalUser struct {
	LocalUsername   string   `json:"local_username"`
	UID             int      `json:"uid,omitempty"`
	PrimaryGID      int      `json:"primary_gid,omitempty"`
	HomeCreatedAt   *string  `json:"home_created_at,omitempty"`
	LastLoginAt     *string  `json:"last_login_at,omitempty"`
	HomeUsedGB      float64  `json:"home_used_gb"`
	QuotaMountpoint string   `json:"quota_mountpoint,omitempty"`
	QuotaUsedMB     *float64 `json:"quota_used_mb,omitempty"`
	QuotaSoftMB     *float64 `json:"quota_soft_mb,omitempty"`
	QuotaHardMB     *float64 `json:"quota_hard_mb,omitempty"`
	HasSudo         bool     `json:"has_sudo"`
	HasDocker       bool     `json:"has_docker"`
}

type NodeUserDiskQuota struct {
	LocalUsername string  `json:"local_username"`
	Mountpoint    string  `json:"mountpoint"`
	UsedMB        float64 `json:"used_mb"`
	SoftMB        float64 `json:"soft_mb"`
	HardMB        float64 `json:"hard_mb"`
}
