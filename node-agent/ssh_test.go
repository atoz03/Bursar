package main

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func uniqueSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func TestSessionUsersFromPS(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []string
	}{
		{"root 的 sshd 主进程", "root     ?        sshd: /usr/sbin/sshd -D [listener] 0 of 10-100 startups", nil},
		{"root 的 priv 进程取标题里的用户", "root     ?        sshd: gpuuser [priv]", []string{"gpuuser"}},
		{"用户自己的会话进程", "gpuuser  ?        sshd: gpuuser@pts/2", []string{"gpuuser"}},
		{"无终端会话（scp、端口转发）", "gpuuser  ?        sshd: gpuuser@notty", []string{"gpuuser"}},
		{"OpenSSH 9.8+ 的 sshd-session", "root     ?        sshd-session: alice [priv]", nil},
		{"属主与标题不同都保留", "alice    ?        sshd: bob@pts/3", []string{"alice", "bob"}},
		{"带点、横线、下划线的用户名", "root     ?        sshd: li.ming-01_x [priv]", []string{"li.ming-01_x"}},
		{"伪终端上的任意进程", "carol    pts/12   python train.py --name sshd", []string{"carol"}},
		{"本地终端", "dave     tty1     -bash", []string{"dave"}},
		{"图形会话的大写 TTY", "dave     TTY2     Xorg", []string{"dave"}},
		{"没有终端的普通进程", "erin     ?        python train.py", nil},
		{"命令行里提到 sshd: 也算（保持原行为）", "erin     ?        grep sshd: /var/log/auth.log", []string{"erin"}},
		{"只有用户与终端两列", "frank    pts/0", []string{"frank"}},
		{"没有 passwd 记录时显示 UID", "20017    pts/1    bash", []string{"20017"}},
		{"超长用户名被 ps 截断（保持原行为）", "zhangsa+ pts/4    bash", []string{"zhangsa+"}},
		{"行首空白", "  gina   pts/5    vim", []string{"gina"}},
		{"内核线程", "root     ?        [kthreadd]", nil},
		{"空行", "   ", nil},
	}
	for _, tc := range cases {
		if got := uniqueSorted(sessionUsersFromPS(tc.line)); !reflect.DeepEqual(got, uniqueSorted(tc.want)) {
			t.Errorf("%s：%q → %v，期望 %v", tc.name, tc.line, got, tc.want)
		}
	}
}

type psRow struct{ user, tty, args string }

// legacySessionUsers 是合并前三次 ps 调用的判断逻辑，逐字保留作为对照：
// `ps -eo user=,args=`、`ps -eo args=`、`ps -eo user=,tty=`。
func legacySessionUsers(rows []psRow) []string {
	var users []string
	add := func(u string) { users = append(users, strings.TrimSpace(u)) }
	for _, r := range rows {
		ln := strings.TrimSpace(fmt.Sprintf("%-8s %s", r.user, r.args))
		if ln == "" || !strings.Contains(ln, "sshd:") {
			continue
		}
		fields := strings.Fields(ln)
		if len(fields) >= 2 {
			owner := strings.TrimSpace(fields[0])
			if owner != "" && owner != "root" {
				add(owner)
				continue
			}
		}
	}
	re := regexp.MustCompile(`sshd:\s*([a-zA-Z0-9._-]+)(?:@|\s+\[)`)
	for _, r := range rows {
		ln := strings.TrimSpace(r.args)
		if ln == "" || !strings.Contains(ln, "sshd:") {
			continue
		}
		m := re.FindStringSubmatch(ln)
		if len(m) >= 2 {
			add(m[1])
		}
	}
	for _, r := range rows {
		ln := strings.TrimSpace(fmt.Sprintf("%-8s %s", r.user, r.tty))
		if ln == "" {
			continue
		}
		fields := strings.Fields(ln)
		if len(fields) < 2 {
			continue
		}
		user := strings.TrimSpace(fields[0])
		tty := strings.TrimSpace(fields[1])
		if user == "" || tty == "" || tty == "?" {
			continue
		}
		ttyLower := strings.ToLower(tty)
		if strings.HasPrefix(ttyLower, "pts/") || strings.HasPrefix(ttyLower, "tty") {
			add(user)
		}
	}
	return users
}

// 随机进程表上，合并后的一次 ps 与原来三次 ps 的结果一致。
func TestSessionUsersFromPSMatchesThreeCalls(t *testing.T) {
	rng := rand.New(rand.NewSource(20261220))
	users := []string{"root", "alice", "bob", "li.ming-01", "zhangsa+", "20017", "gdm", "systemd+", "sshd"}
	ttys := []string{"?", "pts/0", "pts/12", "pts/123456", "tty1", "ttyS0", "TTY2", "console", "-"}
	args := []string{
		"sshd: /usr/sbin/sshd -D [listener] 0 of 10-100 startups", "sshd: alice [priv]", "sshd: bob@pts/2", "sshd: bob@pts/2,pts/3", "sshd: li.ming-01@notty",
		"sshd:alice@pts/1", "sshd: unknown", "sshd: [accepted]", "sshd-session: carol@pts/4", "/usr/sbin/sshd -D", "-bash", "bash", "", "[kworker/0:1]", "[python] <defunct>",
		"python train.py sshd: mallory@pts/9 extra", "grep sshd: log", "vim  a   b", "tmux: server", "sshd: alice  [priv]", "sh -c echo sshd: x@y; echo sshd: z@w",
	}
	for round := 0; round < 3000; round++ {
		rows := make([]psRow, rng.Intn(12))
		var out strings.Builder
		for i := range rows {
			rows[i] = psRow{users[rng.Intn(len(users))], ttys[rng.Intn(len(ttys))], args[rng.Intn(len(args))]}
			fmt.Fprintf(&out, "%-8s %-8s %s\n", rows[i].user, rows[i].tty, rows[i].args)
		}
		got, want := uniqueSorted(sessionUsersFromPS(out.String())), uniqueSorted(legacySessionUsers(rows))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("第 %d 轮结果不一致\n%s合并后 %v\n原逻辑 %v", round, out.String(), got, want)
		}
	}
}

// fakeCommands 在临时目录里放置同名脚本并只用它作 PATH；每次调用把命令行追加到日志，返回读取日志的函数。
func fakeCommands(t *testing.T, scripts map[string]string) func() []string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	for name, body := range scripts {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> '" + logPath + "'\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return func() []string {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			return nil
		}
		calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
		for i := range calls {
			calls[i] = strings.TrimSpace(calls[i])
		}
		return calls
	}
}

func TestGetSSHUsersMergesChannelsWithOnePS(t *testing.T) {
	stubAccountUIDs(t, map[string]int64{"gdm": 120, "alice": 20001, "bob": 20002, "carol": 20003, "dave": 20004, "erin": 20005})
	lookups := map[string]int{}
	inner := lookupAccountUID
	lookupAccountUID = func(username string) (int64, bool) {
		lookups[username]++
		return inner(username)
	}
	calls := fakeCommands(t, map[string]string{
		"who":   "echo 'alice    pts/0        2026-12-20 09:00 (198.51.100.20)'\necho incomplete",
		"w":     "echo 'bob      pts/1    198.51.100.21    09:00    1.00s  0.10s  0.01s w'",
		"users": "echo 'alice carol'",
		"ps": `echo 'root     ?        sshd: /usr/sbin/sshd -D [listener] 0 of 10-100 startups'
echo 'root     ?        sshd: dave [priv]'
echo 'gdm      tty1     /usr/lib/gdm3/gdm-wayland-session'
echo 'gdm      tty1     /usr/bin/gnome-shell'
echo 'erin     pts/3    python train.py'
echo 'erin     pts/3    python train.py'
echo 'root     pts/4    -bash'`,
	})
	a := &NodeAgent{}
	got := a.getSSHUsers(context.Background())
	if want := []string{"alice", "bob", "carol", "dave", "erin"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("users=%v want %v", got, want)
	}
	want := []string{"who", "w -h", "ps -eo user:32=,tty=,args=", "users"}
	if c := calls(); !reflect.DeepEqual(c, want) {
		t.Fatalf("执行的命令 %q，期望 %q", c, want)
	}
	for name, n := range lookups {
		if n != 1 {
			t.Errorf("账号 %s 查询了 %d 次 passwd", name, n)
		}
	}
}

// 某个命令失败或不存在时，其余通道照常工作。
func TestGetSSHUsersToleratesFailingCommands(t *testing.T) {
	stubAccountUIDs(t, map[string]int64{"alice": 20001, "bob": 20002})
	fakeCommands(t, map[string]string{
		"who":   "echo 'alice pts/0 2026-12-20 09:00'",
		"w":     "exit 1",
		"users": "echo bob",
	})
	a := &NodeAgent{}
	if got := a.getSSHUsers(context.Background()); !reflect.DeepEqual(got, []string{"alice", "bob"}) {
		t.Fatalf("users=%v", got)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := a.getSSHUsers(cancelled); got == nil || len(got) != 0 {
		t.Fatalf("取消后应返回空列表：%v", got)
	}
}
