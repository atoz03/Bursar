package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func withLocalZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("缺少时区数据：%v", err)
	}
	prev := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = prev })
	return loc
}

const lastlogSample = `Username         Port     From             Latest
root                                       **Never logged in**
alice            pts/3    198.51.100.20    Thu Oct 30 23:57:10 -0700 2025
zhangsanfeng-longname pts/0    198.51.100.21    Sat Dec 19 21:34:02 -0800 2026
bob                                        **从未登录过**
carol            pts/1                     Tue Jun  2 23:48:16 2026
`

func TestLastLoginsMerge(t *testing.T) {
	loc := withLocalZone(t, "Asia/Shanghai")
	logins := make(lastLogins)
	logins.merge(lastlogSample)
	want := map[string]time.Time{
		"alice":                 time.Date(2025, 10, 30, 23, 57, 10, 0, time.FixedZone("", -7*3600)),
		"zhangsanfeng-longname": time.Date(2026, 12, 19, 21, 34, 2, 0, time.FixedZone("", -8*3600)),
		"carol":                 time.Date(2026, 6, 2, 23, 48, 16, 0, loc), // 不带时区时按节点本地时区
	}
	if len(logins) > len(want) {
		t.Fatalf("从未登录的账号不应有记录：%v", logins)
	}
	for name, at := range want {
		got, ok := logins[name]
		if at.After(time.Now()) {
			if ok {
				t.Errorf("%s：未来时间应判为无效", name)
			}
			continue
		}
		if !ok || !got.Equal(at) {
			t.Errorf("%s：%v（%v），期望 %v", name, got, ok, at)
		}
	}
	// 先得到的结果优先（ISO 输出先于老格式）。
	logins.merge("Username Port From Latest\nalice pts/0 host 2025-01-02 03:04:05 +0800\n")
	if !logins["alice"].Equal(want["alice"]) {
		t.Errorf("已有记录被覆盖：%v", logins["alice"])
	}
	for _, raw := range []string{"", "\n", "Username Port From Latest", "Username Port From Latest\n\n"} {
		empty := make(lastLogins)
		empty.merge(raw)
		if len(empty) != 0 {
			t.Errorf("merge(%q)=%v", raw, empty)
		}
	}
}

// 全部账号只执行两次 lastlog；只有 lastlog 没有记录的账号才再查 wtmp。
func TestLastLoginsRunOncePerRefresh(t *testing.T) {
	withLocalZone(t, "Asia/Shanghai")
	calls := fakeCommands(t, map[string]string{
		"lastlog": `[ "$1" = "--time-format" ] && { echo "lastlog: unrecognized option '--time-format'" >&2; exit 1; }
echo 'Username         Port     From             Latest'
echo 'alice            pts/3    198.51.100.20    Thu Oct 30 23:57:10 +0800 2025'
echo 'bob                                        **Never logged in**'
echo 'dave                                       **Never logged in**'`,
		"last": `[ "$4" = bob ] && echo 'bob      pts/1        198.51.100.21    Mon Nov  3 10:20:30 2025 - Mon Nov  3 11:00:00 2025  (00:39)'
echo
echo 'wtmp begins Mon Sep  1 00:00:01 2025'`,
	})
	ctx := context.Background()
	logins := loadLastLogins(ctx)
	got := map[string]string{}
	for _, name := range []string{"alice", "bob", "dave"} {
		if ts, ok := logins.detect(ctx, name); ok {
			got[name] = ts.Format("2006-01-02 15:04:05")
		}
	}
	if want := map[string]string{"alice": "2025-10-30 23:57:10", "bob": "2025-11-03 10:20:30"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("logins=%v want %v", got, want)
	}
	want := []string{"lastlog --time-format iso", "lastlog", "last -n 1 -F bob", "last -n 1 -F dave"}
	if c := calls(); !reflect.DeepEqual(c, want) {
		t.Fatalf("执行的命令 %q，期望 %q", c, want)
	}
}

func TestLastLoginsWithoutLastlog(t *testing.T) {
	withLocalZone(t, "Asia/Shanghai")
	fakeCommands(t, map[string]string{
		"last": `echo 'bob      pts/1        198.51.100.21    Mon Nov  3 10:20:30 2025 - Mon Nov  3 11:00:00 2025  (00:39)'`,
	})
	logins := loadLastLogins(context.Background())
	if ts, ok := logins.detect(context.Background(), "bob"); !ok || ts.Format("2006-01-02 15:04:05") != "2025-11-03 10:20:30" {
		t.Fatalf("没有 lastlog 的系统应回退到 last：%v %v", ts, ok)
	}
}

// 创建时间与 `stat -c %W` 一致，包括符号链接（取链接本身）与不存在的路径。
func TestHomeCreatedAtMatchesStat(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "alice")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(home, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, link} {
		raw, err := exec.Command("stat", "-c", "%W", path).Output()
		if err != nil {
			t.Skipf("没有 stat 命令：%v", err)
		}
		statEpoch, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		epoch, ok := fileBirthEpoch(path)
		if ok && statEpoch > 0 && epoch != statEpoch {
			t.Errorf("%s：birth=%d，stat=%d", path, epoch, statEpoch)
		}
		got, found := detectHomeCreatedAt(path)
		want := mtime
		if ok {
			want = time.Unix(epoch, 0)
		}
		if !found || !got.Equal(want) {
			t.Errorf("%s：%v（%v），期望 %v", path, got, found, want)
		}
	}
	if _, ok := detectHomeCreatedAt(filepath.Join(dir, "missing")); ok {
		t.Error("不存在的目录不应有创建时间")
	}
}

func TestAccountNamesLookupOncePerUID(t *testing.T) {
	prev := lookupAccountName
	t.Cleanup(func() { lookupAccountName = prev })
	calls := map[int32]int{}
	lookupAccountName = func(uid int32) string {
		calls[uid]++
		if uid == 20001 {
			return "alice"
		}
		return ""
	}
	names := make(accountNames)
	for range 500 {
		if names.lookup(20001) != "alice" || names.lookup(20099) != "" {
			t.Fatal("账号名不正确")
		}
	}
	if !reflect.DeepEqual(calls, map[int32]int{20001: 1, 20099: 1}) {
		t.Fatalf("每个 UID 应只查询一次：%v", calls)
	}
	lookupAccountName = prev
	if me, err := user.Current(); err == nil {
		uid, _ := strconv.Atoi(me.Uid)
		if got := make(accountNames).lookup(int32(uid)); got != me.Username {
			t.Errorf("当前账号：%q want %q", got, me.Username)
		}
	}
}

func TestCPUModelIsReadOnce(t *testing.T) {
	a := &NodeAgent{}
	first := a.cpuModel(context.Background())
	if a.cpuModelCache != first {
		t.Fatalf("未缓存：%q %q", a.cpuModelCache, first)
	}
	a.cpuModelCache = "cached model"
	if got := a.cpuModel(context.Background()); got != "cached model" {
		t.Fatalf("应使用缓存：%q", got)
	}
}

func TestTrackedUserMemorySnapshotFindsOwnProcess(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	snaps, err := collectTrackedUserMemorySnapshots(context.Background(), map[string]float64{me.Username: 1})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, pid := range snaps[me.Username].pids {
		found = found || int(pid) == os.Getpid()
	}
	if !found || snaps[me.Username].totalMB <= 0 || len(snaps) != 1 {
		t.Fatalf("未统计到当前进程：%+v", snaps)
	}
}

func gpuTestAgent(t *testing.T) *NodeAgent {
	return &NodeAgent{
		nodeID: "test", logger: log.New(io.Discard, "", 0), cpuMinPercent: 1000, lastCPUSample: map[int32]cpuSample{}, stateDir: t.TempDir(),
		gpuBusMapCacheTTL: time.Minute, gpuInventoryCacheTTL: time.Minute, gpuCommandTimeout: 4 * time.Second, healthRefreshInterval: time.Hour,
	}
}

const fakeNvidiaSMI = `case "$1" in
  --query-compute-apps=*) [ -n "$APPS" ] && echo "$APPS" ;;
  --query-gpu=index,pci.bus_id) echo '0, 00000000:3B:00.0'; echo '1, 00000000:86:00.0' ;;
  --query-gpu=name) echo 'NVIDIA A100'; echo 'NVIDIA A100' ;;
  --query-gpu=index,uuid,*) [ -n "$DEVICES_FAIL" ] && exit 9
    echo '0, GPU-a, NVIDIA A100, 00000000:3B:00.0, 10, 100, 40960, 40, 60, 250'
    echo '1, GPU-b, NVIDIA A100, 00000000:86:00.0, 0, 0, 40960, 35, 50, 250' ;;
  --query-gpu=index,ecc*) echo '0, 0, 4, 4, 16, 16'; echo '1, 0, 4, 4, 16, 16' ;;
esac
exit 0`

func smiQueries(calls []string) []string {
	var out []string
	for _, c := range calls {
		if rest, ok := strings.CutPrefix(c, "nvidia-smi --query-"); ok {
			out = append(out, strings.Fields(rest)[0])
		}
	}
	return out
}

const (
	smiApps    = "compute-apps=pid,gpu_name,gpu_bus_id,used_memory"
	smiBusMap  = "gpu=index,pci.bus_id"
	smiName    = "gpu=name"
	smiDevices = "gpu=index,uuid,name,pci.bus_id,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw,power.limit"
)

func TestGPUUsageMapSkipsBusMapWithoutProcesses(t *testing.T) {
	calls := fakeCommands(t, map[string]string{"nvidia-smi": fakeNvidiaSMI})
	a := gpuTestAgent(t)
	usage, err := a.getGPUUsageMap(context.Background())
	if err != nil || len(usage) != 0 {
		t.Fatalf("usage=%v err=%v", usage, err)
	}
	if got := smiQueries(calls()); !reflect.DeepEqual(got, []string{smiApps}) {
		t.Fatalf("没有 GPU 进程时只应查询一次：%v", got)
	}
	t.Setenv("APPS", "4321, NVIDIA A100, 00000000:86:00.0, 2048")
	usage, err = a.getGPUUsageMap(context.Background())
	want := map[int32][]GPUUsage{4321: {{GPUID: 1, GPUModel: "NVIDIA A100", GPUBusID: "00000000:86:00.0", MemoryMB: 2048}}}
	if err != nil || !reflect.DeepEqual(usage, want) {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
	if got := smiQueries(calls()); !reflect.DeepEqual(got, []string{smiApps, smiApps, smiBusMap}) {
		t.Fatalf("queries=%v", got)
	}
}

// 逐卡状态可用时不再单独查询型号与数量；不可用时仍回退到清单查询，上报字段不变。
func TestCollectMetricsGPUInventoryFallback(t *testing.T) {
	for _, devicesFail := range []bool{false, true} {
		t.Run("devicesFail="+strconv.FormatBool(devicesFail), func(t *testing.T) {
			calls := fakeCommands(t, map[string]string{"nvidia-smi": fakeNvidiaSMI})
			if devicesFail {
				t.Setenv("DEVICES_FAIL", "1")
			}
			a := gpuTestAgent(t)
			metrics, err := a.CollectMetrics(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if metrics.GPUModel != "NVIDIA A100" || metrics.GPUCount != 2 {
				t.Fatalf("型号=%q 数量=%d", metrics.GPUModel, metrics.GPUCount)
			}
			asked := map[string]int{}
			for _, q := range smiQueries(calls()) {
				asked[q]++
			}
			wantName, wantDevices := 0, 2
			if devicesFail {
				wantName, wantDevices = 1, 0
			}
			if asked[smiName] != wantName || asked[smiDevices] != 1 || len(metrics.GPUDevices) != wantDevices {
				t.Fatalf("查询次数 %v，设备数 %d", asked, len(metrics.GPUDevices))
			}
			if metrics.CPUModel != a.cpuModelCache || metrics.HostUptimeSeconds == 0 || metrics.SSHUsers == nil {
				t.Fatalf("其他字段缺失：%q %d %v", metrics.CPUModel, metrics.HostUptimeSeconds, metrics.SSHUsers)
			}
		})
	}
}

func TestRunCommandLinesMissingBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := runCommandLines(context.Background(), "nvidia-smi"); !errors.Is(err, errNoNvidiaSMI) {
		t.Fatalf("err=%v", err)
	}
}
