package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// fakeSSHNotices 按节点返回固定内容，并记录被查询过的节点。
type fakeSSHNotices struct {
	users   map[string][]AgentSSHNoticeUser
	err     error
	queried []string
}

func (f *fakeSSHNotices) ListNodeSSHNotices(_ context.Context, nodeID string) ([]AgentSSHNoticeUser, error) {
	f.queried = append(f.queried, nodeID)
	return f.users[nodeID], f.err
}

func testSSHNoticeUser(local string, unread int, titles ...string) AgentSSHNoticeUser {
	u := AgentSSHNoticeUser{LocalUsername: local, UnreadCount: unread}
	for i, title := range titles {
		u.Notices = append(u.Notices, AgentSSHNotice{
			ID: int64(i + 1), Priority: NotifyPriorityHigh, EventType: NotifyEventUserPointsLowBalance, Title: title, Body: "正文",
			LinkPath: "/user/balance", CreatedAt: time.Date(2026, 12, 21, 6, 30, 0, 0, time.UTC).In(beijingLocation),
		})
	}
	return u
}

// getSSHNotices 向 h 发一次请求；headers 依次是名称与值。
func getSSHNotices(t *testing.T, h http.Handler, nodeID string, token string, headers ...string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/agent/ssh-notices?node_id="+nodeID, nil)
	if token != "" {
		req.Header.Set("X-Agent-Token", token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func readTestBody(t *testing.T, res *http.Response) string {
	t.Helper()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAgentSSHNoticesAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		enforce bool
		nodeID  string
		token   string
		want    int
	}{
		{"没有 token", true, "60001", "", http.StatusUnauthorized},
		{"未知 token", true, "60001", "nope", http.StatusUnauthorized},
		{"其他节点的 token", true, "60001", "node-60002-token", http.StatusUnauthorized},
		{"强制节点 token 时的全局 token", true, "60001", "global-token", http.StatusUnauthorized},
		{"本节点的 token", true, "60001", "node-60001-token", http.StatusOK},
		{"未强制时的全局 token", false, "60001", "global-token", http.StatusOK},
		{"轮换期的旧 token", false, "60001", "legacy-token", http.StatusOK},
		{"未强制时其他节点的 token", false, "60001", "node-60002-token", http.StatusUnauthorized},
		{"缺少 node_id", true, "", "node-60001-token", http.StatusBadRequest},
		{"node_id 只有空白", true, "%20", "node-60001-token", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAgentAuthTestServer(tc.enforce)
			backend := &fakeSSHNotices{}
			s.sshNoticeStore = backend
			res := getSSHNotices(t, s.RouterInternal(), tc.nodeID, tc.token)
			if res.StatusCode != tc.want {
				t.Fatalf("状态码 %d，期望 %d：%s", res.StatusCode, tc.want, readTestBody(t, res))
			}
			if queried := len(backend.queried) > 0; queried != (tc.want == http.StatusOK) {
				t.Fatalf("鉴权或参数不通过时不应查询消息：%v", backend.queried)
			}
		})
	}
}

func TestAgentSSHNoticesPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := newAgentAuthTestServer(true)
	s.cfg.PublicBaseURL = "https://gpu.example.com"
	s.sshNoticeClock = func() time.Time { return time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC) }
	user := testSSHNoticeUser("alice", 7, "余额不足")
	user.HasRealtimeChannel, user.HasNotificationEmail = true, true
	s.sshNoticeStore = &fakeSSHNotices{users: map[string][]AgentSSHNoticeUser{"60001": {user}}}
	router := s.RouterInternal()

	res := getSSHNotices(t, router, "60001", "node-60001-token")
	want := `{"node_id":"60001","public_base_url":"https://gpu.example.com","generated_at":"2026-12-21T15:00:00+08:00",` +
		`"users":[{"local_username":"alice","unread_count":7,"has_realtime_channel":true,"has_notification_email":true,"notices":[` +
		`{"id":1,"priority":"high","event_type":"user.points.low_balance","title":"余额不足","body":"正文","link_path":"/user/balance",` +
		`"created_at":"2026-12-21T14:30:00+08:00"}]}]}`
	if got := readTestBody(t, res); got != want {
		t.Fatalf("响应：\n%s\n期望：\n%s", got, want)
	}
	if ct, cc := res.Header.Get("Content-Type"), res.Header.Get("Cache-Control"); ct != "application/json; charset=utf-8" || cc != "private, no-cache" {
		t.Fatalf("Content-Type=%q Cache-Control=%q", ct, cc)
	}

	// 没有未读消息时 users 是空数组，不是 null。
	if got := readTestBody(t, getSSHNotices(t, router, "60002", "node-60002-token")); !strings.Contains(got, `"users":[]`) {
		t.Fatalf("空列表：%s", got)
	}
}

func TestAgentSSHNoticesETag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	backend := &fakeSSHNotices{users: map[string][]AgentSSHNoticeUser{
		"60001": {testSSHNoticeUser("alice", 1, "第一条")},
		"60002": {testSSHNoticeUser("alice", 1, "第一条")},
	}}
	s := newAgentAuthTestServer(true)
	s.sshNoticeStore = backend
	s.sshNoticeClock = func() time.Time { return now }
	router := s.RouterInternal()

	first := getSSHNotices(t, router, "60001", "node-60001-token")
	etag := first.Header.Get("ETag")
	if first.StatusCode != http.StatusOK || !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("首次请求：状态码 %d，ETag %q", first.StatusCode, etag)
	}

	// 时间前进不算内容变化。
	now = now.Add(time.Minute)
	res := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
	if body := readTestBody(t, res); res.StatusCode != http.StatusNotModified || body != "" || res.Header.Get("ETag") != etag {
		t.Fatalf("内容不变时：状态码 %d，ETag %q，正文 %q", res.StatusCode, res.Header.Get("ETag"), body)
	}
	if other := getSSHNotices(t, router, "60002", "node-60002-token").Header.Get("ETag"); other == etag {
		t.Fatal("不同节点的 ETag 不应相同")
	}
	// 鉴权先于 304：内容相同也不能用别的 token 取到。
	if res := getSSHNotices(t, router, "60001", "node-60002-token", "If-None-Match", etag); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token 不匹配时：状态码 %d", res.StatusCode)
	}

	previous := etag
	for _, change := range []struct {
		name  string
		apply func()
	}{
		{"新消息", func() {
			backend.users["60001"] = []AgentSSHNoticeUser{testSSHNoticeUser("alice", 2, "第二条", "第一条")}
		}},
		{"绑定实时通道", func() { backend.users["60001"][0].HasRealtimeChannel = true }},
		{"绑定通知邮箱", func() { backend.users["60001"][0].HasNotificationEmail = true }},
		{"只有未读数变化", func() { backend.users["60001"][0].UnreadCount = 9 }},
		{"全部已读", func() { backend.users["60001"] = nil }},
		{"更换对外地址", func() { s.cfg.PublicBaseURL = "https://gpu.example.com" }},
	} {
		change.apply()
		res := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", previous)
		current := res.Header.Get("ETag")
		if res.StatusCode != http.StatusOK || current == previous {
			t.Fatalf("%s：状态码 %d，ETag %q → %q", change.name, res.StatusCode, previous, current)
		}
		previous = current
	}
}

// 未配置 internal_listen_addr 时 Agent 走 Web 端口，那里外层有 gzip；Go 客户端默认声明接受 gzip。
func TestAgentSSHNoticesThroughWebRouter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := newAgentAuthTestServer(true)
	s.sshNoticeStore = &fakeSSHNotices{users: map[string][]AgentSSHNoticeUser{
		"60001": {testSSHNoticeUser("alice", 5, strings.Repeat("长标题", 200), strings.Repeat("长标题", 200))},
	}}
	router := s.RouterWeb()

	res := getSSHNotices(t, router, "60001", "node-60001-token", "Accept-Encoding", "gzip")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("状态码 %d，Content-Encoding %q", res.StatusCode, res.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var got AgentSSHNoticesResponse
	if err := json.NewDecoder(zr).Decode(&got); err != nil || len(got.Users) != 1 || got.Users[0].UnreadCount != 5 {
		t.Fatalf("解压后：%+v err=%v", got, err)
	}
	res = getSSHNotices(t, router, "60001", "node-60001-token", "Accept-Encoding", "gzip", "If-None-Match", res.Header.Get("ETag"))
	if body := readTestBody(t, res); res.StatusCode != http.StatusNotModified || body != "" {
		t.Fatalf("状态码 %d，正文 %q", res.StatusCode, body)
	}
}

func TestAgentSSHNoticesErrorsAndStandby(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := newAgentAuthTestServer(true)
	router := s.RouterInternal()
	if res := getSSHNotices(t, router, "60001", "node-60001-token"); res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("没有数据库时：状态码 %d", res.StatusCode)
	}

	// 出错时不能返回看似有效的空列表：Agent 会据此删掉所有人的横幅。
	backend := &fakeSSHNotices{err: errors.New("connection refused")}
	s.sshNoticeStore = backend
	res := getSSHNotices(t, router, "60001", "node-60001-token")
	if body := readTestBody(t, res); res.StatusCode != http.StatusInternalServerError || strings.Contains(body, "users") || res.Header.Get("ETag") != "" {
		t.Fatalf("查询失败时：状态码 %d，ETag %q，正文 %s", res.StatusCode, res.Header.Get("ETag"), body)
	}

	backend.err = nil
	s.cfg.HAEnabled, s.cfg.HARole = true, "standby"
	if res := getSSHNotices(t, router, "60001", "node-60001-token"); res.StatusCode != http.StatusOK {
		t.Fatalf("HA 备机上应正常只读服务：状态码 %d", res.StatusCode)
	}
}

func TestNormalizePublicBaseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                "",
		"  ":                              "",
		"https://gpu.example.com":         "https://gpu.example.com",
		" https://gpu.example.com/ ":      "https://gpu.example.com",
		"http://10.0.0.5:8080":            "http://10.0.0.5:8080",
		"HTTPS://gpu.example.com/portal/": "https://gpu.example.com/portal",
	} {
		if got, err := normalizePublicBaseURL(raw); err != nil || got != want {
			t.Fatalf("normalizePublicBaseURL(%q)=%q err=%v，期望 %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"gpu.example.com", "//gpu.example.com", "https://", "https://:8443", "ftp://gpu.example.com", "javascript:alert(1)",
		"https://user:pass@gpu.example.com", "https://gpu.example.com/?a=1", "https://gpu.example.com/#x", "https://gpu.example.com/\x1b[31m",
	} {
		if got, err := normalizePublicBaseURL(raw); err == nil {
			t.Fatalf("应拒绝 %q，得到 %q", raw, got)
		}
	}
}
