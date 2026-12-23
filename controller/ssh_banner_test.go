package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ---------- 测试替身 ----------

type fakeSSHBannerStore struct {
	mu       sync.Mutex
	settings SSHBannerSettings
	saves    int
}

func (f *fakeSSHBannerStore) LoadSSHBannerSettings(context.Context) (SSHBannerSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.settings
	out.PolicyLines = append([]string{}, f.settings.PolicyLines...)
	out.SkipUsers = append([]string{}, f.settings.SkipUsers...)
	return out, nil
}

func (f *fakeSSHBannerStore) SaveSSHBannerSettings(_ context.Context, settings SSHBannerSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	settings.PolicyLines = append([]string{}, settings.PolicyLines...)
	settings.SkipUsers = append([]string{}, settings.SkipUsers...)
	f.settings = settings
	f.saves++
	return nil
}

type sshBannerEnv struct {
	t      *testing.T
	s      *Server
	fb     *fakeSSHBannerStore
	router http.Handler
	audits *auditRecorder
}

var sshBannerTestNow = time.Date(2026, 12, 21, 12, 0, 0, 0, beijingLocation)

func newSSHBannerEnv(t *testing.T) *sshBannerEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token"}, nil)
	fb := &fakeSSHBannerStore{settings: defaultSSHBannerSettings()}
	audits := &auditRecorder{}
	s.sshBannerStore = fb
	s.auditSink = audits.record
	s.auditClock = func() time.Time { return sshBannerTestNow }

	r := gin.New()
	auth := func(c *gin.Context) {
		user := strings.TrimSpace(c.GetHeader("X-Test-User"))
		role := strings.TrimSpace(c.GetHeader("X-Test-Role"))
		if user == "" || role == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		perms, _ := strconv.ParseUint(strings.TrimSpace(c.GetHeader("X-Test-Perms")), 10, 32)
		c.Set("auth_user", user)
		c.Set("auth_role", role)
		c.Set("auth_perms", uint32(perms))
		c.Next()
	}
	admin := r.Group("/api/admin")
	admin.Use(auth)
	admin.Use(s.adminAuditMiddleware())
	s.registerSSHBannerAdminRoutes(admin)
	return &sshBannerEnv{t: t, s: s, fb: fb, router: r, audits: audits}
}

func (e *sshBannerEnv) call(method, path string, body any, user, role string) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else if raw, ok := body.(string); ok {
		reader = bytes.NewReader([]byte(raw))
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	req.Header.Set("X-Test-Role", role)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func (e *sshBannerEnv) admin(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call(method, path, body, "root", "admin")
}

func sshBannerDecode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON：%v，原文：%s", err, w.Body.String())
	}
	return out
}

func sshBannerExpect(t *testing.T, w *httptest.ResponseRecorder, code int, reason string) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("期望 HTTP %d，实际 %d：%s", code, w.Code, w.Body.String())
	}
	if reason == "" {
		return
	}
	body := sshBannerDecode[map[string]any](t, w)
	if got, _ := body["reason"].(string); got != reason {
		t.Fatalf("期望 reason=%q，实际 %q：%s", reason, got, w.Body.String())
	}
}

// ---------- 管理端设置 ----------

func TestAdminSSHBannerSettingsDefaultsAndUpdate(t *testing.T) {
	e := newSSHBannerEnv(t)

	// 默认值：未开启、标题 Bursar、保留核心提醒并引用统一通知渠道、显示节假日、不跳过任何账号。
	got := sshBannerDecode[SSHBannerSettings](t, e.admin(http.MethodGet, "/api/admin/ssh-banner/settings", nil))
	defaults := defaultSSHBannerSettings()
	if got.Enabled || !got.ShowHoliday || got.Title != defaults.Title || strings.Join(got.SkipUsers, ",") != "" ||
		strings.Join(got.PolicyLines, "\n") != strings.Join(defaults.PolicyLines, "\n") {
		t.Fatalf("默认设置：%+v", got)
	}
	if got.Theme != sshBannerDefaultTheme || got.Subtitle != sshBannerDefaultSubtitle || got.ASCIIArt != sshBannerDefaultASCIIArt {
		t.Fatalf("默认外观设置：theme=%q subtitle=%q ascii_art=%q", got.Theme, got.Subtitle, got.ASCIIArt)
	}
	if !strings.Contains(strings.Join(got.PolicyLines, "\n"), "通知渠道") || !strings.Contains(strings.Join(got.PolicyLines, "\n"), "/mnt") {
		t.Fatalf("默认提醒应包含统一通知渠道与 /mnt：%v", got.PolicyLines)
	}

	// 普通用户不能读写设置。
	sshBannerExpect(t, e.call(http.MethodGet, "/api/admin/ssh-banner/settings", nil, "alice", "user"), http.StatusForbidden, "")
	sshBannerExpect(t, e.call(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{"enabled": true}, "alice", "user"), http.StatusForbidden, "")

	// 空请求不合法。
	sshBannerExpect(t, e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{}), http.StatusBadRequest, "")
	sshBannerExpect(t, e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", "not-json"), http.StatusBadRequest, "")

	// 只修改出现的字段，并整理格式。
	w := e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{
		"enabled":      true,
		"title":        "  Bursar GPU  集群  ",
		"theme":        " PINK ",
		"subtitle":     "  集群提醒  ",
		"ascii_art":    "██╗\n╚═╝",
		"policy_lines": []string{"  规则一  ", "", "规则二"},
		"show_holiday": false,
		"skip_users":   []string{"root", "alice", "root", "bob, carol"},
	})
	sshBannerExpect(t, w, http.StatusOK, "")
	got = sshBannerDecode[SSHBannerSettings](t, w)
	if !got.Enabled || got.Title != "Bursar GPU 集群" || got.ShowHoliday || got.Theme != "pink" || got.Subtitle != "集群提醒" || got.ASCIIArt != "██╗\n╚═╝" ||
		strings.Join(got.PolicyLines, "|") != "规则一|规则二" || strings.Join(got.SkipUsers, ",") != "root,alice,bob,carol" {
		t.Fatalf("保存后的设置：%+v", got)
	}
	if e.fb.saves != 1 || e.fb.settings.Title != got.Title {
		t.Fatalf("没有写入存储：saves=%d %+v", e.fb.saves, e.fb.settings)
	}

	// 再次只改标题，其余字段保持不变。
	got = sshBannerDecode[SSHBannerSettings](t, e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{"title": "Bursar"}))
	if got.Title != "Bursar" || !got.Enabled || got.ShowHoliday || got.Theme != "pink" ||
		got.Subtitle != "集群提醒" || got.ASCIIArt != "██╗\n╚═╝" || len(got.PolicyLines) != 2 || len(got.SkipUsers) != 4 {
		t.Fatalf("部分更新影响了其他字段：%+v", got)
	}

	entries := make([]AdminAuditEntry, 0)
	for _, entry := range e.audits.all() {
		if entry.Status == "ok" {
			entries = append(entries, entry)
		}
	}
	if len(entries) != 2 {
		t.Fatalf("期望 2 条成功审计，实际 %d：%+v", len(entries), entries)
	}
	entry := entries[0]
	if entry.Action != "ssh_banner.settings_set" || entry.TargetType != "settings" {
		t.Fatalf("审计条目：%+v", entry)
	}
	var before, after SSHBannerSettings
	if raw, ok := entry.Before.(json.RawMessage); !ok || json.Unmarshal(raw, &before) != nil || before.Enabled || before.Title != "Bursar" {
		t.Fatalf("审计修改前：%+v", entry.Before)
	}
	if raw, ok := entry.After.(json.RawMessage); !ok || json.Unmarshal(raw, &after) != nil || !after.Enabled || after.Title != "Bursar GPU 集群" {
		t.Fatalf("审计修改后：%+v", entry.After)
	}
}

func TestAdminSSHBannerSettingsValidation(t *testing.T) {
	e := newSSHBannerEnv(t)
	sshBannerExpect(t, e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{"enabled": true}), http.StatusOK, "")
	before := e.fb.settings

	tooManyLines := make([]string, sshBannerPolicyMaxLines+1)
	for i := range tooManyLines {
		tooManyLines[i] = "规则"
	}
	tooManyUsers := make([]string, sshBannerMaxSkipUsers+1)
	for i := range tooManyUsers {
		tooManyUsers[i] = "u" + strconv.Itoa(i)
	}
	for name, tc := range map[string]struct {
		body   map[string]any
		reason string
	}{
		"标题为空":    {map[string]any{"title": "   "}, "invalid_title"},
		"标题过长":    {map[string]any{"title": strings.Repeat("字", sshBannerTitleMaxRunes+1)}, "invalid_title"},
		"主题不支持":   {map[string]any{"theme": "rainbow"}, "invalid_theme"},
		"副标题过长":   {map[string]any{"subtitle": strings.Repeat("字", sshBannerSubtitleMaxRunes+1)}, "invalid_subtitle"},
		"字符画行数过多": {map[string]any{"ascii_art": strings.Repeat("█\n", sshBannerASCIIArtMaxLines) + "█"}, "invalid_ascii_art"},
		"字符画过宽":   {map[string]any{"ascii_art": strings.Repeat("█", sshBannerASCIIArtMaxCols+1)}, "invalid_ascii_art"},
		"行数过多":    {map[string]any{"policy_lines": tooManyLines}, "invalid_policy_lines"},
		"单行过长":    {map[string]any{"policy_lines": []string{strings.Repeat("字", sshBannerPolicyLineMaxRunes+1)}}, "invalid_policy_lines"},
		"账号不合法":   {map[string]any{"skip_users": []string{"../evil"}}, "invalid_skip_users"},
		"名单过长":    {map[string]any{"skip_users": tooManyUsers}, "invalid_skip_users"},
	} {
		t.Run(name, func(t *testing.T) {
			sshBannerExpect(t, e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", tc.body), http.StatusBadRequest, tc.reason)
		})
	}
	if e.fb.settings.Title != before.Title || e.fb.saves != 1 {
		t.Fatalf("校验失败不应写入：saves=%d %+v", e.fb.saves, e.fb.settings)
	}
}

func TestAdminSSHBannerSettingsSanitization(t *testing.T) {
	e := newSSHBannerEnv(t)
	w := e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{
		"theme":     "  Pink ",
		"subtitle":  "\x1b[31m集群\x07  提醒\x1b[0m",
		"ascii_art": "\x1b[31m██╗\x1b[0m  \r\n╚═╝\t\r\n",
	})
	sshBannerExpect(t, w, http.StatusOK, "")
	got := sshBannerDecode[SSHBannerSettings](t, w)
	if got.Theme != "pink" || got.Subtitle != "集群 提醒" || got.ASCIIArt != "██╗\n╚═╝" {
		t.Fatalf("清理后的设置：%+v", got)
	}
	// 清空字符画是合法的，表示不显示字符画。
	w = e.admin(http.MethodPut, "/api/admin/ssh-banner/settings", map[string]any{"ascii_art": ""})
	sshBannerExpect(t, w, http.StatusOK, "")
	got = sshBannerDecode[SSHBannerSettings](t, w)
	if got.ASCIIArt != "" || got.Theme != "pink" || got.Subtitle != "集群 提醒" {
		t.Fatalf("清空字符画：%+v", got)
	}
}

// ---------- 节点下发 ----------

type bannerTestAgent struct {
	*Server
	notices *fakeSSHNotices
	banner  *fakeSSHBannerStore
}

func newBannerTestAgent(t *testing.T, users map[string][]AgentSSHNoticeUser, settings SSHBannerSettings) *bannerTestAgent {
	t.Helper()
	s := newAgentAuthTestServer(true)
	notices := &fakeSSHNotices{users: users}
	banner := &fakeSSHBannerStore{settings: settings}
	s.sshNoticeStore = notices
	s.sshBannerStore = banner
	return &bannerTestAgent{Server: s, notices: notices, banner: banner}
}

func TestAgentSSHNoticesBanner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	settings := SSHBannerSettings{
		Enabled: true, Title: "Bursar", Theme: "cyan", Subtitle: "集群使用规范与提醒", ASCIIArt: "██╗\n╚═╝",
		PolicyLines: []string{"规则一", "规则二"}, ShowHoliday: true, SkipUsers: []string{"root"},
	}
	a := newBannerTestAgent(t, map[string][]AgentSSHNoticeUser{}, settings)
	a.sshNoticeClock = func() time.Time { return now }
	a.cfg.PublicBaseURL = "https://gpu.example.com"
	router := a.RouterInternal()

	// 没有个人未读消息时也要返回横幅。
	res := getSSHNotices(t, router, "60001", "node-60001-token")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("状态码 %d：%s", res.StatusCode, readTestBody(t, res))
	}
	raw := readTestBody(t, res)
	var got AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.Banner == nil || !got.Banner.Enabled || got.Banner.Title != "Bursar" ||
		got.Banner.Theme != "cyan" || got.Banner.Subtitle != "集群使用规范与提醒" || got.Banner.ASCIIArt != "██╗\n╚═╝" ||
		strings.Join(got.Banner.PolicyLines, "|") != "规则一|规则二" || strings.Join(got.Banner.SkipUsers, ",") != "root" || got.Banner.Holiday != nil {
		t.Fatalf("横幅：%+v", got.Banner)
	}
	if len(got.Users) != 0 || !strings.Contains(raw, `"users":[]`) {
		t.Fatalf("空用户列表：%s", raw)
	}

	// ETag：内容不变返回 304；改横幅设置后 ETag 变化。
	etag := res.Header.Get("ETag")
	second := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
	if second.StatusCode != http.StatusNotModified || readTestBody(t, second) != "" {
		t.Fatalf("内容不变时：状态码 %d", second.StatusCode)
	}
	next := settings
	next.Title = "Bursar GPU"
	a.banner.settings = next
	changed := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
	if changed.StatusCode != http.StatusOK || changed.Header.Get("ETag") == etag {
		t.Fatalf("横幅设置变化后 ETag 应变化：状态码 %d，ETag %q → %q", changed.StatusCode, etag, changed.Header.Get("ETag"))
	}
	etag = changed.Header.Get("ETag")
	for name, mutate := range map[string]func(*SSHBannerSettings){
		"主题":  func(s *SSHBannerSettings) { s.Theme = "pink" },
		"副标题": func(s *SSHBannerSettings) { s.Subtitle = "新的副标题" },
		"字符画": func(s *SSHBannerSettings) { s.ASCIIArt = "██╗" },
	} {
		prev := a.banner.settings
		mutated := prev
		mutate(&mutated)
		a.banner.settings = mutated
		resp := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") == etag {
			t.Fatalf("修改%s后 ETag 应变化：状态码 %d，ETag %q → %q", name, resp.StatusCode, etag, resp.Header.Get("ETag"))
		}
		etag = resp.Header.Get("ETag")
		a.banner.settings = prev
		// 恢复原值后 ETag 也会变化，同步更新以便后续比较。
		restored := getSSHNotices(t, router, "60001", "node-60001-token")
		etag = restored.Header.Get("ETag")
	}

	// 关闭后仍返回 banner（enabled=false），节点据此撤下文件并恢复旧横幅。
	a.banner.settings = SSHBannerSettings{Enabled: false, Title: "Bursar", PolicyLines: []string{}, ShowHoliday: true, SkipUsers: []string{"root"}}
	off := getSSHNotices(t, router, "60001", "node-60001-token")
	var offResp AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(readTestBody(t, off)), &offResp); err != nil {
		t.Fatal(err)
	}
	if offResp.Banner == nil || offResp.Banner.Enabled {
		t.Fatalf("关闭后的横幅：%+v", offResp.Banner)
	}
}

func TestAgentSSHNoticesBannerHoliday(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, beijingLocation)
	settings := SSHBannerSettings{
		Enabled: true, Title: "Bursar", PolicyLines: []string{"规则"}, ShowHoliday: true, SkipUsers: []string{"root"},
	}
	a := newBannerTestAgent(t, map[string][]AgentSSHNoticeUser{}, settings)
	a.sshNoticeClock = func() time.Time { return now }
	a.holidayStore = &fakeHolidayBackend{
		mode: true,
		campaigns: []HolidayCampaign{{
			ID: 1, Name: "双旦连享", PresetKey: "christmas_new_year", StartAt: now.Add(-time.Hour), EndAt: now.Add(time.Hour), Enabled: true,
			DiscountEnabled: true, DiscountRate: 0.5, AutoApprovePointsRequests: true, AutoApproveMaxAmount: 100,
			AtmosphereEffect: "auto", Note: "节假日自动审批：双旦连享",
		}},
	}
	router := a.RouterInternal()

	first := getSSHNotices(t, router, "60001", "node-60001-token")
	raw := readTestBody(t, first)
	for _, forbidden := range []string{"auto_approve", "秒批", "system:holiday", "节假日自动审批", "autoApprove"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("横幅响应泄露了自动审批信息 %q：%s", forbidden, raw)
		}
	}
	var got AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	h := got.Banner.Holiday
	if h == nil || h.Name != "双旦连享" || !h.DiscountEnabled || h.DiscountRate != 0.5 ||
		!h.StartAt.Equal(now.Add(-time.Hour)) || !h.EndAt.Equal(now.Add(time.Hour)) || h.AtmosphereEffect != "snow" {
		t.Fatalf("活动信息：%+v", h)
	}
	etag := first.Header.Get("ETag")

	// 氛围特效变化时 ETag 应随之变化，节点才能及时换用新的节日图形。
	a.holidayStore.(*fakeHolidayBackend).campaigns[0].AtmosphereEffect = "confetti"
	changed := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
	if changed.StatusCode != http.StatusOK || changed.Header.Get("ETag") == etag {
		t.Fatalf("特效变化后 ETag 应变化：状态码 %d，ETag %q → %q", changed.StatusCode, etag, changed.Header.Get("ETag"))
	}
	var changedResp AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(readTestBody(t, changed)), &changedResp); err != nil {
		t.Fatal(err)
	}
	if changedResp.Banner == nil || changedResp.Banner.Holiday == nil || changedResp.Banner.Holiday.AtmosphereEffect != "confetti" {
		t.Fatalf("特效变化后的活动信息：%+v", changedResp.Banner)
	}
	etag = changed.Header.Get("ETag")

	// 活动结束：不再带节日区块，ETag 随之变化。
	now = now.Add(2 * time.Hour)
	ended := getSSHNotices(t, router, "60001", "node-60001-token", "If-None-Match", etag)
	if ended.StatusCode != http.StatusOK || ended.Header.Get("ETag") == etag {
		t.Fatalf("活动结束后 ETag 应变化：状态码 %d，ETag %q → %q", ended.StatusCode, etag, ended.Header.Get("ETag"))
	}
	var endedResp AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(readTestBody(t, ended)), &endedResp); err != nil {
		t.Fatal(err)
	}
	if endedResp.Banner.Holiday != nil {
		t.Fatalf("活动结束后不应返回节日区块：%+v", endedResp.Banner.Holiday)
	}

	// 活动进行中但管理员关闭 show_holiday，或节假日总开关关闭时，不返回节日区块。
	now = now.Add(-2 * time.Hour)
	a.banner.settings.ShowHoliday = false
	var hidden AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(readTestBody(t, getSSHNotices(t, router, "60001", "node-60001-token"))), &hidden); err != nil {
		t.Fatal(err)
	}
	if hidden.Banner.Holiday != nil {
		t.Fatalf("show_holiday=false 时不应返回节日区块：%+v", hidden.Banner.Holiday)
	}
	a.banner.settings.ShowHoliday = true
	a.holidayStore.(*fakeHolidayBackend).mode = false
	var offMode AgentSSHNoticesResponse
	if err := json.Unmarshal([]byte(readTestBody(t, getSSHNotices(t, router, "60001", "node-60001-token"))), &offMode); err != nil {
		t.Fatal(err)
	}
	if offMode.Banner.Holiday != nil {
		t.Fatalf("总开关关闭时不应返回节日区块：%+v", offMode.Banner.Holiday)
	}
}
