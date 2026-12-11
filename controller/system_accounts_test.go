package main

import "testing"

func TestIsSystemAccountName(t *testing.T) {
	for name, want := range map[string]bool{
		"root":                true,
		"gdm":                 true,
		"GDM":                 true,
		"messagebus":          true,
		"systemd-resolve":     true,
		"_apt":                true,
		"Debian-gdm":          true,
		"nvidia-persistenced": true,
		"alice":               false,
		"bob":                 false,
		"":                    false,
	} {
		if got := isSystemAccountName(name); got != want {
			t.Errorf("isSystemAccountName(%q)=%v，期望 %v", name, got, want)
		}
	}
}

func TestIsNodeSystemAccountRespectsReportedRegularAccounts(t *testing.T) {
	uid := func(v int) *int { return &v }
	regular := reportedRegularAccounts([]NodeLocalUser{
		{LocalUsername: "alice", UID: uid(20001)},
		{LocalUsername: "postgres", UID: uid(1005)}, // 与守护进程同名的真实用户
		{LocalUsername: "gdm", UID: uid(120)},       // 系统 UID 不算普通账号
		{LocalUsername: "root", UID: uid(1000)},
	})
	for name, want := range map[string]bool{
		"root":     true, // root 永远是系统账号
		"gdm":      true,
		"postgres": false, // 节点上报的普通账号以上报为准
		"alice":    false,
		"syslog":   true,
	} {
		if got := isNodeSystemAccount(name, regular); got != want {
			t.Errorf("isNodeSystemAccount(%q)=%v，期望 %v", name, got, want)
		}
	}
}
