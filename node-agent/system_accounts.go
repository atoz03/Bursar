package main

import (
	"os/user"
	"strconv"
	"strings"
)

// 系统账号（root、gdm、messagebus、systemd-oom 等守护进程）不是平台用户：
// 不上报它们的进程（因此不会被计费），也不对它们执行任何清理进程的动作。
const (
	minRegularAccountUID = 1000
	// nobody 的 UID（overflow uid）虽然不小于 1000，也是系统账号。
	nobodyAccountUID = 65534
)

func isSystemAccountUID(uid int64) bool {
	return (uid >= 0 && uid < minRegularAccountUID) || uid == nobodyAccountUID
}

// lookupAccountUID 返回本机账号的 UID；账号不存在或 UID 无法解析时 ok=false。测试中可替换。
var lookupAccountUID = func(username string) (int64, bool) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, false
	}
	uid, err := strconv.ParseInt(strings.TrimSpace(u.Uid), 10, 64)
	if err != nil {
		return 0, false
	}
	return uid, true
}

// isProtectedSystemAccount 判断清理进程类动作是否必须跳过该账号：root 与本机 UID 属于系统账号的账号。
// 账号在本机不存在时返回 false，由调用方按原逻辑处理（pkill 会对不存在的账号报错）。
func isProtectedSystemAccount(username string) bool {
	username = strings.TrimSpace(username)
	if username == "root" {
		return true
	}
	uid, ok := lookupAccountUID(username)
	return ok && isSystemAccountUID(uid)
}
