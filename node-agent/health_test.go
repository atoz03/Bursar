package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func floatPtrEq(p *float64, want float64) bool {
	return p != nil && math.Abs(*p-want) < 1e-9
}

func TestParseChronyTracking(t *testing.T) {
	raw := `Reference ID    : C000020A (192.0.2.10)
Stratum         : 4
Ref time (UTC)  : Thu Dec 18 02:11:09 2026
System time     : 0.000312500 seconds slow of NTP time
Last offset     : -0.000020771 seconds
RMS offset      : 0.000041233 seconds
Frequency       : 12.345 ppm fast
Leap status     : Normal
`
	src, offset, synced := parseChronyTracking(raw)
	if src != "192.0.2.10" {
		t.Fatalf("source=%q", src)
	}
	if !floatPtrEq(offset, -0.3125) {
		t.Fatalf("offset=%v", offset)
	}
	if synced == nil || !*synced {
		t.Fatalf("synced=%v", synced)
	}

	_, fast, _ := parseChronyTracking("System time     : 1.5 seconds fast of NTP time\nLeap status     : Not synchronised\n")
	if !floatPtrEq(fast, 1500) {
		t.Fatalf("fast offset=%v", fast)
	}
	_, noRefOffset, unsynced := parseChronyTracking("Reference ID    : 00000000 ()\nStratum         : 0\nSystem time     : 0.000000017 seconds fast of NTP time\nLeap status     : Not synchronised\n")
	if unsynced == nil || *unsynced {
		t.Fatalf("expected not synchronised, got %v", unsynced)
	}
	if noRefOffset != nil {
		t.Fatalf("offset without a reference is meaningless and must be omitted, got %v", *noRefOffset)
	}
	if src, _, _ := parseChronyTracking("Reference ID    : 7F7F0101 ()\nSystem time     : 0.0 seconds fast of NTP time\nLeap status     : Normal\n"); src != "local" {
		t.Fatalf("local reference source=%q", src)
	}
	if src, off, syn := parseChronyTracking("506 Cannot talk to daemon\n"); src != "" || off != nil || syn != nil {
		t.Fatalf("garbage must parse to nothing: %q %v %v", src, off, syn)
	}
}

func TestParseTimedatectlAndTimesync(t *testing.T) {
	if v := parseYesNo("yes\n"); v == nil || !*v {
		t.Fatalf("yes=%v", v)
	}
	if v := parseYesNo("no"); v == nil || *v {
		t.Fatalf("no=%v", v)
	}
	if v := parseYesNo("maybe"); v != nil {
		t.Fatalf("unknown must be nil, got %v", *v)
	}
	status := "               Local time: Thu 2026-12-18 10:00:00 CST\n System clock synchronized: no\n              NTP service: active\n"
	if v := parseTimedatectlStatus(status); v == nil || *v {
		t.Fatalf("status synced=%v", v)
	}
	legacy := "NTP synchronized: yes\n"
	if v := parseTimedatectlStatus(legacy); v == nil || !*v {
		t.Fatalf("legacy synced=%v", v)
	}

	timesync := `       Server: 192.0.2.10 (192.0.2.10)
Poll interval: 34min 8s (min: 32s; max 34min 8s)
         Leap: normal
      Version: 4
      Stratum: 4
       Offset: -1.234ms
        Delay: 412us
`
	src, offset := parseTimesyncStatus(timesync)
	if src != "192.0.2.10" || !floatPtrEq(offset, -1.234) {
		t.Fatalf("timesync src=%q offset=%v", src, offset)
	}
	for text, want := range map[string]float64{"+412us": 0.412, "2.5s": 2500, "-750ns": -0.00075, "3": 3, "1min": 60000} {
		got, ok := parseDurationMS(text)
		if !ok || math.Abs(got-want) > 1e-9 {
			t.Fatalf("parseDurationMS(%q)=%v,%v want %v", text, got, ok, want)
		}
	}
	if _, ok := parseDurationMS("n/a"); ok {
		t.Fatal("n/a must not parse")
	}
}

func TestParseNtpqPeers(t *testing.T) {
	raw := `     remote           refid      st t when poll reach   delay   offset  jitter
==============================================================================
+192.0.2.20      192.0.2.10       5 u   12   64  377    0.211    0.031   0.012
*192.0.2.10      .LOCL.           4 u   33   64  377    0.123   -0.456   0.010
`
	src, offset, ok := parseNtpqPeers(raw)
	if !ok || src != "192.0.2.10" || !floatPtrEq(offset, -0.456) {
		t.Fatalf("ntpq src=%q offset=%v ok=%v", src, offset, ok)
	}
	if _, _, ok := parseNtpqPeers("     remote refid\n 198.51.100.7 .INIT. 16 u - 64 0 0 0 0\n"); ok {
		t.Fatal("no system peer must report not found")
	}
}

func TestParseNvidiaDriverVersion(t *testing.T) {
	for raw, want := range map[string]string{
		"NVRM version: NVIDIA UNIX x86_64 Kernel Module  535.129.03  Thu Oct 19 18:56:32 UTC 2023\nGCC version:  gcc version 11.4.0\n": "535.129.03",
		"NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  550.54.14  Release Build  (dvs-builder@U16)\n":                       "550.54.14",
		"garbage": "",
	} {
		if got := parseNvidiaDriverVersion(raw); got != want {
			t.Fatalf("parseNvidiaDriverVersion(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestProcStatStateAndDStateCount(t *testing.T) {
	if got := procStatState("42 (python (worker) x) D 1 42 42 0 -1"); got != 'D' {
		t.Fatalf("state=%q", got)
	}
	if got := procStatState("garbage"); got != 0 {
		t.Fatalf("state=%q", got)
	}
	root := t.TempDir()
	write := func(pid, content string) {
		dir := filepath.Join(root, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("1", "1 (systemd) S 0 1 1")
	write("200", "200 (nfs client) D 1 200 200")
	write("201", "201 (python) D 1 201 201")
	write("202", "202 (bash) R 1 202 202")
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := countDStateProcesses(root); got != 2 {
		t.Fatalf("D-state count=%d want 2", got)
	}
	if got := countDStateProcesses(filepath.Join(root, "missing")); got != 0 {
		t.Fatalf("missing proc root must count 0, got %d", got)
	}
}

func TestCountXidLines(t *testing.T) {
	raw := "[  12.3] NVRM: loading NVIDIA UNIX x86_64 Kernel Module\n" +
		"[ 812.1] NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, GPU has fallen off the bus.\n" +
		"[ 900.2] NVRM: Xid (PCI:0000:5e:00): 48, pid=999, An uncorrectable double bit error\n"
	if got := countXidLines(raw); got != 2 {
		t.Fatalf("xid lines=%d", got)
	}
}

func TestCountPendingReports(t *testing.T) {
	dir := t.TempDir()
	a := &NodeAgent{stateDir: dir}
	if got := a.countPendingReports(); got != 0 {
		t.Fatalf("missing pending file must count 0, got %d", got)
	}
	long := `{"report_id":"x","pad":"` + strings.Repeat("a", 200*1024) + `"}`
	content := "{\"report_id\":\"a\"}\n\n" + long + "\n{\"report_id\":\"c\"}"
	if err := os.WriteFile(filepath.Join(dir, pendingFileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.countPendingReports(); got != 3 {
		t.Fatalf("pending count=%d want 3 (blank lines skipped, long line counted once)", got)
	}
}

func TestParseMountTableAndSelectLocalMounts(t *testing.T) {
	raw := `/dev/nvme0n1p2 / ext4 rw,relatime 0 0
proc /proc proc rw 0 0
tmpfs /run tmpfs rw 0 0
/dev/nvme0n1p1 /boot/efi vfat rw 0 0
/dev/sda1 /home xfs rw 0 0
/dev/sdb1 /mnt/data\040disk ext4 rw 0 0
/dev/sdb1 /srv/bind-of-data ext4 rw 0 0
overlay /var/lib/docker/overlay2/abc/merged overlay rw 0 0
/dev/loop3 /snap/core20/1234 squashfs ro 0 0
/dev/sdc1 /var/lib/docker ext4 rw 0 0
192.0.2.10:/export/cluster /shared/cluster nfs4 rw,hard 0 0
tank/data /tank/data zfs rw 0 0
`
	entries := parseMountTable(raw)
	if len(entries) != 12 {
		t.Fatalf("entries=%d", len(entries))
	}
	if entries[5].Mountpoint != "/mnt/data disk" {
		t.Fatalf("octal escape not decoded: %q", entries[5].Mountpoint)
	}
	selected := selectLocalMounts(entries)
	got := make([]string, 0, len(selected))
	for _, e := range selected {
		got = append(got, e.Mountpoint)
	}
	want := []string{"/", "/home", "/mnt/data disk", "/tank/data"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("selected=%v want %v", got, want)
	}
}

func TestMountUsageFromStatfsMatchesDf(t *testing.T) {
	st := syscall.Statfs_t{
		Bsize:  4096,
		Blocks: 1000,
		Bfree:  300, // used = 700 blocks
		Bavail: 250, // 50 blocks reserved for root
		Files:  100,
		Ffree:  40,
	}
	usage, ok := mountUsageFromStatfs(mountEntry{Mountpoint: "/home", Device: "/dev/sda1", FSType: "xfs"}, st)
	if !ok {
		t.Fatal("expected usage")
	}
	// df: Use% = used / (used + avail) = 700 / 950
	if math.Abs(usage.UsedPct-73.68) > 0.01 {
		t.Fatalf("used_pct=%v", usage.UsedPct)
	}
	if usage.InodesUsedPct != 60 {
		t.Fatalf("inodes_used_pct=%v", usage.InodesUsedPct)
	}
	if usage.TotalGB <= usage.UsedGB || usage.AvailGB <= 0 {
		t.Fatalf("unexpected capacity: %+v", usage)
	}
	if _, ok := mountUsageFromStatfs(mountEntry{Mountpoint: "/empty"}, syscall.Statfs_t{}); ok {
		t.Fatal("zero-sized filesystem must be skipped")
	}
}

func TestCollectNFSTargetsMergesFstabAndAutomount(t *testing.T) {
	fstab := parseFstab(`# comment
UUID=abcd / ext4 defaults 0 1
192.0.2.10:/export/nodes/node-01 /shared/node nfs vers=4.1,rw,hard,_netdev,x-systemd.automount 0 0
192.0.2.10:/export/cluster /shared/cluster nfs vers=4.1,rw,hard,_netdev,x-systemd.automount 0 0
192.0.2.10:/archive /archive nfs noauto,ro 0 0
192.0.2.10:/gone /shared/gone nfs defaults 0 0
`)
	mounts := parseMountTable(`systemd-1 /shared/node autofs rw 0 0
systemd-1 /shared/cluster autofs rw 0 0
192.0.2.10:/export/cluster /shared/cluster nfs4 rw,hard 0 0
192.0.2.11:/scratch /scratch nfs rw 0 0
`)
	targets := collectNFSTargets(mounts, fstab)
	byMount := map[string]nfsTarget{}
	for _, tg := range targets {
		byMount[tg.Mountpoint] = tg
	}
	if _, ok := byMount["/archive"]; ok {
		t.Fatal("noauto fstab entries are not expected mounts")
	}
	if tg := byMount["/shared/cluster"]; !tg.Mounted || !tg.Automount || tg.Source != "192.0.2.10:/export/cluster" {
		t.Fatalf("cluster target: %+v", tg)
	}
	if tg := byMount["/shared/node"]; tg.Mounted || !tg.Automount {
		t.Fatalf("node target (automount, not yet mounted): %+v", tg)
	}
	if tg := byMount["/shared/gone"]; tg.Mounted || tg.Automount {
		t.Fatalf("gone target: %+v", tg)
	}
	if tg := byMount["/scratch"]; !tg.Mounted {
		t.Fatalf("mounted-only target: %+v", tg)
	}
}

func TestProbeNFSMountsWithFakeStatfs(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	var calls atomic.Int32
	a := &NodeAgent{}
	a.statfs.statfs = func(path string, st *syscall.Statfs_t) error {
		calls.Add(1)
		switch path {
		case "/shared/cluster":
			st.Type = nfsSuperMagic
			return nil
		case "/shared/node":
			<-block // 模拟 NFS 服务端失联：statfs 卡住
			return nil
		case "/shared/stale":
			return syscall.ESTALE
		}
		return errors.New("unexpected path " + path)
	}
	mounts := parseMountTable(`h:/c /shared/cluster nfs4 rw 0 0
h:/n /shared/node nfs4 rw 0 0
h:/s /shared/stale nfs4 rw 0 0
`)
	fstab := parseFstab("h:/x /shared/missing nfs defaults 0 0\n")

	start := time.Now()
	got := a.probeNFSMounts(mounts, fstab)
	if elapsed := time.Since(start); elapsed > healthProbeTimeout+time.Second {
		t.Fatalf("probe took %s; a hung mount must not block past the timeout", elapsed)
	}
	byMount := map[string]NFSMountHealth{}
	for _, m := range got {
		byMount[m.Mountpoint] = m
	}
	if m := byMount["/shared/cluster"]; !m.Reachable || !m.Mounted || m.LatencyMS == nil || m.Error != "" {
		t.Fatalf("cluster: %+v", m)
	}
	if m := byMount["/shared/node"]; m.Reachable || m.Error != "timeout" || m.LatencyMS != nil {
		t.Fatalf("hung mount: %+v", m)
	}
	if m := byMount["/shared/stale"]; m.Reachable || m.Error != "stale file handle" {
		t.Fatalf("stale: %+v", m)
	}
	if m := byMount["/shared/missing"]; m.Mounted || m.Reachable || m.Error != "not mounted" {
		t.Fatalf("missing: %+v", m)
	}

	// 上一次探测仍卡住时不再派生新的 goroutine，直接报告超时。
	before := calls.Load()
	again := a.probeNFSMounts(parseMountTable("h:/n /shared/node nfs4 rw 0 0\n"), nil)
	if len(again) != 1 || again[0].Error != "timeout" {
		t.Fatalf("second probe: %+v", again)
	}
	if calls.Load() != before {
		t.Fatalf("a still-blocked mount must not be probed again (calls %d -> %d)", before, calls.Load())
	}
}

func TestAutomountNotEstablishedIsNotReachable(t *testing.T) {
	item := nfsProbeResult(nfsTarget{Mountpoint: "/shared/node", Automount: true}, syscall.Statfs_t{Type: 0x0187}, time.Millisecond, nil)
	if item.Reachable || item.Mounted || item.Error != "not mounted" {
		t.Fatalf("autofs-only statfs: %+v", item)
	}
}

func TestCollectHealthCachedKeepsSnapshotButRefreshesPending(t *testing.T) {
	dir := t.TempDir()
	a := &NodeAgent{stateDir: dir, healthRefreshInterval: time.Hour}
	synced := true
	a.healthCache = &NodeHealthDiagnostics{Hostname: "cached-host", NTPSynced: &synced, PendingReportsCount: 99}
	a.healthCachedAt = time.Now()
	if err := os.WriteFile(filepath.Join(dir, pendingFileName), []byte("{}\n{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := a.collectHealthCached(context.Background())
	if got.Hostname != "cached-host" || got.PendingReportsCount != 2 {
		t.Fatalf("cached health: %+v", got)
	}
	// 返回的是副本：调用方修改不能污染缓存。
	*got.NTPSynced = false
	if !*a.healthCache.NTPSynced {
		t.Fatal("cache mutated through returned pointer")
	}
}

func TestHealthJSONOmitsEmptyFields(t *testing.T) {
	raw, err := json.Marshal(MetricsData{NodeID: "n1", Users: []UserProcess{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "health") {
		t.Fatalf("nil health must be omitted: %s", raw)
	}
	raw, err = json.Marshal(GPUDeviceStatus{Index: 0})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ecc_uncorrected", "pcie_link_gen", "pcie_link_width"} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("zero %s must be omitted: %s", key, raw)
		}
	}
}
