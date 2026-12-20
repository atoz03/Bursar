package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// testEd25519Key 生成一把格式完整的 ssh-ed25519 公钥（“类型 base64”）。
func testEd25519Key(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return encodeTestSSHKey("ssh-ed25519", "ssh-ed25519", pub)
}

// encodeTestSSHKey 分别指定行首类型与 base64 内嵌的类型，用于构造不一致的公钥。
func encodeTestSSHKey(lineType string, blobType string, payload []byte) string {
	field := func(b []byte) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) }
	return lineType + " " + base64.StdEncoding.EncodeToString(append(field([]byte(blobType)), field(payload)...))
}

func managedBlock(keys ...string) string {
	return managedKeysBegin + "\n" + strings.Join(append(keys, ""), "\n") + managedKeysEnd + "\n"
}

type testHome struct {
	t   *testing.T
	dir string
}

func newTestHome(t *testing.T) testHome { return testHome{t: t, dir: t.TempDir()} }

func (h testHome) path(parts ...string) string {
	return filepath.Join(append([]string{h.dir}, parts...)...)
}

func (h testHome) mkSSH(content string) {
	h.t.Helper()
	if err := os.Mkdir(h.path(".ssh"), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(".ssh", "authorized_keys"), []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h testHome) sync(keys ...string) (bool, error) {
	return writeManagedAuthorizedKeys(h.dir, os.Getuid(), os.Getgid(), append([]string{}, keys...))
}

func (h testHome) mustSync(keys ...string) bool {
	h.t.Helper()
	changed, err := h.sync(keys...)
	if err != nil {
		h.t.Fatalf("同步失败：%v", err)
	}
	return changed
}

func (h testHome) read() string {
	h.t.Helper()
	b, err := os.ReadFile(h.path(".ssh", "authorized_keys"))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func (h testHome) assertMode(want os.FileMode, parts ...string) {
	h.t.Helper()
	st, err := os.Lstat(h.path(parts...))
	if err != nil {
		h.t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != want {
		h.t.Fatalf("%s 权限=%o，期望 %o", filepath.Join(parts...), got, want)
	}
	if sys := st.Sys().(*syscall.Stat_t); int(sys.Uid) != os.Getuid() || int(sys.Gid) != os.Getgid() {
		h.t.Fatalf("%s 属主=%d:%d", filepath.Join(parts...), sys.Uid, sys.Gid)
	}
}

// assertNoTempFiles 确认成功或失败之后都没有遗留临时文件。
func (h testHome) assertNoTempFiles() {
	h.t.Helper()
	entries, err := os.ReadDir(h.path(".ssh"))
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".gpuops-") {
			h.t.Fatalf("遗留临时文件：%s", e.Name())
		}
	}
}

func TestManagedKeysFreshAccount(t *testing.T) {
	h := newTestHome(t)
	a, b := testEd25519Key(t), testEd25519Key(t)
	if !h.mustSync(a, b) {
		t.Fatal("首次写入应报告有改动")
	}
	if got, want := h.read(), managedBlock(a, b); got != want {
		t.Fatalf("内容：\n%s\n期望：\n%s", got, want)
	}
	h.assertMode(0o700, ".ssh")
	h.assertMode(0o600, ".ssh", "authorized_keys")
	h.assertNoTempFiles()

	// 内容不变时不重写文件。
	before, _ := os.Stat(h.path(".ssh", "authorized_keys"))
	if h.mustSync(a, b) {
		t.Fatal("内容不变时不应报告改动")
	}
	after, _ := os.Stat(h.path(".ssh", "authorized_keys"))
	if !os.SameFile(before, after) {
		t.Fatal("内容不变时不应替换文件")
	}
}

func TestManagedKeysPreserveManualLines(t *testing.T) {
	manual := "# my laptop\n" +
		"ssh-ed25519 AAAAmanual1 me@laptop\n" +
		"\n" +
		"command=\"/usr/bin/backup\",no-pty ssh-rsa AAAAmanual2 backup\r\n" +
		"ssh-ed25519 AAAAmanual3 no-trailing-newline"
	h := newTestHome(t)
	h.mkSSH(manual)
	a, b := testEd25519Key(t), testEd25519Key(t)
	h.mustSync(a)
	if got, want := h.read(), manual+"\n"+managedBlock(a); got != want {
		t.Fatalf("追加区块：\n%q\n期望：\n%q", got, want)
	}

	// 用户在区块之后又添加了自己的公钥：更新时区块留在原位置，前后内容都不变。
	if err := os.WriteFile(h.path(".ssh", "authorized_keys"), []byte(manual+"\n"+managedBlock(a)+"ssh-ed25519 AAAAmanual4 later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.mustSync(b, a)
	if got, want := h.read(), manual+"\n"+managedBlock(b, a)+"ssh-ed25519 AAAAmanual4 later\n"; got != want {
		t.Fatalf("替换区块：\n%q\n期望：\n%q", got, want)
	}

	// 清空：只移除托管区块。
	h.mustSync()
	if got, want := h.read(), manual+"\nssh-ed25519 AAAAmanual4 later\n"; got != want {
		t.Fatalf("清空后：\n%q\n期望：\n%q", got, want)
	}
	h.assertMode(0o600, ".ssh", "authorized_keys")
	h.assertNoTempFiles()
}

func TestManagedKeysMergeDuplicateBlocks(t *testing.T) {
	a, b, c := testEd25519Key(t), testEd25519Key(t), testEd25519Key(t)
	h := newTestHome(t)
	h.mkSSH("first\n  " + managedBlock(a) + "middle\n" + managedBlock(b) + "last\n")
	h.mustSync(c)
	if got, want := h.read(), "first\n"+managedBlock(c)+"middle\nlast\n"; got != want {
		t.Fatalf("重复区块应合并到第一个的位置：\n%q\n期望：\n%q", got, want)
	}
}

func TestManagedKeysEmptyListCreatesNothing(t *testing.T) {
	h := newTestHome(t)
	if h.mustSync() {
		t.Fatal("没有公钥且没有 .ssh 时不应有改动")
	}
	if _, err := os.Lstat(h.path(".ssh")); !os.IsNotExist(err) {
		t.Fatalf("不应创建 .ssh：%v", err)
	}
	if err := os.Mkdir(h.path(".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.mustSync()
	if _, err := os.Lstat(h.path(".ssh", "authorized_keys")); !os.IsNotExist(err) {
		t.Fatalf("不应创建 authorized_keys：%v", err)
	}
}

func TestManagedKeysRefuseUnbalancedMarkers(t *testing.T) {
	a := testEd25519Key(t)
	for name, content := range map[string]string{
		"缺少 END":   "manual\n" + managedKeysBegin + "\n" + a + "\nmanual after\n",
		"缺少 BEGIN": "manual\n" + a + "\n" + managedKeysEnd + "\n",
		"BEGIN 嵌套": managedKeysBegin + "\n" + managedKeysBegin + "\n" + managedKeysEnd + "\n",
	} {
		h := newTestHome(t)
		h.mkSSH(content)
		if _, err := h.sync(testEd25519Key(t)); err == nil || !strings.Contains(err.Error(), "托管标记不完整") {
			t.Errorf("%s：期望拒绝，得到 %v", name, err)
		}
		if got := h.read(); got != content {
			t.Errorf("%s：拒绝时文件不应改变：%q", name, got)
		}
		h.assertNoTempFiles()
	}
}

func TestManagedKeysRefuseSymlinksAndForeignFiles(t *testing.T) {
	key := testEd25519Key(t)
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := newTestHome(t)
	if err := os.Symlink(outside, h.path(".ssh")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sync(key); err == nil || !strings.Contains(err.Error(), ".ssh 是符号链接") {
		t.Fatalf(".ssh 为符号链接：%v", err)
	}
	if _, err := h.sync(); err == nil {
		t.Fatal("清空公钥时同样必须拒绝符号链接")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatalf("不应写入链接目标：%v", entries)
	}

	h = newTestHome(t)
	if err := os.Mkdir(h.path(".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, h.path(".ssh", "authorized_keys")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sync(key); err == nil || !strings.Contains(err.Error(), "authorized_keys 是符号链接") {
		t.Fatalf("authorized_keys 为符号链接：%v", err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "secret\n" {
		t.Fatalf("链接目标被改写：%q", b)
	}

	// 硬链接可能指向他人的文件：内容不能被读出后写进用户可读的新文件。
	h = newTestHome(t)
	if err := os.Mkdir(h.path(".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	original := h.path("other")
	if err := os.WriteFile(original, []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, h.path(".ssh", "authorized_keys")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sync(key); err == nil || !strings.Contains(err.Error(), "硬链接") {
		t.Fatalf("硬链接：%v", err)
	}

	// FIFO 既不能被读取，也不能让 Agent 卡住。
	h = newTestHome(t)
	if err := os.Mkdir(h.path(".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(h.path(".ssh", "authorized_keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sync(key); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Fatalf("FIFO：%v", err)
	}
	h.assertNoTempFiles()

	// .ssh 是普通文件。
	h = newTestHome(t)
	if err := os.WriteFile(h.path(".ssh"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sync(key); err == nil {
		t.Fatal(".ssh 不是目录时必须拒绝")
	}
}

// 属于 root 的文件改写后归用户所有：用户本来读不到的内容不能经由同步泄露给他。
func TestAuthorizedKeysStatOwnership(t *testing.T) {
	const uid, gid = 1500, 1600
	stat := func(uid uint32, gid uint32, mode uint32, nlink uint64) unix.Stat_t {
		st := unix.Stat_t{Uid: uid, Gid: gid, Mode: mode}
		reflect.ValueOf(&st).Elem().FieldByName("Nlink").SetUint(nlink) // Nlink 的宽度因架构而异
		return st
	}
	for name, tc := range map[string]struct {
		st   unix.Stat_t
		want string
	}{
		"本人的文件":          {stat(uid, gid, unix.S_IFREG|0o600, 1), ""},
		"root 的文件，所有人可读": {stat(0, 0, unix.S_IFREG|0o644, 1), ""},
		"root 的文件，本组可读":  {stat(0, gid, unix.S_IFREG|0o640, 1), ""},
		"root 专用文件":      {stat(0, 0, unix.S_IFREG|0o600, 1), "该账号不可读"},
		"root 的文件，别的组可读": {stat(0, 0, unix.S_IFREG|0o640, 1), "该账号不可读"},
		"其他用户的文件":        {stat(uid+1, gid, unix.S_IFREG|0o644, 1), "不属于该账号"},
		"有其他硬链接":         {stat(uid, gid, unix.S_IFREG|0o600, 2), "硬链接"},
		"命名管道":           {stat(uid, gid, unix.S_IFIFO|0o600, 1), "不是普通文件"},
	} {
		err := checkAuthorizedKeysStat(tc.st, uid, gid)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s：err=%v，期望包含 %q", name, err, tc.want)
		}
	}
}

// 写出的文件要能被 OpenSSH 读懂：手写公钥与托管公钥一把不少，标记行被当作注释。
func TestManagedKeysAreReadableByOpenSSH(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("未安装 ssh-keygen")
	}
	h := newTestHome(t)
	manual, a, b := testEd25519Key(t), testEd25519Key(t), testEd25519Key(t)
	h.mkSSH("# 手动添加\nno-pty " + manual + " me@old-laptop") // 末尾没有换行
	h.mustSync(a, b)
	out, err := exec.Command(keygen, "-l", "-f", h.path(".ssh", "authorized_keys")).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen 读取失败：%v\n%s\n文件：\n%s", err, out, h.read())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		t.Fatalf("应识别 3 把公钥，得到：\n%s", out)
	}
	for i, key := range []string{manual, a, b} {
		blob, err := base64.StdEncoding.DecodeString(strings.Fields(key)[1])
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(blob)
		if want := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]); !strings.Contains(lines[i], want) {
			t.Fatalf("第 %d 把公钥：%s，期望指纹 %s", i+1, lines[i], want)
		}
	}
}

func TestManagedKeysRefuseHomeOwnedByOthers(t *testing.T) {
	// 家目录路径被换成指向他人目录（例如 /root）的符号链接：以打开后的属主判断。
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("以 root 运行时 /etc 属于当前用户")
	}
	if _, err := writeManagedAuthorizedKeys(link, os.Getuid(), os.Getgid(), []string{testEd25519Key(t)}); err == nil || !strings.Contains(err.Error(), "家目录不属于该账号") {
		t.Fatalf("他人家目录：%v", err)
	}
	for _, dir := range []string{"", "/", "relative/home", filepath.Join(t.TempDir(), "missing")} {
		if _, err := writeManagedAuthorizedKeys(dir, os.Getuid(), os.Getgid(), []string{}); err == nil {
			t.Errorf("家目录 %q 应被拒绝", dir)
		}
	}
}

func TestManagedKeysTightenPermissions(t *testing.T) {
	key := testEd25519Key(t)
	h := newTestHome(t)
	h.mkSSH(managedBlock(key))
	if err := os.Chmod(h.path(".ssh"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.path(".ssh", "authorized_keys"), 0o666); err != nil {
		t.Fatal(err)
	}
	// sshd 的 StrictModes 会忽略组 / 其他用户可写的文件：内容不变也要修正。
	if !h.mustSync(key) {
		t.Fatal("权限过宽时应重写文件")
	}
	h.assertMode(0o755, ".ssh")
	h.assertMode(0o600, ".ssh", "authorized_keys")
}

func TestManagedKeysRefuseOversizedFile(t *testing.T) {
	h := newTestHome(t)
	h.mkSSH(strings.Repeat("# filler\n", maxAuthorizedKeysBytes/9+1))
	if _, err := h.sync(testEd25519Key(t)); err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("超大文件：%v", err)
	}
}

func TestNormalizeManagedSSHKeys(t *testing.T) {
	good := testEd25519Key(t)
	other := testEd25519Key(t)
	sk := encodeTestSSHKey("sk-ssh-ed25519@openssh.com", "sk-ssh-ed25519@openssh.com", make([]byte, 32))
	got, err := normalizeManagedSSHKeys([]string{good, sk, good, other})
	if err != nil || !reflect.DeepEqual(got, []string{good, sk, other}) {
		t.Fatalf("合法公钥：%v %v", got, err)
	}
	if got, err := normalizeManagedSSHKeys([]string{}); err != nil || len(got) != 0 {
		t.Fatalf("空列表表示清空：%v %v", got, err)
	}
	if _, err := normalizeManagedSSHKeys(nil); err == nil {
		t.Fatal("缺少公钥列表时必须拒绝，不能当成清空")
	}
	if _, err := normalizeManagedSSHKeys(make([]string, maxManagedSSHKeys+1)); err == nil {
		t.Fatal("超过上限必须拒绝")
	}

	_, encoded, _ := strings.Cut(good, " ")
	for name, bad := range map[string]string{
		"换行注入第二把公钥":   good + "\n" + other,
		"base64 中间换行": "ssh-ed25519 " + encoded[:10] + "\n" + encoded[10:],
		"回车":          good + "\r",
		"伪造托管标记":      good + "\n" + managedKeysEnd,
		"选项注入":        `command="/bin/sh" ` + good,
		"选项紧贴类型":      `no-pty,ssh-ed25519 ` + encoded,
		"带注释":         good + " me@laptop",
		"前导空格":        " " + good,
		"两个空格":        "ssh-ed25519  " + encoded,
		"制表符":         "ssh-ed25519\t" + encoded,
		"空字符":         good + "\x00",
		"DSA":         encodeTestSSHKey("ssh-dss", "ssh-dss", make([]byte, 64)),
		"类型不一致":       encodeTestSSHKey("ssh-ed25519", "ssh-rsa", make([]byte, 32)),
		"非 base64":    "ssh-ed25519 not*base64",
		"内容截断":        "ssh-ed25519 AAAA",
		"只有类型":        "ssh-ed25519",
		"空行":          "",
	} {
		if _, err := normalizeManagedSSHKeys([]string{good, bad}); err == nil {
			t.Errorf("%s：%q 应被拒绝", name, bad)
		}
	}
}

func TestSyncSSHKeysActionRefusesSystemAccounts(t *testing.T) {
	a := &NodeAgent{}
	keys := []string{testEd25519Key(t)}
	for username, want := range map[string]string{
		"root":                       "系统账号",
		"daemon":                     "系统账号",
		"gpuops-no-such-user":        "没有该账号",
		"../etc":                     "非法本地账号名",
		"alice\nssh-ed25519 AAAA...": "非法本地账号名",
	} {
		err := a.ExecuteAction(context.Background(), Action{Type: "sync_ssh_keys", Username: username, SSHPublicKeys: keys})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("账号 %q：%v，期望包含 %q", username, err, want)
		}
	}
}

// 控制器把“清空”编码为 []，缺少字段则是 nil：两者在节点上必须可区分。
func TestSSHPublicKeysPayloadDistinguishesClearFromMissing(t *testing.T) {
	var resp ControllerResponse
	if err := json.Unmarshal([]byte(`{"actions":[{"type":"sync_ssh_keys","username":"alice","ssh_public_keys":[]},{"type":"sync_ssh_keys","username":"alice"}]}`), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Actions[0].SSHPublicKeys == nil || resp.Actions[1].SSHPublicKeys != nil {
		t.Fatalf("解码结果：%#v", resp.Actions)
	}
}
