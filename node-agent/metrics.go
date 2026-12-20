package main

import (
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
	gonet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
	"golang.org/x/sys/unix"
)

type cpuSample struct {
	total float64
	ts    time.Time
}

func init() {
	// gopsutil 读取每个进程的 stat 时都会重读 /proc/stat 换算创建时间。这个文件的生成耗时随核数增长，
	// 核数与进程数都多的机器上会占去列进程的大部分时间；缓存开机时间后只读一次。本程序不使用进程创建时间。
	process.EnableBootTimeCache(true)
}

// cpuModel 返回 CPU 型号。型号在运行期间不变，而 cpu.Info 要解析整个 /proc/cpuinfo 并逐核读取 sysfs，
// 因此读到一次后不再重复。
func (a *NodeAgent) cpuModel(ctx context.Context) string {
	a.cacheMu.Lock()
	cached := a.cpuModelCache
	a.cacheMu.Unlock()
	if cached != "" {
		return cached
	}
	infos, err := cpu.InfoWithContext(ctx)
	if err != nil || len(infos) == 0 {
		return ""
	}
	model := strings.TrimSpace(infos[0].ModelName)
	a.cacheMu.Lock()
	a.cpuModelCache = model
	a.cacheMu.Unlock()
	return model
}

// lookupAccountName 返回 UID 对应的本机账号名；没有对应账号或查询失败时返回空串。测试中可替换。
var lookupAccountName = func(uid int32) string {
	u, err := user.LookupId(strconv.Itoa(int(uid)))
	if err != nil {
		return ""
	}
	return u.Username
}

// accountNames 在一次进程扫描内缓存 UID 到账号名的映射：逐进程查询要对每个进程解析一遍 /etc/passwd。
// 只在单次扫描内使用，账号改名或新建后下一轮即可看到。
type accountNames map[int32]string

func (m accountNames) lookup(uid int32) string {
	name, ok := m[uid]
	if !ok {
		name = lookupAccountName(uid)
		m[uid] = name
	}
	return name
}

func (a *NodeAgent) CollectMetrics(ctx context.Context) (*MetricsData, error) {
	metrics := &MetricsData{
		NodeID:         a.nodeID,
		Timestamp:      formatRFC3339InBeijing(nowInBeijing()),
		AgentVersion:   currentAgentVersionLabel(),
		AgentSessionID: strings.TrimSpace(a.sessionID),
		Users:          []UserProcess{},
	}
	metrics.CPUCount = a.numCPU
	metrics.CPUModel = a.cpuModel(ctx)
	if hi, err := host.InfoWithContext(ctx); err == nil && hi != nil {
		metrics.HostUptimeSeconds = hi.Uptime
		metrics.OSVersion = strings.TrimSpace(strings.Join([]string{
			strings.TrimSpace(hi.Platform),
			strings.TrimSpace(hi.PlatformVersion),
		}, " "))
		metrics.OSVersion = strings.TrimSpace(metrics.OSVersion)
		metrics.KernelVersion = strings.TrimSpace(hi.KernelVersion)
	}
	if cpuPercents, err := cpu.PercentWithContext(ctx, 250*time.Millisecond, false); err == nil && len(cpuPercents) > 0 {
		metrics.HostCPUPercent = cpuPercents[0]
	}
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil && vm != nil {
		metrics.HostMemoryTotalMB = float64(vm.Total) / 1024.0 / 1024.0
		metrics.HostMemoryUsedMB = float64(vm.Used) / 1024.0 / 1024.0
	}
	if avg, err := load.AvgWithContext(ctx); err == nil && avg != nil {
		metrics.HostLoad1 = avg.Load1
		metrics.HostLoad5 = avg.Load5
		metrics.HostLoad15 = avg.Load15
	}
	if self, err := process.NewProcess(int32(os.Getpid())); err == nil {
		if memoryInfo, err := self.MemoryInfoWithContext(ctx); err == nil && memoryInfo != nil {
			metrics.AgentMemoryMB = float64(memoryInfo.RSS) / 1024.0 / 1024.0
		}
	}
	metrics.MonitorMetricsAvailable = true
	metrics.NodeIP, metrics.NodeMAC = collectPrimaryNodeNetworkIdentity(ctx)
	metrics.SecuritySignals = a.collectSecuritySignals(ctx)

	// GPU 驱动异常不应阻断整台节点的 CPU、内存和在线状态上报。
	// 保留空的进程映射继续采集；GPU 恢复后下一轮会自动带回明细。
	gpuMap := make(map[int32][]GPUUsage)
	if collected, err := a.getGPUUsageMap(ctx); err != nil {
		a.logger.Printf("GPU 进程指标采集失败，降级继续上报主机状态：%v", err)
	} else {
		gpuMap = collected
	}
	if devices, err := a.getGPUDeviceStatuses(ctx); err == nil {
		if len(devices) > 0 {
			devices = applyGPUHealth(devices, a.getGPUHealthCached(ctx))
		}
		metrics.GPUDevices = applyGPUProcessCounts(devices, gpuMap)
		if len(devices) > 0 {
			metrics.GPUModel = devices[0].Name
			metrics.GPUCount = len(devices)
		}
	}
	if metrics.GPUModel == "" || metrics.GPUCount == 0 {
		// 逐卡状态已经给出型号与数量时不再单独查询。
		if model, count, err := a.getGPUInventory(ctx); err == nil {
			if metrics.GPUModel == "" {
				metrics.GPUModel = model
			}
			if metrics.GPUCount == 0 {
				metrics.GPUCount = count
			}
		}
	}
	if du, err := disk.UsageWithContext(ctx, "/"); err == nil && du != nil {
		metrics.DiskTotalGB = float64(du.Total) / 1024.0 / 1024.0 / 1024.0
		metrics.DiskUsedGB = float64(du.Used) / 1024.0 / 1024.0 / 1024.0
	}
	if du, err := disk.UsageWithContext(ctx, "/home"); err == nil && du != nil {
		metrics.HomeTotalGB = float64(du.Total) / 1024.0 / 1024.0 / 1024.0
		metrics.HomeUsedGB = float64(du.Used) / 1024.0 / 1024.0 / 1024.0
	}
	if total, used := collectMountPrefixUsageGB(ctx, "/mnt"); total > 0 {
		metrics.MntTotalGB = total
		metrics.MntUsedGB = used
	}
	if ioStats, err := gonet.IOCountersWithContext(ctx, false); err == nil && len(ioStats) > 0 {
		metrics.NetRxBytes = ioStats[0].BytesRecv
		metrics.NetTxBytes = ioStats[0].BytesSent
	}
	metrics.Health = a.collectHealthCached(ctx)
	metrics.SSHUsers = a.getSSHUsers(ctx)
	metrics.SystemServicesCheckedAt, metrics.SystemServices = a.collectSystemServicesCached(ctx)
	localUsers := a.collectNodeLocalUsersCached(ctx)
	quotaInstalled, quotaMounts, userQuotas := a.collectDiskQuotaSnapshotCached(ctx, localUsers)
	metrics.DiskQuotaInstalled = quotaInstalled
	metrics.DiskQuotaMounts = quotaMounts
	metrics.UserDiskQuotas = userQuotas
	preferredQuotaMount := selectPreferredQuotaMount(quotaMounts)
	if preferredQuotaMount != "" && len(localUsers) > 0 && len(userQuotas) > 0 {
		quotaByUser := make(map[string]NodeUserDiskQuota, len(userQuotas))
		for _, q := range userQuotas {
			if strings.TrimSpace(q.Mountpoint) != preferredQuotaMount {
				continue
			}
			name := strings.TrimSpace(q.LocalUsername)
			if name == "" {
				continue
			}
			quotaByUser[name] = q
		}
		for i := range localUsers {
			name := strings.TrimSpace(localUsers[i].LocalUsername)
			if name == "" {
				continue
			}
			if q, ok := quotaByUser[name]; ok {
				localUsers[i].QuotaMountpoint = preferredQuotaMount
				vUsed := q.UsedMB
				vSoft := q.SoftMB
				vHard := q.HardMB
				localUsers[i].QuotaUsedMB = &vUsed
				localUsers[i].QuotaSoftMB = &vSoft
				localUsers[i].QuotaHardMB = &vHard
			}
		}
	}
	metrics.LocalUsers = localUsers

	// CPU 计费需要观察 CPU-only 进程，因此进行一次全量扫描；
	// 为控制开销，只上报「占用 CPU 超过阈值」或「使用 GPU」的进程。
	procs, err := process.Processes()
	if err != nil {
		return nil, fmt.Errorf("获取进程列表失败：%w", err)
	}

	now := time.Now()
	seen := make(map[int32]struct{}, len(procs))
	names := make(accountNames)
	for _, proc := range procs {
		pid := proc.Pid
		if pid <= 0 {
			continue
		}
		seen[pid] = struct{}{}

		// 系统账号（真实 UID < 1000 或 nobody）的进程不上报：守护进程不是平台用户，不应计费。
		uids, err := proc.UidsWithContext(ctx)
		if err != nil || len(uids) == 0 || isSystemAccountUID(int64(uids[0])) {
			continue
		}
		username := names.lookup(uids[0])
		if username == "" || username == "root" {
			continue
		}

		// 计算 CPU 百分比（自维护采样差分，避免依赖 gopsutil 的内部缓存行为）
		cpuPercent := a.computeCPUPercent(ctx, proc, now)
		gpuUsage := gpuMap[pid]

		if len(gpuUsage) == 0 && cpuPercent < a.cpuMinPercent {
			continue
		}

		memInfo, _ := proc.MemoryInfo()
		memoryMB := 0.0
		if memInfo != nil {
			memoryMB = float64(memInfo.RSS) / 1024 / 1024
		}
		cmdline, _ := proc.Cmdline()
		cmdline = sanitizeReportedCommand(cmdline)

		metrics.Users = append(metrics.Users, UserProcess{
			Username:   username,
			PID:        pid,
			CPUPercent: cpuPercent,
			MemoryMB:   memoryMB,
			GPUUsage:   gpuUsage,
			Command:    cmdline,
		})
	}

	// 清理不再存在的 pid，防止内存增长
	for pid := range a.lastCPUSample {
		if _, ok := seen[pid]; !ok {
			delete(a.lastCPUSample, pid)
		}
	}

	return metrics, nil
}

func cloneNodeLocalUsers(in []NodeLocalUser) []NodeLocalUser {
	if len(in) == 0 {
		return nil
	}
	out := make([]NodeLocalUser, len(in))
	copy(out, in)
	return out
}

func (a *NodeAgent) collectNodeLocalUsersCached(ctx context.Context) []NodeLocalUser {
	now := time.Now()

	a.cacheMu.Lock()
	cached := cloneNodeLocalUsers(a.localUsersCache)
	cachedAt := a.localUsersCachedAt
	refresh := a.localUsersRefreshInterval
	a.cacheMu.Unlock()

	if refresh <= 0 {
		refresh = 15 * time.Minute
	}
	if len(cached) > 0 && !cachedAt.IsZero() && now.Sub(cachedAt) < refresh {
		return cached
	}

	collectCtx := ctx
	var cancel context.CancelFunc
	if a.localUsersCollectTimeout > 0 {
		collectCtx, cancel = context.WithTimeout(ctx, a.localUsersCollectTimeout)
		defer cancel()
	}

	fresh := collectNodeLocalUsers(collectCtx)
	if len(fresh) == 0 && len(cached) > 0 {
		// 重采集失败时兜底返回上一次结果，避免控制面短时“清空”。
		return cached
	}

	a.cacheMu.Lock()
	a.localUsersCache = cloneNodeLocalUsers(fresh)
	a.localUsersCachedAt = now
	a.cacheMu.Unlock()
	return fresh
}

func collectPrimaryNodeNetworkIdentity(ctx context.Context) (string, string) {
	type candidate struct {
		ip    string
		mac   string
		score int
	}
	ifaces, err := gonet.InterfacesWithContext(ctx)
	if err != nil || len(ifaces) == 0 {
		return "", ""
	}
	best := candidate{}
	for _, it := range ifaces {
		flags := make(map[string]struct{}, len(it.Flags))
		for _, f := range it.Flags {
			flags[strings.ToLower(strings.TrimSpace(f))] = struct{}{}
		}
		if _, ok := flags["loopback"]; ok {
			continue
		}
		if _, ok := flags["up"]; !ok {
			continue
		}
		mac := strings.TrimSpace(it.HardwareAddr)
		if mac == "" {
			continue
		}
		for _, addr := range it.Addrs {
			raw := strings.TrimSpace(addr.Addr)
			if raw == "" {
				continue
			}
			ip := ""
			if strings.Contains(raw, "/") {
				if parsed, _, err := net.ParseCIDR(raw); err == nil && parsed != nil {
					ip = parsed.String()
				}
			} else if parsed := net.ParseIP(raw); parsed != nil {
				ip = parsed.String()
			}
			if ip == "" {
				continue
			}
			parsedIP := net.ParseIP(ip)
			if parsedIP == nil || parsedIP.IsLoopback() || parsedIP.To4() == nil || parsedIP.IsLinkLocalUnicast() {
				continue
			}
			score := 10
			if _, ok := flags["broadcast"]; ok {
				score += 2
			}
			name := strings.ToLower(strings.TrimSpace(it.Name))
			if strings.HasPrefix(name, "eth") || strings.HasPrefix(name, "en") || strings.HasPrefix(name, "bond") {
				score += 3
			}
			if score > best.score {
				best = candidate{ip: ip, mac: mac, score: score}
			}
		}
	}
	return best.ip, best.mac
}

func collectNodeLocalUsers(ctx context.Context) []NodeLocalUser {
	if ctx.Err() != nil {
		return nil
	}
	userRecords := loadHomeUserRecords()
	if len(userRecords) == 0 {
		return nil
	}
	users := make([]string, 0, len(userRecords))
	for _, rec := range userRecords {
		users = append(users, rec.Username)
	}
	priv := collectPrivilegeMap(users)
	logins := loadLastLogins(ctx)
	out := make([]NodeLocalUser, 0, len(userRecords))
	for _, rec := range userRecords {
		username := rec.Username
		homeDir := filepath.Join("/home", username)
		var createdAt *string
		var lastLoginAt *string
		homeUsedGB := 0.0
		if ctx.Err() == nil {
			if ts, ok := detectHomeCreatedAt(homeDir); ok {
				v := formatRFC3339InBeijing(ts)
				createdAt = &v
			}
			if ts, ok := logins.detect(ctx, username); ok {
				v := formatRFC3339InBeijing(ts)
				lastLoginAt = &v
			}
			duCtx, cancelDU := context.WithTimeout(ctx, 1200*time.Millisecond)
			homeUsedGB = detectHomeUsedGB(duCtx, homeDir)
			cancelDU()
		}
		out = append(out, NodeLocalUser{
			LocalUsername: username,
			UID:           rec.UID,
			PrimaryGID:    rec.PrimaryGID,
			HomeCreatedAt: createdAt,
			LastLoginAt:   lastLoginAt,
			HomeUsedGB:    homeUsedGB,
			HasSudo:       priv.hasSudo(username),
			HasDocker:     priv.hasDocker(username),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LocalUsername < out[j].LocalUsername
	})
	return out
}

type privilegeMap struct {
	sudoUsers   map[string]bool
	dockerUsers map[string]bool
}

func (p privilegeMap) hasSudo(username string) bool {
	return p.sudoUsers[strings.TrimSpace(username)]
}

func (p privilegeMap) hasDocker(username string) bool {
	return p.dockerUsers[strings.TrimSpace(username)]
}

func collectPrivilegeMap(users []string) privilegeMap {
	sudoUsers := map[string]bool{}
	dockerUsers := map[string]bool{}

	markGroupMembers := func(groupName string, target map[string]bool) {
		for _, u := range loadGroupMembers(groupName) {
			target[u] = true
		}
	}

	// Linux 常见 sudo 组名：sudo / wheel / admin（部分发行版）。
	markGroupMembers("sudo", sudoUsers)
	markGroupMembers("wheel", sudoUsers)
	markGroupMembers("admin", sudoUsers)
	markGroupMembers("docker", dockerUsers)

	// 若在 sudoers/sudoers.d 中明确授权，也视为有 sudo 权限。
	explicitSudo := loadExplicitSudoUsers(users)
	for u := range explicitSudo {
		sudoUsers[u] = true
	}

	return privilegeMap{
		sudoUsers:   sudoUsers,
		dockerUsers: dockerUsers,
	}
}

func loadGroupMembers(groupName string) []string {
	raw, err := os.ReadFile("/etc/group")
	if err != nil {
		return nil
	}
	groupName = strings.TrimSpace(groupName)
	if groupName == "" {
		return nil
	}
	out := make([]string, 0)
	seen := map[string]struct{}{}
	for _, ln := range strings.Split(string(raw), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		parts := strings.Split(ln, ":")
		if len(parts) < 4 {
			continue
		}
		if strings.TrimSpace(parts[0]) != groupName {
			continue
		}
		members := strings.Split(parts[3], ",")
		for _, m := range members {
			u := strings.TrimSpace(m)
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			out = append(out, u)
		}
	}
	return out
}

func loadExplicitSudoUsers(users []string) map[string]bool {
	out := map[string]bool{}
	candidates := []string{"/etc/sudoers"}
	if files, err := filepath.Glob("/etc/sudoers.d/*"); err == nil {
		candidates = append(candidates, files...)
	}
	for _, f := range candidates {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		text := string(raw)
		for _, u := range users {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			if sudoersHasUserRule(text, u) {
				out[u] = true
			}
		}
	}
	return out
}

func sudoersHasUserRule(content string, username string) bool {
	quotedUser := regexp.QuoteMeta(strings.TrimSpace(username))
	if quotedUser == "" {
		return false
	}
	re := regexp.MustCompile(`(?m)^[ \t]*` + quotedUser + `[ \t]+ALL\s*=`)
	return re.FindStringIndex(content) != nil
}

type homeUserRecord struct {
	Username   string
	UID        int
	PrimaryGID int
}

func loadHomeUserRecords() []homeUserRecord {
	raw, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return nil
	}
	out := make([]homeUserRecord, 0, 128)
	seen := map[string]struct{}{}
	for _, ln := range strings.Split(string(raw), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		parts := strings.Split(ln, ":")
		if len(parts) < 7 {
			continue
		}
		username := strings.TrimSpace(parts[0])
		uidText := strings.TrimSpace(parts[2])
		gidText := strings.TrimSpace(parts[3])
		homeDir := strings.TrimSpace(parts[5])
		shell := strings.TrimSpace(parts[6])
		if username == "" || homeDir == "" {
			continue
		}
		if !strings.HasPrefix(homeDir, "/home/") {
			continue
		}
		uid, err := strconv.Atoi(uidText)
		if err != nil || uid < 1000 {
			continue
		}
		gid, err := strconv.Atoi(gidText)
		if err != nil || gid < 0 {
			continue
		}
		if strings.Contains(shell, "nologin") || strings.Contains(shell, "false") {
			continue
		}
		if _, ok := seen[username]; ok {
			continue
		}
		seen[username] = struct{}{}
		out = append(out, homeUserRecord{
			Username:   username,
			UID:        uid,
			PrimaryGID: gid,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Username < out[j].Username
	})
	return out
}

func loadHomeUsers() []string {
	records := loadHomeUserRecords()
	if len(records) == 0 {
		return nil
	}
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.Username)
	}
	return out
}

func detectHomeCreatedAt(homeDir string) (time.Time, bool) {
	info, err := os.Stat(homeDir)
	if err != nil {
		return time.Time{}, false
	}
	// 使用 birth time（若支持）优先，否则回退 mtime。
	if epoch, ok := fileBirthEpoch(homeDir); ok {
		return time.Unix(epoch, 0), true
	}
	return info.ModTime(), true
}

// fileBirthEpoch 返回文件的创建时间（秒），口径与 `stat -c %W` 一致：不跟随符号链接，内核或文件系统不支持时 ok=false。
func fileBirthEpoch(path string) (int64, bool) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &st); err != nil {
		return 0, false
	}
	if st.Mask&unix.STATX_BTIME == 0 || st.Btime.Sec <= 0 {
		return 0, false
	}
	return st.Btime.Sec, true
}

func detectHomeUsedGB(ctx context.Context, homeDir string) float64 {
	if ctx.Err() != nil {
		return 0
	}
	out, err := exec.CommandContext(ctx, "du", "-s", "-B1", homeDir).Output()
	if err != nil {
		return 0
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return 0
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return 0
	}
	bytes, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || bytes < 0 {
		return 0
	}
	return bytes / 1024.0 / 1024.0 / 1024.0
}

// lastLogins 是 lastlog 给出的各账号最近登录时间；从未登录或无法解析的账号不在其中。
type lastLogins map[string]time.Time

// loadLastLogins 一次读出全部账号的 lastlog 记录，取代逐账号执行 lastlog -u。
func loadLastLogins(ctx context.Context) lastLogins {
	logins := make(lastLogins)
	for _, args := range [][]string{
		{"--time-format", "iso"}, // 优先使用 ISO 时间，规避本地化语言导致解析失败；多数版本不支持该参数。
		nil,                      // 老格式
	} {
		cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		out, err := exec.CommandContext(cmdCtx, "lastlog", args...).Output()
		cancel()
		if err != nil {
			continue
		}
		logins.merge(string(out))
	}
	return logins
}

// merge 解析 lastlog 输出（首行为表头，每行首列为账号名），已有记录的账号保留先得到的结果。
func (l lastLogins) merge(raw string) {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if _, ok := l[fields[0]]; ok {
			continue
		}
		if t, ok := parseLastLoginLine(line); ok {
			l[fields[0]] = t
		}
	}
}

// detect 返回账号最近一次登录时间；lastlog 没有记录时尝试从 wtmp 读取。
func (l lastLogins) detect(ctx context.Context, username string) (time.Time, bool) {
	if t, ok := l[username]; ok {
		return t, true
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "last", "-n", "1", "-F", username).Output()
	if err != nil {
		return time.Time{}, false
	}
	return parseLastCommandOutput(string(out))
}

func parseLastLoginLine(line string) (time.Time, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return time.Time{}, false
	}
	lower := strings.ToLower(line)
	if strings.Contains(lower, "never logged in") || strings.Contains(lower, "never") || strings.Contains(line, "从未") {
		return time.Time{}, false
	}
	for i := 0; i < len(line); i++ {
		candidate := strings.TrimSpace(line[i:])
		if t, ok := parseFlexibleTime(candidate); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func parseLastCommandOutput(raw string) (time.Time, bool) {
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "wtmp begins") || strings.Contains(lower, "still logged in") {
			continue
		}
		for i := 0; i < len(line); i++ {
			candidate := strings.TrimSpace(line[i:])
			if t, ok := parseFlexibleTime(candidate); ok {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

var flexibleTimePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [+-]\d{4})`),
	regexp.MustCompile(`(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`),
	regexp.MustCompile(`([A-Z][a-z]{2} [A-Z][a-z]{2}\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}\s+[A-Z]{3}\s+\d{4})`),
	regexp.MustCompile(`([A-Z][a-z]{2} [A-Z][a-z]{2}\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}\s+[+-]\d{4}\s+\d{4})`),
	regexp.MustCompile(`([A-Z][a-z]{2} [A-Z][a-z]{2}\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}\s+\d{4})`),
}

func parseFlexibleTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}

	// 先直接从文本中提取常见时间片段，避免整行含有额外字段导致解析失败。
	for _, re := range flexibleTimePatterns {
		if m := re.FindStringSubmatch(s); len(m) >= 2 {
			if t, ok := parseTimeLayouts(m[1]); ok {
				return t, true
			}
		}
	}
	return parseTimeLayouts(s)
}

func parseTimeLayouts(s string) (time.Time, bool) {
	type layoutDef struct {
		layout  string
		hasZone bool
	}
	layouts := []layoutDef{
		{layout: "2006-01-02 15:04:05 -0700", hasZone: true},
		{layout: "2006-01-02 15:04:05", hasZone: false},
		{layout: "Mon Jan 2 15:04:05 -0700 2006", hasZone: true},
		{layout: "Mon Jan 2 15:04:05 2006", hasZone: false},
		{layout: "Mon Jan 2 15:04:05 MST 2006", hasZone: true},
	}
	for _, it := range layouts {
		var (
			t   time.Time
			err error
		)
		if it.hasZone {
			t, err = time.Parse(it.layout, s)
		} else {
			// lastlog/last 常见输出不带时区，按节点本地时区解析，避免被误当 UTC 导致“未来时间”。
			t, err = time.ParseInLocation(it.layout, s, time.Local)
		}
		if err == nil {
			// 防御：若采样时钟/解析异常导致未来时间，直接判为无效，避免前端出现“明天登录”。
			if t.After(time.Now().Add(2 * time.Minute)) {
				return time.Time{}, false
			}
			return t, true
		}
	}
	return time.Time{}, false
}

func (a *NodeAgent) validateConfig() error {
	if a.nodeID == "" {
		return fmt.Errorf("NODE_ID 不能为空")
	}
	if a.controllerURL == "" {
		return fmt.Errorf("CONTROLLER_URL 不能为空")
	}
	if a.agentToken == "" {
		return fmt.Errorf("AGENT_TOKEN 不能为空")
	}
	return nil
}

func (a *NodeAgent) computeCPUPercent(ctx context.Context, proc *process.Process, now time.Time) float64 {
	t, err := proc.TimesWithContext(ctx)
	if err != nil {
		return 0
	}
	total := t.User + t.System

	last, ok := a.lastCPUSample[proc.Pid]
	a.lastCPUSample[proc.Pid] = cpuSample{total: total, ts: now}
	if !ok {
		return 0
	}

	elapsed := now.Sub(last.ts).Seconds()
	if elapsed <= 0 {
		return 0
	}
	delta := total - last.total
	if delta <= 0 {
		return 0
	}

	percent := (delta / elapsed) * 100.0
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		return 0
	}
	// 某些平台可能出现短时间抖动，做个上限保护（不严格依赖 numCPU）
	if percent < 0 {
		return 0
	}
	return percent
}

// collectMountPrefixUsageGB 统计某个挂载前缀（如 /mnt）下所有挂载点的总容量/已用容量。
// 这样当真实挂载点是 /mnt/data 时，不会误把 /mnt 目录当作根分区容量。
func collectMountPrefixUsageGB(ctx context.Context, prefix string) (float64, float64) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || prefix == "/" {
		return 0, 0
	}
	parts, err := disk.PartitionsWithContext(ctx, true)
	if err != nil {
		return 0, 0
	}
	totalGB := 0.0
	usedGB := 0.0
	seen := make(map[string]struct{})
	for _, p := range parts {
		mp := filepath.Clean(strings.TrimSpace(p.Mountpoint))
		if mp == "." || mp == "/" {
			continue
		}
		if mp != prefix && !strings.HasPrefix(mp, prefix+"/") {
			continue
		}
		// 规避重复挂载点重复累加。
		key := strings.TrimSpace(p.Device) + "|" + mp
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		du, err := disk.UsageWithContext(ctx, mp)
		if err != nil || du == nil || du.Total == 0 {
			continue
		}
		totalGB += float64(du.Total) / 1024.0 / 1024.0 / 1024.0
		usedGB += float64(du.Used) / 1024.0 / 1024.0 / 1024.0
	}
	return totalGB, usedGB
}
