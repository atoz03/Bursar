package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ---------- 测试替身 ----------

type auditRecorder struct {
	mu      sync.Mutex
	entries []AdminAuditEntry
}

func (r *auditRecorder) record(e AdminAuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
}

func (r *auditRecorder) all() []AdminAuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AdminAuditEntry(nil), r.entries...)
}

func (r *auditRecorder) only(t *testing.T) AdminAuditEntry {
	t.Helper()
	got := r.all()
	if len(got) != 1 {
		t.Fatalf("want exactly 1 audit entry, got %d: %+v", len(got), got)
	}
	return got[0]
}

type fakeAuditBackend struct {
	mu         sync.Mutex
	logs       []AdminAuditEntry
	total      int64
	actors     []string
	filters    []adminAuditFilter
	inserted   []AdminAuditEntry
	insertErr  error
	insertGate chan struct{}
	listErr    error
}

func (f *fakeAuditBackend) InsertAdminAuditLog(_ context.Context, e AdminAuditEntry) error {
	if f.insertGate != nil {
		<-f.insertGate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inserted = append(f.inserted, e)
	return f.insertErr
}

func (f *fakeAuditBackend) ListAdminAuditLogs(_ context.Context, filter adminAuditFilter) ([]AdminAuditEntry, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filter)
	if f.listErr != nil {
		return nil, 0, f.listErr
	}
	return append([]AdminAuditEntry(nil), f.logs...), f.total, nil
}

func (f *fakeAuditBackend) ListAdminAuditActors(_ context.Context) ([]string, error) {
	return f.actors, nil
}

func (f *fakeAuditBackend) insertedEntries() []AdminAuditEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AdminAuditEntry(nil), f.inserted...)
}

var auditTestNow = time.Date(2026, 12, 19, 10, 30, 0, 0, beijingLocation)

func newAuditTestServer(t *testing.T) (*Server, *auditRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token", SampleIntervalSeconds: 60}, nil)
	rec := &auditRecorder{}
	s.auditSink = rec.record
	s.auditClock = func() time.Time { return auditTestNow }
	return s, rec
}

// auditRoleRouter 模拟已登录会话：X-Test-Role / X-Test-User 写入鉴权上下文，再挂上审计中间件。
func auditRoleRouter(s *Server, register func(admin *gin.RouterGroup)) *gin.Engine {
	r := gin.New()
	admin := r.Group("/api/admin")
	admin.Use(func(c *gin.Context) {
		role := strings.TrimSpace(c.GetHeader("X-Test-Role"))
		if role == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Set("auth_method", "session")
		c.Set("auth_user", c.GetHeader("X-Test-User"))
		c.Set("auth_role", role)
		c.Set("auth_perms", uint32(permViewBoard|permViewNodes|permManageNodes))
		c.Next()
	})
	admin.Use(s.adminAuditMiddleware())
	register(admin)
	return r
}

func doAuditRequest(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func auditJSONMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, ok := v.(json.RawMessage)
	if !ok {
		t.Fatalf("want json.RawMessage, got %T (%v)", v, v)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("invalid JSON %s: %v", raw, err)
	}
	return out
}

// ---------- 脱敏 ----------

func TestIsSensitiveAuditKey(t *testing.T) {
	for _, k := range []string{"password", "new_password", "smtp_pass", "PASS", "bot_token", "X-Api-Token", "secret", "device_key",
		"private_key", "decrypt_code", "encrypted_payload", "Authorization", "totp_code", "captcha_token", "api_key", "session_id"} {
		if !isSensitiveAuditKey(k) {
			t.Errorf("%q should be sensitive", k)
		}
	}
	for _, k := range []string{"username", "node_id", "delta", "reason", "dr_key_file", "rotate_key", "monthly_points", "url", "local_username", "code"} {
		if isSensitiveAuditKey(k) {
			t.Errorf("%q should not be sensitive", k)
		}
	}
}

func TestSanitizeAuditPayloadRedactsSecretsAndKeepsFacts(t *testing.T) {
	longText := strings.Repeat("长", adminAuditMaxStringRunes+40)
	usernames := make([]any, 0, adminAuditMaxArrayItems+5)
	for range adminAuditMaxArrayItems + 5 {
		usernames = append(usernames, "u")
	}
	in := map[string]any{
		"username":    "alice",
		"password":    "hunter2",
		"smtp_pass":   "mail-secret",
		"update_pass": true,
		"has_secret":  true,
		"empty_token": "",
		"delta":       json.Number("12345678901234567"),
		"note":        "line\x00break",
		"key_text":    "-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY-----",
		"long":        longText,
		"usernames":   usernames,
		"config": map[string]any{
			"bot_token":    "123:ABC",
			"chat_id":      "-100200",
			"url":          "https://open.feishu.cn/open-apis/bot/v2/hook/abcdef?sign=1",
			"api_base_url": "https://api.telegram.org",
			"headers":      map[string]any{"Authorization": "Bearer xyz", "X-Trace": "keep-me"},
		},
	}
	raw := sanitizeAuditPayload(in)
	text := string(raw)
	for _, secret := range []string{"hunter2", "mail-secret", "123:ABC", "Bearer xyz", "BEGIN OPENSSH", "abcdef", "sign=1", "\\u0000"} {
		if strings.Contains(text, secret) {
			t.Fatalf("sanitized payload leaked %q: %s", secret, text)
		}
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["username"] != "alice" || out["password"] != auditRedacted || out["smtp_pass"] != auditRedacted {
		t.Fatalf("basic fields: %v", out)
	}
	if out["update_pass"] != true || out["has_secret"] != true || out["empty_token"] != "" {
		t.Fatalf("booleans and empty secrets must be kept as facts: %v", out)
	}
	if out["delta"] != json.Number("12345678901234567") {
		t.Fatalf("large numbers must keep precision: %v", out["delta"])
	}
	if out["note"] != "linebreak" || out["key_text"] != auditRedacted {
		t.Fatalf("NUL bytes / private keys: %q %q", out["note"], out["key_text"])
	}
	if long, _ := out["long"].(string); !strings.Contains(long, "chars)") || len([]rune(long)) > adminAuditMaxStringRunes+20 {
		t.Fatalf("long text must be truncated: %d runes", len([]rune(long)))
	}
	list, _ := out["usernames"].([]any)
	if len(list) != adminAuditMaxArrayItems+1 || list[len(list)-1] != "…(+5)" {
		t.Fatalf("arrays must be capped: len=%d last=%v", len(list), list[len(list)-1])
	}
	cfg, _ := out["config"].(map[string]any)
	if cfg["bot_token"] != auditRedacted || cfg["chat_id"] != "-100200" {
		t.Fatalf("config: %v", cfg)
	}
	if cfg["url"] != "https://open.feishu.cn/…" || cfg["api_base_url"] != "https://api.telegram.org" {
		t.Fatalf("URL masking: %v / %v", cfg["url"], cfg["api_base_url"])
	}
	headers, _ := cfg["headers"].(map[string]any)
	if headers["Authorization"] != auditRedacted || headers["X-Trace"] != "keep-me" {
		t.Fatalf("headers: %v", headers)
	}
}

func TestSanitizeAuditPayloadHandlesStructsNilAndOversize(t *testing.T) {
	if sanitizeAuditPayload(nil) != nil || sanitizeAuditPayload(json.RawMessage("  ")) != nil {
		t.Fatal("nil / empty payloads must stay nil")
	}
	type view struct {
		Name     string `json:"name"`
		APIToken string `json:"api_token"`
	}
	if got := string(sanitizeAuditPayload(view{Name: "ch", APIToken: "t0k"})); got != `{"api_token":"[redacted]","name":"ch"}` {
		t.Fatalf("struct payload: %s", got)
	}
	big := map[string]any{}
	for i := range 200 {
		big["k"+strings.Repeat("x", 3)+string(rune('a'+i%26))+strings.Repeat("y", i%7)] = strings.Repeat("v", 400)
	}
	out := auditJSONMap(t, sanitizeAuditPayload(big))
	if out["_truncated"] != true {
		t.Fatalf("oversized payload must be summarized: %v", out)
	}
	if keys, _ := out["_keys"].([]any); len(keys) == 0 || len(keys) > 50 {
		t.Fatalf("summary keys: %v", out["_keys"])
	}
}

func TestCSVSafeCell(t *testing.T) {
	cases := map[string]string{
		"=HYPERLINK(\"x\")": "'=HYPERLINK(\"x\")",
		"+1":                "'+1",
		"-2+3":              "'-2+3",
		"@SUM(A1)":          "'@SUM(A1)",
		"\tcmd":             "'\tcmd",
		"\rcmd":             "'\rcmd",
		"  =1+1":            "'  =1+1",
		"alice":             "alice",
		"":                  "",
		"张三":                "张三",
	}
	for in, want := range cases {
		if got := csvSafeCell(in); got != want {
			t.Errorf("csvSafeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPrepareAdminAuditEntryNormalizesFields(t *testing.T) {
	s, _ := newAuditTestServer(t)
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/x", nil)
	c.Request.RemoteAddr = "198.51.100.20:5555"
	c.Set("auth_method", "token")
	e := s.prepareAdminAuditEntry(c, AdminAuditEntry{Status: "weird", Summary: "a\x00b", Before: map[string]any{"token": "x"}})
	if e.Actor != "admin_token" || e.ActorRole != "admin" || e.Action != "unknown" || e.TargetType != "unknown" {
		t.Fatalf("defaults: %+v", e)
	}
	if e.Status != auditStatusError || e.Summary != "ab" || e.ClientIP != "198.51.100.20" || !e.CreatedAt.Equal(auditTestNow) {
		t.Fatalf("normalization: %+v", e)
	}
	if got := auditJSONMap(t, e.Before); got["token"] != auditRedacted {
		t.Fatalf("before must be sanitized: %v", got)
	}
	if e.After != nil {
		t.Fatalf("empty after must stay nil: %v", e.After)
	}
	sys := s.prepareAdminAuditEntry(nil, AdminAuditEntry{Action: "points.budget_alert"})
	if sys.Actor != "system" || sys.ActorRole != "system" || sys.Status != auditStatusOK {
		t.Fatalf("system entry: %+v", sys)
	}
}

// ---------- 路由表 ----------

func TestAdminAuditRouteTableMatchesRegisteredRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token"}, nil)
	registered := map[string]bool{}
	for _, r := range s.RouterWeb().Routes() {
		registered[r.Method+" "+r.Path] = true
	}
	seen := map[string]bool{}
	for _, r := range adminAuditRouteTable {
		key := r.Method + " " + r.Path
		if seen[key] {
			t.Errorf("duplicate audit route %s", key)
		}
		seen[key] = true
		if !registered[key] {
			t.Errorf("audit route %s is not registered in RouterWeb", key)
		}
		if r.Spec.Action == "" || r.Spec.TargetType == "" || !strings.Contains(r.Spec.Action, ".") {
			t.Errorf("audit route %s needs action (group.verb) and target_type: %+v", key, r.Spec)
		}
		if !strings.HasPrefix(r.Path, "/api/admin/") && r.Path != "/api/users/:username/recharge" {
			t.Errorf("audit route %s is outside the audited groups", key)
		}
	}
	// 每个列出的变更路由都应在审计表里（只读接口除外）。
	for _, must := range []string{
		"POST /api/admin/points/adjust", "POST /api/admin/whitelist", "DELETE /api/admin/blacklist", "POST /api/admin/exemptions",
		"POST /api/admin/nodes/:id/ssh-guard", "POST /api/admin/nodes/:id/ssh-exclusive", "POST /api/admin/nodes/:id/processes/kill-user",
		"POST /api/admin/cluster/doctor/:node_id/gpu-baseline", "POST /api/admin/notifications/channels", "DELETE /api/admin/notifications/channels/:id",
		"POST /api/admin/ha/sync/now", "POST /api/admin/ha/sync/config", "POST /api/admin/setup",
		"POST /api/admin/accounts/provision", "PUT /api/admin/power-users/:username/permissions",
		"POST /api/admin/points-requests/:id/approve", "POST /api/users/:username/recharge",
		"POST /api/admin/announcements", "PATCH /api/admin/announcements/:id", "POST /api/admin/announcements/reorder", "DELETE /api/admin/announcements/:id",
		"PUT /api/admin/holidays/settings", "POST /api/admin/holidays/campaigns", "PUT /api/admin/holidays/campaigns/:id", "DELETE /api/admin/holidays/campaigns/:id",
	} {
		if !seen[must] {
			t.Errorf("%s must be audited", must)
		}
	}
	catalog := adminAuditActionCatalog()
	for i := 1; i < len(catalog); i++ {
		if catalog[i-1].Action >= catalog[i].Action {
			t.Fatalf("catalog must be sorted and unique: %q >= %q", catalog[i-1].Action, catalog[i].Action)
		}
	}
}

// ---------- 中间件 ----------

func TestAdminAuditMiddlewareRecordsTokenActionThroughRouterWeb(t *testing.T) {
	s, rec := newAuditTestServer(t)
	backend := &fakeGovernanceBackend{resetResult: map[string]int{"60006": 3}}
	s.governanceStore = backend
	router := s.RouterWeb()

	w := doAuditRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", "", map[string]string{"Authorization": "Bearer admin-token"})
	if w.Code != http.StatusOK {
		t.Fatalf("gpu-baseline: %d %s", w.Code, w.Body.String())
	}
	e := rec.only(t)
	if e.Action != "node.gpu_baseline_reset" || e.TargetType != "node" || e.TargetID != "60006" || e.Status != auditStatusOK {
		t.Fatalf("entry: %+v", e)
	}
	if e.Actor != "admin_token" || e.ActorRole != "admin" || e.ClientIP == "" || !e.CreatedAt.Equal(auditTestNow) {
		t.Fatalf("actor fields: %+v", e)
	}
	after := auditJSONMap(t, e.After)
	if after["node_id"] != "60006" || after["gpu_expected"] != float64(3) {
		t.Fatalf("after must merge request params and handler result: %v", after)
	}

	// 未登记的变更结果（404）记为 error 并带上错误信息。
	rec.entries = nil
	w = doAuditRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60099/gpu-baseline", "", map[string]string{"Authorization": "Bearer admin-token"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown node: %d", w.Code)
	}
	e = rec.only(t)
	if e.Status != auditStatusError || e.ErrorMessage != "节点尚无监控数据" || e.TargetID != "60099" {
		t.Fatalf("error entry: %+v", e)
	}

	// 读接口与未鉴权请求不记录。
	rec.entries = nil
	doAuditRequest(t, router, http.MethodGet, "/api/admin/cluster/doctor", "", map[string]string{"Authorization": "Bearer admin-token"})
	doAuditRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", "", map[string]string{"Authorization": "Bearer wrong"})
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("reads and unauthenticated requests must not be audited: %+v", got)
	}
}

func TestAdminAuditMiddlewareRecordsDeniedAttempts(t *testing.T) {
	s, rec := newAuditTestServer(t)
	s.governanceStore = &fakeGovernanceBackend{resetResult: map[string]int{"60006": 3}}
	router := auditRoleRouter(s, s.registerClusterGovernanceRoutes)
	w := doAuditRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", "", map[string]string{"X-Test-Role": "power_user", "X-Test-User": "pu1"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("power user: %d", w.Code)
	}
	e := rec.only(t)
	if e.Status != auditStatusDenied || e.Actor != "pu1" || e.ActorRole != "power_user" || e.ErrorMessage != "forbidden" {
		t.Fatalf("denied entry: %+v", e)
	}
}

func TestAdminAuditMiddlewareCapturesBodyQueryAndHandlerNotes(t *testing.T) {
	s, rec := newAuditTestServer(t)
	var gotBody string
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.POST("/points/adjust", func(c *gin.Context) {
			var req adminPointsAdjustReq
			raw, _ := c.GetRawData()
			gotBody = string(raw)
			_ = json.Unmarshal(raw, &req)
			if e := adminAuditFrom(c); e != nil {
				e.Before = gin.H{"usable_balance": 10.5}
				e.After = gin.H{"usable_balance": 110.5}
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
		admin.DELETE("/whitelist", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
		admin.POST("/notifications/channels", func(c *gin.Context) {
			if e := adminAuditFrom(c); e != nil {
				e.After = gin.H{"channel_id": 42}
			}
			c.JSON(http.StatusOK, gin.H{"ok": true, "channel": gin.H{"channel_id": 42}})
		})
		admin.POST("/ha/sync/now", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"ok": false, "error": "已有 HA 同步任务在运行"})
		})
		admin.GET("/unlisted", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	})
	headers := map[string]string{"X-Test-Role": "admin", "X-Test-User": "opsadmin"}

	body := `{"username":"alice","delta":100,"scope":"general","reason":"补发","password":"nope"}`
	if w := doAuditRequest(t, router, http.MethodPost, "/api/admin/points/adjust", body, headers); w.Code != http.StatusOK {
		t.Fatalf("adjust: %d", w.Code)
	}
	if gotBody != body {
		t.Fatalf("handler must still read the full body, got %q", gotBody)
	}
	e := rec.only(t)
	if e.Action != "points.adjust" || e.TargetID != "alice" || e.Summary != "delta=100 scope=general reason=补发" || e.Actor != "opsadmin" {
		t.Fatalf("adjust entry: %+v", e)
	}
	after := auditJSONMap(t, e.After)
	if after["usable_balance"] != 110.5 || after["delta"] != float64(100) || after["password"] != auditRedacted {
		t.Fatalf("after: %v", after)
	}
	if before := auditJSONMap(t, e.Before); before["usable_balance"] != 10.5 {
		t.Fatalf("before: %v", before)
	}

	rec.entries = nil
	doAuditRequest(t, router, http.MethodDelete, "/api/admin/whitelist?node_id=60009&local_username=bob", "", headers)
	e = rec.only(t)
	if e.Action != "ssh.whitelist_delete" || e.TargetID != "60009/bob" {
		t.Fatalf("composite target from query: %+v", e)
	}

	rec.entries = nil
	doAuditRequest(t, router, http.MethodPost, "/api/admin/notifications/channels",
		`{"name":"ops","channel_type":"webhook","config":{"url":"https://hooks.example/abc","secret":"s"}}`, headers)
	e = rec.only(t)
	after = auditJSONMap(t, e.After)
	if e.TargetID != "42" || after["config"] != nil || after["channel_id"] != float64(42) || e.Summary != "name=ops channel_type=webhook" {
		t.Fatalf("channel create: %+v after=%v", e, after)
	}

	rec.entries = nil
	doAuditRequest(t, router, http.MethodPost, "/api/admin/ha/sync/now", `{"direction":"primary_to_standby"}`, headers)
	e = rec.only(t)
	if e.Status != auditStatusError || e.ErrorMessage != "已有 HA 同步任务在运行" {
		t.Fatalf("ok:false must be recorded as error: %+v", e)
	}

	rec.entries = nil
	doAuditRequest(t, router, http.MethodGet, "/api/admin/unlisted", "", headers)
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("unlisted routes must not be audited: %+v", got)
	}
}

func TestAdminAuditMiddlewareReadsUndeclaredJSONAndKeepsForms(t *testing.T) {
	s, rec := newAuditTestServer(t)
	var gotJSON adminPointsAdjustReq
	var gotForm string
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.POST("/points/adjust", func(c *gin.Context) {
			_ = c.ShouldBindJSON(&gotJSON)
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
		admin.POST("/guideline", func(c *gin.Context) {
			gotForm = c.PostForm("title")
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
	})
	send := func(path, contentType, body string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Test-Role", "admin")
		router.ServeHTTP(httptest.NewRecorder(), req)
	}
	send("/api/admin/points/adjust", "application/x-www-form-urlencoded", ` {"username":"alice","delta":5}`)
	if gotJSON.Username != "alice" {
		t.Fatalf("handler must still bind the body: %+v", gotJSON)
	}
	if e := rec.only(t); e.TargetID != "alice" || e.Summary != "delta=5" {
		t.Fatalf("undeclared JSON must be recorded: %+v", e)
	}
	rec.entries = nil
	send("/api/admin/guideline", "application/x-www-form-urlencoded", "title=hello&content=long+text")
	e := rec.only(t)
	after := auditJSONMap(t, e.After)
	if gotForm != "hello" || after["title"] != "hello" || after["content"] != nil {
		t.Fatalf("form values are merged after parsing and Omit still applies: form=%q after=%v", gotForm, after)
	}
}

func TestAdminAuditRecordsSetupSaveWithoutSecrets(t *testing.T) {
	s, rec := newAuditTestServer(t)
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.POST("/setup", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	})
	body := `{"platform":{"platform_name":"Example GPU","provision_ssh_host":"ssh.example.org"},` +
		`"user_guideline":"long guideline text","mail":{"enabled":true,"smtp_host":"smtp.example.org","smtp_pass":"hunter2"}}`
	if w := doAuditRequest(t, router, http.MethodPost, "/api/admin/setup", body, map[string]string{"X-Test-Role": "admin", "X-Test-User": "opsadmin"}); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	e := rec.only(t)
	if e.Action != "settings.setup_save" || e.TargetType != "settings" || e.Actor != "opsadmin" || e.Status != auditStatusOK {
		t.Fatalf("entry: %+v", e)
	}
	raw := string(e.After.(json.RawMessage))
	if strings.Contains(raw, "hunter2") || strings.Contains(raw, "long guideline text") || !strings.Contains(raw, "ssh.example.org") {
		t.Fatalf("after_json must drop the guideline and redact the SMTP password: %s", raw)
	}
}

func TestAdminAuditMiddlewarePassesLargeBodiesThrough(t *testing.T) {
	s, rec := newAuditTestServer(t)
	var gotLen int
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.POST("/announcements", func(c *gin.Context) {
			raw, _ := c.GetRawData()
			gotLen = len(raw)
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
	})
	content := strings.Repeat("x", adminAuditMaxRequestBytes+1024)
	body := `{"title":"maintenance","content":"` + content + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/admin/announcements", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Role", "admin")
	req.ContentLength = -1 // 未知长度：中间件读满上限后仍须把剩余部分交给处理器
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || gotLen != len(body) {
		t.Fatalf("handler got %d of %d bytes (status %d)", gotLen, len(body), w.Code)
	}
	e := rec.only(t)
	after := auditJSONMap(t, e.After)
	if after["_body_bytes_over"] == nil || strings.Contains(string(e.After.(json.RawMessage)), "xxxx") {
		t.Fatalf("oversized bodies must not be stored: %v", after)
	}
}

func TestRecordAdminAuditIsBestEffortAndAsync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token"}, nil)
	gate := make(chan struct{})
	backend := &fakeAuditBackend{insertGate: gate, insertErr: errors.New("db down")}
	s.auditStore = backend
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.POST("/points/monthly-reset", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doAuditRequest(t, router, http.MethodPost, "/api/admin/points/monthly-reset", `{"force":true}`, map[string]string{"X-Test-Role": "admin", "X-Test-User": "opsadmin"})
	}()
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("request must succeed while the audit write is blocked: %d", w.Code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request blocked on the audit write")
	}
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for len(backend.insertedEntries()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := backend.insertedEntries()
	if len(got) != 1 || got[0].Action != "points.monthly_reset" || got[0].Summary != "force=true" {
		t.Fatalf("insert attempt: %+v", got)
	}
}

// ---------- 查询 ----------

func TestBuildAdminAuditWhere(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, beijingLocation)
	where, args := buildAdminAuditWhere(adminAuditFilter{
		Actor: "opsadmin", Action: "points", TargetType: "user", Status: "denied", Query: "50%_off", From: &from,
	})
	for _, frag := range []string{"actor = $1", "(action = $2 OR action LIKE $3 ESCAPE '\\')", "target_type = $4", "status = $5", "target_id ILIKE $6", "created_at >= $7"} {
		if !strings.Contains(where, frag) {
			t.Fatalf("where %q missing %q", where, frag)
		}
	}
	if len(args) != 7 || args[2] != "points.%" || args[5] != `%50\%\_off%` || args[4] != auditStatusDenied {
		t.Fatalf("args: %#v", args)
	}
	if where, args := buildAdminAuditWhere(adminAuditFilter{}); where != "" || len(args) != 0 {
		t.Fatalf("empty filter: %q %v", where, args)
	}
	if _, args := buildAdminAuditWhere(adminAuditFilter{Action: "node.ssh_guard_set"}); args[1] != `node.ssh\_guard\_set.%` {
		t.Fatalf("underscores must be escaped: %v", args)
	}
}

func TestHandleAdminAuditLogsJSONAndCSV(t *testing.T) {
	s, rec := newAuditTestServer(t)
	backend := &fakeAuditBackend{
		total:  3,
		actors: []string{"admin_token", "opsadmin"},
		logs: []AdminAuditEntry{{
			ID: 7, CreatedAt: auditTestNow, Actor: "opsadmin", ActorRole: "admin", Action: "points.adjust", TargetType: "user",
			TargetID: "=cmd|' /C calc'!A0", Summary: "-delta=1", Before: json.RawMessage(`{"usable_balance":1}`),
			After: json.RawMessage(`{"usable_balance":2}`), Status: auditStatusOK, ClientIP: "192.0.2.1",
		}},
	}
	s.auditStore = backend
	router := auditRoleRouter(s, s.registerAdminAuditRoutes)
	admin := map[string]string{"X-Test-Role": "admin", "X-Test-User": "opsadmin"}

	w := doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs?actor=opsadmin&action=points&status=ok&q=alice&from=2026-12-01&to=2026-12-19&limit=9999&offset=30", "", admin)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Logs    []map[string]any       `json:"logs"`
		Total   int64                  `json:"total"`
		Limit   int                    `json:"limit"`
		Offset  int                    `json:"offset"`
		Actions []adminAuditActionInfo `json:"actions"`
		Actors  []string               `json:"actors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 3 || resp.Limit != adminAuditMaxLimit || resp.Offset != 30 || len(resp.Logs) != 1 || len(resp.Actors) != 2 || len(resp.Actions) == 0 {
		t.Fatalf("response: %+v", resp)
	}
	if before, _ := resp.Logs[0]["before_json"].(map[string]any); before["usable_balance"] != float64(1) {
		t.Fatalf("before_json must be embedded as JSON: %v", resp.Logs[0])
	}
	f := backend.filters[0]
	if f.Actor != "opsadmin" || f.Action != "points" || f.Status != "ok" || f.Query != "alice" || f.From == nil || f.To == nil {
		t.Fatalf("filter: %+v", f)
	}
	if f.From.Format(time.RFC3339) != "2026-12-01T00:00:00+08:00" || f.To.Format("2006-01-02 15:04") != "2026-12-19 23:59" {
		t.Fatalf("date range: %v %v", f.From, f.To)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("plain queries must not be audited: %+v", rec.all())
	}

	w = doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs", "", admin)
	if w.Code != http.StatusOK || backend.filters[1].Limit != adminAuditDefaultLimit {
		t.Fatalf("default limit: %d %+v", w.Code, backend.filters[1])
	}

	w = doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs?format=csv&actor=opsadmin", "", admin)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if backend.filters[2].Limit != adminAuditMaxCSVRows {
		t.Fatalf("csv limit: %+v", backend.filters[2])
	}
	raw := w.Body.Bytes()
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("csv must start with a UTF-8 BOM")
	}
	records, err := csv.NewReader(bytes.NewReader(raw[3:])).ReadAll()
	if err != nil || len(records) != 2 {
		t.Fatalf("csv rows: %v %v", records, err)
	}
	if records[0][0] != "id" || records[1][6] != "'=cmd|' /C calc'!A0" || records[1][8] != "'-delta=1" || records[1][11] != `{"usable_balance":1}` {
		t.Fatalf("csv cells: %q", records[1])
	}
	e := rec.only(t)
	if e.Action != "audit.export_csv" || e.Summary != "actor=opsadmin" {
		t.Fatalf("csv export must be audited: %+v", e)
	}

	for _, q := range []string{"status=maybe", "from=yesterday", "to=2026-01-01&from=2026-02-01", "q=" + strings.Repeat("x", 201)} {
		if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs?"+q, "", admin); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", q, w.Code)
		}
	}
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs", "", map[string]string{"X-Test-Role": "power_user"}); w.Code != http.StatusForbidden {
		t.Fatalf("power user must be refused: %d", w.Code)
	}
	backend.listErr = errors.New("boom")
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/audit-logs", "", admin); w.Code != http.StatusInternalServerError {
		t.Fatalf("backend error: %d", w.Code)
	}
	noStore := NewServer(Config{}, nil)
	if w := doAuditRequest(t, auditRoleRouter(noStore, noStore.registerAdminAuditRoutes), http.MethodGet, "/api/admin/audit-logs", "", admin); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no database: %d", w.Code)
	}
}

func TestPowerUserPermissionFlags(t *testing.T) {
	flags := powerUserPermissionFlags(permViewBoard | permPointsUsers | permManagePlatformUsers)
	if len(flags) != 12 || !flags["can_view_board"] || !flags["can_points_users"] || !flags["can_manage_platform_users"] || flags["can_manage_nodes"] {
		t.Fatalf("flags: %v", flags)
	}
}

// ---------- 节点 401 统计 ----------

func TestAgentAuthFailureLoggerCountsPerNode(t *testing.T) {
	l := newAgentAuthFailureLogger(time.Minute)
	l.logf = func(string, ...any) {}
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, beijingLocation)
	for i := range 5 {
		l.note(base.Add(time.Duration(i)*time.Second), agentAuthInvalidToken, "192.0.2.1", "60006", "/api/registry/nodes/:node_id/guard-state", "")
	}
	l.note(base.Add(-90*time.Minute), agentAuthMissingToken, "192.0.2.2", "60007", "/x", "")
	l.note(base.Add(30*time.Minute), agentAuthNodeNotAuthorized, "192.0.2.1", "60006", "/y", "")
	l.note(base, agentAuthMissingToken, "192.0.2.3", "", "/api/metrics", "")

	got := l.recentByNode(base.Add(30*time.Minute), time.Hour)
	if len(got) != 1 || got["60006"].Count != 6 || got["60006"].LastReason != agentAuthNodeNotAuthorized || !got["60006"].LastAt.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("recent counts: %+v", got)
	}
	// 窗口外的桶不计入；同一分钟桶被一小时后的新计数复用时先清零。
	if later := l.recentByNode(base.Add(61*time.Minute), time.Hour); later["60006"].Count != 1 {
		t.Fatalf("one-hour window must drop the first minute: %+v", later)
	}
	if short := l.recentByNode(base.Add(61*time.Minute), 10*time.Minute); len(short) != 0 {
		t.Fatalf("10-minute window: %+v", short)
	}
	l.note(base.Add(60*time.Minute), agentAuthInvalidToken, "192.0.2.1", "60006", "/z", "")
	if again := l.recentByNode(base.Add(60*time.Minute), time.Minute); again["60006"].Count != 1 {
		t.Fatalf("reused bucket must restart: %+v", again)
	}
	for i := range agentAuthNodeStatMaxNodes + 10 {
		l.mu.Lock()
		l.countNode(base, "n"+strings.Repeat("x", i%3)+time.Duration(i).String(), agentAuthInvalidToken)
		l.mu.Unlock()
	}
	if len(l.nodes) > agentAuthNodeStatMaxNodes {
		t.Fatalf("tracked nodes must be capped: %d", len(l.nodes))
	}
	var nilLogger *agentAuthFailureLogger
	if len(nilLogger.recentByNode(base, time.Hour)) != 0 {
		t.Fatal("nil logger must return an empty map")
	}
}
