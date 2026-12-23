package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// testNoticeController 模拟控制器：默认按 resp 应答并支持 ETag，status 非 0 时固定返回该状态码。
type testNoticeController struct {
	mu       sync.Mutex
	resp     SSHNoticesResponse
	etag     string
	status   int
	body     string // 非空时原样返回
	requests []*http.Request
}

func (c *testNoticeController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, r)
	if c.status != 0 {
		http.Error(w, "unavailable", c.status)
		return
	}
	w.Header().Set("ETag", c.etag)
	if c.etag != "" && r.Header.Get("If-None-Match") == c.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if c.body != "" {
		_, _ = io.WriteString(w, c.body)
		return
	}
	_ = json.NewEncoder(w).Encode(c.resp)
}

func (c *testNoticeController) set(etag string, users ...SSHNoticeUser) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.etag, c.resp = etag, SSHNoticesResponse{NodeID: "60001", PublicBaseURL: "https://gpu.example.com", Users: users}
}

func (c *testNoticeController) setWithBanner(etag string, banner *SSHBanner, users ...SSHNoticeUser) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.etag, c.resp = etag, SSHNoticesResponse{NodeID: "60001", PublicBaseURL: "https://gpu.example.com", Users: users, Banner: banner}
}

func (c *testNoticeController) fail(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

// reply 让控制器原样返回 body，不带 ETag；空串恢复正常应答。
func (c *testNoticeController) reply(body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.etag, c.body = "", body
}

func (c *testNoticeController) requestCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func (c *testNoticeController) lastRequest() *http.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests[len(c.requests)-1]
}

type testNoticeSync struct {
	*sshNoticeSyncer
	t          *testing.T
	controller *testNoticeController
	url        string
	logs       *bytes.Buffer
	accounts   map[string]bool // 本机存在的账号，属主都是当前用户
}

// newTestNoticeSync 准备一套只使用临时目录的同步环境，本机账号为 alice 与 bob。
func newTestNoticeSync(t *testing.T) *testNoticeSync {
	t.Helper()
	controller := &testNoticeController{}
	srv := httptest.NewServer(controller)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profile.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	agent := &NodeAgent{
		nodeID: "60001", controllerURL: srv.URL + "/", agentToken: "test-token", client: srv.Client(), logger: log.New(logs, "", 0),
		sshNotices: sshNoticeConfig{
			enabled: true, interval: time.Hour, dir: filepath.Join(root, "notices"),
			profileScript: filepath.Join(root, "profile.d", "99-gpuops-notices.sh"), zshProfile: filepath.Join(root, "zprofile"),
			legacyBanner: filepath.Join(root, "profile.d", "00-legacy-banner.sh"),
		},
	}
	n := &testNoticeSync{
		sshNoticeSyncer: newSSHNoticeSyncer(agent, agent.sshNotices), t: t, controller: controller, url: srv.URL, logs: logs,
		accounts: map[string]bool{"alice": true, "bob": true},
	}
	n.lookup = func(username string) (int, int, bool) { return os.Getuid(), os.Getgid(), n.accounts[username] }
	return n
}

func (n *testNoticeSync) path(name string) string { return filepath.Join(n.cfg.dir, name) }

// files 返回横幅目录里的文件名，按字母排序；目录不存在时为空。
func (n *testNoticeSync) files() []string {
	n.t.Helper()
	entries, err := os.ReadDir(n.cfg.dir)
	if err != nil && !os.IsNotExist(err) {
		n.t.Fatal(err)
	}
	out := make([]string, 0)
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func (n *testNoticeSync) expectFiles(when string, want ...string) {
	n.t.Helper()
	if got := n.files(); !slices.Equal(got, want) {
		n.t.Fatalf("%s：横幅目录里有 %v，期望 %v\n日志：%s", when, got, want, n.logs)
	}
}

func (n *testNoticeSync) read(name string) string {
	n.t.Helper()
	raw, err := os.ReadFile(n.path(name))
	if err != nil {
		n.t.Fatal(err)
	}
	return string(raw)
}

func testUserWith(local string, title string) SSHNoticeUser {
	u := testNoticeUser(1, testNotice("high", title, "正文"))
	u.LocalUsername = local
	return u
}

func TestSSHNoticeSyncWritesPrivateFiles(t *testing.T) {
	old := syscall.Umask(0o077) // 目录与文件的权限不能取决于 umask
	defer syscall.Umask(old)
	n := newTestNoticeSync(t)

	n.controller.set(`W/"0"`)
	n.sync(t.Context())
	if _, err := os.Stat(n.cfg.dir); !os.IsNotExist(err) {
		t.Fatalf("没有未读消息时不必创建目录：%v", err)
	}

	n.controller.set(`W/"1"`, testUserWith("alice", "给 alice 的消息"), testUserWith("bob", "给 bob 的消息"))
	n.sync(t.Context())
	n.expectFiles("首次写入", "alice.ansi", "alice.plain", "bob.ansi", "bob.plain")
	if st, err := os.Stat(n.cfg.dir); err != nil || st.Mode().Perm() != 0o711 {
		t.Fatalf("目录权限 %v err=%v，其他用户应能进入但不能列出文件名", st.Mode(), err)
	}
	for _, name := range n.files() {
		st, err := os.Lstat(n.path(name))
		if err != nil || st.Mode() != 0o600 {
			t.Fatalf("%s：权限 %v err=%v，只有账号本人可读", name, st.Mode(), err)
		}
		if sys := st.Sys().(*syscall.Stat_t); int(sys.Uid) != os.Getuid() || int(sys.Gid) != os.Getgid() {
			t.Fatalf("%s：属主 %d:%d", name, sys.Uid, sys.Gid)
		}
		local, _, _ := strings.Cut(name, ".")
		if text := n.read(name); !strings.Contains(text, "给 "+local+" 的消息") || strings.Contains(text, "\x1b") != strings.HasSuffix(name, ".ansi") {
			t.Fatalf("%s 的内容：%q", name, text)
		}
	}

	req := n.controller.lastRequest()
	if req.Method != http.MethodGet || req.URL.String() != "/api/agent/ssh-notices?node_id=60001" || req.Header.Get("X-Agent-Token") != "test-token" ||
		req.Header.Get("If-None-Match") != `W/"0"` {
		t.Fatalf("请求：%s %s %v", req.Method, req.URL, req.Header)
	}
	if n.logs.Len() != 0 {
		t.Fatalf("一切正常时不应有日志：%s", n.logs)
	}
}

func TestSSHNoticeSyncRemovesStaleFiles(t *testing.T) {
	n := newTestNoticeSync(t)
	n.controller.set(`W/"1"`, testUserWith("alice", "一"), testUserWith("bob", "二"))
	n.sync(t.Context())
	for _, name := range []string{"README", "notes.txt", ".alice.ansi.gpuops-0011223344556677", "carol.ansi", ".hidden.ansi"} {
		if err := os.WriteFile(n.path(name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// alice 读完了消息，只剩 bob；无主的横幅与写到一半的临时文件一并清理，其他文件不动。
	n.controller.set(`W/"2"`, testUserWith("bob", "二"))
	n.sync(t.Context())
	n.expectFiles("alice 已读", ".hidden.ansi", "README", "bob.ansi", "bob.plain", "notes.txt")

	n.controller.set(`W/"3"`)
	n.sync(t.Context())
	n.expectFiles("全部已读", ".hidden.ansi", "README", "notes.txt")
}

func TestSSHNoticeSyncNotModified(t *testing.T) {
	n := newTestNoticeSync(t)
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	n.sync(t.Context())
	before, err := os.Stat(n.path("alice.ansi"))
	if err != nil {
		t.Fatal(err)
	}

	n.sync(t.Context())
	if got := n.controller.lastRequest().Header.Get("If-None-Match"); got != `W/"1"` {
		t.Fatalf("应带上次的 ETag：%q", got)
	}
	after, err := os.Stat(n.path("alice.ansi"))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("内容不变时不应重写文件：%v", err)
	}

	// 304 时也会修复：文件被删、内容或权限被改、账号后来才创建。
	for name, damage := range map[string]func() error{
		"删除":   func() error { return os.Remove(n.path("alice.ansi")) },
		"改内容":  func() error { return os.WriteFile(n.path("alice.ansi"), []byte("伪造"), 0o600) },
		"撑大文件": func() error { return os.Truncate(n.path("alice.ansi"), 1<<30) },
		"改权限":  func() error { return os.Chmod(n.path("alice.ansi"), 0o644) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		n.sync(t.Context())
		if st, err := os.Stat(n.path("alice.ansi")); err != nil || st.Mode() != 0o600 || !strings.Contains(n.read("alice.ansi"), "一") {
			t.Fatalf("%s之后没有恢复：%v err=%v", name, st, err)
		}
	}
	n.controller.set(`W/"2"`, testUserWith("carol", "三"))
	n.sync(t.Context())
	n.expectFiles("carol 在本机还没有账号")
	n.accounts["carol"] = true
	n.sync(t.Context())
	n.expectFiles("账号创建之后", "carol.ansi", "carol.plain")
}

func TestSSHNoticeSyncRejectsInvalidUsernames(t *testing.T) {
	n := newTestNoticeSync(t)
	var asked []string
	n.lookup = func(username string) (int, int, bool) {
		asked = append(asked, username)
		return os.Getuid(), os.Getgid(), username != "ghost"
	}
	users := []SSHNoticeUser{testUserWith("alice", "一"), testUserWith("zhang.san-01", "二"), testUserWith("ghost", "本机没有该账号")}
	for _, bad := range []string{
		"", ".", "..", "../evil", "/etc/passwd", "a/b", `a\b`, ".hidden", "-rf", "a b", "a\nb", "a\x00b", "\x1b[31m", "张三", strings.Repeat("a", 65),
	} {
		users = append(users, testUserWith(bad, "不应写入"))
	}
	zero := testUserWith("bob", "没有未读")
	zero.UnreadCount = 0
	n.controller.set(`W/"1"`, append(users, zero)...)
	n.sync(t.Context())
	n.expectFiles("只写合法且存在的账号", "alice.ansi", "alice.plain", "zhang.san-01.ansi", "zhang.san-01.plain")
	if want := []string{"alice", "zhang.san-01", "ghost"}; !slices.Equal(asked, want) {
		t.Fatalf("不合法的名字不应拿去查账号：%q", asked)
	}
	if entries, _ := os.ReadDir(filepath.Dir(n.cfg.dir)); len(entries) != 2 {
		t.Fatalf("目录之外出现了文件：%v", entries)
	}
}

func TestSSHNoticeSyncDoesNotFollowSymlinks(t *testing.T) {
	n := newTestNoticeSync(t)
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("原内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(n.cfg.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice.ansi", "bob.plain"} {
		if err := os.Symlink(victim, n.path(name)); err != nil {
			t.Fatal(err)
		}
	}
	n.sync(t.Context())
	n.expectFiles("符号链接被真正的文件取代或删除", "alice.ansi", "alice.plain")
	if st, err := os.Lstat(n.path("alice.ansi")); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("alice.ansi 仍是符号链接：%v err=%v", st, err)
	}
	st, _ := os.Stat(victim)
	if raw, _ := os.ReadFile(victim); string(raw) != "原内容" || st.Mode() != 0o644 {
		t.Fatalf("链接指向的文件被改动：%q %v", raw, st.Mode())
	}

	// 链接指向内容、权限完全相同的副本时，也不能当作已经写好。
	copied := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(copied, []byte(n.read("alice.ansi")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(n.path("alice.ansi")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(copied, n.path("alice.ansi")); err != nil {
		t.Fatal(err)
	}
	n.sync(t.Context())
	if st, err := os.Lstat(n.path("alice.ansi")); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("指向相同内容的符号链接没有被取代：%v err=%v", st, err)
	}
}

func TestSSHNoticeSyncRefusesUnsafeDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(dir string) error
		want    string
	}{
		"其他人可写":   {func(dir string) error { return os.Mkdir(dir, 0o777) }, "0711"},
		"其他人不能进入": {func(dir string) error { return os.Mkdir(dir, 0o700) }, "0711"},
		"符号链接": {func(dir string) error {
			real := dir + "-real"
			if err := os.Mkdir(real, 0o755); err != nil {
				return err
			}
			return os.Symlink(real, dir)
		}, "符号链接"},
		"普通文件": {func(dir string) error { return os.WriteFile(dir, nil, 0o600) }, "不是目录"},
	} {
		t.Run(name, func(t *testing.T) {
			old := syscall.Umask(0)
			defer syscall.Umask(old)
			n := newTestNoticeSync(t)
			if err := tc.prepare(n.cfg.dir); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(n.cfg.dir)
			n.controller.set(`W/"1"`, testUserWith("alice", "一"))
			for range 3 {
				n.sync(t.Context())
			}
			if logs := n.logs.String(); !strings.Contains(logs, tc.want) || strings.Count(logs, "\n") != 1 {
				t.Fatalf("应记一行原因，且不重复：%q", logs)
			}
			after, _ := os.Stat(n.cfg.dir)
			if after.Mode() != before.Mode() {
				t.Fatalf("不应改动已有目录的权限：%v → %v", before.Mode(), after.Mode())
			}
			if after.IsDir() {
				n.expectFiles("拒绝写入")
			}
		})
	}
}

// 早期版本创建的 0755 目录在升级后的第一次同步就收紧，不论有没有未读消息；其他名字的已有目录保持原样。
func TestSSHNoticeSyncTightensLegacyDirectory(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	for name, want := range map[string]os.FileMode{filepath.Base(defaultSSHNoticeDir): 0o711, "srv": 0o755} {
		n := newTestNoticeSync(t)
		n.cfg.dir = filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(n.cfg.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		n.controller.set(`W/"0"`)
		n.sync(t.Context())
		if st, err := os.Stat(n.cfg.dir); err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s：目录权限 %v err=%v，期望 %v", name, st.Mode(), err, want)
		}
		n.controller.set(`W/"1"`, testUserWith("alice", "一"))
		n.sync(t.Context())
		n.expectFiles(name, "alice.ansi", "alice.plain")
		if st, err := os.Stat(n.cfg.dir); err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s：写入后目录权限 %v err=%v，期望 %v", name, st.Mode(), err, want)
		}
	}
}

func TestSSHNoticeSyncFailures(t *testing.T) {
	n := newTestNoticeSync(t)
	banner := []string{"alice.ansi", "alice.plain"}
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	n.sync(t.Context())

	// 控制器出错、鉴权失败、应答不完整或张冠李戴时，横幅保持原样。
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusUnauthorized} {
		n.controller.fail(status)
		n.sync(t.Context())
		n.sync(t.Context())
		n.expectFiles(http.StatusText(status), banner...)
	}
	if got := strings.Count(n.logs.String(), "\n"); got != 3 || strings.Contains(n.logs.String(), "test-token") {
		t.Fatalf("每种错误只记一行，且不带 token：%s", n.logs)
	}
	n.controller.fail(0)
	for _, body := range []string{`{"node_id":"60001","users":[{"local`, `<html></html>`, `{"node_id":"60002","users":[]}`, `{}`} {
		n.controller.reply(body)
		n.sync(t.Context())
		n.expectFiles(body, banner...)
	}

	// 恢复之后照常更新。
	n.controller.reply("")
	n.controller.set(`W/"2"`, testUserWith("bob", "二"))
	n.sync(t.Context())
	n.expectFiles("恢复", "bob.ansi", "bob.plain")
	if !strings.Contains(n.logs.String(), "已恢复同步") {
		t.Fatalf("恢复时应记一行：%s", n.logs)
	}

	// 长时间取不到新内容时撤下横幅，恢复后重新取全量。
	n.controller.fail(http.StatusInternalServerError)
	n.freshAt = time.Now().Add(-sshNoticeMaxStale + time.Minute)
	n.sync(t.Context())
	n.expectFiles("尚未超时", "bob.ansi", "bob.plain")
	n.freshAt = time.Now().Add(-sshNoticeMaxStale - time.Minute)
	n.sync(t.Context())
	n.expectFiles("超时")
	n.controller.fail(0)
	n.sync(t.Context())
	n.expectFiles("超时后恢复", "bob.ansi", "bob.plain")

	// 旧版控制器没有该接口：不留下无法更新的横幅，升级后自动生效。
	n.controller.fail(http.StatusNotFound)
	n.sync(t.Context())
	n.expectFiles("控制器回退到旧版")
	n.controller.fail(0)
	n.sync(t.Context())
	n.expectFiles("控制器升级", "bob.ansi", "bob.plain")
}

// 刚启动、还没有取到过内容时，上次运行留下的横幅先保留。
func TestSSHNoticeSyncStartsOffline(t *testing.T) {
	n := newTestNoticeSync(t)
	if err := os.Mkdir(n.cfg.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.path("alice.ansi"), []byte("上次的横幅"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.agent.controllerURL = "http://127.0.0.1:1"
	n.sync(t.Context())
	n.expectFiles("控制器连不上", "alice.ansi")
	n.freshAt = time.Now().Add(-2 * sshNoticeMaxStale)
	n.sync(t.Context())
	n.expectFiles("一直连不上")
}

func TestSSHNoticeRunLifecycle(t *testing.T) {
	account := testRegularAccount(t)
	n := newTestNoticeSync(t)
	n.agent.sshNotices.interval = 20 * time.Millisecond
	n.controller.set(`W/"1"`, testUserWith(account, "一"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.agent.runSSHNotices(ctx)
	}()
	waitFor := func(when string, want ...string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !slices.Equal(n.files(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("%s：横幅目录里有 %v，期望 %v", when, n.files(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("启动后立即同步", account+".ansi", account+".plain")
	if _, err := os.Stat(n.cfg.profileScript); err != nil {
		t.Fatalf("登录脚本没有安装：%v", err)
	}
	n.controller.set(`W/"2"`)
	waitFor("读完之后的下一轮")
	n.controller.set(`W/"3"`, testUserWith(account, "二"))
	waitFor("又有新消息", account+".ansi", account+".plain")

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("退出时没有及时返回")
	}
	n.expectFiles("退出后撤下横幅")
}

// 处理消息时崩溃不能带垮整个 Agent。
func TestSSHNoticeStepRecovers(t *testing.T) {
	n := newTestNoticeSync(t)
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	n.lookup = func(string) (int, int, bool) { panic("lookup 崩溃") }
	n.step(t.Context())
	n.step(t.Context())
	if logs := n.logs.String(); strings.Count(logs, "lookup 崩溃") == 0 || strings.Count(logs, "\n") != 1 {
		t.Fatalf("日志：%q", logs)
	}
	n.lookup = func(string) (int, int, bool) { return os.Getuid(), os.Getgid(), true }
	n.step(t.Context())
	n.expectFiles("下一轮照常进行", "alice.ansi", "alice.plain")
}

// testRegularAccount 返回运行测试的普通账号；以 root 或系统账号运行时跳过。
func testRegularAccount(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skipf("无法识别当前账号：%v", err)
	}
	if uid, err := strconv.Atoi(u.Uid); err != nil || isSystemAccountUID(int64(uid)) || !sshNoticeUsernamePattern.MatchString(u.Username) {
		t.Skipf("当前账号 %s（uid=%s）不是普通账号", u.Username, u.Uid)
	}
	return u.Username
}

func TestLookupSSHNoticeAccount(t *testing.T) {
	for _, name := range []string{"root", "daemon", "nobody", "gpuops-no-such-user"} {
		if _, _, ok := lookupSSHNoticeAccount(name); ok {
			t.Fatalf("%s 不应写横幅", name)
		}
	}
	if uid, gid, ok := lookupSSHNoticeAccount(testRegularAccount(t)); !ok || uid != os.Getuid() || gid < 0 {
		t.Fatalf("当前账号：uid=%d gid=%d ok=%v", uid, gid, ok)
	}
}

func TestSSHNoticeConfigFromEnv(t *testing.T) {
	defaults := sshNoticeConfig{
		enabled: true, interval: time.Minute, dir: "/run/gpuops-ssh-notices",
		profileScript: "/etc/profile.d/99-gpuops-notices.sh", zshProfile: "/etc/zsh/zprofile",
		legacyBanner: "",
	}
	with := func(change func(*sshNoticeConfig)) sshNoticeConfig {
		cfg := defaults
		change(&cfg)
		return cfg
	}
	for name, tc := range map[string]struct {
		env   map[string]string
		want  sshNoticeConfig
		valid bool
	}{
		"默认":    {nil, defaults, true},
		"关闭":    {map[string]string{"SSH_NOTICES_ENABLED": " False "}, with(func(c *sshNoticeConfig) { c.enabled = false }), true},
		"显式开启":  {map[string]string{"SSH_NOTICES_ENABLED": "true"}, defaults, true},
		"间隔":    {map[string]string{"SSH_NOTICES_SYNC_INTERVAL_SECONDS": "15"}, with(func(c *sshNoticeConfig) { c.interval = 15 * time.Second }), true},
		"间隔不合法": {map[string]string{"SSH_NOTICES_SYNC_INTERVAL_SECONDS": "-5"}, defaults, true},
		"路径": {map[string]string{"SSH_NOTICES_DIR": "/srv/notices/", "SSH_NOTICES_PROFILE_SCRIPT": "/opt/p.sh", "SSH_NOTICES_ZSH_PROFILE": "/opt/zprofile"},
			with(func(c *sshNoticeConfig) {
				c.dir, c.profileScript, c.zshProfile = "/srv/notices", "/opt/p.sh", "/opt/zprofile"
			}), true},
		"旧横幅路径": {map[string]string{"SSH_NOTICES_LEGACY_BANNER": "/srv/legacy.sh"},
			with(func(c *sshNoticeConfig) { c.legacyBanner = "/srv/legacy.sh" }), true},
		"不处理 zsh":   {map[string]string{"SSH_NOTICES_ZSH_PROFILE": "off"}, with(func(c *sshNoticeConfig) { c.zshProfile = "" }), true},
		"相对路径":      {map[string]string{"SSH_NOTICES_DIR": "notices"}, with(func(c *sshNoticeConfig) { c.dir = "notices" }), false},
		"根目录":       {map[string]string{"SSH_NOTICES_DIR": "/"}, with(func(c *sshNoticeConfig) { c.dir = "/" }), false},
		"会被脚本展开的路径": {map[string]string{"SSH_NOTICES_DIR": "/run/$(id)"}, with(func(c *sshNoticeConfig) { c.dir = "/run/$(id)" }), false},
		"带引号的路径": {map[string]string{"SSH_NOTICES_PROFILE_SCRIPT": "/etc/a'b.sh"}, with(func(c *sshNoticeConfig) {
			c.profileScript = "/etc/a'b.sh"
		}), false},
	} {
		got := sshNoticeConfigFromEnv(func(key string) string { return tc.env[key] })
		if got != tc.want {
			t.Errorf("%s：%+v，期望 %+v", name, got, tc.want)
		}
		if err := got.validate(); (err == nil) != tc.valid {
			t.Errorf("%s：validate() = %v", name, err)
		}
	}
}

// 配置有误或零值时不碰任何文件。
func TestSSHNoticeRunIgnoresInvalidConfig(t *testing.T) {
	n := newTestNoticeSync(t)
	n.agent.sshNotices.dir += "/$(id)"
	n.agent.runSSHNotices(t.Context())
	if _, err := os.Stat(n.cfg.profileScript); !os.IsNotExist(err) || !strings.Contains(n.logs.String(), "SSH_NOTICES_DIR") {
		t.Fatalf("err=%v 日志：%s", err, n.logs)
	}
	n.logs.Reset()
	n.agent.sshNotices = sshNoticeConfig{}
	n.agent.runSSHNotices(t.Context())
	if n.logs.Len() != 0 || n.controller.requestCount() != 0 {
		t.Fatalf("零值配置：%d 次请求，日志：%s", n.controller.requestCount(), n.logs)
	}
}

// 两个版本的字段名须与控制器的响应一致（controller/agent_ssh_notices.go）。
func TestSSHNoticesResponseDecoding(t *testing.T) {
	raw := `{"node_id":"60001","public_base_url":"https://gpu.example.com","generated_at":"2026-12-21T15:00:00+08:00",` +
		`"users":[{"local_username":"alice","unread_count":7,"has_realtime_channel":true,"has_notification_email":true,"notices":[` +
		`{"id":1,"priority":"high","event_type":"user.points.low_balance","title":"余额不足","body":"正文","link_path":"/user/balance",` +
		`"created_at":"2026-12-21T14:30:00+08:00"}]}]}`
	var got SSHNoticesResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.NodeID != "60001" || got.PublicBaseURL != "https://gpu.example.com" || len(got.Users) != 1 {
		t.Fatalf("%+v", got)
	}
	u := got.Users[0]
	if u.LocalUsername != "alice" || u.UnreadCount != 7 || !u.HasRealtimeChannel || !u.HasNotificationEmail || len(u.Notices) != 1 || u.Notices[0].Priority != "high" ||
		u.Notices[0].Title != "余额不足" || u.Notices[0].Body != "正文" || !u.Notices[0].CreatedAt.Equal(time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC)) {
		t.Fatalf("%+v", u)
	}
}

func testBanner() *SSHBanner {
	return &SSHBanner{
		Enabled: true, Title: "Bursar", PolicyLines: []string{"1. 不提供远程桌面。", "2. 数据放在 /mnt 下。"}, SkipUsers: []string{"root", "alice"},
		Holiday: &SSHBannerHoliday{
			Name: "双旦连享", DiscountEnabled: true, DiscountRate: 0.5, AtmosphereEffect: "snow",
			StartAt: time.Date(2026, 12, 24, 0, 0, 0, 0, beijingLocation),
			EndAt:   time.Date(2026, 12, 26, 23, 59, 0, 0, beijingLocation),
		},
	}
}

func TestSSHNoticeSyncBannerFiles(t *testing.T) {
	old := syscall.Umask(0o077) // 权限不能取决于 umask
	defer syscall.Umask(old)
	n := newTestNoticeSync(t)
	n.controller.setWithBanner(`W/"1"`, testBanner(), testUserWith("alice", "一"))
	n.sync(t.Context())
	n.expectFiles("首次写入", "_banner.ansi", "_banner.plain", "_banner.skip", "alice.ansi", "alice.plain")

	for _, name := range []string{"_banner.ansi", "_banner.plain", "_banner.skip"} {
		st, err := os.Lstat(n.path(name))
		if err != nil || st.Mode() != 0o644 {
			t.Fatalf("%s：权限 %v err=%v，应为 0644", name, st.Mode(), err)
		}
		if sys := st.Sys().(*syscall.Stat_t); int(sys.Uid) != os.Geteuid() || int(sys.Gid) != os.Getegid() {
			t.Fatalf("%s：属主 %d:%d，应为 %d:%d", name, sys.Uid, sys.Gid, os.Geteuid(), os.Getegid())
		}
	}
	if st, err := os.Lstat(n.path("alice.ansi")); err != nil || st.Mode() != 0o600 {
		t.Fatalf("个人横幅仍应为 0600：%v err=%v", st.Mode(), err)
	}
	if got := n.read("_banner.skip"); got != "root\nalice\n" {
		t.Fatalf("跳过名单：%q", got)
	}
	plain := n.read("_banner.plain")
	for _, want := range []string{"Bursar | 集群使用规范与提醒", "不提供远程桌面", "[节假日特惠] 双旦连享  [算力半价] GPU/CPU 5 折优惠 (0.5x)"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("横幅缺少 %q：\n%s", want, plain)
		}
	}
	if strings.Contains(n.read("_banner.ansi"), "Bursar") == false || !strings.Contains(n.read("_banner.ansi"), "\x1b") {
		t.Fatalf("彩色横幅：%q", n.read("_banner.ansi"))
	}

	// 内容不变时不重写。
	before, err := os.Stat(n.path("_banner.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	n.sync(t.Context())
	after, err := os.Stat(n.path("_banner.ansi"))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("内容不变时不应重写横幅：%v err=%v", after, err)
	}

	// 关闭横幅：只删除 _banner.*，个人横幅保留。
	n.controller.setWithBanner(`W/"2"`, &SSHBanner{Enabled: false, Title: "Bursar", PolicyLines: []string{}, SkipUsers: []string{"root"}}, testUserWith("alice", "一"))
	n.sync(t.Context())
	n.expectFiles("关闭横幅", "alice.ansi", "alice.plain")

	// 没有个人未读消息时也要写入横幅。
	n.controller.setWithBanner(`W/"3"`, testBanner())
	n.sync(t.Context())
	n.expectFiles("没有未读消息", "_banner.ansi", "_banner.plain", "_banner.skip")
	if st, err := os.Stat(n.cfg.dir); err != nil || st.Mode().Perm() != 0o711 {
		t.Fatalf("目录权限 %v err=%v", st.Mode(), err)
	}

	// 卸载（退出）时全部撤下。
	if err := n.apply(&SSHNoticesResponse{}); err != nil {
		t.Fatal(err)
	}
	n.expectFiles("卸载后")
}

// 横幅启用且不在跳过名单时，个人文件合并集群横幅与未读消息；跳过账号只写个人消息。
func TestSSHNoticeSyncMergesBannerWithPersonalNotices(t *testing.T) {
	n := newTestNoticeSync(t)
	banner := testBanner()
	banner.SkipUsers = []string{"bob"}
	n.controller.setWithBanner(`W/"1"`, banner, testUserWith("alice", "给 alice 的消息"), testUserWith("bob", "给 bob 的消息"))
	n.sync(t.Context())
	n.expectFiles("首次写入", "_banner.ansi", "_banner.plain", "_banner.skip", "alice.ansi", "alice.plain", "bob.ansi", "bob.plain")

	merged := n.read("alice.plain")
	for _, want := range []string{"Bursar | 集群使用规范与提醒", "不提供远程桌面", "[节假日特惠] 双旦连享", "给 alice 的消息", "GPU-OPS | 你有 1 条未读消息"} {
		if !strings.Contains(merged, want) {
			t.Fatalf("合并框缺少 %q：\n%s", want, merged)
		}
	}
	if strings.Count(merged, "\n+===") != 2 || strings.Count(merged, "平台入口:") != 1 {
		t.Fatalf("合并框应只有一个外框和一个平台入口：\n%s", merged)
	}
	if !strings.Contains(n.read("alice.ansi"), "┣") {
		t.Fatalf("彩色合并框缺少分隔线：\n%q", n.read("alice.ansi"))
	}
	if strings.Contains(n.read("_banner.plain"), "给 alice 的消息") {
		t.Fatalf("_banner.plain 不应包含个人消息：\n%s", n.read("_banner.plain"))
	}

	skipped := n.read("bob.plain")
	if !strings.Contains(skipped, "给 bob 的消息") || strings.Contains(skipped, "集群使用规范与提醒") || strings.Contains(skipped, "双旦连享") {
		t.Fatalf("跳过账号只应写个人消息：\n%s", skipped)
	}
}

func TestSSHNoticeSyncBannerSkipUsers(t *testing.T) {
	n := newTestNoticeSync(t)
	banner := testBanner()
	banner.SkipUsers = []string{"", "../evil", "_banner", "root", "root", "bob", "a b"}
	n.controller.setWithBanner(`W/"1"`, banner)
	n.sync(t.Context())
	if got := n.read("_banner.skip"); got != "root\nbob\n" {
		t.Fatalf("跳过名单应过滤非法名字并去重：%q", got)
	}
}

func TestSSHNoticeSyncLegacyBanner(t *testing.T) {
	n := newTestNoticeSync(t)
	legacy := n.cfg.legacyBanner
	disabled := legacy + sshBannerLegacyDisabledSuffix
	if err := os.WriteFile(legacy, []byte("echo legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 启用横幅：旧静态横幅改名为 .disabled-by-gpuops。
	n.controller.setWithBanner(`W/"1"`, testBanner())
	n.sync(t.Context())
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		t.Fatalf("旧横幅应已改名：%v", err)
	}
	if raw, err := os.ReadFile(disabled); err != nil || string(raw) != "echo legacy\n" {
		t.Fatalf("停用的旧横幅内容：%q err=%v", raw, err)
	}

	// 停用横幅：恢复旧横幅。
	n.controller.setWithBanner(`W/"2"`, &SSHBanner{Enabled: false, Title: "Bursar", PolicyLines: []string{}, SkipUsers: []string{}})
	n.sync(t.Context())
	if raw, err := os.ReadFile(legacy); err != nil || string(raw) != "echo legacy\n" {
		t.Fatalf("恢复的旧横幅内容：%q err=%v", raw, err)
	}
	if _, err := os.Lstat(disabled); !os.IsNotExist(err) {
		t.Fatalf("恢复后不应残留 .disabled-by-gpuops：%v", err)
	}

	// 再次启用后卸载，应恢复旧横幅。
	n.controller.setWithBanner(`W/"3"`, testBanner())
	n.sync(t.Context())
	if _, err := os.Lstat(disabled); err != nil {
		t.Fatalf("应再次停用旧横幅：%v", err)
	}
	if err := n.apply(&SSHNoticesResponse{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("卸载后应恢复旧横幅：%v", err)
	}

	// 两个文件都存在时保留现状，不覆盖已有的旧横幅。
	n.controller.setWithBanner(`W/"4"`, testBanner())
	n.sync(t.Context())
	if err := os.WriteFile(legacy, []byte("echo new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.controller.setWithBanner(`W/"5"`, &SSHBanner{Enabled: false, Title: "Bursar", PolicyLines: []string{}, SkipUsers: []string{}})
	n.sync(t.Context())
	if raw, _ := os.ReadFile(legacy); string(raw) != "echo new\n" {
		t.Fatalf("已有旧横幅时不应被覆盖：%q", raw)
	}
	if _, err := os.Stat(disabled); err != nil {
		t.Fatalf("另一份 .disabled-by-gpuops 应保留：%v", err)
	}
}

func TestSSHNoticeSyncRestoresLegacyWithoutNoticeDir(t *testing.T) {
	n := newTestNoticeSync(t)
	legacy := n.cfg.legacyBanner
	disabled := legacy + sshBannerLegacyDisabledSuffix
	if err := os.WriteFile(disabled, []byte("echo legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.controller.setWithBanner(`W/"1"`, &SSHBanner{Enabled: false, Title: "Bursar", PolicyLines: []string{}, SkipUsers: []string{}})
	n.sync(t.Context())
	if raw, err := os.ReadFile(legacy); err != nil || string(raw) != "echo legacy\n" {
		t.Fatalf("横幅目录不存在时也应恢复旧横幅：%q err=%v", raw, err)
	}
	if _, err := os.Lstat(disabled); !os.IsNotExist(err) {
		t.Fatalf("恢复后不应残留 .disabled-by-gpuops：%v", err)
	}
}

func TestSSHNoticeSyncLegacyBannerSkipsSymlink(t *testing.T) {
	n := newTestNoticeSync(t)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("原内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, n.cfg.legacyBanner); err != nil {
		t.Fatal(err)
	}
	n.controller.setWithBanner(`W/"1"`, testBanner())
	n.sync(t.Context())
	if st, err := os.Lstat(n.cfg.legacyBanner); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("符号链接不应被改名：%v err=%v", st, err)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "原内容" {
		t.Fatalf("链接目标被改动：%q", raw)
	}
	if _, err := os.Lstat(n.cfg.legacyBanner + sshBannerLegacyDisabledSuffix); !os.IsNotExist(err) {
		t.Fatalf("不应生成 .disabled-by-gpuops：%v", err)
	}
}

// 除了横幅目录与两个登录脚本，同步不应写其他位置。
func TestSSHNoticeStepOnlyWritesOwnPaths(t *testing.T) {
	n := newTestNoticeSync(t)
	if err := os.WriteFile(n.cfg.zshProfile, []byte("# zprofile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.controller.set(`W/"1"`, testUserWith("alice", "一"))
	n.step(t.Context())
	root := filepath.Dir(n.cfg.dir)
	got := map[string]bool{}
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(root, path)
			got[rel] = true
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"notices/alice.ansi": true, "notices/alice.plain": true, "profile.d/99-gpuops-notices.sh": true, "zprofile": true}
	if !maps.Equal(got, want) {
		t.Fatalf("写入的文件：%v", got)
	}
}
