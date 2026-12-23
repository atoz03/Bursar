package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// 全局管理操作审计（第二期）：
//   - adminAuditMiddleware 挂在 /api/admin 组上（authAdmin 之后），按 adminAuditRouteTable 记录管理员与高级用户
//     发起的变更操作。成功（ok）、失败（error）与权限不足（denied）都记一行；表外的路由原样放行。
//   - after_json 默认是脱敏后的请求参数（JSON 请求体 + 查询参数 + 路由参数）；处理器可用 adminAuditFrom(c)
//     补充 before_json / after_json（与请求参数合并）/ 摘要，例如调整前后的积分。
//   - 写库在后台进行，失败只打印警告，绝不影响原请求。密码、令牌、私钥、提取码等字段在写入前替换为 [redacted]。
//   - GET /api/admin/audit-logs（超级管理员）按条件查询，?format=csv 导出（文本单元格防公式注入）。

const (
	auditStatusOK     = "ok"
	auditStatusError  = "error"
	auditStatusDenied = "denied"

	adminAuditContextKey = "admin_audit_entry"
	auditRedacted        = "[redacted]"

	adminAuditMaxRequestBytes = 64 << 10 // 只解析 64 KiB 以内的 JSON 请求体
	adminAuditMaxCaptureBytes = 8 << 10  // 只缓存响应前 8 KiB，用于读取错误信息与新建对象的 ID，不落库
	adminAuditMaxJSONBytes    = 16 << 10 // before_json / after_json 单列上限
	adminAuditMaxStringRunes  = 512
	adminAuditMaxArrayItems   = 200
	adminAuditMaxDepth        = 6
	adminAuditWriteTimeout    = 5 * time.Second

	adminAuditDefaultLimit = 100
	adminAuditMaxLimit     = 500
	adminAuditMaxCSVRows   = 20000
)

// AdminAuditEntry 是 admin_audit_logs 的一行。写入时 Before / After 可以是任意值（落库前统一脱敏），
// 读出时为 json.RawMessage。
type AdminAuditEntry struct {
	ID           int64     `json:"id"`
	CreatedAt    time.Time `json:"created_at"`
	Actor        string    `json:"actor"`
	ActorRole    string    `json:"actor_role"`
	Action       string    `json:"action"`
	TargetType   string    `json:"target_type"`
	TargetID     string    `json:"target_id"`
	Summary      string    `json:"summary"`
	Before       any       `json:"before_json"`
	After        any       `json:"after_json"`
	Status       string    `json:"status"`
	ErrorMessage string    `json:"error_message"`
	ClientIP     string    `json:"client_ip"`
}

type adminAuditFilter struct {
	Actor      string
	Action     string
	TargetType string
	Status     string
	Query      string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

type adminAuditBackend interface {
	InsertAdminAuditLog(ctx context.Context, e AdminAuditEntry) error
	ListAdminAuditLogs(ctx context.Context, f adminAuditFilter) ([]AdminAuditEntry, int64, error)
	ListAdminAuditActors(ctx context.Context) ([]string, error)
}

func (s *Server) auditBackend() adminAuditBackend {
	if s.auditStore != nil {
		return s.auditStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

// ---------- 脱敏 ----------

var auditSensitiveKeyParts = []string{
	"password", "passwd", "secret", "token", "private", "credential", "cookie", "session", "otp",
	"signature", "authorization", "apikey", "api_key", "access_key", "device_key", "decrypt", "encrypted", "captcha",
}

// isSensitiveAuditKey 判断字段名是否可能承载凭据；命中后字符串、数字等值一律替换为 [redacted]（布尔值保留）。
func isSensitiveAuditKey(key string) bool {
	k := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	if k == "" {
		return false
	}
	if k == "pass" || k == "pwd" || strings.HasSuffix(k, "_pass") || strings.HasSuffix(k, "_pwd") {
		return true
	}
	for _, part := range auditSensitiveKeyParts {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func isAuditURLKey(key string) bool {
	k := strings.ToLower(key)
	return strings.Contains(k, "url") || strings.Contains(k, "hook") || strings.Contains(k, "endpoint")
}

// maskAuditURL 只保留协议与主机：Webhook 等地址的路径和查询串里常带有令牌。
func maskAuditURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return raw
	}
	out := u.Scheme + "://" + u.Host
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		out += "/…"
	}
	return out
}

// cleanAuditText 把文本整理成可写入 PostgreSQL TEXT 的形态：合法 UTF-8、无 NUL、按字符截断。
func cleanAuditText(v string, maxRunes int) string {
	v = strings.ToValidUTF8(v, "�")
	v = strings.ReplaceAll(v, "\x00", "")
	v = strings.TrimSpace(v)
	if maxRunes > 0 && utf8.RuneCountInString(v) > maxRunes {
		runes := []rune(v)
		v = string(runes[:maxRunes]) + fmt.Sprintf("…(%d chars)", len(runes))
	}
	return v
}

func sanitizeAuditString(key string, v string) string {
	if strings.Contains(v, "PRIVATE KEY") {
		return auditRedacted
	}
	if isAuditURLKey(key) {
		v = maskAuditURL(v)
	}
	return cleanAuditText(v, adminAuditMaxStringRunes)
}

func sanitizeAuditValue(key string, v any, depth int) any {
	if isSensitiveAuditKey(key) {
		switch t := v.(type) {
		case nil, bool:
			return t
		case string:
			if strings.TrimSpace(t) == "" {
				return ""
			}
		}
		return auditRedacted
	}
	switch t := v.(type) {
	case map[string]any:
		if depth >= adminAuditMaxDepth {
			return "[nested]"
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[cleanAuditText(k, 128)] = sanitizeAuditValue(k, val, depth+1)
		}
		return out
	case []any:
		if depth >= adminAuditMaxDepth {
			return "[nested]"
		}
		limit := min(len(t), adminAuditMaxArrayItems)
		out := make([]any, 0, limit+1)
		for i := 0; i < limit; i++ {
			out = append(out, sanitizeAuditValue(key, t[i], depth+1))
		}
		if len(t) > limit {
			out = append(out, fmt.Sprintf("…(+%d)", len(t)-limit))
		}
		return out
	case string:
		return sanitizeAuditString(key, t)
	default:
		return t
	}
}

// decodeAuditJSON 解析 JSON（数字保留为 json.Number，避免大整数丢精度）。
func decodeAuditJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// toAuditGeneric 把任意值转成 map / slice / 标量组成的通用结构；无法编码时返回 nil。
func toAuditGeneric(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case json.RawMessage:
		if len(bytes.TrimSpace(t)) == 0 {
			return nil
		}
		out, err := decodeAuditJSON(t)
		if err != nil {
			return nil
		}
		return out
	case map[string]any, []any, string, bool, json.Number:
		return t
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	out, err := decodeAuditJSON(raw)
	if err != nil {
		return nil
	}
	return out
}

// sanitizeAuditPayload 返回可落库的 JSON；nil 表示无内容。超过上限时只保留字节数与顶层字段名。
func sanitizeAuditPayload(v any) json.RawMessage {
	generic := toAuditGeneric(v)
	if generic == nil {
		return nil
	}
	clean := sanitizeAuditValue("", generic, 0)
	out, err := json.Marshal(clean)
	if err != nil {
		return nil
	}
	if len(out) > adminAuditMaxJSONBytes {
		summary := map[string]any{"_truncated": true, "_bytes": len(out)}
		if m, ok := clean.(map[string]any); ok {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if len(keys) > 50 {
				keys = keys[:50]
			}
			summary["_keys"] = keys
		}
		out, _ = json.Marshal(summary)
	}
	return out
}

// csvSafeCell 防 CSV 公式注入：以 = + - @ 或制表符、回车开头的文本单元格前加单引号，表格软件不会把它当作公式执行。
// 只用于文本列；平台自己格式化的数字不经过这里，负数仍能按数字读取。
func csvSafeCell(v string) string {
	trimmed := strings.TrimLeft(v, " ")
	if trimmed == "" {
		return v
	}
	switch trimmed[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + v
	}
	return v
}

// ---------- 记录 ----------

func auditActorFromContext(c *gin.Context) (string, string) {
	if c == nil {
		return "system", "system"
	}
	role := getAuthRole(c)
	if strings.TrimSpace(c.GetString("auth_method")) == "token" {
		if role == "" {
			role = "admin"
		}
		return "admin_token", role
	}
	user := strings.TrimSpace(c.GetString("auth_user"))
	if user == "" {
		user = "unknown"
	}
	if role == "" {
		role = "unknown"
	}
	return user, role
}

func normalizeAuditStatus(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", auditStatusOK:
		return auditStatusOK
	case auditStatusDenied:
		return auditStatusDenied
	default:
		return auditStatusError
	}
}

func (s *Server) auditNow() time.Time {
	if s.auditClock != nil {
		return s.auditClock()
	}
	return time.Now()
}

// prepareAdminAuditEntry 补齐操作人、时间与来源 IP，并把各字段整理成可落库的形态。
func (s *Server) prepareAdminAuditEntry(c *gin.Context, e AdminAuditEntry) AdminAuditEntry {
	if strings.TrimSpace(e.Actor) == "" || strings.TrimSpace(e.ActorRole) == "" {
		actor, role := auditActorFromContext(c)
		if strings.TrimSpace(e.Actor) == "" {
			e.Actor = actor
		}
		if strings.TrimSpace(e.ActorRole) == "" {
			e.ActorRole = role
		}
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = s.auditNow()
	}
	if strings.TrimSpace(e.ClientIP) == "" && c != nil && c.Request != nil {
		e.ClientIP = c.ClientIP()
	}
	e.Actor = cleanAuditText(e.Actor, 64)
	e.ActorRole = cleanAuditText(e.ActorRole, 32)
	e.Action = cleanAuditText(e.Action, 80)
	if e.Action == "" {
		e.Action = "unknown"
	}
	e.TargetType = cleanAuditText(e.TargetType, 64)
	if e.TargetType == "" {
		e.TargetType = "unknown"
	}
	e.TargetID = cleanAuditText(e.TargetID, 200)
	e.Summary = cleanAuditText(e.Summary, 500)
	e.Status = normalizeAuditStatus(e.Status)
	e.ErrorMessage = cleanAuditText(e.ErrorMessage, 1000)
	e.ClientIP = cleanAuditText(e.ClientIP, 64)
	if raw := sanitizeAuditPayload(e.Before); raw != nil {
		e.Before = raw
	} else {
		e.Before = nil
	}
	if raw := sanitizeAuditPayload(e.After); raw != nil {
		e.After = raw
	} else {
		e.After = nil
	}
	return e
}

// recordAdminAudit 尽力记录一条审计日志：在后台写库，失败只打印警告，从不阻塞或改变原请求的结果。
// c 可以为 nil（例如定时任务），此时操作人记为 system。
func (s *Server) recordAdminAudit(c *gin.Context, entry AdminAuditEntry) {
	if s == nil {
		return
	}
	entry = s.prepareAdminAuditEntry(c, entry)
	if s.auditSink != nil {
		s.auditSink(entry)
		return
	}
	backend := s.auditBackend()
	if backend == nil {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[warn] 审计日志写入异常：action=%s err=%v", entry.Action, r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), adminAuditWriteTimeout)
		defer cancel()
		if err := backend.InsertAdminAuditLog(ctx, entry); err != nil {
			log.Printf("[warn] 审计日志写入失败：action=%s actor=%s target=%s/%s err=%v", entry.Action, entry.Actor, entry.TargetType, entry.TargetID, err)
		}
	}()
}

// adminAuditFrom 返回当前请求正在构建的审计记录；路由不在审计表内时返回 nil。
// 处理器可以填写 Before / After / Summary / TargetID，After 与请求参数合并（同名字段以处理器为准）。
func adminAuditFrom(c *gin.Context) *AdminAuditEntry {
	if c == nil {
		return nil
	}
	v, ok := c.Get(adminAuditContextKey)
	if !ok {
		return nil
	}
	e, _ := v.(*AdminAuditEntry)
	return e
}

// ---------- 路由表 ----------

type adminAuditSpec struct {
	Action     string
	TargetType string
	// Target 依次在路由参数、查询参数与 JSON 请求体中查找目标 ID；Composite 为 true 时把找到的值都用 "/" 连接。
	Target    []string
	Composite bool
	// ResponseTarget：上面都没有时，从成功响应的 JSON 中按点号路径取目标 ID（例如新建通道 "channel.channel_id"）。
	ResponseTarget string
	// Summary：摘要依次列出的请求字段；为空时列出全部标量字段（按字母序，最多 8 个）。
	Summary []string
	// Omit：不进入 after_json 与摘要的请求字段（在默认的敏感字段脱敏之外），例如脚本或长文本正文。
	Omit []string
	// When 返回 false 时本次请求不记录（例如只记录 CSV 导出）。
	When func(*gin.Context) bool
}

type adminAuditRoute struct {
	Method string
	Path   string
	Spec   adminAuditSpec
}

func auditWhenCSV(c *gin.Context) bool {
	return strings.EqualFold(strings.TrimSpace(c.Query("format")), "csv")
}

var (
	auditTargetUser        = []string{"username", "billing_username"}
	auditTargetNode        = []string{"id", "node_id"}
	auditTargetNodeAccount = []string{"node_id", "local_username"}
	auditSSHListSummary    = []string{"node_id", "usernames", "billing_usernames", "local_username", "reason"}
	auditHolidaySummary    = []string{"name", "start_at", "end_at", "enabled", "discount_enabled", "discount_rate", "auto_approve_points_requests", "auto_approve_max_amount"}
	auditPermissionSummary = []string{
		"can_view_board", "can_view_nodes", "can_manage_nodes", "can_manage_points", "can_points_users",
		"can_points_batch_filtered", "can_points_batch_all", "can_points_records", "can_points_monthly",
		"can_points_special_rules", "can_review_requests", "can_manage_platform_users",
	}
)

// adminAuditRouteTable 列出要审计的路由（方法 + gin 完整路径）。测试会校验每一项都对应已注册的路由。
var adminAuditRouteTable = []adminAuditRoute{
	// 平台账号与角色
	{"POST", "/api/admin/bootstrap", adminAuditSpec{Action: "admin.bootstrap", TargetType: "admin", Target: []string{"username"}}},
	{"GET", "/api/admin/users/export.csv", adminAuditSpec{Action: "user.export_csv", TargetType: "user"}},
	{"POST", "/api/admin/users/import.csv", adminAuditSpec{Action: "user.import_csv", TargetType: "user"}},
	{"GET", "/api/admin/users/graduation-due/export.csv", adminAuditSpec{Action: "user.graduation_export_csv", TargetType: "user"}},
	{"POST", "/api/admin/users/graduation-reminders/send", adminAuditSpec{Action: "user.graduation_reminders_send", TargetType: "user", Target: []string{"usernames"}, Summary: []string{"usernames"}}},
	{"POST", "/api/admin/users/:username/2fa/enable", adminAuditSpec{Action: "user.2fa_enable", TargetType: "user", Target: []string{"username"}}},
	{"POST", "/api/admin/users/:username/2fa/disable", adminAuditSpec{Action: "user.2fa_disable", TargetType: "user", Target: []string{"username"}}},
	{"POST", "/api/admin/users/:username/block", adminAuditSpec{Action: "user.block", TargetType: "user", Target: []string{"username"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/users/:username/unblock", adminAuditSpec{Action: "user.unblock", TargetType: "user", Target: []string{"username"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/users/:username/delete", adminAuditSpec{Action: "user.delete", TargetType: "user", Target: []string{"username"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/users/:username/archive", adminAuditSpec{Action: "user.archive", TargetType: "user", Target: []string{"username"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/users/:username/remove", adminAuditSpec{Action: "user.remove", TargetType: "user", Target: []string{"username"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/users/deleted/:id/restore", adminAuditSpec{Action: "user.restore", TargetType: "deleted_user", Target: []string{"id"}}},
	{"POST", "/api/admin/power-users", adminAuditSpec{Action: "power_user.create", TargetType: "user", Target: []string{"username"}, Summary: auditPermissionSummary}},
	{"POST", "/api/admin/power-users/promote", adminAuditSpec{Action: "power_user.promote", TargetType: "user", Target: []string{"username"}, Summary: auditPermissionSummary}},
	{"PUT", "/api/admin/power-users/:username/permissions", adminAuditSpec{Action: "power_user.permissions", TargetType: "user", Target: []string{"username"}, Summary: auditPermissionSummary}},
	{"POST", "/api/admin/power-users/:username/demote", adminAuditSpec{Action: "power_user.demote", TargetType: "user", Target: []string{"username"}}},
	{"DELETE", "/api/admin/power-users/:username", adminAuditSpec{Action: "power_user.delete", TargetType: "user", Target: []string{"username"}}},

	// 审核
	{"POST", "/api/admin/requests/:id/approve", adminAuditSpec{Action: "account_request.approve", TargetType: "account_request", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/requests/:id/reject", adminAuditSpec{Action: "account_request.reject", TargetType: "account_request", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/requests/:id/reopen", adminAuditSpec{Action: "account_request.reopen", TargetType: "account_request", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/requests/batch-review", adminAuditSpec{Action: "account_request.batch_review", TargetType: "account_request", Target: []string{"request_ids"}, Summary: []string{"new_status", "request_ids", "reason"}}},
	{"POST", "/api/admin/registration-requests/:id/approve", adminAuditSpec{Action: "registration.approve", TargetType: "registration", Target: []string{"id"}}},
	{"POST", "/api/admin/registration-requests/:id/reject", adminAuditSpec{Action: "registration.reject", TargetType: "registration", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/registration-requests/:id/ignore", adminAuditSpec{Action: "registration.ignore", TargetType: "registration", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/profile-change-requests/:id/approve", adminAuditSpec{Action: "profile_change.approve", TargetType: "profile_change", Target: []string{"id"}}},
	{"POST", "/api/admin/profile-change-requests/:id/reject", adminAuditSpec{Action: "profile_change.reject", TargetType: "profile_change", Target: []string{"id"}, Summary: []string{"reason"}}},
	{"POST", "/api/admin/register-security/disposable-domains", adminAuditSpec{Action: "register_security.domain_upsert", TargetType: "email_domain", Target: []string{"domain"}, Summary: []string{"enabled", "note"}}},
	{"DELETE", "/api/admin/register-security/disposable-domains/:domain", adminAuditSpec{Action: "register_security.domain_delete", TargetType: "email_domain", Target: []string{"domain"}}},

	// 积分
	{"POST", "/api/users/:username/recharge", adminAuditSpec{Action: "points.recharge", TargetType: "user", Target: []string{"username"}, Summary: []string{"amount", "method"}}},
	{"POST", "/api/admin/points/adjust", adminAuditSpec{Action: "points.adjust", TargetType: "user", Target: []string{"username"}, Summary: []string{"delta", "scope", "node_id", "reason"}}},
	{"POST", "/api/admin/points/batch-grant", adminAuditSpec{Action: "points.batch_grant", TargetType: "points", Summary: []string{"amount", "scope", "node_id", "reason"}}},
	{"POST", "/api/admin/points/batch-adjust-users", adminAuditSpec{Action: "points.batch_adjust", TargetType: "points", Target: []string{"usernames"}, Summary: []string{"amount", "scope", "node_id", "usernames", "reason"}}},
	{"POST", "/api/admin/points/batch-set-users", adminAuditSpec{Action: "points.batch_set", TargetType: "points", Target: []string{"usernames"}, Summary: []string{"value", "scope", "node_id", "usernames", "reason"}}},
	{"POST", "/api/admin/points/special-rules", adminAuditSpec{Action: "points.special_rule_upsert", TargetType: "user", Target: []string{"username"}, Summary: []string{"monthly_points", "enabled", "note"}}},
	{"DELETE", "/api/admin/points/special-rules/:username", adminAuditSpec{Action: "points.special_rule_delete", TargetType: "user", Target: []string{"username"}}},
	{"POST", "/api/admin/points/monthly-config", adminAuditSpec{Action: "points.monthly_config", TargetType: "settings", Summary: []string{"doctor_points", "master_points", "other_points", "carryover_limit", "max_overdraft_limit"}}},
	{"POST", "/api/admin/points/monthly-reset", adminAuditSpec{Action: "points.monthly_reset", TargetType: "points", Summary: []string{"force"}}},
	{"POST", "/api/admin/points-requests/:id/approve", adminAuditSpec{Action: "points_request.approve", TargetType: "points_request", Target: []string{"id"}, Summary: []string{"approved_amount", "review_note"}}},
	{"POST", "/api/admin/points-requests/:id/reject", adminAuditSpec{Action: "points_request.reject", TargetType: "points_request", Target: []string{"id"}, Summary: []string{"review_note"}}},
	{"POST", "/api/admin/prices", adminAuditSpec{Action: "price.set", TargetType: "gpu_model", Target: []string{"gpu_model"}, Summary: []string{"price_per_minute"}}},

	// 节假日活动
	{"PUT", "/api/admin/holidays/settings", adminAuditSpec{Action: "holiday.settings_set", TargetType: "settings", Summary: []string{"holiday_mode_enabled"}}},
	{"POST", "/api/admin/holidays/campaigns", adminAuditSpec{Action: "holiday.campaign_create", TargetType: "holiday_campaign", ResponseTarget: "campaign.id", Summary: auditHolidaySummary}},
	{"PUT", "/api/admin/holidays/campaigns/:id", adminAuditSpec{Action: "holiday.campaign_update", TargetType: "holiday_campaign", Target: []string{"id"}, Summary: auditHolidaySummary}},
	{"DELETE", "/api/admin/holidays/campaigns/:id", adminAuditSpec{Action: "holiday.campaign_delete", TargetType: "holiday_campaign", Target: []string{"id"}}},

	// 年度回顾
	{"PUT", "/api/admin/annual-review/settings", adminAuditSpec{Action: "annual_review.settings_set", TargetType: "settings", Summary: []string{"enabled", "year", "greeting"}}},

	// 统一动态 SSH 登录横幅
	{"PUT", "/api/admin/ssh-banner/settings", adminAuditSpec{Action: "ssh_banner.settings_set", TargetType: "settings", Summary: []string{"enabled", "title", "show_holiday", "skip_users"}}},

	// SSH 名单与节点策略
	{"POST", "/api/admin/whitelist", adminAuditSpec{Action: "ssh.whitelist_upsert", TargetType: "ssh_list", Target: []string{"node_id"}, Summary: auditSSHListSummary}},
	{"DELETE", "/api/admin/whitelist", adminAuditSpec{Action: "ssh.whitelist_delete", TargetType: "ssh_list", Target: auditTargetNodeAccount, Composite: true}},
	{"POST", "/api/admin/blacklist", adminAuditSpec{Action: "ssh.blacklist_upsert", TargetType: "ssh_list", Target: []string{"node_id"}, Summary: auditSSHListSummary}},
	{"DELETE", "/api/admin/blacklist", adminAuditSpec{Action: "ssh.blacklist_delete", TargetType: "ssh_list", Target: auditTargetNodeAccount, Composite: true}},
	{"POST", "/api/admin/exemptions", adminAuditSpec{Action: "ssh.exemption_upsert", TargetType: "ssh_list", Target: []string{"node_id"}, Summary: auditSSHListSummary}},
	{"DELETE", "/api/admin/exemptions", adminAuditSpec{Action: "ssh.exemption_delete", TargetType: "ssh_list", Target: auditTargetNodeAccount, Composite: true}},
	{"POST", "/api/admin/temporary-users", adminAuditSpec{Action: "ssh.temporary_user_upsert", TargetType: "ssh_list", Target: []string{"node_id"}, Summary: auditSSHListSummary}},
	{"DELETE", "/api/admin/temporary-users", adminAuditSpec{Action: "ssh.temporary_user_delete", TargetType: "ssh_list", Target: auditTargetNodeAccount, Composite: true}},
	{"POST", "/api/admin/nodes/:id/ssh-guard", adminAuditSpec{Action: "node.ssh_guard_set", TargetType: "node", Target: auditTargetNode, Summary: []string{"enabled", "kick_ssh_all"}}},
	{"POST", "/api/admin/nodes/:id/ssh-exclusive", adminAuditSpec{Action: "node.ssh_exclusive_set", TargetType: "node", Target: auditTargetNode, Summary: []string{"enabled", "block_other_ssh", "exclusive_users"}}},
	{"POST", "/api/admin/nodes/:id/view-access", adminAuditSpec{Action: "node.view_access_set", TargetType: "node", Target: auditTargetNode, Summary: []string{"restricted", "allowed_power_users"}}},

	// 节点动作与资源限制
	{"POST", "/api/admin/nodes/:id/points-intercept", adminAuditSpec{Action: "node.points_intercept_set", TargetType: "node", Target: auditTargetNode}},
	{"POST", "/api/admin/nodes/:id/disk-quota", adminAuditSpec{Action: "node.disk_quota_set", TargetType: "node", Target: auditTargetNode}},
	{"POST", "/api/admin/nodes/:id/disk-quota/apply", adminAuditSpec{Action: "node.disk_quota_apply", TargetType: "node", Target: auditTargetNode, Summary: []string{"mountpoint", "all_users", "soft_mb", "hard_mb", "users"}}},
	{"POST", "/api/admin/nodes/:id/cpu-limits", adminAuditSpec{Action: "node.cpu_limit_upsert", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username", "cpu_quota_percent", "reason"}}},
	{"DELETE", "/api/admin/nodes/:id/cpu-limits", adminAuditSpec{Action: "node.cpu_limit_delete", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username"}}},
	{"POST", "/api/admin/nodes/:id/memory-limits", adminAuditSpec{Action: "node.memory_limit_upsert", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username", "memory_limit_gb", "reason"}}},
	{"DELETE", "/api/admin/nodes/:id/memory-limits", adminAuditSpec{Action: "node.memory_limit_delete", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username"}}},
	{"POST", "/api/admin/nodes/:id/gpu-visibility", adminAuditSpec{Action: "node.gpu_visibility_upsert", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username", "gpu_indices", "deny_all", "reason"}}},
	{"DELETE", "/api/admin/nodes/:id/gpu-visibility", adminAuditSpec{Action: "node.gpu_visibility_delete", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username"}}},
	{"POST", "/api/admin/nodes/:id/price", adminAuditSpec{Action: "node.price_set", TargetType: "node", Target: auditTargetNode, Summary: []string{"price_per_minute", "cpu_price_per_core_minute", "use_default"}}},
	{"POST", "/api/admin/nodes/:id/sync-now", adminAuditSpec{Action: "node.sync_now", TargetType: "node", Target: auditTargetNode}},
	{"POST", "/api/admin/nodes/:id/ssh/disconnect-user", adminAuditSpec{Action: "node.ssh_disconnect_user", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username"}}},
	{"POST", "/api/admin/nodes/:id/ssh/disconnect-all", adminAuditSpec{Action: "node.ssh_disconnect_all", TargetType: "node", Target: auditTargetNode}},
	{"POST", "/api/admin/nodes/:id/processes/kill-all-users", adminAuditSpec{Action: "node.kill_all_user_processes", TargetType: "node", Target: auditTargetNode}},
	{"POST", "/api/admin/nodes/:id/processes/kill-user", adminAuditSpec{Action: "node.kill_user_processes", TargetType: "node", Target: auditTargetNode, Summary: []string{"local_username"}}},
	{"POST", "/api/admin/cluster/doctor/:node_id/gpu-baseline", adminAuditSpec{Action: "node.gpu_baseline_reset", TargetType: "node", Target: []string{"node_id"}}},
	{"POST", "/api/admin/power-racks", adminAuditSpec{Action: "power_rack.upsert", TargetType: "power_rack", Target: []string{"rack_code"}, Summary: []string{"name", "capacity_w", "slot_count", "location"}}},
	{"DELETE", "/api/admin/power-racks/:code", adminAuditSpec{Action: "power_rack.delete", TargetType: "power_rack", Target: []string{"code"}}},
	{"POST", "/api/admin/power-racks/:code/nodes", adminAuditSpec{Action: "power_rack.node_upsert", TargetType: "power_rack", Target: []string{"code", "node_id"}, Composite: true, Summary: []string{"slot_number", "allocated_power_w", "device_label"}}},
	{"DELETE", "/api/admin/power-racks/:code/nodes/:node_id", adminAuditSpec{Action: "power_rack.node_delete", TargetType: "power_rack", Target: []string{"code", "node_id"}, Composite: true}},

	// 节点账号
	{"POST", "/api/admin/accounts", adminAuditSpec{Action: "account.upsert", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username"}}},
	{"PUT", "/api/admin/accounts", adminAuditSpec{Action: "account.update", TargetType: "node_account", Target: []string{"new_node_id", "new_local_username"}, Composite: true, Summary: []string{"old_billing_username", "old_node_id", "old_local_username", "new_billing_username"}}},
	{"DELETE", "/api/admin/accounts", adminAuditSpec{Action: "account.delete", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username", "reason"}}},
	{"POST", "/api/admin/accounts/provision", adminAuditSpec{Action: "account.provision", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username", "ssh_host", "ssh_port", "rotate_key", "confirm_existing_local_user"}}},
	{"POST", "/api/admin/accounts/disable", adminAuditSpec{Action: "account.disable", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username", "reason"}}},
	{"POST", "/api/admin/accounts/enable", adminAuditSpec{Action: "account.enable", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username", "reason"}}},
	{"POST", "/api/admin/accounts/unbind-request", adminAuditSpec{Action: "account.unbind_request", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true, Summary: []string{"billing_username", "reason"}}},
	{"POST", "/api/admin/accounts/bind-policy", adminAuditSpec{Action: "account.bind_policy_set", TargetType: "settings"}},
	{"POST", "/api/admin/accounts/bind-cooldowns/unfreeze", adminAuditSpec{Action: "account.bind_cooldown_unfreeze", TargetType: "user", Target: []string{"billing_username"}}},
	{"POST", "/api/admin/accounts/mapping-risks/clear", adminAuditSpec{Action: "account.mapping_risk_clear", TargetType: "node_account", Target: auditTargetNodeAccount, Composite: true}},

	// 通知通道（管理端）
	{"POST", "/api/admin/notifications/channels", adminAuditSpec{Action: "notification_channel.create", TargetType: "notification_channel", ResponseTarget: "channel.channel_id", Summary: []string{"name", "channel_type", "scope", "enabled", "subscribed_events"}, Omit: []string{"config"}}},
	{"PUT", "/api/admin/notifications/channels/:id", adminAuditSpec{Action: "notification_channel.update", TargetType: "notification_channel", Target: []string{"id"}, Summary: []string{"name", "channel_type", "scope", "enabled", "subscribed_events"}, Omit: []string{"config"}}},
	{"DELETE", "/api/admin/notifications/channels/:id", adminAuditSpec{Action: "notification_channel.delete", TargetType: "notification_channel", Target: []string{"id"}}},

	// 容灾
	{"POST", "/api/admin/ha/sync/config", adminAuditSpec{Action: "ha.sync_config_set", TargetType: "ha", Summary: []string{"enabled", "interval_days", "start_hour", "dr_node_id", "dr_host", "auto_failover"}}},
	{"POST", "/api/admin/ha/sync/now", adminAuditSpec{Action: "ha.sync_now", TargetType: "ha", ResponseTarget: "run_id", Summary: []string{"direction", "trigger_mode"}}},
	{"POST", "/api/admin/ha/failover/activate", adminAuditSpec{Action: "ha.failover_activate", TargetType: "ha"}},

	// 平台设置、公告与数据
	{"POST", "/api/admin/setup", adminAuditSpec{Action: "settings.setup_save", TargetType: "settings", Omit: []string{"user_guideline"}}},
	{"POST", "/api/admin/mail/settings", adminAuditSpec{Action: "mail.settings_set", TargetType: "settings", Summary: []string{"smtp_host", "smtp_port", "smtp_user", "from_email", "update_pass", "points_warning_email_threshold", "backup_smtp_enabled", "backup_smtp_mode", "backup_smtp_host", "backup_smtp_port", "backup_smtp_user", "backup_from_email", "update_backup_pass"}}},
	{"POST", "/api/admin/mail/send", adminAuditSpec{Action: "mail.send", TargetType: "user", Target: []string{"usernames"}, Summary: []string{"all_users", "usernames", "subject"}, Omit: []string{"body"}}},
	{"POST", "/api/admin/guideline", adminAuditSpec{Action: "guideline.set", TargetType: "settings", Omit: []string{"content"}}},
	{"POST", "/api/admin/announcements", adminAuditSpec{Action: "announcement.create", TargetType: "announcement", Summary: []string{"title", "pinned"}, Omit: []string{"content"}}},
	{"PATCH", "/api/admin/announcements/:id", adminAuditSpec{Action: "announcement.update", TargetType: "announcement", Target: []string{"id"}, Summary: []string{"title", "pinned", "sort_order"}, Omit: []string{"content"}}},
	{"POST", "/api/admin/announcements/reorder", adminAuditSpec{Action: "announcement.reorder", TargetType: "announcement", Summary: []string{"announcement_ids"}}},
	{"DELETE", "/api/admin/announcements/:id", adminAuditSpec{Action: "announcement.delete", TargetType: "announcement", Target: []string{"id"}}},
	{"POST", "/api/admin/usage/retention", adminAuditSpec{Action: "usage.retention_set", TargetType: "settings", Summary: []string{"retention_days"}}},
	{"POST", "/api/admin/usage/delete-range", adminAuditSpec{Action: "usage.delete_range", TargetType: "usage", Summary: []string{"from", "to", "billing_username", "local_username", "unregistered_only", "confirm"}}},
	{"GET", "/api/admin/usage/export.csv", adminAuditSpec{Action: "usage.export_csv", TargetType: "usage", Summary: []string{"from", "to", "billing_username", "local_username", "unregistered_only"}}},
	{"GET", "/api/admin/usage/capacity-trend", adminAuditSpec{Action: "usage.capacity_trend_export_csv", TargetType: "usage", Summary: []string{"days"}, When: auditWhenCSV}},
	{"GET", "/api/admin/billing/monthly-report", adminAuditSpec{Action: "billing.monthly_report_export_csv", TargetType: "billing", Target: []string{"month"}, When: auditWhenCSV}},
	{"GET", "/api/admin/audit-logs", adminAuditSpec{Action: "audit.export_csv", TargetType: "audit", Summary: []string{"actor", "action", "target_type", "status", "q", "from", "to"}, When: auditWhenCSV}},
}

var adminAuditSpecs = func() map[string]adminAuditSpec {
	out := make(map[string]adminAuditSpec, len(adminAuditRouteTable))
	for _, r := range adminAuditRouteTable {
		out[r.Method+" "+r.Path] = r.Spec
	}
	return out
}()

func lookupAdminAuditSpec(method string, fullPath string) (adminAuditSpec, bool) {
	spec, ok := adminAuditSpecs[strings.ToUpper(method)+" "+fullPath]
	return spec, ok
}

type adminAuditActionInfo struct {
	Action     string `json:"action"`
	TargetType string `json:"target_type"`
}

// adminAuditActionCatalog 返回审计表覆盖的全部动作（按动作名排序），供前端筛选。
func adminAuditActionCatalog() []adminAuditActionInfo {
	seen := map[string]bool{}
	out := make([]adminAuditActionInfo, 0, len(adminAuditRouteTable))
	for _, r := range adminAuditRouteTable {
		if seen[r.Spec.Action] {
			continue
		}
		seen[r.Spec.Action] = true
		out = append(out, adminAuditActionInfo{Action: r.Spec.Action, TargetType: r.Spec.TargetType})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Action < out[j].Action })
	return out
}

// ---------- 中间件 ----------

// auditReplayBody 把已读出的请求体前缀放回去，处理器仍能读到完整请求体。
type auditReplayBody struct {
	io.Reader
	closer io.Closer
}

func (b auditReplayBody) Close() error { return b.closer.Close() }

// readAuditRequestBody 读取并归还 JSON 请求体；超过上限的请求体不读取，只记录大小。
// 没有声明 JSON 类型（空、text/plain、urlencoded）但内容以 { 或 [ 开头的请求体也按 JSON 记录，
// 因为处理器的 ShouldBindJSON 不看 Content-Type；multipart 等其他类型不读取，处理器解析后再补记表单字段。
func readAuditRequestBody(req *http.Request) any {
	if req == nil || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	declaredJSON := mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
	if !declaredJSON && mediaType != "" && mediaType != "text/plain" && mediaType != "application/x-www-form-urlencoded" {
		return nil
	}
	if req.ContentLength > adminAuditMaxRequestBytes {
		return map[string]any{"_body_bytes": req.ContentLength}
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, adminAuditMaxRequestBytes+1))
	req.Body = auditReplayBody{Reader: io.MultiReader(bytes.NewReader(raw), req.Body), closer: req.Body}
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if len(raw) > adminAuditMaxRequestBytes {
		return map[string]any{"_body_bytes_over": adminAuditMaxRequestBytes}
	}
	if trimmed := bytes.TrimLeft(raw, " \t\r\n"); !declaredJSON && (len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[')) {
		return nil
	}
	v, err := decodeAuditJSON(raw)
	if err != nil {
		return nil
	}
	return v
}

// captureAdminAuditRequest 合并请求参数：JSON 请求体 → 查询参数 → 路由参数（同名时后者为准）。
func captureAdminAuditRequest(c *gin.Context) map[string]any {
	out := map[string]any{}
	switch body := readAuditRequestBody(c.Request).(type) {
	case nil:
	case map[string]any:
		for k, v := range body {
			out[k] = v
		}
	default:
		out["_body"] = body
	}
	if c.Request != nil && c.Request.URL != nil {
		for k, vals := range c.Request.URL.Query() {
			if len(vals) == 1 {
				out[k] = vals[0]
			} else if len(vals) > 1 {
				items := make([]any, 0, len(vals))
				for _, v := range vals {
					items = append(items, v)
				}
				out[k] = items
			}
		}
	}
	for _, p := range c.Params {
		out[p.Key] = p.Value
	}
	return out
}

// mergeAuditFormValues 在处理器解析过表单（multipart / urlencoded）后补记非文件字段与上传文件的名称、大小。
func mergeAuditFormValues(c *gin.Context, req map[string]any) {
	if c.Request == nil {
		return
	}
	if mf := c.Request.MultipartForm; mf != nil {
		for k, vals := range mf.Value {
			if _, exists := req[k]; !exists && len(vals) > 0 {
				req[k] = vals[0]
			}
		}
		files := make([]any, 0)
		for field, headers := range mf.File {
			for _, h := range headers {
				files = append(files, map[string]any{"field": field, "filename": h.Filename, "bytes": h.Size})
			}
		}
		if len(files) > 0 {
			req["_files"] = files
		}
		return
	}
	for k, vals := range c.Request.PostForm {
		if _, exists := req[k]; !exists && len(vals) > 0 {
			req[k] = vals[0]
		}
	}
}

type auditResponseWriter struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (w *auditResponseWriter) capture(b []byte) {
	room := adminAuditMaxCaptureBytes - w.buf.Len()
	if room <= 0 {
		return
	}
	if len(b) > room {
		b = b[:room]
	}
	w.buf.Write(b)
}

func (w *auditResponseWriter) Write(b []byte) (int, error) {
	w.capture(b)
	return w.ResponseWriter.Write(b)
}

func (w *auditResponseWriter) WriteString(s string) (int, error) {
	if w.buf.Len() < adminAuditMaxCaptureBytes {
		w.capture([]byte(s))
	}
	return w.ResponseWriter.WriteString(s)
}

func auditStatusForHTTP(code int) string {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return auditStatusDenied
	case code >= 400:
		return auditStatusError
	default:
		return auditStatusOK
	}
}

func parseAuditJSONObject(raw []byte) map[string]any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	v, err := decodeAuditJSON(raw)
	if err != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

func auditLookupPath(m map[string]any, path string) any {
	var cur any = m
	for _, part := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[part]
	}
	return cur
}

// auditScalarText 把标量格式化为文本；数组列出前 3 个标量并注明剩余个数；对象与空值返回空串。
func auditScalarText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case []any:
		parts := make([]string, 0, 4)
		for _, item := range t {
			if len(parts) == 3 {
				break
			}
			if s := auditScalarText(item); s != "" {
				if _, isMap := item.(map[string]any); !isMap {
					parts = append(parts, s)
				}
			}
		}
		if len(t) > len(parts) && len(parts) > 0 {
			parts = append(parts, fmt.Sprintf("+%d", len(t)-len(parts)))
		} else if len(parts) == 0 && len(t) > 0 {
			return fmt.Sprintf("[%d]", len(t))
		}
		return strings.Join(parts, ",")
	default:
		return ""
	}
}

func auditTargetID(spec adminAuditSpec, req map[string]any, resp map[string]any) string {
	values := make([]string, 0, len(spec.Target))
	for _, key := range spec.Target {
		v := auditScalarText(req[key])
		if v == "" {
			continue
		}
		values = append(values, v)
		if !spec.Composite {
			break
		}
	}
	if len(values) == 0 && spec.ResponseTarget != "" && resp != nil {
		if v := auditScalarText(auditLookupPath(resp, spec.ResponseTarget)); v != "" {
			values = append(values, v)
		}
	}
	return strings.Join(values, "/")
}

func auditOmitted(spec adminAuditSpec, key string) bool {
	for _, k := range spec.Omit {
		if k == key {
			return true
		}
	}
	return false
}

// auditSummary 生成 “字段=值” 形式的摘要；只用请求里出现的字段，敏感字段与 Omit 字段不进入摘要。
func auditSummary(spec adminAuditSpec, req map[string]any) string {
	keys := spec.Summary
	if len(keys) == 0 {
		for k, v := range req {
			if strings.HasPrefix(k, "_") {
				continue
			}
			switch v.(type) {
			case map[string]any, []any, nil:
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 8 {
			keys = keys[:8]
		}
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v, ok := req[k]
		if !ok || auditOmitted(spec, k) || isSensitiveAuditKey(k) {
			continue
		}
		text := auditScalarText(sanitizeAuditValue(k, v, 1))
		if text == "" {
			continue
		}
		parts = append(parts, k+"="+cleanAuditText(text, 80))
	}
	return strings.Join(parts, " ")
}

func auditErrorMessage(resp map[string]any, raw []byte, code int) string {
	for _, key := range []string{"error", "message"} {
		if s, ok := resp[key].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	if resp == nil {
		if text := strings.TrimSpace(string(raw)); text != "" {
			return text
		}
	}
	return http.StatusText(code)
}

// adminAuditMiddleware 按路由表记录审计日志；不在表内（或 When 返回 false）的请求直接放行。
func (s *Server) adminAuditMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		spec, ok := lookupAdminAuditSpec(c.Request.Method, c.FullPath())
		if !ok || (spec.When != nil && !spec.When(c)) {
			c.Next()
			return
		}
		req := captureAdminAuditRequest(c)
		entry := &AdminAuditEntry{Action: spec.Action, TargetType: spec.TargetType}
		c.Set(adminAuditContextKey, entry)
		writer := &auditResponseWriter{ResponseWriter: c.Writer}
		c.Writer = writer
		defer func() {
			c.Writer = writer.ResponseWriter
		}()

		c.Next()

		mergeAuditFormValues(c, req)
		code := writer.Status()
		resp := parseAuditJSONObject(writer.buf.Bytes())
		status := auditStatusForHTTP(code)
		if status == auditStatusOK {
			if okValue, has := resp["ok"].(bool); has && !okValue {
				status = auditStatusError
			}
		}
		if entry.Status == "" {
			entry.Status = status
		}
		if entry.Status != auditStatusOK && entry.ErrorMessage == "" {
			entry.ErrorMessage = auditErrorMessage(resp, writer.buf.Bytes(), code)
		}
		if entry.TargetID == "" {
			var okResp map[string]any
			if status == auditStatusOK {
				okResp = resp
			}
			entry.TargetID = auditTargetID(spec, req, okResp)
		}
		for _, k := range spec.Omit {
			delete(req, k)
		}
		if entry.Summary == "" {
			entry.Summary = auditSummary(spec, req)
		}
		entry.After = mergeAuditAfter(req, entry.After)
		s.recordAdminAudit(c, *entry)
	}
}

// mergeAuditAfter 把处理器提供的结果合并进请求参数；两者都是对象时同名字段以处理器为准，否则处理器的值优先。
func mergeAuditAfter(req map[string]any, handlerAfter any) any {
	if handlerAfter == nil {
		if len(req) == 0 {
			return nil
		}
		return req
	}
	extra, ok := toAuditGeneric(handlerAfter).(map[string]any)
	if !ok {
		return handlerAfter
	}
	merged := make(map[string]any, len(req)+len(extra))
	for k, v := range req {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	return merged
}

// ---------- 存储 ----------

func auditJSONParam(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case json.RawMessage:
		if len(t) == 0 {
			return nil
		}
		return string(t)
	}
	if raw := sanitizeAuditPayload(v); raw != nil {
		return string(raw)
	}
	return nil
}

func (s *Store) InsertAdminAuditLog(ctx context.Context, e AdminAuditEntry) error {
	if s == nil || s.db == nil {
		return errors.New("database unavailable")
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO admin_audit_logs(
  created_at, actor, actor_role, action, target_type, target_id, summary,
  before_json, after_json, status, error_message, client_ip
)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,$10,$11,$12)`,
		e.CreatedAt, e.Actor, e.ActorRole, e.Action, e.TargetType, e.TargetID, e.Summary,
		auditJSONParam(e.Before), auditJSONParam(e.After), normalizeAuditStatus(e.Status), e.ErrorMessage, e.ClientIP,
	)
	return err
}

// escapeAuditLike 转义 LIKE / ILIKE 模式里的通配符（配合 ESCAPE '\'）。
func escapeAuditLike(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
}

// buildAdminAuditWhere 生成筛选条件；action 既匹配完整动作名，也匹配 “前缀.” 开头的一组动作（例如 points）。
func buildAdminAuditWhere(f adminAuditFilter) (string, []any) {
	conds := make([]string, 0, 8)
	args := make([]any, 0, 8)
	add := func(cond string, vals ...any) {
		args = append(args, vals...)
		conds = append(conds, cond)
	}
	if v := strings.TrimSpace(f.Actor); v != "" {
		add(fmt.Sprintf("actor = $%d", len(args)+1), v)
	}
	if v := strings.TrimSpace(f.Action); v != "" {
		n := len(args)
		add(fmt.Sprintf(`(action = $%d OR action LIKE $%d ESCAPE '\')`, n+1, n+2), v, escapeAuditLike(v)+".%")
	}
	if v := strings.TrimSpace(f.TargetType); v != "" {
		add(fmt.Sprintf("target_type = $%d", len(args)+1), v)
	}
	if v := strings.TrimSpace(f.Status); v != "" {
		add(fmt.Sprintf("status = $%d", len(args)+1), normalizeAuditStatus(v))
	}
	if v := strings.TrimSpace(f.Query); v != "" {
		n := len(args) + 1
		add(fmt.Sprintf(`(target_id ILIKE $%[1]d ESCAPE '\' OR summary ILIKE $%[1]d ESCAPE '\' OR actor ILIKE $%[1]d ESCAPE '\'
  OR action ILIKE $%[1]d ESCAPE '\' OR error_message ILIKE $%[1]d ESCAPE '\' OR client_ip ILIKE $%[1]d ESCAPE '\')`, n), "%"+escapeAuditLike(v)+"%")
	}
	if f.From != nil {
		add(fmt.Sprintf("created_at >= $%d", len(args)+1), *f.From)
	}
	if f.To != nil {
		add(fmt.Sprintf("created_at <= $%d", len(args)+1), *f.To)
	}
	if len(conds) == 0 {
		return "", args
	}
	return "WHERE " + strings.Join(conds, "\n  AND "), args
}

func (s *Store) ListAdminAuditLogs(ctx context.Context, f adminAuditFilter) ([]AdminAuditEntry, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, errors.New("database unavailable")
	}
	where, args := buildAdminAuditWhere(f)
	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_audit_logs `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := f.Limit
	if limit <= 0 {
		limit = adminAuditDefaultLimit
	}
	offset := max(f.Offset, 0)
	n := len(args)
	query := fmt.Sprintf(`
SELECT id, created_at, actor, actor_role, action, target_type, target_id, summary,
       COALESCE(before_json::text, ''), COALESCE(after_json::text, ''), status, error_message, client_ip
FROM admin_audit_logs
%s
ORDER BY created_at DESC, id DESC
LIMIT $%d OFFSET $%d`, where, n+1, n+2)
	rows, err := s.db.QueryContext(ctx, query, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]AdminAuditEntry, 0)
	for rows.Next() {
		var e AdminAuditEntry
		var before, after string
		if err := rows.Scan(&e.ID, &e.CreatedAt, &e.Actor, &e.ActorRole, &e.Action, &e.TargetType, &e.TargetID, &e.Summary,
			&before, &after, &e.Status, &e.ErrorMessage, &e.ClientIP); err != nil {
			return nil, 0, err
		}
		e.CreatedAt = inBeijing(e.CreatedAt)
		if before != "" {
			e.Before = json.RawMessage(before)
		}
		if after != "" {
			e.After = json.RawMessage(after)
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

func (s *Store) ListAdminAuditActors(ctx context.Context) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("database unavailable")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT actor FROM admin_audit_logs ORDER BY actor LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var actor string
		if err := rows.Scan(&actor); err != nil {
			return nil, err
		}
		out = append(out, actor)
	}
	return out, rows.Err()
}

// ---------- 查询接口 ----------

// parseAuditTimeParam 解析 RFC3339 或北京时间日期（YYYY-MM-DD）；endOfDay 为 true 时日期取当天最后一刻。
func parseAuditTimeParam(v string, endOfDay bool) (*time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return &t, nil
	}
	t, err := time.ParseInLocation("2006-01-02", v, beijingLocation)
	if err != nil {
		return nil, err
	}
	if endOfDay {
		t = endOfDateForPostgres(t)
	}
	return &t, nil
}

func parseAdminAuditFilter(c *gin.Context, csvMode bool) (adminAuditFilter, error) {
	f := adminAuditFilter{
		Actor:      strings.TrimSpace(c.Query("actor")),
		Action:     strings.TrimSpace(c.Query("action")),
		TargetType: strings.TrimSpace(c.Query("target_type")),
		Status:     strings.TrimSpace(c.Query("status")),
		Query:      strings.TrimSpace(c.Query("q")),
		Offset:     parseOffset(c.Query("offset"), 0, 10_000_000),
	}
	if len([]rune(f.Query)) > 200 {
		return f, errors.New("q 不能超过 200 个字符")
	}
	if f.Status != "" {
		switch f.Status {
		case auditStatusOK, auditStatusError, auditStatusDenied:
		default:
			return f, errors.New("status 只能是 ok、error 或 denied")
		}
	}
	if csvMode {
		f.Limit = parseLimit(c.Query("limit"), adminAuditMaxCSVRows, adminAuditMaxCSVRows)
	} else {
		f.Limit = parseLimit(c.Query("limit"), adminAuditDefaultLimit, adminAuditMaxLimit)
	}
	from, err := parseAuditTimeParam(c.Query("from"), false)
	if err != nil {
		return f, errors.New("from 时间格式不合法，建议 RFC3339 或 YYYY-MM-DD")
	}
	to, err := parseAuditTimeParam(c.Query("to"), true)
	if err != nil {
		return f, errors.New("to 时间格式不合法，建议 RFC3339 或 YYYY-MM-DD")
	}
	if from != nil && to != nil && to.Before(*from) {
		return f, errors.New("to 不能早于 from")
	}
	f.From, f.To = from, to
	return f, nil
}

func auditJSONText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case json.RawMessage:
		return string(t)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

func writeAdminAuditCSV(c *gin.Context, rows []AdminAuditEntry, now time.Time) {
	filename := fmt.Sprintf("admin_audit_%s.csv", inBeijing(now).Format("20060102_150405"))
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{"id", "created_at", "actor", "actor_role", "action", "target_type", "target_id", "status", "summary", "error_message", "client_ip", "before_json", "after_json"})
	for _, e := range rows {
		_ = w.Write([]string{
			strconv.FormatInt(e.ID, 10),
			formatRFC3339InBeijing(e.CreatedAt),
			csvSafeCell(e.Actor),
			csvSafeCell(e.ActorRole),
			csvSafeCell(e.Action),
			csvSafeCell(e.TargetType),
			csvSafeCell(e.TargetID),
			csvSafeCell(e.Status),
			csvSafeCell(e.Summary),
			csvSafeCell(e.ErrorMessage),
			csvSafeCell(e.ClientIP),
			csvSafeCell(auditJSONText(e.Before)),
			csvSafeCell(auditJSONText(e.After)),
		})
	}
	w.Flush()
}

// handleAdminAuditLogs：GET /api/admin/audit-logs（超级管理员），?format=csv 导出。
func (s *Server) handleAdminAuditLogs(c *gin.Context) {
	backend := s.auditBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	csvMode := auditWhenCSV(c)
	f, err := parseAdminAuditFilter(c, csvMode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	logs, total, err := backend.ListAdminAuditLogs(ctx, f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if csvMode {
		writeAdminAuditCSV(c, logs, s.auditNow())
		return
	}
	actors, err := backend.ListAdminAuditActors(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"logs":    logs,
		"total":   total,
		"limit":   f.Limit,
		"offset":  f.Offset,
		"actions": adminAuditActionCatalog(),
		"actors":  actors,
	})
}

func (s *Server) registerAdminAuditRoutes(admin *gin.RouterGroup) {
	admin.GET("/audit-logs", s.requireSuperAdmin(), s.handleAdminAuditLogs)
}

// powerUserPermissionFlags 把权限位展开成与请求字段同名的开关，便于在审计详情里对照变更前后。
func powerUserPermissionFlags(perms uint32) map[string]bool {
	return map[string]bool{
		"can_view_board":            perms&permViewBoard != 0,
		"can_view_nodes":            perms&permViewNodes != 0,
		"can_manage_nodes":          perms&permManageNodes != 0,
		"can_manage_points":         perms&permManagePoints != 0,
		"can_points_users":          perms&permPointsUsers != 0,
		"can_points_batch_filtered": perms&permPointsBatchFiltered != 0,
		"can_points_batch_all":      perms&permPointsBatchAll != 0,
		"can_points_records":        perms&permPointsRecords != 0,
		"can_points_monthly":        perms&permPointsMonthly != 0,
		"can_points_special_rules":  perms&permPointsSpecialRules != 0,
		"can_review_requests":       perms&permReviewRequests != 0,
		"can_manage_platform_users": perms&permManagePlatformUsers != 0,
	}
}
