package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// testShell 是一种登录 shell 加载登录脚本的方式。
type testShell struct {
	name   string
	args   []string                 // 不读任何用户或系统配置
	source func(path string) string // 加载脚本的命令
}

func dotSource(path string) string { return ". " + path }

// testShells 返回本机装有的 shell；zsh 使用写进 zprofile 的那一行。
func testShells(t *testing.T) []testShell {
	t.Helper()
	out := make([]testShell, 0)
	for _, sh := range []testShell{
		{"sh", nil, dotSource},
		{"bash", []string{"--noprofile", "--norc"}, dotSource},
		{"dash", nil, dotSource},
		{"zsh", []string{"-f"}, func(path string) string { return strings.Join(sshNoticeZshLines(path), "\n") }},
	} {
		if _, err := exec.LookPath(sh.name); err == nil {
			out = append(out, sh)
		}
	}
	if len(out) == 0 {
		t.Skip("没有可用的 shell")
	}
	return out
}

// testShellEnv 是干净的登录环境，再加上 extra；值为空表示不设置该变量。
func testShellEnv(extra ...string) []string {
	env := map[string]string{"PATH": os.Getenv("PATH"), "HOME": "/nonexistent", "TERM": "xterm-256color"}
	for i := 0; i+1 < len(extra); i += 2 {
		env[extra[i]] = extra[i+1]
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// runInTerminal 在伪终端里运行命令，返回屏幕上收到的内容（换行统一为 \n）。环境没有伪终端时跳过。
func runInTerminal(t *testing.T, env []string, name string, args ...string) string {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("无法打开伪终端：%v", err)
	}
	defer master.Close()
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("无法解锁伪终端：%v", err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Skipf("无法取得伪终端编号：%v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("无法打开伪终端：%v", err)
	}
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	err = cmd.Start()
	_ = slave.Close()
	if err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	var out bytes.Buffer
	_, _ = io.Copy(&out, master) // 对端全部关闭后得到 EIO
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%s %q：%v\n%s", name, args, err, out.String())
	}
	return strings.ReplaceAll(out.String(), "\r\n", "\n")
}

// installTestHook 安装登录脚本，并为当前账号写好横幅；返回脚本路径。
func installTestHook(t *testing.T) (*testNoticeSync, string) {
	t.Helper()
	account := testRegularAccount(t)
	n := newTestNoticeSync(t)
	n.accounts[account] = true
	n.controller.set(`W/"1"`, testUserWith(account, "只给我看"), testUserWith("bob", "bob 的私信"))
	n.step(t.Context())
	n.expectFiles("安装", sortedNames("bob", account)...)
	return n, account
}

func sortedNames(accounts ...string) []string {
	out := make([]string, 0)
	for _, a := range accounts {
		out = append(out, a+".ansi", a+".plain")
	}
	if accounts[0] > accounts[1] {
		out = append(out[2:], out[:2]...)
	}
	return out
}

func TestSSHNoticeScriptSyntax(t *testing.T) {
	n := newTestNoticeSync(t)
	if err := n.installHooks(); err != nil {
		t.Fatal(err)
	}
	for _, sh := range testShells(t) {
		if out, err := exec.Command(sh.name, "-n", n.cfg.profileScript).CombinedOutput(); err != nil || len(out) != 0 {
			t.Errorf("%s -n：%v %s", sh.name, err, out)
		}
	}
	// 默认路径下的完整脚本里没有遗留的占位符。
	if script := string(sshNoticeProfileScript(defaultSSHNoticeDir)); strings.Contains(script, "%!") || strings.Contains(script, "%[1]s") || strings.Count(script, "/run/gpuops-ssh-notices/$name.") != 2 {
		t.Fatalf("脚本：\n%s", script)
	}
}

func TestSSHNoticeScriptSilentWithoutTerminal(t *testing.T) {
	n, _ := installTestHook(t)
	for _, sh := range testShells(t) {
		for name, args := range map[string][]string{
			"直接执行":      {n.cfg.profileScript},
			"非交互加载":     {"-c", sh.source(n.cfg.profileScript) + "\necho after=$?"},
			"交互但输出不是终端": {"-i", "-c", sh.source(n.cfg.profileScript) + "\necho after=$?"},
		} {
			if name == "直接执行" && sh.name == "zsh" {
				continue // zsh 只经 emulate sh 加载
			}
			cmd := exec.Command(sh.name, append(append([]string{}, sh.args...), args...)...)
			cmd.Env = testShellEnv()
			var out bytes.Buffer
			cmd.Stdout = &out // 不看 stderr：没有终端的交互 shell 会提示无法控制作业
			if err := cmd.Run(); err != nil {
				t.Errorf("%s %s：%v", sh.name, name, err)
			}
			want := "after=0\n"
			if name == "直接执行" {
				want = ""
			}
			if out.String() != want {
				t.Errorf("%s %s：输出 %q，期望 %q", sh.name, name, out.String(), want)
			}
		}
	}

	// 非交互 shell 即使有终端（ssh -t 执行命令）也不显示。
	if got := runInTerminal(t, testShellEnv(), "sh", "-c", ". "+n.cfg.profileScript+"\necho after=$?"); got != "after=0\n" {
		t.Errorf("有终端的非交互 shell：%q", got)
	}
}

func TestSSHNoticeScriptInTerminal(t *testing.T) {
	n, account := installTestHook(t)
	ansi, plain := n.read(account+".ansi"), n.read(account+".plain")
	if !strings.Contains(plain, "只给我看") {
		t.Fatalf("横幅：%s", plain)
	}
	// 登录用户对横幅目录只有 x 权限（0711）：脚本只能按文件名打开，不能依赖列目录。
	if err := os.Chmod(n.cfg.dir, 0o111); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(n.cfg.dir, sshNoticeDirMode) }()
	for _, sh := range testShells(t) {
		run := func(command string, env ...string) string {
			t.Helper()
			return runInTerminal(t, testShellEnv(env...), sh.name, append(append([]string{}, sh.args...), "-i", "-c", command)...)
		}
		load := sh.source(n.cfg.profileScript) + "\necho after=$?"
		for name, tc := range map[string]struct {
			env  []string
			want string
		}{
			"彩色终端":        {nil, ansi},
			"NO_COLOR":    {[]string{"NO_COLOR", "1"}, plain},
			"TERM=dumb":   {[]string{"TERM", "dumb"}, plain},
			"没有 TERM":     {[]string{"TERM", ""}, plain},
			"已经显示过":       {[]string{"_GPUOPS_SSH_NOTICE_SHOWN", "1"}, ""},
			"USER 被改成了别人": {[]string{"USER", "bob", "LOGNAME", "bob"}, ansi},
		} {
			if got := run(load, tc.env...); got != tc.want+"after=0\n" {
				t.Errorf("%s %s：\n%q\n期望：\n%q", sh.name, name, got, tc.want+"after=0\n")
			}
		}

		// 同一会话里只显示一次，子 shell 也不再显示；不留下变量，也不改动已有的同名变量。
		nested := sh.name + " " + strings.Join(append(append([]string{}, sh.args...), "-i", "-c"), " ") + ` "` + strings.ReplaceAll(sh.source(n.cfg.profileScript), `"`, `\"`) + `"`
		got := run("name=keep\n" + sh.source(n.cfg.profileScript) + "\n" + load + "\n" + nested + "\necho name=$name file=$file shown=$_GPUOPS_SSH_NOTICE_SHOWN")
		if want := ansi + "after=0\nname=keep file= shown=1\n"; got != want {
			t.Errorf("%s 重复加载：\n%q\n期望：\n%q", sh.name, got, want)
		}

		// 用户开启 set -eu 也不受影响。
		if got := run("set -eu\n" + load); got != ansi+"after=0\n" {
			t.Errorf("%s set -eu：%q", sh.name, got)
		}
	}
}

func TestSSHNoticeScriptShowsBannerAndNotices(t *testing.T) {
	account := testRegularAccount(t)
	n := newTestNoticeSync(t)
	n.accounts[account] = true
	banner := testBanner()
	banner.SkipUsers = []string{}
	n.controller.setWithBanner(`W/"1"`, banner, testUserWith(account, "只给我看"))
	n.step(t.Context())
	want := []string{"_banner.ansi", "_banner.plain", "_banner.skip", account + ".ansi", account + ".plain"}
	slices.Sort(want)
	n.expectFiles("安装", want...)

	bannerANSI, bannerPlain := n.read("_banner.ansi"), n.read("_banner.plain")
	mergedANSI, mergedPlain := n.read(account+".ansi"), n.read(account+".plain")
	if !strings.Contains(bannerPlain, "Bursar") || !strings.Contains(bannerPlain, "双旦连享") {
		t.Fatalf("集群横幅：\n%s", bannerPlain)
	}
	if strings.Contains(bannerPlain, "只给我看") {
		t.Fatalf("_banner.plain 不应包含个人未读消息：\n%s", bannerPlain)
	}
	// 横幅启用且不在跳过名单时，个人文件已合并为单个框：顶部为横幅，分隔线后是个人未读消息。
	for _, want := range []string{"Bursar | 集群使用规范与提醒", "不提供远程桌面", "[节假日特惠] 双旦连享", "只给我看", "GPU-OPS | 你有 1 条未读消息"} {
		if !strings.Contains(mergedPlain, want) {
			t.Fatalf("合并框缺少 %q：\n%s", want, mergedPlain)
		}
	}
	if strings.Count(mergedPlain, "\n+===") != 2 || strings.Count(mergedPlain, "平台入口: https://gpu.example.com/user/notifications") != 1 {
		t.Fatalf("合并框应只有一个外框和一个平台入口：\n%s", mergedPlain)
	}
	if !strings.Contains(mergedANSI, "┣") || !strings.Contains(mergedANSI, "┗") {
		t.Fatalf("合并框缺少分隔线：\n%q", mergedANSI)
	}
	for _, sh := range testShells(t) {
		run := func(env ...string) string {
			t.Helper()
			return runInTerminal(t, testShellEnv(env...), sh.name, append(append([]string{}, sh.args...), "-i", "-c", sh.source(n.cfg.profileScript)+"\necho after=$?")...)
		}
		gotANSI := run()
		if !strings.Contains(gotANSI, mergedANSI) || !strings.Contains(gotANSI, "主机: ") || !strings.Contains(gotANSI, "用户: "+account) ||
			!strings.HasSuffix(gotANSI, "after=0\n") || strings.Contains(gotANSI, bannerANSI) || strings.Count(gotANSI, "┏") != 1 || strings.Count(gotANSI, "┗") != 1 {
			t.Errorf("%s 彩色输出不符合预期：\n%q", sh.name, gotANSI)
		}
		gotPlain := run("NO_COLOR", "1")
		if !strings.HasPrefix(gotPlain, mergedPlain) || !strings.Contains(gotPlain, "主机: ") || !strings.Contains(gotPlain, "用户: "+account) ||
			!strings.HasSuffix(gotPlain, "after=0\n") || strings.Contains(gotPlain, bannerPlain) || strings.Count(gotPlain, "\n+===") != 2 {
			t.Errorf("%s 纯文本输出不符合预期：\n%q", sh.name, gotPlain)
		}
	}

	// 跳过名单里的账号不显示集群横幅，只显示个人未读消息。
	banner.SkipUsers = []string{account}
	n.controller.setWithBanner(`W/"2"`, banner, testUserWith(account, "只给我看"))
	n.step(t.Context())
	if got := n.read("_banner.skip"); got != account+"\n" {
		t.Fatalf("跳过名单文件：%q", got)
	}
	personalANSI, personalPlain := n.read(account+".ansi"), n.read(account+".plain")
	if strings.Contains(personalPlain, "集群使用规范与提醒") || strings.Contains(personalPlain, "双旦连享") {
		t.Fatalf("跳过账号的个人文件不应包含集群横幅：\n%s", personalPlain)
	}
	for _, sh := range testShells(t) {
		got := runInTerminal(t, testShellEnv(), sh.name, append(append([]string{}, sh.args...), "-i", "-c", sh.source(n.cfg.profileScript)+"\necho after=$?")...)
		if want := personalANSI + "after=0\n"; got != want {
			t.Errorf("%s 跳过集群横幅：\n%q\n期望：\n%q", sh.name, got, want)
		}
	}

	// 跳过名单最后一行没有换行时也能匹配。
	if err := os.WriteFile(n.path("_banner.skip"), []byte(account), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := testShells(t)[0]
	got := runInTerminal(t, testShellEnv(), sh.name, append(append([]string{}, sh.args...), "-i", "-c", sh.source(n.cfg.profileScript)+"\necho after=$?")...)
	if want := personalANSI + "after=0\n"; got != want {
		t.Errorf("%s 无换行跳过名单：\n%q\n期望：\n%q", sh.name, got, want)
	}
}

// 横幅启用但没有未读消息的账号只看到集群横幅。
func TestSSHNoticeScriptBannerOnlyWithoutUnread(t *testing.T) {
	n := newTestNoticeSync(t)
	banner := testBanner()
	banner.SkipUsers = []string{}
	n.controller.setWithBanner(`W/"1"`, banner)
	n.step(t.Context())
	n.expectFiles("只有横幅", "_banner.ansi", "_banner.plain", "_banner.skip")
	bannerANSI, bannerPlain := n.read("_banner.ansi"), n.read("_banner.plain")
	for _, sh := range testShells(t) {
		run := func(env ...string) string {
			t.Helper()
			return runInTerminal(t, testShellEnv(env...), sh.name, append(append([]string{}, sh.args...), "-i", "-c", sh.source(n.cfg.profileScript)+"\necho after=$?")...)
		}
		if got := run(); !strings.Contains(got, bannerANSI) || !strings.Contains(got, "主机: ") || !strings.HasSuffix(got, "after=0\n") || strings.Count(got, "┏") != 1 {
			t.Errorf("%s 只有横幅的彩色输出：\n%q", sh.name, got)
		}
		if got := run("NO_COLOR", "1"); !strings.HasPrefix(got, bannerPlain) || !strings.Contains(got, "主机: ") || !strings.HasSuffix(got, "after=0\n") {
			t.Errorf("%s 只有横幅的纯文本输出：\n%q", sh.name, got)
		}
	}
}

func TestSSHNoticeScriptWithoutBanner(t *testing.T) {
	n, account := installTestHook(t)
	banner := n.path(account + ".ansi")
	for _, tc := range []struct {
		name    string
		prepare func() error
	}{
		{"文件不存在", func() error { return os.Remove(banner) }},
		{"文件为空", func() error { return os.WriteFile(banner, nil, 0o600) }},
		{"文件不可读", func() error { return os.Chmod(banner, 0) }},
		{"目录不可进入", func() error { return os.Chmod(n.cfg.dir, 0) }},
		{"目录不存在", func() error { return os.RemoveAll(n.cfg.dir) }},
	} {
		n.step(t.Context())
		if err := tc.prepare(); err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		for _, sh := range testShells(t) {
			got := runInTerminal(t, testShellEnv(), sh.name, append(append([]string{}, sh.args...), "-i", "-c", sh.source(n.cfg.profileScript)+"\necho after=$?")...)
			if got != "after=0\n" {
				t.Errorf("%s %s：%q", sh.name, tc.name, got)
			}
		}
		if err := os.Chmod(n.cfg.dir, sshNoticeDirMode); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func TestSSHNoticeInstallHooks(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	n := newTestNoticeSync(t)
	script := n.cfg.profileScript
	install := func() os.FileInfo {
		t.Helper()
		if err := n.installHooks(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(script)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(script); st.Mode() != 0o644 || !bytes.Equal(raw, sshNoticeProfileScript(n.cfg.dir)) {
			t.Fatalf("权限 %v，内容：\n%s", st.Mode(), raw)
		}
		return st
	}
	first := install()
	if !os.SameFile(first, install()) {
		t.Fatal("内容没有变化时不应重写")
	}
	if err := os.WriteFile(script, []byte("旧版本的脚本\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	install()
	if _, err := os.Stat(n.cfg.zshProfile); !os.IsNotExist(err) {
		t.Fatalf("没有安装 zsh 时不应创建 zprofile：%v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(script)); len(entries) != 1 {
		t.Fatalf("遗留了临时文件：%v", entries)
	}

	n.cfg.profileScript = filepath.Join(t.TempDir(), "missing", "x.sh")
	if err := n.installHooks(); err == nil {
		t.Fatal("profile.d 不存在时应报错，而不是自行创建")
	}
}

func TestSSHNoticeZshProfile(t *testing.T) {
	const stock = "# /etc/zsh/zprofile: system-wide .zprofile file for zsh(1).\n#\n# Global Order: zshenv, zprofile, zshrc, zlogin\n"
	for name, content := range map[string]string{
		"发行版自带的文件": stock,
		"末尾没有换行":   stock + "export FOO=1",
		"空文件":      "",
	} {
		t.Run(name, func(t *testing.T) {
			n := newTestNoticeSync(t)
			path := n.cfg.zshProfile
			if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := n.installHooks(); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			block := sshNoticeZshBegin + "\n" + sshNoticeZshLines(n.cfg.profileScript)[0] + "\n" + sshNoticeZshEnd + "\n"
			if !strings.HasPrefix(string(raw), content) || !strings.HasSuffix(string(raw), "\n"+block) && string(raw) != block {
				t.Fatalf("应在末尾追加区块，原有内容不变：\n%s", raw)
			}
			before, err := os.Stat(path)
			if err != nil || before.Mode() != 0o640 {
				t.Fatalf("应保留原来的权限：%v err=%v", before.Mode(), err)
			}
			if err := n.installHooks(); err != nil {
				t.Fatal(err)
			}
			if after, _ := os.Stat(path); !os.SameFile(before, after) {
				t.Fatal("内容没有变化时不应重写")
			}
			// 移除区块后回到原来的内容（至多多出补上的换行）。
			if err := n.updateZshProfile(nil); err != nil {
				t.Fatal(err)
			}
			if raw, _ := os.ReadFile(path); strings.TrimSuffix(string(raw), "\n") != strings.TrimSuffix(content, "\n") {
				t.Fatalf("移除区块之后：\n%q\n原内容：\n%q", raw, content)
			}
		})
	}

	n := newTestNoticeSync(t)
	target := filepath.Join(t.TempDir(), "zprofile")
	if err := os.WriteFile(target, []byte(stock), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, n.cfg.zshProfile); err != nil {
		t.Fatal(err)
	}
	if err := n.installHooks(); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("zprofile 是符号链接时应拒绝：%v", err)
	}
	if raw, _ := os.ReadFile(target); string(raw) != stock {
		t.Fatalf("链接目标被改动：%s", raw)
	}
	if _, err := os.Stat(n.cfg.profileScript); err != nil {
		t.Fatalf("zsh 接入失败不影响其他 shell：%v", err)
	}

	if err := os.Remove(n.cfg.zshProfile); err != nil {
		t.Fatal(err)
	}
	broken := stock + sshNoticeZshBegin + "\n用户的内容\n"
	if err := os.WriteFile(n.cfg.zshProfile, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := n.installHooks(); err == nil {
		t.Fatal("标记不成对时应报错")
	}
	if raw, _ := os.ReadFile(n.cfg.zshProfile); string(raw) != broken {
		t.Fatalf("标记不成对时不应改动文件：%s", raw)
	}

	// 设为 off 时完全不碰。
	n.cfg.zshProfile = ""
	if err := n.installHooks(); err != nil {
		t.Fatal(err)
	}
}

func TestSSHNoticeDisabled(t *testing.T) {
	n := newTestNoticeSync(t)
	const zprofile = "# 原有内容\n"
	if err := os.WriteFile(n.cfg.zshProfile, []byte(zprofile), 0o644); err != nil {
		t.Fatal(err)
	}
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	n.step(t.Context())
	n.expectFiles("停用之前", "alice.ansi", "alice.plain")

	n.agent.sshNotices.enabled = false
	before := n.controller.requestCount()
	n.agent.runSSHNotices(t.Context())
	n.expectFiles("停用之后")
	if _, err := os.Stat(n.cfg.profileScript); !os.IsNotExist(err) {
		t.Fatalf("登录脚本应已移除：%v", err)
	}
	if raw, _ := os.ReadFile(n.cfg.zshProfile); string(raw) != zprofile {
		t.Fatalf("zprofile 应恢复原样：%s", raw)
	}
	if after := n.controller.requestCount(); after != before || n.logs.Len() != 0 {
		t.Fatalf("停用时不应请求控制器：%d → %d，日志：%s", before, after, n.logs)
	}

	// 同名但不是 Agent 写的脚本保留；从未安装过时什么也不做。
	if err := os.WriteFile(n.cfg.profileScript, []byte("echo 管理员自己的脚本\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.agent.runSSHNotices(t.Context())
	if _, err := os.Stat(n.cfg.profileScript); err != nil {
		t.Fatalf("不是 Agent 写的脚本不应删除：%v", err)
	}
}
