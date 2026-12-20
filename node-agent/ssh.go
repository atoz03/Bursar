package main

import (
	"context"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

// sessionCommandTimeout 限制单条会话查询命令的时长：某个命令卡住时由其余通道兜底，不耗尽整轮采集的时间。
const sessionCommandTimeout = 5 * time.Second

// sshdSessionTitle 匹配 sshd 会话进程标题里的用户名，典型格式：sshd: gpuuser@pts/2 / sshd: gpuuser [priv]
var sshdSessionTitle = regexp.MustCompile(`sshd:\s*([a-zA-Z0-9._-]+)(?:@|\s+\[)`)

func (a *NodeAgent) getSSHUsers(ctx context.Context) []string {
	seen := map[string]struct{}{}
	users := make([]string, 0)

	addUser := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		// 系统账号也记入 seen：同一账号往往有很多进程，每轮只查一次 passwd。
		seen[u] = struct{}{}
		if !isProtectedSystemAccount(u) {
			users = append(users, u)
		}
	}

	// 通道1：who（覆盖大多数标准 SSH 会话）
	for _, ln := range strings.Split(sessionCommandOutput(ctx, "who"), "\n") {
		if fields := strings.Fields(ln); len(fields) >= 2 {
			addUser(fields[0])
		}
	}

	// 通道2：w -h（某些系统 who 为空时，w 仍可拿到会话）
	for _, ln := range strings.Split(sessionCommandOutput(ctx, "w", "-h"), "\n") {
		if fields := strings.Fields(ln); len(fields) > 0 {
			addUser(fields[0])
		}
	}

	// 通道3：进程表兜底（避免 who/w 不更新导致漏报），一次 ps 同时用于 sshd 进程与终端会话的判断。
	for _, u := range sessionUsersFromPS(sessionCommandOutput(ctx, "ps", "-eo", "user:32=,tty=,args=")) {
		addUser(u)
	}

	// 通道4：users（某些发行版上 who/w 输出不完整时，这个命令更稳定）
	for _, u := range strings.Fields(sessionCommandOutput(ctx, "users")) {
		addUser(u)
	}

	sort.Strings(users)
	return users
}

// sessionCommandOutput 返回命令的标准输出；命令不存在、失败或超时返回空串。
func sessionCommandOutput(ctx context.Context, name string, args ...string) string {
	cmdCtx, cancel := context.WithTimeout(ctx, sessionCommandTimeout)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, name, args...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// sessionUsersFromPS 从 `ps -eo user=,tty=,args=` 的输出中找出有登录会话的账号，结果可能重复、可能含系统账号：
//   - sshd 进程的属主；root 往往是 sshd master/priv 进程，不取属主；
//   - sshd 进程标题里的用户名，补充属主为 root 的会话；
//   - 绑定了终端（pts/*、tty*）的进程的属主。不看命令名，避免用户切换 shell/program 后漏掉在线会话。
//
// ps 会把命令行里的换行等控制字符替换掉，因此 args 不会伪造出额外的行；前两列也不会出现 "sshd:"。
func sessionUsersFromPS(output string) []string {
	users := make([]string, 0)
	for _, ln := range strings.Split(output, "\n") {
		owner, rest := cutPSField(ln)
		if owner == "" {
			continue
		}
		tty, args := cutPSField(rest)
		if strings.Contains(args, "sshd:") {
			if owner != "root" {
				users = append(users, owner)
			}
			if m := sshdSessionTitle.FindStringSubmatch(args); len(m) >= 2 {
				users = append(users, m[1])
			}
		}
		if tty = strings.ToLower(tty); strings.HasPrefix(tty, "pts/") || strings.HasPrefix(tty, "tty") {
			users = append(users, owner)
		}
	}
	return users
}

// cutPSField 取出行首的一列，返回该列与其余部分。
func cutPSField(s string) (string, string) {
	s = strings.TrimLeft(s, " \t")
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}
