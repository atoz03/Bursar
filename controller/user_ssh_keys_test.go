package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// ---------- 测试公钥 ----------

func testAuthorizedKey(t *testing.T, pub any) string {
	t.Helper()
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func testEd25519AuthorizedKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testAuthorizedKey(t, pub)
}

func testRSAAuthorizedKey(t *testing.T, bits int) string {
	t.Helper()
	// Go 1.24 起默认拒绝生成 1024 位以下的密钥；这里最小只用 1024 位。
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return testAuthorizedKey(t, &key.PublicKey)
}

// testWireKey 直接编码一把公钥，用于 sk-*、DSA 与证书等不便生成的类型。
func testWireKey(lineType string, fields ...any) string {
	blob := []byte{}
	for _, f := range fields {
		blob = append(blob, ssh.Marshal(struct{ V []byte }{[]byte(fmt.Sprint(f))})...)
	}
	return lineType + " " + base64.StdEncoding.EncodeToString(blob)
}

// ---------- 校验 ----------

func TestParseUserSSHPublicKeyAccepts(t *testing.T) {
	ed := testEd25519AuthorizedKey(t)
	cases := map[string]string{
		ssh.KeyAlgoED25519: ed,
		ssh.KeyAlgoRSA:     testRSAAuthorizedKey(t, 2048),
		// sk 公钥：32 字节的 ed25519 点与应用名。
		ssh.KeyAlgoSKED25519: testWireKey(ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKED25519, strings.Repeat("k", 32), "ssh:"),
	}
	for algo, curve := range map[string]elliptic.Curve{ssh.KeyAlgoECDSA256: elliptic.P256(), ssh.KeyAlgoECDSA384: elliptic.P384(), ssh.KeyAlgoECDSA521: elliptic.P521()} {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cases[algo] = testAuthorizedKey(t, &key.PublicKey)
	}
	for algo, line := range cases {
		got, err := parseUserSSHPublicKey("  " + line + " me@laptop \n")
		if err != nil {
			t.Errorf("%s：%v", algo, err)
			continue
		}
		// 规范形式不含注释与首尾空白，因此节点侧只会收到“类型 base64”。
		if got.Type != algo || got.Canonical != line || got.Comment != "me@laptop" || !strings.HasPrefix(got.Fingerprint, "SHA256:") {
			t.Errorf("%s：%+v", algo, got)
		}
	}
	parsed, _ := parseUserSSHPublicKey(ed + " a b\tc")
	again, _ := parseUserSSHPublicKey(strings.Replace(ed, " ", "\t", 1))
	if parsed.Canonical != again.Canonical || parsed.Fingerprint != again.Fingerprint {
		t.Fatalf("注释与分隔符不影响指纹：%+v %+v", parsed, again)
	}
}

func TestParseUserSSHPublicKeyRejects(t *testing.T) {
	ed, other := testEd25519AuthorizedKey(t), testEd25519AuthorizedKey(t)
	encoded := strings.TrimPrefix(ed, "ssh-ed25519 ")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "me")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ raw, reason string }{
		"空内容":         {" \n ", "invalid_public_key"},
		"OpenSSH 私钥":  {string(pem.EncodeToMemory(block)), "private_key_rejected"},
		"单行私钥标记":      {"-----BEGIN RSA PRIVATE KEY-----", "private_key_rejected"},
		"PuTTY 私钥":    {"PuTTY-User-Key-File-3: ssh-ed25519", "private_key_rejected"},
		"两把公钥":        {ed + "\n" + other, "invalid_public_key"},
		"回车注入":        {ed + "\r" + other, "invalid_public_key"},
		"伪造托管标记":      {ed + "\n# END GPU-OPS MANAGED KEYS", "invalid_public_key"},
		"空字符":         {ed + " a\x00b", "invalid_public_key"},
		"转义字符":        {ed + " \x1b[31m", "invalid_public_key"},
		"command 选项":  {`command="/bin/sh" ` + ed, "invalid_public_key"},
		"from 选项":     {`from="*" ` + ed, "invalid_public_key"},
		"单个选项":        {"restrict " + ed, "invalid_public_key"},
		"注释行":         {"# " + ed, "invalid_public_key"},
		"DSA":         {testWireKey("ssh-dss", "ssh-dss", "p", "q", "g", "y"), "invalid_public_key"},
		"SSH 证书":      {testWireKey("ssh-ed25519-cert-v01@openssh.com", "ssh-ed25519-cert-v01@openssh.com"), "invalid_public_key"},
		"类型与内容不一致":    {"ssh-rsa " + encoded, "invalid_public_key"},
		"base64 损坏":   {"ssh-ed25519 " + encoded[:20], "invalid_public_key"},
		"缺少内容":        {"ssh-ed25519", "invalid_public_key"},
		"弱 RSA":       {testRSAAuthorizedKey(t, 1024), "invalid_public_key"},
		"RFC4716 格式":  {"---- BEGIN SSH2 PUBLIC KEY ----\nAAAA\n---- END SSH2 PUBLIC KEY ----", "invalid_public_key"},
		"过长":          {ed + " " + strings.Repeat("x", sshKeyMaxInputBytes), "invalid_public_key"},
		"known_hosts": {"host.example " + ed, "invalid_public_key"},
	} {
		got, err := parseUserSSHPublicKey(tc.raw)
		var we *workspaceError
		if err == nil || got != (parsedSSHKey{}) {
			t.Errorf("%s：应被拒绝，得到 %+v", name, got)
		} else if we, _ = err.(*workspaceError); we == nil || we.Reason != tc.reason || we.Status != http.StatusBadRequest {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 指纹要与用户在本机用 ssh-keygen 看到的一致；同一对密钥的私钥文件必须被拒绝。
func TestParseUserSSHPublicKeyMatchesOpenSSH(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("未安装 ssh-keygen")
	}
	for _, args := range [][]string{{"ed25519"}, {"ecdsa", "-b", "256"}, {"ecdsa", "-b", "384"}, {"ecdsa", "-b", "521"}, {"rsa", "-b", "2048"}} {
		name := strings.Join(args, "")
		path := filepath.Join(t.TempDir(), "id")
		if out, err := exec.Command(keygen, append([]string{"-q", "-N", "", "-C", "me@laptop", "-f", path, "-t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s：生成密钥失败：%v %s", name, err, out)
		}
		pub, err := os.ReadFile(path + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		listed, err := exec.Command(keygen, "-l", "-f", path+".pub").Output()
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseUserSSHPublicKey(string(pub))
		if err != nil || got.Comment != "me@laptop" || !slices.Contains(strings.Fields(string(listed)), got.Fingerprint) {
			t.Errorf("%s：%+v err=%v，ssh-keygen：%s", name, got, err, listed)
		}
		private, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseUserSSHPublicKey(string(private)); err == nil || !strings.Contains(err.Error(), "私钥") {
			t.Errorf("%s：私钥应被拒绝，err=%v", name, err)
		}
	}
}

func TestSSHKeyLabel(t *testing.T) {
	parsed := parsedSSHKey{Type: "ssh-ed25519", Comment: "me@laptop"}
	for in, want := range map[string]string{
		"  工作站 ":                  "工作站",
		"":                        "me@laptop",
		"a\nb":                    "a b",
		strings.Repeat("长", 80):   strings.Repeat("长", sshKeyLabelMaxRunes),
		"\x00":                    "me@laptop",
		"<script>alert</script>!": "<script>alert</script>!", // 只按纯文本展示，前端负责转义
	} {
		if got := sshKeyLabel(in, parsed); got != want {
			t.Errorf("sshKeyLabel(%q)=%q，期望 %q", in, got, want)
		}
	}
	if got := sshKeyLabel("", parsedSSHKey{Type: "ssh-ed25519"}); got != "ssh-ed25519" {
		t.Errorf("没有名称与注释时用类型：%q", got)
	}
}

// ---------- 同步状态 ----------

func TestBuildSSHKeySyncTargetStates(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, beijingLocation)
	ago := func(m int) *time.Time { v := now.Add(-time.Duration(m) * time.Minute); return &v }
	base := sshKeySyncRecord{NodeID: "60009", LocalUsername: "la", Node: NodeStatus{LastSeenAt: now, IntervalSeconds: 60}}
	with := func(edit func(r *sshKeySyncRecord)) sshKeySyncRecord { r := base; edit(&r); return r }
	synced := func(r *sshKeySyncRecord) {
		r.JobStatus, r.JobUpdatedAt, r.SyncedByMe, r.SyncedKeys, r.SyncedAt = "succeeded", ago(30), true, []string{"k1", "k2"}, ago(30)
	}
	for name, tc := range map[string]struct {
		record  sshKeySyncRecord
		current []string
		state   string
		keys    int
		errPart string
	}{
		"从未同步":         {base, []string{"k1"}, sshKeySyncNever, 0, ""},
		"已同步（与顺序无关）":   {with(synced), []string{"k2", "k1"}, sshKeySyncSynced, 2, ""},
		"新增公钥后":        {with(synced), []string{"k1", "k2", "k3"}, sshKeySyncOutdated, 2, ""},
		"删除公钥后":        {with(synced), []string{"k1"}, sshKeySyncOutdated, 2, ""},
		"替换公钥后":        {with(synced), []string{"k1", "k3"}, sshKeySyncOutdated, 2, ""},
		"等待执行":         {with(func(r *sshKeySyncRecord) { synced(r); r.JobStatus = "pending" }), []string{"k1"}, sshKeySyncQueued, 2, ""},
		"重试中显示上次错误":    {with(func(r *sshKeySyncRecord) { r.JobStatus, r.JobError = "leased", "磁盘已满" }), []string{"k1"}, sshKeySyncQueued, 0, "磁盘已满"},
		"失败":           {with(func(r *sshKeySyncRecord) { r.JobStatus, r.JobError = "failed", ".ssh 是符号链接" }), []string{"k1"}, sshKeySyncFailed, 0, "符号链接"},
		"旧版 Agent":     {with(func(r *sshKeySyncRecord) { r.JobStatus, r.JobError = "failed", "未知 action.type：sync_ssh_keys" }), nil, sshKeySyncFailed, 0, "版本过旧"},
		"任务被取消后看上次结果":  {with(func(r *sshKeySyncRecord) { synced(r); r.JobStatus = "cancelled" }), []string{"k1", "k2"}, sshKeySyncSynced, 2, ""},
		"同步后账号被重新开通":   {with(func(r *sshKeySyncRecord) { synced(r); r.RewrittenAt = ago(5) }), []string{"k1", "k2"}, sshKeySyncOutdated, 0, ""},
		"开通在同步之前":      {with(func(r *sshKeySyncRecord) { synced(r); r.RewrittenAt = ago(60) }), []string{"k1", "k2"}, sshKeySyncSynced, 2, ""},
		"最近一次是前任用户的同步": {with(func(r *sshKeySyncRecord) { synced(r); r.JobStatus, r.SyncedByMe = "", false }), []string{"k1", "k2"}, sshKeySyncNever, 0, ""},
		"清空并已同步":       {with(func(r *sshKeySyncRecord) { synced(r); r.SyncedKeys = []string{} }), nil, sshKeySyncSynced, 0, ""},
	} {
		got := buildSSHKeySyncTarget(tc.record, tc.current, now)
		if got.State != tc.state || got.KeyCount != tc.keys || !strings.Contains(got.LastError, tc.errPart) || (tc.errPart == "" && got.LastError != "") || !got.NodeOnline {
			t.Errorf("%s：%+v，期望 %s / %d 把", name, got, tc.state, tc.keys)
		}
	}
	if got := buildSSHKeySyncTarget(with(func(r *sshKeySyncRecord) { r.Node.LastSeenAt = now.Add(-time.Hour) }), nil, now); got.NodeOnline {
		t.Error("一小时没有心跳的节点应显示离线")
	}
}

// 清空与缺失在任务内容里必须可区分：Agent 把缺失当作错误，把 [] 当作移除托管区块。
func TestSSHKeySyncPayloadKeepsEmptyList(t *testing.T) {
	raw, err := json.Marshal(Action{Type: sshKeySyncActionType, Username: "la", SSHPublicKeys: []string{}})
	if err != nil || !strings.Contains(string(raw), `"ssh_public_keys":[]`) {
		t.Fatalf("空列表必须编码为 []：%s %v", raw, err)
	}
	if keys := sshKeysFromPayload(string(raw)); keys == nil || len(keys) != 0 {
		t.Fatalf("从数据库读回后仍是非 nil 的空列表：%#v", keys)
	}
	raw, _ = json.Marshal(Action{Type: "notify", Username: "la"})
	if strings.Contains(string(raw), "ssh_public_keys") {
		t.Fatalf("其他动作不应带这个字段：%s", raw)
	}
}

// ---------- 接口 ----------

type fakeSSHKeyBackend struct {
	mu      sync.Mutex
	ws      *wsFakeBackend
	keys    []UserSSHKey
	nextID  int64
	syncs   [][]string // 每次排入同步时的“节点/本地账号”
	records map[string][]sshKeySyncRecord
}

var _ sshKeyBackend = (*fakeSSHKeyBackend)(nil)

func (f *fakeSSHKeyBackend) ListUserSSHKeys(_ context.Context, username string) ([]UserSSHKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []UserSSHKey{}
	for _, k := range f.keys {
		if k.BillingUsername == username {
			out = append(out, k)
		}
	}
	return out, nil
}

func (f *fakeSSHKeyBackend) ListSSHKeySyncRecords(ctx context.Context, username string) ([]sshKeySyncRecord, error) {
	rows, _ := f.ws.ListUserNodeMappings(ctx, username)
	out := []sshKeySyncRecord{}
	for _, r := range rows {
		out = append(out, sshKeySyncRecord{NodeID: r.NodeID, LocalUsername: r.LocalUsername})
	}
	return out, nil
}

func (f *fakeSSHKeyBackend) QueueUserSSHKeySync(ctx context.Context, username string, nodeIDs []string) (int, error) {
	rows, _ := f.ws.ListUserNodeMappings(ctx, username)
	want := wsStringSet(nodeIDs)
	targets := []string{}
	for _, r := range rows {
		if len(nodeIDs) == 0 || want[r.NodeID] {
			targets = append(targets, r.NodeID+"/"+r.LocalUsername)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncs = append(f.syncs, targets)
	return len(targets), nil
}

func (f *fakeSSHKeyBackend) AddUserSSHKey(ctx context.Context, in UserSSHKey, sync bool, now time.Time, check func(int, bool) error) (UserSSHKey, int, error) {
	mine, _ := f.ListUserSSHKeys(ctx, in.BillingUsername)
	duplicate := false
	for _, k := range mine {
		duplicate = duplicate || k.Fingerprint == in.Fingerprint
	}
	if err := check(len(mine), duplicate); err != nil {
		return UserSSHKey{}, 0, err
	}
	f.mu.Lock()
	f.nextID++
	in.ID, in.CreatedAt, in.UpdatedAt = f.nextID, now, now
	f.keys = append(f.keys, in)
	f.mu.Unlock()
	queued := 0
	if sync {
		queued, _ = f.QueueUserSSHKeySync(ctx, in.BillingUsername, nil)
	}
	return in, queued, nil
}

func (f *fakeSSHKeyBackend) DeleteUserSSHKey(ctx context.Context, username string, id int64, sync bool) (UserSSHKey, int, error) {
	f.mu.Lock()
	for i, k := range f.keys {
		if k.ID == id && k.BillingUsername == username {
			f.keys = append(f.keys[:i], f.keys[i+1:]...)
			f.mu.Unlock()
			queued := 0
			if sync {
				queued, _ = f.QueueUserSSHKeySync(ctx, username, nil)
			}
			return k, queued, nil
		}
	}
	f.mu.Unlock()
	return UserSSHKey{}, 0, sql.ErrNoRows
}

func newSSHKeyEnv(t *testing.T) (*wsEnv, *fakeSSHKeyBackend) {
	t.Helper()
	e := newWSEnv(t)
	b := &fakeSSHKeyBackend{ws: e.fb}
	e.s.sshKeyStore = b
	return e, b
}

func TestUserSSHKeysAddListDeleteSync(t *testing.T) {
	e, b := newSSHKeyEnv(t)
	e.fb.mapUser("60009", "la", "alice")
	e.fb.mapUser("60010", "la2", "alice")
	e.fb.mapUser("60010", "lb", "bob")
	line := testEd25519AuthorizedKey(t)
	add := func(user, key, label string, sync bool) wsCall {
		return wsCall{method: http.MethodPost, path: "/api/user/ssh-keys", user: user, body: map[string]any{"public_key": key, "label": label, "sync": sync}}
	}

	w := e.do(add("alice", line+" me@laptop\n", "", false))
	wsExpect(t, w, http.StatusOK, "")
	created := wsDecode[struct {
		Key    UserSSHKey `json:"key"`
		Queued int        `json:"queued"`
	}](t, w)
	if created.Queued != 0 || len(b.syncs) != 0 || created.Key.Label != "me@laptop" || created.Key.PublicKey != line || created.Key.KeyType != "ssh-ed25519" {
		t.Fatalf("默认只保存、不同步：%+v %v", created, b.syncs)
	}
	wsExpect(t, e.do(add("alice", line, "again", true)), http.StatusConflict, "ssh_key_duplicate")
	wsExpect(t, e.do(add("alice", "not a key", "", true)), http.StatusBadRequest, "invalid_public_key")
	if len(b.syncs) != 0 {
		t.Fatalf("失败的请求不能触发同步：%v", b.syncs)
	}
	wsExpect(t, e.do(add("bob", line, "", false)), http.StatusOK, "") // 唯一性按用户计算

	wsExpect(t, e.do(add("alice", testEd25519AuthorizedKey(t), "desktop", true)), http.StatusOK, "")
	if want := [][]string{{"60009/la", "60010/la2"}}; !reflect.DeepEqual(b.syncs, want) {
		t.Fatalf("只同步本人绑定的账号：%v", b.syncs)
	}

	w = e.do(wsCall{method: http.MethodGet, path: "/api/user/ssh-keys", user: "alice"})
	wsExpect(t, w, http.StatusOK, "")
	list := wsDecode[struct {
		Keys    []UserSSHKey           `json:"keys"`
		MaxKeys int                    `json:"max_keys"`
		Targets []UserSSHKeySyncTarget `json:"targets"`
	}](t, w)
	if len(list.Keys) != 2 || list.MaxKeys != sshKeyMaxPerUser || len(list.Targets) != 2 || list.Targets[0].State != sshKeySyncNever {
		t.Fatalf("列表：%s", w.Body.String())
	}

	sync := func(user string, body any) wsCall {
		return wsCall{method: http.MethodPost, path: "/api/user/ssh-keys/sync", user: user, body: body}
	}
	wsExpect(t, e.do(sync("alice", nil)), http.StatusOK, "")
	wsExpect(t, e.do(sync("alice", map[string]any{"node_ids": []string{"60010"}})), http.StatusOK, "")
	if got := b.syncs[len(b.syncs)-2:]; !reflect.DeepEqual(got, [][]string{{"60009/la", "60010/la2"}, {"60010/la2"}}) {
		t.Fatalf("全部 / 指定节点：%v", got)
	}
	before := len(b.syncs)
	wsExpect(t, e.do(sync("alice", map[string]any{"node_ids": []string{"60010", "60099"}})), http.StatusForbidden, "node_not_mapped")
	wsExpect(t, e.do(sync("carol", nil)), http.StatusConflict, "ssh_key_no_targets")
	wsExpect(t, e.do(sync("alice", "[")), http.StatusBadRequest, "")
	if len(b.syncs) != before {
		t.Fatalf("被拒绝的请求不能排入任务：%v", b.syncs)
	}

	del := func(user, path string) wsCall {
		return wsCall{method: http.MethodDelete, path: "/api/user/ssh-keys/" + path, user: user}
	}
	wsExpect(t, e.do(del("bob", fmt.Sprint(created.Key.ID))), http.StatusNotFound, "not_found")
	wsExpect(t, e.do(del("alice", fmt.Sprintf("%d?sync=1", created.Key.ID))), http.StatusOK, "")
	if len(b.syncs) != before+1 {
		t.Fatalf("删除时可以随即同步：%v", b.syncs)
	}
	wsExpect(t, e.do(del("alice", fmt.Sprint(created.Key.ID))), http.StatusNotFound, "not_found")
	wsExpect(t, e.do(del("alice", "abc")), http.StatusBadRequest, "")
}

func TestUserSSHKeysCap(t *testing.T) {
	e, _ := newSSHKeyEnv(t)
	for i := range sshKeyMaxPerUser + 1 {
		w := e.do(wsCall{method: http.MethodPost, path: "/api/user/ssh-keys", user: "alice", body: map[string]any{"public_key": testEd25519AuthorizedKey(t)}})
		if i < sshKeyMaxPerUser {
			wsExpect(t, w, http.StatusOK, "")
		} else {
			wsExpect(t, w, http.StatusConflict, "ssh_key_limit_reached")
		}
	}
}

func TestDurableActionsRejectUnknownTypes(t *testing.T) {
	for _, actionType := range []string{"", "kill_process", "create_local_account' OR 1=1 --"} {
		if _, err := queueNodeActionTx(context.Background(), nil, "n", "l", "b", Action{Type: actionType, Username: "l"}); err == nil || !strings.Contains(err.Error(), "不支持持久化") {
			t.Errorf("%q 应被拒绝：%v", actionType, err)
		}
	}
}
