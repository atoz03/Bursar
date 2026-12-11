package main

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// 控制器内置最小监控指标（Prometheus 文本格式的子集）
// 目标：上线可观测性，不引入额外依赖。
type controllerMetrics struct {
	reportsTotal          atomic.Int64
	reportsDuplicateTotal atomic.Int64
	usageRecordsTotal     atomic.Int64

	actionsNotifyTotal      atomic.Int64
	actionsBlockUserTotal   atomic.Int64
	actionsUnblockUserTotal atomic.Int64
	actionsKillTotal        atomic.Int64
	actionsCPUQuotaTotal    atomic.Int64
	actionsMemoryLimitTotal atomic.Int64

	lastReportUnix atomic.Int64

	reportsReplayTotal          atomic.Int64
	reportsReplayDuplicateTotal atomic.Int64
	replayUsageRecordsTotal     atomic.Int64
	reportsRejected4xxTotal     atomic.Int64
	reportsFailed5xxTotal       atomic.Int64
	// reportsTooOldTotal 统计因上报时间超过 metrics_max_report_age、或补报没有有效上报时间而被 422 拒收的上报（也计入 rejected_4xx）。
	reportsTooOldTotal atomic.Int64
	// systemAccountProcessesDroppedTotal 统计上报中被丢弃、不计费的系统账号进程数。
	systemAccountProcessesDroppedTotal atomic.Int64

	agentAuthMissingTokenTotal      atomic.Int64
	agentAuthInvalidTokenTotal      atomic.Int64
	agentAuthNodeNotAuthorizedTotal atomic.Int64
}

// observeReplay 统计节点补报（重放的历史上报）；不更新 last_report。
func (m *controllerMetrics) observeReplay(duplicate bool, usageRecords int) {
	if m == nil {
		return
	}
	if duplicate {
		m.reportsReplayDuplicateTotal.Add(1)
		return
	}
	m.reportsReplayTotal.Add(1)
	m.replayUsageRecordsTotal.Add(int64(usageRecords))
}

// observeReportFailure 统计 /api/metrics 处理失败（4xx 为节点数据问题，5xx 为控制器侧问题）。
func (m *controllerMetrics) observeReportFailure(status int) {
	if m == nil {
		return
	}
	if status >= 500 {
		m.reportsFailed5xxTotal.Add(1)
		return
	}
	m.reportsRejected4xxTotal.Add(1)
}

func (m *controllerMetrics) observeReportTooOld() {
	if m == nil {
		return
	}
	m.reportsTooOldTotal.Add(1)
	m.reportsRejected4xxTotal.Add(1)
}

func (m *controllerMetrics) observeSystemAccountProcessesDropped(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.systemAccountProcessesDroppedTotal.Add(int64(n))
}

func (m *controllerMetrics) observeAgentAuthFailure(reason string) {
	if m == nil {
		return
	}
	switch reason {
	case agentAuthMissingToken:
		m.agentAuthMissingTokenTotal.Add(1)
	case agentAuthInvalidToken:
		m.agentAuthInvalidTokenTotal.Add(1)
	case agentAuthNodeNotAuthorized:
		m.agentAuthNodeNotAuthorizedTotal.Add(1)
	}
}

func (m *controllerMetrics) observeReport(receivedAt time.Time, duplicate bool, usageRecords int, actions []Action) {
	if duplicate {
		m.reportsDuplicateTotal.Add(1)
		return
	}
	m.reportsTotal.Add(1)
	m.usageRecordsTotal.Add(int64(usageRecords))
	m.lastReportUnix.Store(receivedAt.Unix())

	for _, a := range actions {
		switch a.Type {
		case "notify":
			m.actionsNotifyTotal.Add(1)
		case "block_user":
			m.actionsBlockUserTotal.Add(1)
		case "unblock_user":
			m.actionsUnblockUserTotal.Add(1)
		case "kill_process", "kill_all_processes", "kill_all_user_processes":
			m.actionsKillTotal.Add(1)
		case "set_cpu_quota":
			m.actionsCPUQuotaTotal.Add(1)
		case "set_memory_limit":
			m.actionsMemoryLimitTotal.Add(1)
		}
	}
}

func (m *controllerMetrics) render() string {
	var b strings.Builder
	write := func(name string, v int64) {
		_, _ = fmt.Fprintf(&b, "%s %d\n", name, v)
	}
	write("gpuops_controller_reports_total", m.reportsTotal.Load())
	write("gpuops_controller_reports_duplicate_total", m.reportsDuplicateTotal.Load())
	write("gpuops_controller_usage_records_total", m.usageRecordsTotal.Load())

	write("gpuops_controller_actions_notify_total", m.actionsNotifyTotal.Load())
	write("gpuops_controller_actions_block_user_total", m.actionsBlockUserTotal.Load())
	write("gpuops_controller_actions_unblock_user_total", m.actionsUnblockUserTotal.Load())
	write("gpuops_controller_actions_kill_process_total", m.actionsKillTotal.Load())
	write("gpuops_controller_actions_set_cpu_quota_total", m.actionsCPUQuotaTotal.Load())
	write("gpuops_controller_actions_set_memory_limit_total", m.actionsMemoryLimitTotal.Load())

	write("gpuops_controller_last_report_unix", m.lastReportUnix.Load())

	write("gpuops_controller_reports_replay_total", m.reportsReplayTotal.Load())
	write("gpuops_controller_reports_replay_duplicate_total", m.reportsReplayDuplicateTotal.Load())
	write("gpuops_controller_replay_usage_records_total", m.replayUsageRecordsTotal.Load())
	write("gpuops_controller_reports_rejected_4xx_total", m.reportsRejected4xxTotal.Load())
	write("gpuops_controller_reports_failed_5xx_total", m.reportsFailed5xxTotal.Load())
	write("gpuops_controller_reports_too_old_total", m.reportsTooOldTotal.Load())
	write("gpuops_controller_system_account_processes_dropped_total", m.systemAccountProcessesDroppedTotal.Load())

	write("gpuops_controller_agent_auth_missing_token_total", m.agentAuthMissingTokenTotal.Load())
	write("gpuops_controller_agent_auth_invalid_token_total", m.agentAuthInvalidTokenTotal.Load())
	write("gpuops_controller_agent_auth_node_not_authorized_total", m.agentAuthNodeNotAuthorizedTotal.Load())
	return b.String()
}
