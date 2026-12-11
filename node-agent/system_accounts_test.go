package main

import (
	"context"
	"testing"
	"time"
)

func stubAccountUIDs(t *testing.T, uids map[string]int64) {
	t.Helper()
	prev := lookupAccountUID
	lookupAccountUID = func(username string) (int64, bool) {
		uid, ok := uids[username]
		return uid, ok
	}
	t.Cleanup(func() { lookupAccountUID = prev })
}

func TestIsSystemAccountUID(t *testing.T) {
	cases := map[int64]bool{
		0:     true,  // root
		120:   true,  // gdm
		999:   true,  // 最后一个系统 UID
		1000:  false, // 第一个普通账号
		20001: false,
		65534: true, // nobody
		-1:    false,
	}
	for uid, want := range cases {
		if got := isSystemAccountUID(uid); got != want {
			t.Errorf("isSystemAccountUID(%d)=%v，期望 %v", uid, got, want)
		}
	}
}

func TestIsProtectedSystemAccount(t *testing.T) {
	stubAccountUIDs(t, map[string]int64{
		"gdm":         120,
		"messagebus":  102,
		"systemd-oom": 996,
		"nobody":      65534,
		"alice":       20001,
	})
	for name, want := range map[string]bool{
		"root":        true, // 不依赖账号查询
		"gdm":         true,
		"messagebus":  true,
		"systemd-oom": true,
		"nobody":      true,
		"alice":       false,
		"ghost":       false, // 本机不存在的账号按原逻辑处理
	} {
		if got := isProtectedSystemAccount(name); got != want {
			t.Errorf("isProtectedSystemAccount(%q)=%v，期望 %v", name, got, want)
		}
	}
}

// 欠费越线下发的 kill_all_processes 与按 PID 清理都不能落到系统账号上。
// 用本机不存在的账号名，即使保护失效也只会让 pkill 报错，不会误杀测试机上的进程。
func TestKillActionsSkipSystemAccounts(t *testing.T) {
	const fakeDaemon = "gpuops-test-daemon"
	stubAccountUIDs(t, map[string]int64{fakeDaemon: 120})
	a := &NodeAgent{}
	if err := a.killAllProcessesByUser(context.Background(), fakeDaemon, "test"); err != nil {
		t.Fatalf("系统账号的 kill_all_processes 应直接跳过，实际 err=%v", err)
	}
	start := time.Now()
	if err := a.killProcesses(context.Background(), fakeDaemon, []int32{1}, "test"); err != nil {
		t.Fatalf("系统账号的 kill_process 应直接跳过，实际 err=%v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("系统账号的 kill_process 进入了 SIGTERM 等待流程（耗时 %s）", elapsed)
	}
	killed, kept, err := a.killUserProcessesExceptSSH(context.Background(), fakeDaemon, []int32{1}, "test")
	if err != nil || killed != 0 || kept != 0 {
		t.Fatalf("系统账号的内存超限清理应直接跳过：killed=%d kept=%d err=%v", killed, kept, err)
	}
}
