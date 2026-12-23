package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 统一动态 SSH 登录横幅（管理端“趣味 → SSH 横幅”）。
//
// 设置保存在 app_settings，节点 Agent 通过 /api/agent/ssh-notices 随个人未读消息一起取回，
// 渲染与落盘见 node-agent/ssh_notices*.go。横幅是集群级的，与账号无关：
//   - 使用规范与资源提醒由管理员配置，登录时只读本地文件，不做 du 之类的耗时统计。
//   - 节假日活动进行中时附带公开信息（名称、折扣、时间窗口），绝不包含自动审批等管理端规则。
//   - skip_users 里的账号不显示集群横幅（仍会显示个人未读消息），默认不跳过任何账号。

const (
	appSettingSSHBannerEnabled     = "ssh_banner_enabled"
	appSettingSSHBannerTitle       = "ssh_banner_title"
	appSettingSSHBannerTheme       = "ssh_banner_theme"
	appSettingSSHBannerSubtitle    = "ssh_banner_subtitle"
	appSettingSSHBannerASCIIArt    = "ssh_banner_ascii_art"
	appSettingSSHBannerPolicyLines = "ssh_banner_policy_lines"
	appSettingSSHBannerShowHoliday = "ssh_banner_show_holiday"
	appSettingSSHBannerSkipUsers   = "ssh_banner_skip_users"

	sshBannerDefaultTitle       = "Bursar"
	sshBannerDefaultTheme       = "cyan"
	sshBannerDefaultSubtitle    = "集群使用规范与提醒"
	sshBannerTitleMaxRunes      = 80
	sshBannerSubtitleMaxRunes   = 80
	sshBannerASCIIArtMaxLines   = 12
	sshBannerASCIIArtMaxCols    = 72
	sshBannerPolicyMaxLines     = 20
	sshBannerPolicyLineMaxRunes = 300
	sshBannerMaxSkipUsers       = 100
	sshBannerDefaultASCIIArt    = `██████╗ ██╗   ██╗██████╗ ███████╗ █████╗ ██████╗
██╔══██╗██║   ██║██╔══██╗██╔════╝██╔══██╗██╔══██╗
██████╔╝██║   ██║██████╔╝███████╗███████║██████╔╝
██╔══██╗██║   ██║██╔══██╗╚════██║██╔══██║██╔══██╗
██████╔╝╚██████╔╝██║  ██║███████║██║  ██║██║  ██║
╚═════╝  ╚═════╝ ╚═╝  ╚═╝╚══════╝╚═╝  ╚═╝╚═╝  ╚═╝`
)

var sshBannerSkipUserPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

// sshBannerThemes 是允许的配色主题，与 node-agent/ssh_notices_render.go 的调色板一一对应。
var sshBannerThemes = map[string]struct{}{
	"cyan":    {},
	"pink":    {},
	"festive": {},
	"emerald": {},
	"amber":   {},
	"violet":  {},
}

// sshBannerTerminalSequence 匹配终端控制序列（CSI / OSC / DCS / 其余 ESC 序列及 C1 单字符写法）。
// 管理员粘贴的字符画可能携带颜色转义，保存前一律剥离，避免把控制符写进数据库并下发到登录横幅。
var sshBannerTerminalSequence = regexp.MustCompile(
	`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]` +
		`|(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}-\x{9f}])[^\x07\x1b\x{9c}]*(?:\x07|\x1b\\|\x{9c})?` +
		`|\x1b[ -/]*[0-~]`)

// SSHBannerSettings 是动态 SSH 登录横幅的管理端设置。
type SSHBannerSettings struct {
	Enabled     bool     `json:"enabled"`
	Title       string   `json:"title"`
	Theme       string   `json:"theme"`
	Subtitle    string   `json:"subtitle"`
	ASCIIArt    string   `json:"ascii_art"`
	PolicyLines []string `json:"policy_lines"`
	ShowHoliday bool     `json:"show_holiday"`
	SkipUsers   []string `json:"skip_users"`
}

// sshBannerSettingsBackend 是设置的读写接口，Store 与测试替身都实现它。
type sshBannerSettingsBackend interface {
	LoadSSHBannerSettings(ctx context.Context) (SSHBannerSettings, error)
	SaveSSHBannerSettings(ctx context.Context, settings SSHBannerSettings) error
}

// sshBannerDefaultPolicyLines 返回默认的使用规范与资源提醒（每次返回新切片，调用方可以修改）。
func sshBannerDefaultPolicyLines() []string {
	return []string{
		"1. 仅支持 SSH 命令行访问，不提供远程桌面。",
		"2. 训练环境与数据请放在 /mnt 下，不要占用 $HOME。",
		"3. 严禁挖矿或运行来源不明的脚本。",
		"4. GPU 共享使用：先查看占用，显存按需申请，用完及时释放。",
		"5. 磁盘、配额与余额提醒统一走平台通知渠道，请留意查看。",
	}
}

// defaultSSHBannerSettings 默认关闭，滚动升级时不会与旧静态横幅重复显示，由管理员确认后再打开。
func defaultSSHBannerSettings() SSHBannerSettings {
	return SSHBannerSettings{
		Enabled:     false,
		Title:       sshBannerDefaultTitle,
		Theme:       sshBannerDefaultTheme,
		Subtitle:    sshBannerDefaultSubtitle,
		ASCIIArt:    sshBannerDefaultASCIIArt,
		PolicyLines: sshBannerDefaultPolicyLines(),
		ShowHoliday: true,
		SkipUsers:   []string{},
	}
}

// AgentSSHBanner 是下发给节点 Agent 的集群横幅内容。
type AgentSSHBanner struct {
	Enabled     bool                   `json:"enabled"`
	Title       string                 `json:"title"`
	Theme       string                 `json:"theme"`
	Subtitle    string                 `json:"subtitle"`
	ASCIIArt    string                 `json:"ascii_art"`
	PolicyLines []string               `json:"policy_lines"`
	SkipUsers   []string               `json:"skip_users"`
	Holiday     *AgentSSHBannerHoliday `json:"holiday,omitempty"`
}

// AgentSSHBannerHoliday 只包含用户可见的公开字段，不要增加自动审批相关字段。
type AgentSSHBannerHoliday struct {
	Name             string    `json:"name"`
	DiscountEnabled  bool      `json:"discount_enabled"`
	DiscountRate     float64   `json:"discount_rate"`
	StartAt          time.Time `json:"start_at"`
	EndAt            time.Time `json:"end_at"`
	AtmosphereEffect string    `json:"atmosphere_effect,omitempty"`
}

func (s *Server) sshBannerSettingsStorage() sshBannerSettingsBackend {
	if s.sshBannerStore != nil {
		return s.sshBannerStore
	}
	if b, ok := s.sshNoticeStorage().(sshBannerSettingsBackend); ok {
		return b
	}
	if s.store != nil && s.store.db != nil {
		return s.store
	}
	return nil
}

// ---------- 存储 ----------

func (s *Store) LoadSSHBannerSettings(ctx context.Context) (SSHBannerSettings, error) {
	out := defaultSSHBannerSettings()
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM app_settings WHERE key = ANY($1)`,
		pq.Array([]string{
			appSettingSSHBannerEnabled,
			appSettingSSHBannerTitle,
			appSettingSSHBannerTheme,
			appSettingSSHBannerSubtitle,
			appSettingSSHBannerASCIIArt,
			appSettingSSHBannerPolicyLines,
			appSettingSSHBannerShowHoliday,
			appSettingSSHBannerSkipUsers,
		}))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	stored := make(map[string]string, 8)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return out, err
		}
		stored[key] = value
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if v, ok := stored[appSettingSSHBannerEnabled]; ok {
		out.Enabled = parseSettingBool(v, false)
	}
	if v, ok := stored[appSettingSSHBannerTitle]; ok {
		if title := strings.TrimSpace(v); title != "" {
			out.Title = title
		}
	}
	if v, ok := stored[appSettingSSHBannerTheme]; ok {
		if theme, err := normalizeSSHBannerTheme(v); err == nil {
			out.Theme = theme
		}
	}
	if v, ok := stored[appSettingSSHBannerSubtitle]; ok {
		if subtitle := sanitizeSSHBannerLine(v); subtitle != "" {
			if utf8.RuneCountInString(subtitle) > sshBannerSubtitleMaxRunes {
				subtitle = string([]rune(subtitle)[:sshBannerSubtitleMaxRunes])
			}
			out.Subtitle = subtitle
		}
	}
	if v, ok := stored[appSettingSSHBannerASCIIArt]; ok {
		out.ASCIIArt = sanitizeSSHBannerASCIIArt(v)
	}
	if v, ok := stored[appSettingSSHBannerPolicyLines]; ok {
		var lines []string
		if err := json.Unmarshal([]byte(v), &lines); err == nil {
			if lines == nil {
				lines = []string{}
			}
			out.PolicyLines = lines
		}
	}
	if v, ok := stored[appSettingSSHBannerShowHoliday]; ok {
		out.ShowHoliday = parseSettingBool(v, true)
	}
	if v, ok := stored[appSettingSSHBannerSkipUsers]; ok {
		var users []string
		if err := json.Unmarshal([]byte(v), &users); err == nil {
			if users == nil {
				users = []string{}
			}
			out.SkipUsers = users
		}
	}
	return out, nil
}

func (s *Store) SaveSSHBannerSettings(ctx context.Context, settings SSHBannerSettings) error {
	policyLines := settings.PolicyLines
	if policyLines == nil {
		policyLines = []string{}
	}
	skipUsers := settings.SkipUsers
	if skipUsers == nil {
		skipUsers = []string{}
	}
	policyJSON, err := json.Marshal(policyLines)
	if err != nil {
		return err
	}
	skipJSON, err := json.Marshal(skipUsers)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at)
VALUES ($1, $2, NOW()), ($3, $4, NOW()), ($5, $6, NOW()), ($7, $8, NOW()),
       ($9, $10, NOW()), ($11, $12, NOW()), ($13, $14, NOW()), ($15, $16, NOW())
ON CONFLICT (key) DO UPDATE
SET value=EXCLUDED.value, updated_at=NOW()`,
		appSettingSSHBannerEnabled, strconv.FormatBool(settings.Enabled),
		appSettingSSHBannerTitle, settings.Title,
		appSettingSSHBannerTheme, settings.Theme,
		appSettingSSHBannerSubtitle, settings.Subtitle,
		appSettingSSHBannerASCIIArt, settings.ASCIIArt,
		appSettingSSHBannerPolicyLines, string(policyJSON),
		appSettingSSHBannerShowHoliday, strconv.FormatBool(settings.ShowHoliday),
		appSettingSSHBannerSkipUsers, string(skipJSON))
	return err
}

// ---------- 校验 ----------

func normalizeSSHBannerTitle(raw string) (string, error) {
	title := strings.Join(strings.Fields(strings.ReplaceAll(clipWorkspaceText(raw, 0), "\x00", "")), " ")
	if title == "" {
		return "", workspaceBadRequest("invalid_title", "横幅标题不能为空")
	}
	if utf8.RuneCountInString(title) > sshBannerTitleMaxRunes {
		return "", workspaceBadRequest("invalid_title", fmt.Sprintf("横幅标题不能超过 %d 个字", sshBannerTitleMaxRunes))
	}
	return title, nil
}

func normalizeSSHBannerTheme(raw string) (string, error) {
	theme := strings.ToLower(strings.TrimSpace(raw))
	if theme == "" {
		return sshBannerDefaultTheme, nil
	}
	if _, ok := sshBannerThemes[theme]; !ok {
		return "", workspaceBadRequest("invalid_theme", "不支持的配色主题")
	}
	return theme, nil
}

// sanitizeSSHBannerLine 清理单行文本里的终端控制序列与不可见字符，合并连续空白。
func sanitizeSSHBannerLine(raw string) string {
	cleaned := sshBannerTerminalSequence.ReplaceAllString(strings.ToValidUTF8(raw, ""), "")
	var b strings.Builder
	for _, r := range cleaned {
		if unicode.IsSpace(r) {
			b.WriteByte(' ')
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func normalizeSSHBannerSubtitle(raw string) (string, error) {
	subtitle := sanitizeSSHBannerLine(raw)
	if subtitle == "" {
		return sshBannerDefaultSubtitle, nil
	}
	if utf8.RuneCountInString(subtitle) > sshBannerSubtitleMaxRunes {
		return "", workspaceBadRequest("invalid_subtitle", fmt.Sprintf("副标题不能超过 %d 个字", sshBannerSubtitleMaxRunes))
	}
	return subtitle, nil
}

// sanitizeSSHBannerASCIIArt 保留换行与行首空格，去掉 ANSI/控制字符，统一换行符并去掉行尾空白。
func sanitizeSSHBannerASCIIArt(raw string) string {
	cleaned := strings.ToValidUTF8(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")
	cleaned = sshBannerTerminalSequence.ReplaceAllString(cleaned, "")
	lines := strings.Split(cleaned, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		var b strings.Builder
		for _, r := range line {
			if r == '\t' {
				b.WriteByte(' ')
				continue
			}
			if !unicode.IsPrint(r) {
				continue
			}
			b.WriteRune(r)
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

// sshBannerRuneDisplayWidth 与 node-agent 的宽度规则一致：东亚宽字符与表情按 2 列，组合符号 0 列。
func sshBannerRuneDisplayWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case unicode.In(r, unicode.Mn, unicode.Me):
		return 0
	case r >= 0x1100 && r <= 0x115f,
		r >= 0x2600 && r <= 0x27bf,
		r >= 0x2e80 && r <= 0xa4cf,
		r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f,
		r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f000 && r <= 0x1faff,
		r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func sshBannerDisplayWidth(text string) int {
	width := 0
	for _, r := range text {
		width += sshBannerRuneDisplayWidth(r)
	}
	return width
}

func normalizeSSHBannerASCIIArt(raw string) (string, error) {
	art := sanitizeSSHBannerASCIIArt(raw)
	if art == "" {
		return "", nil
	}
	lines := strings.Split(art, "\n")
	if len(lines) > sshBannerASCIIArtMaxLines {
		return "", workspaceBadRequest("invalid_ascii_art", fmt.Sprintf("字符画最多 %d 行", sshBannerASCIIArtMaxLines))
	}
	for _, line := range lines {
		if sshBannerDisplayWidth(line) > sshBannerASCIIArtMaxCols {
			return "", workspaceBadRequest("invalid_ascii_art", fmt.Sprintf("字符画每行不能超过 %d 列", sshBannerASCIIArtMaxCols))
		}
	}
	return art, nil
}

func normalizeSSHBannerPolicyLines(raw []string) ([]string, error) {
	if len(raw) > sshBannerPolicyMaxLines {
		return nil, workspaceBadRequest("invalid_policy_lines", fmt.Sprintf("使用提醒最多 %d 行", sshBannerPolicyMaxLines))
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text := strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(item, "\x00", ""), "\r\n", "\n")), " ")
		if text == "" {
			continue
		}
		if utf8.RuneCountInString(text) > sshBannerPolicyLineMaxRunes {
			return nil, workspaceBadRequest("invalid_policy_lines", fmt.Sprintf("每行使用提醒不能超过 %d 个字", sshBannerPolicyLineMaxRunes))
		}
		out = append(out, text)
	}
	return out, nil
}

func normalizeSSHBannerSkipUsers(raw []string) ([]string, error) {
	if len(raw) > sshBannerMaxSkipUsers {
		return nil, workspaceBadRequest("invalid_skip_users", fmt.Sprintf("跳过名单最多 %d 个账号", sshBannerMaxSkipUsers))
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, name := range strings.FieldsFunc(item, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if !sshBannerSkipUserPattern.MatchString(name) {
				return nil, workspaceBadRequest("invalid_skip_users", fmt.Sprintf("账号名不合法：%s", name))
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	if len(out) > sshBannerMaxSkipUsers {
		return nil, workspaceBadRequest("invalid_skip_users", fmt.Sprintf("跳过名单最多 %d 个账号", sshBannerMaxSkipUsers))
	}
	return out, nil
}

// ---------- 节点下发 ----------

// sshBannerForAgent 组装节点 Agent 需要的横幅内容。没有设置后端时返回 nil，保持与旧版节点兼容。
func (s *Server) sshBannerForAgent(ctx context.Context, now time.Time) (*AgentSSHBanner, error) {
	backend := s.sshBannerSettingsStorage()
	if backend == nil {
		return nil, nil
	}
	settings, err := backend.LoadSSHBannerSettings(ctx)
	if err != nil {
		return nil, err
	}
	theme := sshBannerDefaultTheme
	if normalized, err := normalizeSSHBannerTheme(settings.Theme); err == nil {
		theme = normalized
	}
	subtitle := sanitizeSSHBannerLine(settings.Subtitle)
	if subtitle == "" {
		subtitle = sshBannerDefaultSubtitle
	}
	if utf8.RuneCountInString(subtitle) > sshBannerSubtitleMaxRunes {
		subtitle = strings.TrimSpace(string([]rune(subtitle)[:sshBannerSubtitleMaxRunes]))
	}
	banner := &AgentSSHBanner{
		Enabled:     settings.Enabled,
		Title:       settings.Title,
		Theme:       theme,
		Subtitle:    subtitle,
		ASCIIArt:    sanitizeSSHBannerASCIIArt(settings.ASCIIArt),
		PolicyLines: append([]string{}, settings.PolicyLines...),
		SkipUsers:   append([]string{}, settings.SkipUsers...),
	}
	if banner.PolicyLines == nil {
		banner.PolicyLines = []string{}
	}
	if banner.SkipUsers == nil {
		banner.SkipUsers = []string{}
	}
	if settings.ShowHoliday {
		campaign, err := s.activeHolidayCampaign(ctx, now)
		if err != nil {
			return nil, err
		}
		if campaign != nil {
			banner.Holiday = &AgentSSHBannerHoliday{
				Name:             campaign.Name,
				DiscountEnabled:  campaign.discounted(),
				DiscountRate:     campaign.DiscountRate,
				StartAt:          inBeijing(campaign.StartAt),
				EndAt:            inBeijing(campaign.EndAt),
				AtmosphereEffect: resolveHolidayEffect(campaign.AtmosphereEffect, campaign.PresetKey),
			}
		}
	}
	return banner, nil
}

// ---------- 接口 ----------

// registerSSHBannerAdminRoutes 挂在 /api/admin 下，仅超级管理员。
func (s *Server) registerSSHBannerAdminRoutes(admin *gin.RouterGroup) {
	admin.GET("/ssh-banner/settings", s.requireSuperAdmin(), s.handleAdminSSHBannerSettings)
	admin.PUT("/ssh-banner/settings", s.requireSuperAdmin(), s.handleAdminSSHBannerSettingsSet)
}

func (s *Server) sshBannerBackendOr500(c *gin.Context) (sshBannerSettingsBackend, bool) {
	b := s.sshBannerSettingsStorage()
	if b == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "存储未初始化"})
		return nil, false
	}
	return b, true
}

// handleAdminSSHBannerSettings：GET /api/admin/ssh-banner/settings
func (s *Server) handleAdminSSHBannerSettings(c *gin.Context) {
	b, ok := s.sshBannerBackendOr500(c)
	if !ok {
		return
	}
	settings, err := b.LoadSSHBannerSettings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, settings)
}

// handleAdminSSHBannerSettingsSet：PUT /api/admin/ssh-banner/settings，只修改请求中出现的字段。
func (s *Server) handleAdminSSHBannerSettingsSet(c *gin.Context) {
	var req struct {
		Enabled     *bool     `json:"enabled"`
		Title       *string   `json:"title"`
		Theme       *string   `json:"theme"`
		Subtitle    *string   `json:"subtitle"`
		ASCIIArt    *string   `json:"ascii_art"`
		PolicyLines *[]string `json:"policy_lines"`
		ShowHoliday *bool     `json:"show_holiday"`
		SkipUsers   *[]string `json:"skip_users"`
	}
	if err := c.ShouldBindJSON(&req); err != nil ||
		(req.Enabled == nil && req.Title == nil && req.Theme == nil && req.Subtitle == nil && req.ASCIIArt == nil &&
			req.PolicyLines == nil && req.ShowHoliday == nil && req.SkipUsers == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	b, ok := s.sshBannerBackendOr500(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	prev, err := b.LoadSSHBannerSettings(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	next := prev
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.Title != nil {
		title, err := normalizeSSHBannerTitle(*req.Title)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.Title = title
	}
	if req.Theme != nil {
		theme, err := normalizeSSHBannerTheme(*req.Theme)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.Theme = theme
	}
	if req.Subtitle != nil {
		subtitle, err := normalizeSSHBannerSubtitle(*req.Subtitle)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.Subtitle = subtitle
	}
	if req.ASCIIArt != nil {
		art, err := normalizeSSHBannerASCIIArt(*req.ASCIIArt)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.ASCIIArt = art
	}
	if req.PolicyLines != nil {
		lines, err := normalizeSSHBannerPolicyLines(*req.PolicyLines)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.PolicyLines = lines
	}
	if req.ShowHoliday != nil {
		next.ShowHoliday = *req.ShowHoliday
	}
	if req.SkipUsers != nil {
		users, err := normalizeSSHBannerSkipUsers(*req.SkipUsers)
		if err != nil {
			writeWorkspaceError(c, err, "")
			return
		}
		next.SkipUsers = users
	}
	if err := b.SaveSSHBannerSettings(ctx, next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before, e.After = prev, next
	}
	c.JSON(http.StatusOK, next)
}
