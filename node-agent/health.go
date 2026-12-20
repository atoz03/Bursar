package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 全集群巡检的轻量诊断：时间同步、NFS 可达性、D 状态进程、待补报队列、内核/驱动版本、
// NVIDIA Xid 计数与本地磁盘挂载容量。每项都有 2 秒超时、失败即留空，整组结果缓存
// healthRefreshInterval（默认 60 秒）；待补报条数每轮实时读取。

const (
	defaultHealthRefreshInterval = 60 * time.Second
	healthProbeTimeout           = 2 * time.Second
	maxHealthLocalMounts         = 32
	maxHealthNFSMounts           = 8
	nfsSuperMagic                = 0x6969
	bytesPerGiB                  = 1024.0 * 1024.0 * 1024.0
)

var (
	errStatfsTimeout = errors.New("timeout")
	errStatfsStuck   = errors.New("previous probe still blocked")
)

// statfsInflight 记录仍未返回的 statfs（NFS 失联时会卡在不可中断睡眠里）。
// 同一路径上一次探测还没返回时不再派生新的 goroutine，避免每轮泄漏一个。
type statfsGuard struct {
	mu       sync.Mutex
	inflight map[string]time.Time
	statfs   func(path string, st *syscall.Statfs_t) error
}

func (g *statfsGuard) probe(path string, timeout time.Duration) (syscall.Statfs_t, time.Duration, error) {
	g.mu.Lock()
	if g.inflight == nil {
		g.inflight = make(map[string]time.Time)
	}
	if started, busy := g.inflight[path]; busy {
		g.mu.Unlock()
		return syscall.Statfs_t{}, time.Since(started), errStatfsStuck
	}
	statfs := g.statfs
	if statfs == nil {
		statfs = syscall.Statfs
	}
	start := time.Now()
	g.inflight[path] = start
	g.mu.Unlock()

	type result struct {
		st      syscall.Statfs_t
		err     error
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		var st syscall.Statfs_t
		err := statfs(path, &st)
		elapsed := time.Since(start)
		g.mu.Lock()
		delete(g.inflight, path)
		g.mu.Unlock()
		done <- result{st: st, err: err, elapsed: elapsed}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.st, r.elapsed, r.err
	case <-timer.C:
		return syscall.Statfs_t{}, time.Since(start), errStatfsTimeout
	}
}

func (h *NodeHealthDiagnostics) clone() *NodeHealthDiagnostics {
	if h == nil {
		return nil
	}
	out := *h
	if h.NTPSynced != nil {
		v := *h.NTPSynced
		out.NTPSynced = &v
	}
	if h.ClockOffsetMS != nil {
		v := *h.ClockOffsetMS
		out.ClockOffsetMS = &v
	}
	if h.XidCount != nil {
		v := *h.XidCount
		out.XidCount = &v
	}
	if h.NFSMounts != nil {
		out.NFSMounts = make([]NFSMountHealth, len(h.NFSMounts))
		for i, m := range h.NFSMounts {
			if m.LatencyMS != nil {
				v := *m.LatencyMS
				m.LatencyMS = &v
			}
			out.NFSMounts[i] = m
		}
	}
	if h.Mounts != nil {
		out.Mounts = append([]NodeMountUsage(nil), h.Mounts...)
	}
	return &out
}

// collectHealthCached 返回缓存的诊断快照（过期则重新采集），待补报条数每轮实时读取。
func (a *NodeAgent) collectHealthCached(ctx context.Context) *NodeHealthDiagnostics {
	now := time.Now()
	a.cacheMu.Lock()
	cached := a.healthCache.clone()
	cachedAt := a.healthCachedAt
	ttl := a.healthRefreshInterval
	a.cacheMu.Unlock()
	if ttl <= 0 {
		ttl = defaultHealthRefreshInterval
	}

	out := cached
	if out == nil || cachedAt.IsZero() || now.Sub(cachedAt) >= ttl {
		out = a.collectHealth(ctx)
		a.cacheMu.Lock()
		a.healthCache = out.clone()
		a.healthCachedAt = now
		a.cacheMu.Unlock()
	}
	out.PendingReportsCount = a.countPendingReports()
	return out
}

func (a *NodeAgent) collectHealth(ctx context.Context) *NodeHealthDiagnostics {
	h := &NodeHealthDiagnostics{CollectedAt: formatRFC3339InBeijing(nowInBeijing())}
	if hn, err := os.Hostname(); err == nil {
		h.Hostname = strings.TrimSpace(hn)
	}
	h.KernelVersion = readTrimmedFile("/proc/sys/kernel/osrelease")
	if raw, err := os.ReadFile("/proc/driver/nvidia/version"); err == nil {
		h.NvidiaDriverVersion = parseNvidiaDriverVersion(string(raw))
	}

	ntp := probeTimeSync(ctx)
	h.NTPSynced, h.NTPSource, h.ClockOffsetMS = ntp.Synced, ntp.Source, ntp.OffsetMS

	h.DStateProcesses = countDStateProcesses("/proc")
	h.XidCount = countKernelXidEvents(ctx)

	mounts := readMountTable("/proc/self/mounts")
	var fstab []mountEntry
	if raw, err := os.ReadFile("/etc/fstab"); err == nil {
		fstab = parseFstab(string(raw))
	}
	var wg sync.WaitGroup
	wg.Go(func() { h.Mounts = a.collectLocalMountUsage(mounts) })
	wg.Go(func() { h.NFSMounts = a.probeNFSMounts(mounts, fstab) })
	wg.Wait()
	return h
}

func readTrimmedFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

var nvidiaDriverVersionRe = regexp.MustCompile(`Kernel Module(?:\s+for\s+\S+)?\s+([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)

// parseNvidiaDriverVersion 解析 /proc/driver/nvidia/version 的内核模块版本（不调用 nvidia-smi）。
func parseNvidiaDriverVersion(raw string) string {
	if m := nvidiaDriverVersionRe.FindStringSubmatch(raw); len(m) == 2 {
		return m[1]
	}
	return ""
}

// ---------- 待补报队列 ----------

func (a *NodeAgent) countPendingReports() int {
	if strings.TrimSpace(a.stateDir) == "" {
		return 0
	}
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	n, err := countNonEmptyLines(a.pendingPath())
	if err != nil {
		return 0
	}
	return n
}

func countNonEmptyLines(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64*1024)
	count := 0
	for {
		line, err := reader.ReadSlice('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			count++
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// 超长行：跳过剩余部分，只计一次。
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = reader.ReadSlice('\n')
			}
		}
		if err != nil {
			break
		}
	}
	return count, nil
}

// ---------- D 状态进程 ----------

// countDStateProcesses 统计 /proc/<pid>/stat 中处于不可中断睡眠（D）的进程数。
func countDStateProcesses(procRoot string) int {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0
	}
	count := 0
	for _, e := range entries {
		name := e.Name()
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procRoot, name, "stat"))
		if err != nil {
			continue
		}
		if procStatState(string(raw)) == 'D' {
			count++
		}
	}
	return count
}

// procStatState 返回 stat 行中的进程状态字符；comm 可能含空格和括号，因此从最后一个 ')' 之后解析。
func procStatState(stat string) byte {
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 {
		return 0
	}
	rest := strings.TrimLeft(stat[idx+1:], " ")
	if rest == "" {
		return 0
	}
	return rest[0]
}

// ---------- NVIDIA Xid ----------

// countKernelXidEvents 统计内核环形缓冲区里的 NVRM Xid 行数（自开机或缓冲区回卷以来）；
// 读不到 dmesg（权限或超时）时返回 nil。
func countKernelXidEvents(ctx context.Context) *int {
	out, err := runProbe(ctx, "dmesg")
	if err != nil {
		return nil
	}
	n := countXidLines(out)
	return &n
}

func countXidLines(raw string) int {
	return strings.Count(raw, "NVRM: Xid")
}

// ---------- 时间同步 ----------

type timeSyncProbe struct {
	Synced   *bool
	Source   string
	OffsetMS *float64
}

// probeTimeSync：同步状态以 timedatectl（内核时钟同步标志）为准；时间源与偏差依次尝试
// chrony、systemd-timesyncd、ntpd，节点上沿用的是哪个守护进程就读哪个。
func probeTimeSync(ctx context.Context) timeSyncProbe {
	ctx, cancel := context.WithTimeout(ctx, 2*healthProbeTimeout)
	defer cancel()
	var out timeSyncProbe
	if raw, err := runProbe(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "--value"); err == nil {
		out.Synced = parseYesNo(raw)
	}
	if out.Synced == nil {
		if raw, err := runProbe(ctx, "timedatectl", "status"); err == nil {
			out.Synced = parseTimedatectlStatus(raw)
		}
	}
	if raw, err := runProbe(ctx, "chronyc", "-n", "tracking"); err == nil {
		src, offset, synced := parseChronyTracking(raw)
		if src != "" || offset != nil {
			out.Source, out.OffsetMS = src, offset
			if out.Synced == nil {
				out.Synced = synced
			}
			return out
		}
	}
	if raw, err := runProbe(ctx, "timedatectl", "timesync-status"); err == nil {
		src, offset := parseTimesyncStatus(raw)
		if src != "" || offset != nil {
			out.Source, out.OffsetMS = src, offset
			return out
		}
	}
	if raw, err := runProbe(ctx, "ntpq", "-pn"); err == nil {
		if src, offset, ok := parseNtpqPeers(raw); ok {
			out.Source, out.OffsetMS = src, offset
			if out.Synced == nil {
				v := true
				out.Synced = &v
			}
		}
	}
	return out
}

func runProbe(ctx context.Context, name string, args ...string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 500 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func parseYesNo(raw string) *bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yes", "true", "1":
		v := true
		return &v
	case "no", "false", "0":
		v := false
		return &v
	}
	return nil
}

// parseTimedatectlStatus 兼容旧版 systemd（无 timedatectl show）："System clock synchronized: yes"
// 或 "NTP synchronized: yes"。
func parseTimedatectlStatus(raw string) *bool {
	for _, line := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "system clock synchronized", "ntp synchronized":
			return parseYesNo(value)
		}
	}
	return nil
}

func keyValueLines(raw string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if _, seen := out[key]; !seen {
			out[key] = strings.TrimSpace(value)
		}
	}
	return out
}

var parenthesizedRe = regexp.MustCompile(`\(([^()]*)\)`)

// parseChronyTracking 解析 chronyc -n tracking：Reference ID 括号内为时间源；System time 为当前时钟
// 相对 NTP 时间的偏差（fast 为正、slow 为负）；Leap status 为 Not synchronised 表示未同步。
func parseChronyTracking(raw string) (string, *float64, *bool) {
	kv := keyValueLines(raw)
	source := ""
	noReference := false
	if ref, ok := kv["reference id"]; ok {
		refID := ""
		if fields := strings.Fields(ref); len(fields) > 0 {
			refID = strings.ToUpper(fields[0])
		}
		if m := parenthesizedRe.FindStringSubmatch(ref); len(m) == 2 {
			source = strings.TrimSpace(m[1])
		}
		switch refID {
		case "00000000":
			// 没有任何参考源：System time 不是相对真实时间的偏差，不上报。
			noReference = true
		case "7F7F0101":
			if source == "" {
				source = "local"
			}
		}
	}
	var offset *float64
	if sys, ok := kv["system time"]; ok && !noReference {
		fields := strings.Fields(sys)
		if len(fields) >= 3 {
			if secs, err := strconv.ParseFloat(fields[0], 64); err == nil {
				ms := secs * 1000
				if strings.EqualFold(fields[2], "slow") {
					ms = -ms
				}
				offset = &ms
			}
		}
	}
	var synced *bool
	if leap, ok := kv["leap status"]; ok {
		v := !noReference && !strings.Contains(strings.ToLower(leap), "not synchronised") && !strings.Contains(strings.ToLower(leap), "not synchronized")
		synced = &v
	}
	return source, offset, synced
}

// parseTimesyncStatus 解析 timedatectl timesync-status：Server 行的第一个字段为时间源，Offset 带单位。
func parseTimesyncStatus(raw string) (string, *float64) {
	kv := keyValueLines(raw)
	source := ""
	if server, ok := kv["server"]; ok {
		if fields := strings.Fields(server); len(fields) > 0 {
			source = fields[0]
		}
	}
	var offset *float64
	if text, ok := kv["offset"]; ok {
		if ms, ok := parseDurationMS(text); ok {
			offset = &ms
		}
	}
	return source, offset
}

var durationValueRe = regexp.MustCompile(`^([+-]?[0-9]*\.?[0-9]+)\s*(ns|us|µs|ms|s|min)?$`)

func parseDurationMS(text string) (float64, bool) {
	m := durationValueRe.FindStringSubmatch(strings.TrimSpace(text))
	if len(m) != 3 {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	switch m[2] {
	case "ns":
		return v / 1e6, true
	case "us", "µs":
		return v / 1e3, true
	case "ms", "":
		return v, true
	case "s":
		return v * 1e3, true
	case "min":
		return v * 60e3, true
	}
	return 0, false
}

// parseNtpqPeers 解析 ntpq -pn：以 '*' 开头的是当前系统同步源，第 9 列为偏差（毫秒）。
func parseNtpqPeers(raw string) (string, *float64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "*") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "*"))
		if len(fields) < 9 {
			continue
		}
		var offset *float64
		if v, err := strconv.ParseFloat(fields[8], 64); err == nil {
			offset = &v
		}
		return fields[0], offset, true
	}
	return "", nil, false
}

// ---------- 挂载表 ----------

type mountEntry struct {
	Device     string
	Mountpoint string
	FSType     string
	Options    string
}

func readMountTable(path string) []mountEntry {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseMountTable(string(raw))
}

// parseMountTable 解析 /proc/self/mounts；挂载点中的空格等字符以 \040 形式转义。
func parseMountTable(raw string) []mountEntry {
	out := make([]mountEntry, 0, 32)
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		out = append(out, mountEntry{
			Device:     unescapeMountField(fields[0]),
			Mountpoint: unescapeMountField(fields[1]),
			FSType:     fields[2],
			Options:    fields[3],
		})
	}
	return out
}

func parseFstab(raw string) []mountEntry {
	out := make([]mountEntry, 0, 8)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		entry := mountEntry{
			Device:     unescapeMountField(fields[0]),
			Mountpoint: unescapeMountField(fields[1]),
			FSType:     fields[2],
		}
		if len(fields) >= 4 {
			entry.Options = fields[3]
		}
		out = append(out, entry)
	}
	return out
}

func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hasMountOption(options string, name string) bool {
	for _, opt := range strings.Split(options, ",") {
		if strings.TrimSpace(opt) == name {
			return true
		}
	}
	return false
}

// ---------- 本地磁盘容量 ----------

var localFilesystemTypes = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "bcachefs": true, "nilfs2": true,
}

var excludedMountPrefixes = []string{
	"/boot", "/snap", "/proc", "/sys", "/dev", "/run",
	"/var/lib/docker", "/var/lib/containers", "/var/lib/kubelet", "/var/snap",
}

func mountUnderPrefix(mountpoint string, prefix string) bool {
	return mountpoint == prefix || strings.HasPrefix(mountpoint, prefix+"/")
}

// selectLocalMounts 选出本地真实文件系统（/、/home、/mnt/* 等），跳过伪文件系统、snap、tmpfs、
// overlay 与网络文件系统；同一设备的多个挂载点（bind mount、btrfs 子卷）只保留最短的那个。
func selectLocalMounts(entries []mountEntry) []mountEntry {
	candidates := make([]mountEntry, 0, len(entries))
	for _, e := range entries {
		mp := filepath.Clean(strings.TrimSpace(e.Mountpoint))
		if !strings.HasPrefix(mp, "/") || !localFilesystemTypes[strings.ToLower(e.FSType)] {
			continue
		}
		excluded := false
		for _, prefix := range excludedMountPrefixes {
			if mountUnderPrefix(mp, prefix) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}
		e.Mountpoint = mp
		candidates = append(candidates, e)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if len(candidates[i].Mountpoint) != len(candidates[j].Mountpoint) {
			return len(candidates[i].Mountpoint) < len(candidates[j].Mountpoint)
		}
		return candidates[i].Mountpoint < candidates[j].Mountpoint
	})
	seenDevice := make(map[string]bool, len(candidates))
	seenMount := make(map[string]bool, len(candidates))
	out := make([]mountEntry, 0, len(candidates))
	for _, e := range candidates {
		if seenMount[e.Mountpoint] {
			continue
		}
		device := strings.TrimSpace(e.Device)
		if device != "" && seenDevice[device] {
			continue
		}
		seenMount[e.Mountpoint] = true
		if device != "" {
			seenDevice[device] = true
		}
		out = append(out, e)
		if len(out) >= maxHealthLocalMounts {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mountpoint < out[j].Mountpoint })
	return out
}

// mountUsageFromStatfs 与 df 口径一致：used = total - free，used_pct = used / (used + avail)。
func mountUsageFromStatfs(e mountEntry, st syscall.Statfs_t) (NodeMountUsage, bool) {
	bsize := float64(st.Bsize)
	if st.Frsize > 0 {
		bsize = float64(st.Frsize)
	}
	total := float64(st.Blocks) * bsize
	if total <= 0 {
		return NodeMountUsage{}, false
	}
	free := float64(st.Bfree) * bsize
	avail := float64(st.Bavail) * bsize
	used := total - free
	if used < 0 {
		used = 0
	}
	usage := NodeMountUsage{
		Mountpoint: e.Mountpoint,
		Device:     e.Device,
		FSType:     e.FSType,
		TotalGB:    roundTo(total/bytesPerGiB, 3),
		UsedGB:     roundTo(used/bytesPerGiB, 3),
		AvailGB:    roundTo(avail/bytesPerGiB, 3),
	}
	if used+avail > 0 {
		usage.UsedPct = roundTo(used/(used+avail)*100, 2)
	}
	if st.Files > 0 && st.Files >= st.Ffree {
		usage.InodesUsedPct = roundTo(float64(st.Files-st.Ffree)/float64(st.Files)*100, 2)
	}
	return usage, true
}

func roundTo(v float64, digits int) float64 {
	p := 1.0
	for range digits {
		p *= 10
	}
	if v >= 0 {
		return float64(int64(v*p+0.5)) / p
	}
	return -float64(int64(-v*p+0.5)) / p
}

func (a *NodeAgent) collectLocalMountUsage(entries []mountEntry) []NodeMountUsage {
	selected := selectLocalMounts(entries)
	if len(selected) == 0 {
		return nil
	}
	results := make([]*NodeMountUsage, len(selected))
	var wg sync.WaitGroup
	for i, e := range selected {
		wg.Go(func() {
			st, _, err := a.statfs.probe(e.Mountpoint, healthProbeTimeout)
			if err != nil {
				return
			}
			if usage, ok := mountUsageFromStatfs(e, st); ok {
				results[i] = &usage
			}
		})
	}
	wg.Wait()
	out := make([]NodeMountUsage, 0, len(results))
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// ---------- NFS ----------

func isNFSType(fstype string) bool {
	fstype = strings.ToLower(strings.TrimSpace(fstype))
	return fstype == "nfs" || fstype == "nfs4"
}

type nfsTarget struct {
	Mountpoint string
	Source     string
	Mounted    bool // /proc/self/mounts 中已有 nfs/nfs4 条目
	Automount  bool // 挂载点上是 systemd automount（autofs），访问时才真正挂载
}

// collectNFSTargets 合并实际挂载与 /etc/fstab 中声明的 NFS（noauto 除外），按挂载点去重。
func collectNFSTargets(mounts []mountEntry, fstab []mountEntry) []nfsTarget {
	byMount := make(map[string]*nfsTarget)
	order := make([]string, 0, 8)
	get := func(mp string) *nfsTarget {
		if t, ok := byMount[mp]; ok {
			return t
		}
		t := &nfsTarget{Mountpoint: mp}
		byMount[mp] = t
		order = append(order, mp)
		return t
	}
	for _, e := range fstab {
		if !isNFSType(e.FSType) || hasMountOption(e.Options, "noauto") {
			continue
		}
		mp := filepath.Clean(strings.TrimSpace(e.Mountpoint))
		if !strings.HasPrefix(mp, "/") {
			continue
		}
		t := get(mp)
		if t.Source == "" {
			t.Source = strings.TrimSpace(e.Device)
		}
	}
	autofs := make(map[string]bool)
	for _, e := range mounts {
		mp := filepath.Clean(strings.TrimSpace(e.Mountpoint))
		if strings.EqualFold(e.FSType, "autofs") {
			autofs[mp] = true
			continue
		}
		if !isNFSType(e.FSType) {
			continue
		}
		t := get(mp)
		t.Mounted = true
		t.Source = strings.TrimSpace(e.Device)
	}
	sort.Strings(order)
	out := make([]nfsTarget, 0, len(order))
	for _, mp := range order {
		t := byMount[mp]
		t.Automount = autofs[mp]
		out = append(out, *t)
		if len(out) >= maxHealthNFSMounts {
			break
		}
	}
	return out
}

func nfsProbeResult(t nfsTarget, st syscall.Statfs_t, elapsed time.Duration, err error) NFSMountHealth {
	item := NFSMountHealth{Mountpoint: t.Mountpoint, Source: t.Source, Mounted: t.Mounted}
	switch {
	case err == nil:
		// automount 挂载点上 statfs 会触发挂载；返回的仍不是 NFS 说明挂载没有建立。
		if int64(st.Type) != nfsSuperMagic && !t.Mounted {
			item.Error = "not mounted"
			return item
		}
		item.Mounted = true
		item.Reachable = true
		ms := roundTo(float64(elapsed.Microseconds())/1000.0, 2)
		item.LatencyMS = &ms
	case errors.Is(err, errStatfsTimeout), errors.Is(err, errStatfsStuck):
		item.Error = "timeout"
	default:
		ms := roundTo(float64(elapsed.Microseconds())/1000.0, 2)
		item.LatencyMS = &ms
		item.Error = shortProbeError(err)
	}
	return item
}

func shortProbeError(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ESTALE:
			return "stale file handle"
		case syscall.EIO:
			return "i/o error"
		case syscall.ENOENT:
			return "no such directory"
		case syscall.EACCES, syscall.EPERM:
			return "permission denied"
		}
		return errno.Error()
	}
	text := strings.TrimSpace(err.Error())
	if len(text) > 80 {
		text = text[:80]
	}
	return text
}

func (a *NodeAgent) probeNFSMounts(mounts []mountEntry, fstab []mountEntry) []NFSMountHealth {
	targets := collectNFSTargets(mounts, fstab)
	if len(targets) == 0 {
		return nil
	}
	out := make([]NFSMountHealth, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		if !t.Mounted && !t.Automount {
			out[i] = NFSMountHealth{Mountpoint: t.Mountpoint, Source: t.Source, Error: "not mounted"}
			continue
		}
		wg.Go(func() {
			st, elapsed, err := a.statfs.probe(t.Mountpoint, healthProbeTimeout)
			out[i] = nfsProbeResult(t, st, elapsed, err)
		})
	}
	wg.Wait()
	return out
}
