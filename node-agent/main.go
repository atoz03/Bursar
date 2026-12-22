package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type NodeAgent struct {
	nodeID        string
	controllerURL string
	agentToken    string
	interval      time.Duration
	actionPoll    time.Duration
	stateDir      string
	sessionID     string

	client *http.Client
	logger *log.Logger

	cpuMinPercent float64
	numCPU        int
	cpuModelCache string
	lastCPUSample map[int32]cpuSample
	tickMu        sync.Mutex
	// pendingMu 串行化 pending.jsonl / pending.dead.jsonl 的读写。
	pendingMu sync.Mutex
	// deadLetterMaxBytes 为死信文件轮转阈值；0 表示使用 maxDeadLetterBytes。
	deadLetterMaxBytes int64

	forceSyncMu sync.Mutex
	forceSyncOn bool

	cacheMu sync.Mutex

	localUsersCache               []NodeLocalUser
	localUsersCachedAt            time.Time
	localUsersRefreshInterval     time.Duration
	localUsersCollectTimeout      time.Duration
	systemServicesCache           []NodeSystemServiceStatus
	systemServicesCachedAt        time.Time
	systemServicesRefreshInterval time.Duration
	systemServicesCollectTimeout  time.Duration
	systemServiceUnits            []string
	diskQuotaInstalledCache       bool
	diskQuotaMountsCache          []string
	userDiskQuotasCache           []NodeUserDiskQuota
	diskQuotaCachedAt             time.Time
	diskQuotaRefreshInterval      time.Duration
	gpuBusMapCache                map[string]int32
	gpuBusMapCachedAt             time.Time
	gpuBusMapCacheTTL             time.Duration
	gpuInventoryModelCache        string
	gpuInventoryCountCache        int
	gpuInventoryCachedAt          time.Time
	gpuInventoryCacheTTL          time.Duration
	gpuCommandTimeout             time.Duration

	// 全集群巡检诊断（health.go）与 GPU 硬件健康字段（gpu.go）的缓存。
	healthCache           *NodeHealthDiagnostics
	healthCachedAt        time.Time
	healthRefreshInterval time.Duration
	gpuHealthCache        map[int32]gpuHealthFields
	gpuHealthCachedAt     time.Time
	gpuHealthRetryAfter   time.Time
	statfs                statfsGuard

	sshNotices sshNoticeConfig
}

func main() {
	if len(os.Args) > 1 {
		switch strings.TrimSpace(os.Args[1]) {
		case "-version", "--version", "version":
			// 部署脚本用它在替换前核对二进制的版本标签，不读取任何配置。
			fmt.Println(currentAgentVersionLabel())
			return
		}
	}
	setDefaultTimezone()

	agent := &NodeAgent{
		nodeID:                        strings.TrimSpace(os.Getenv("NODE_ID")),
		controllerURL:                 strings.TrimSpace(os.Getenv("CONTROLLER_URL")),
		agentToken:                    strings.TrimSpace(os.Getenv("AGENT_TOKEN")),
		interval:                      60 * time.Second,
		actionPoll:                    1 * time.Second,
		stateDir:                      strings.TrimSpace(os.Getenv("STATE_DIR")),
		sessionID:                     newReportID(),
		logger:                        log.New(os.Stdout, "[node-agent] ", log.LstdFlags|log.Lmicroseconds),
		cpuMinPercent:                 1.0,
		numCPU:                        runtime.NumCPU(),
		lastCPUSample:                 map[int32]cpuSample{},
		localUsersRefreshInterval:     15 * time.Minute,
		localUsersCollectTimeout:      8 * time.Second,
		systemServicesRefreshInterval: 30 * time.Minute,
		systemServicesCollectTimeout:  8 * time.Second,
		systemServiceUnits:            defaultSystemServiceUnits(),
		diskQuotaRefreshInterval:      2 * time.Minute,
		gpuBusMapCacheTTL:             10 * time.Minute,
		gpuInventoryCacheTTL:          30 * time.Minute,
		gpuCommandTimeout:             4 * time.Second,
		healthRefreshInterval:         defaultHealthRefreshInterval,
	}

	if sec := strings.TrimSpace(os.Getenv("INTERVAL_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.interval = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("ACTION_POLL_INTERVAL_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.actionPoll = time.Duration(v) * time.Second
		}
	}
	if v := strings.TrimSpace(os.Getenv("CPU_MIN_PERCENT")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			agent.cpuMinPercent = f
		}
	}
	if sec := strings.TrimSpace(os.Getenv("LOCAL_USERS_REFRESH_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.localUsersRefreshInterval = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("LOCAL_USERS_COLLECT_TIMEOUT_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.localUsersCollectTimeout = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("SYSTEM_SERVICES_REFRESH_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.systemServicesRefreshInterval = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("SYSTEM_SERVICES_COLLECT_TIMEOUT_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.systemServicesCollectTimeout = time.Duration(v) * time.Second
		}
	}
	if raw := strings.TrimSpace(os.Getenv("SYSTEM_SERVICES_CHECK_UNITS")); raw != "" {
		agent.systemServiceUnits = normalizeSystemServiceUnitList(raw)
	}
	if sec := strings.TrimSpace(os.Getenv("DISK_QUOTA_REFRESH_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.diskQuotaRefreshInterval = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("GPU_BUS_MAP_CACHE_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.gpuBusMapCacheTTL = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("GPU_INVENTORY_CACHE_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.gpuInventoryCacheTTL = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("GPU_COMMAND_TIMEOUT_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.gpuCommandTimeout = time.Duration(v) * time.Second
		}
	}
	if sec := strings.TrimSpace(os.Getenv("HEALTH_REFRESH_SECONDS")); sec != "" {
		if v, err := strconv.Atoi(sec); err == nil && v > 0 {
			agent.healthRefreshInterval = time.Duration(v) * time.Second
		}
	}

	agent.sshNotices = sshNoticeConfigFromEnv(os.Getenv)

	if agent.nodeID == "" {
		hn, _ := os.Hostname()
		agent.nodeID = hn
	}
	if agent.stateDir == "" {
		agent.stateDir = filepath.FromSlash("/var/lib/gpu-node-agent")
	}
	agent.client = agent.defaultClient()

	if err := agent.validateConfig(); err != nil {
		agent.logger.Fatalf("配置错误：%v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	agent.logger.Printf(
		"启动：version=%s session=%s node_id=%s controller=%s interval=%s action_poll=%s",
		currentAgentVersionLabel(),
		strings.TrimSpace(agent.sessionID),
		agent.nodeID,
		agent.controllerURL,
		agent.interval,
		agent.actionPoll,
	)
	agent.Run(ctx)
}

func (a *NodeAgent) Run(ctx context.Context) {
	// SSH 登录提醒单独运行：一轮上报可能超过一分钟，不应推迟提醒。退出前等它清理完横幅。
	var notices sync.WaitGroup
	notices.Go(func() { a.runSSHNotices(ctx) })
	defer notices.Wait()

	reportTicker := time.NewTicker(a.interval)
	actionTicker := time.NewTicker(a.actionPoll)
	defer reportTicker.Stop()
	defer actionTicker.Stop()

	restoreLimitsCtx, cancelLimits := context.WithTimeout(ctx, 90*time.Second)
	a.reconcilePersistedResourceLimits(restoreLimitsCtx)
	cancelLimits()
	restoreGPUCtx, cancelGPU := context.WithTimeout(ctx, 30*time.Second)
	a.reconcilePersistedGPUExclusive(restoreGPUCtx)
	cancelGPU()
	restoreGPUVisibilityCtx, cancelGPUVisibility := context.WithTimeout(ctx, 30*time.Second)
	a.reconcilePersistedGPUVisibility(restoreGPUVisibilityCtx)
	cancelGPUVisibility()

	if err := a.tick(ctx); err != nil {
		a.logger.Printf("tick 异常：%v", err)
	}
	if err := a.actionTick(ctx); err != nil {
		a.logger.Printf("action tick 异常：%v", err)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-reportTicker.C:
			if err := a.tick(ctx); err != nil {
				a.logger.Printf("tick 异常：%v", err)
			}
		case <-actionTicker.C:
			if err := a.actionTick(ctx); err != nil {
				a.logger.Printf("action tick 异常：%v", err)
			}
		}
	}
}

func (a *NodeAgent) tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// tick 会读写 lastCPUSample，并串行执行采集/上报/动作回执。
	// force_sync 可能与定时 tick 并发触发，这里统一串行化，避免 map 并发读写导致 panic。
	a.tickMu.Lock()
	defer a.tickMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	collectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	metrics, err := a.CollectMetrics(collectCtx)
	if err != nil {
		return err
	}
	metrics.IntervalSeconds = int(a.interval.Seconds())
	metrics.ReportID = newReportID()

	reportCtx, cancel2 := context.WithTimeout(ctx, 15*time.Second)
	defer cancel2()

	resp, err := a.ReportToController(reportCtx, metrics)
	if err != nil {
		return err
	}

	a.executeActions(ctx, resp.Actions)
	enforceCtx, cancel3 := context.WithTimeout(ctx, 20*time.Second)
	if err := a.enforcePersistedMemoryLimits(enforceCtx); err != nil {
		a.logger.Printf("内存限额巡检异常：%v", err)
	}
	cancel3()

	// 本轮实时上报已成功（控制器可用），再补报积压的历史上报；数量与时长都有上限，坏记录会移入死信。
	flushCtx, cancel4 := context.WithTimeout(ctx, pendingFlushTimeout)
	if err := a.flushPending(flushCtx); err != nil {
		a.logger.Printf("补报积压上报异常（下轮重试）：%v", err)
	}
	cancel4()

	return nil
}

func (a *NodeAgent) actionTick(ctx context.Context) error {
	pollTimeout := 900 * time.Millisecond
	if a.actionPoll < 900*time.Millisecond {
		pollTimeout = a.actionPoll
	}
	pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()

	resp, err := a.FetchActions(pollCtx)
	if err != nil {
		return err
	}
	a.executeActions(ctx, resp.Actions)
	if hasPositiveMemoryLimitAction(resp.Actions) {
		enforceCtx, cancel2 := context.WithTimeout(ctx, 20*time.Second)
		if err := a.enforcePersistedMemoryLimits(enforceCtx); err != nil {
			a.logger.Printf("动作后内存限额巡检异常：%v", err)
		}
		cancel2()
	}
	return nil
}

func (a *NodeAgent) executeActions(ctx context.Context, actions []Action) {
	for _, act := range actions {
		actCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		actionErr := a.ExecuteAction(actCtx, act)
		if actionErr != nil {
			a.logger.Printf("执行 action 失败：id=%d type=%s user=%s err=%v", act.ActionID, act.Type, act.Username, actionErr)
		}
		cancel()
		if act.ActionID > 0 {
			ackCtx, ackCancel := context.WithTimeout(ctx, 5*time.Second)
			if err := a.ReportActionResult(ackCtx, act, actionErr); err != nil {
				a.logger.Printf("上报 action 回执失败（控制器将在租约到期后重试）：id=%d type=%s user=%s err=%v", act.ActionID, act.Type, act.Username, err)
			}
			ackCancel()
		}
	}
}

func hasPositiveMemoryLimitAction(actions []Action) bool {
	for _, act := range actions {
		if act.Type == "set_memory_limit" && act.MemoryLimitGB > 0 {
			return true
		}
	}
	return false
}

func (a *NodeAgent) triggerForceSync(reason string) {
	a.forceSyncMu.Lock()
	if a.forceSyncOn {
		a.forceSyncMu.Unlock()
		return
	}
	a.forceSyncOn = true
	a.forceSyncMu.Unlock()

	go func() {
		defer func() {
			a.forceSyncMu.Lock()
			a.forceSyncOn = false
			a.forceSyncMu.Unlock()
		}()

		a.logger.Printf("收到 force_sync 动作：%s", strings.TrimSpace(reason))
		syncCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if err := a.tick(syncCtx); err != nil {
			a.logger.Printf("force_sync 失败：%v", err)
		}
	}()
}

func (a *NodeAgent) invalidateLocalUsersAndQuotaCache() {
	a.cacheMu.Lock()
	a.localUsersCache = nil
	a.localUsersCachedAt = time.Time{}
	a.diskQuotaInstalledCache = false
	a.diskQuotaMountsCache = nil
	a.userDiskQuotasCache = nil
	a.diskQuotaCachedAt = time.Time{}
	a.cacheMu.Unlock()
}
