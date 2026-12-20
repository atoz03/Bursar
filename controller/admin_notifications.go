package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

const (
	// 管理员 / 运维事件
	NotifyEventRegistrationCreated  = "registration.created"
	NotifyEventProfileChangeCreated = "profile_change.created"
	NotifyEventPointsRequestCreated = "points_request.created"
	NotifyEventAccountRequestOpen   = "account_request.open"
	NotifyEventAccountRequestUnbind = "account_request.unbind"
	NotifyEventNodeAlert            = "node.alert"
	NotifyEventSecurityAlert        = "security.alert"

	// 集群健康与资源治理（cluster_governance.go、gpu_idle_watch.go），仅超级管理员可订阅。
	NotifyEventGPUHardwareAlert = "gpu.hardware.alert"
	NotifyEventDiskUsageAlert   = "disk.usage.alert"
	NotifyEventGPUIdleEscalated = "gpu.idle.escalated"

	// 普通用户 / 个人中心事件
	NotifyEventUserPointsLowBalance       = "user.points.low_balance"
	NotifyEventUserPointsRequestReviewed  = "user.points_request.reviewed"
	NotifyEventUserAccountRequestReviewed = "user.account_request.reviewed"
	NotifyEventUserProfileChangeReviewed  = "user.profile_change.reviewed"
	NotifyEventUserGPURequestIncoming     = "user.gpu_request.incoming"
	NotifyEventUserGPURequestResponded    = "user.gpu_request.responded"
	NotifyEventUserProcessKilled          = "user.process.killed"
	NotifyEventUserAnnouncementPublished  = "user.announcement.published"
	NotifyEventUserGPUIdleReminder        = "user.gpu.idle_reminder"
	// 空卡提醒（gpu_availability_watch.go）：用户订阅的节点 / 型号空出足够 GPU 时，每条订阅发送一次。
	NotifyEventUserGPUAvailable = "user.gpu.available"
	// 月度预算预警（billing_monthly_report.go）：当月已用积分达到月度额度的预警比例时，每月提醒一次。
	NotifyEventUserPointsBudgetAlert = "user.points.budget_alert"

	notifyChannelTypeTelegram = "telegram"
	notifyChannelTypeBark     = "bark"
	notifyChannelTypeWebhook  = "webhook"

	notifyScopeGlobal   = "global"
	notifyScopePersonal = "personal"

	NotifyPriorityLow      = "low"
	NotifyPriorityNormal   = "normal"
	NotifyPriorityHigh     = "high"
	NotifyPriorityCritical = "critical"

	notifyMaxAttempts           = 5
	maxPersonalChannelsForUser  = 3
	userTestNotifyCooldown      = 15 * time.Second
	defaultUserPointsLowThresh  = 100.0
	defaultQuietStartHour       = 23
	defaultQuietEndHour         = 8
)

type AdminNotificationEventDef struct {
	Key             string `json:"key"`
	Label           string `json:"label"`
	Description     string `json:"description"`
	Category        string `json:"category"` // "admin" | "user"
	DefaultPriority string `json:"default_priority"`
	AdminOnly       bool   `json:"admin_only"`
}

var allAdminNotificationEvents = []AdminNotificationEventDef{
	// 管理员 / 运维事件
	{
		Key:             NotifyEventRegistrationCreated,
		Label:           "新注册申请",
		Description:     "用户完成注册邮箱验证并进入审核队列时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventProfileChangeCreated,
		Label:           "资料变更申请",
		Description:     "用户提交用户名/邮箱/学号变更申请时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventPointsRequestCreated,
		Label:           "积分申请",
		Description:     "用户提交通用或节点积分申请时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventAccountRequestOpen,
		Label:           "节点账号开通申请",
		Description:     "用户申请在节点开通新账号时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
		AdminOnly:       true,
	},
	{
		Key:             NotifyEventAccountRequestUnbind,
		Label:           "节点账号解绑申请",
		Description:     "用户申请解绑已有节点账号时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
		AdminOnly:       true,
	},
	{
		Key:             NotifyEventNodeAlert,
		Label:           "节点磁盘/运行告警",
		Description:     "节点触发磁盘打满风险等运行告警时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityLow,
	},
	{
		Key:             NotifyEventSecurityAlert,
		Label:           "节点安全异常告警",
		Description:     "检测到疑似挖矿、高CPU负载、SSH爆破或端口扫描时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityLow,
	},
	{
		Key:             NotifyEventGPUHardwareAlert,
		Label:           "GPU 硬件告警",
		Description:     "连续上报出现掉卡、ECC 不可纠正错误或 GPU 过热时通知",
		Category:        "admin",
		DefaultPriority: NotifyPriorityHigh,
		AdminOnly:       true,
	},
	{
		Key:             NotifyEventDiskUsageAlert,
		Label:           "磁盘容量预警",
		Description:     "本地挂载使用率达到预警或严重阈值时通知，同一挂载点每级每天一次",
		Category:        "admin",
		DefaultPriority: NotifyPriorityNormal,
		AdminOnly:       true,
	},
	{
		Key:             NotifyEventGPUIdleEscalated,
		Label:           "GPU 空转升级通知",
		Description:     "进程占用显存而所在 GPU 空闲达到提醒时长两倍时通知管理员",
		Category:        "admin",
		DefaultPriority: NotifyPriorityNormal,
		AdminOnly:       true,
	},
	// 普通用户 / 个人中心事件
	{
		Key:             NotifyEventUserPointsLowBalance,
		Label:           "积分不足预警",
		Description:     "通用+结转余额降到自定义预警阈值以下时触发一次",
		Category:        "user",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventUserPointsBudgetAlert,
		Label:           "月度预算预警",
		Description:     "本月已用积分达到月度额度的预警比例（默认 80%）时提醒，每月一次",
		Category:        "user",
		DefaultPriority: NotifyPriorityNormal,
	},
	{
		Key:             NotifyEventUserPointsRequestReviewed,
		Label:           "积分申请审批结果",
		Description:     "管理员通过或驳回你的积分申请时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventUserAccountRequestReviewed,
		Label:           "节点账号开通/解绑结果",
		Description:     "管理员审批你的节点账号开通或解绑申请时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventUserProfileChangeReviewed,
		Label:           "资料变更审核结果",
		Description:     "管理员审批你的用户名/邮箱/学号变更申请时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityNormal,
	},
	{
		Key:             NotifyEventUserGPURequestIncoming,
		Label:           "收到同节点约卡请求",
		Description:     "他人向你的占卡声明发起约卡或借卡请求时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventUserGPURequestResponded,
		Label:           "约卡请求已获回复",
		Description:     "对方同意或拒绝你的约卡请求时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityHigh,
	},
	{
		Key:             NotifyEventUserProcessKilled,
		Label:           "进程被系统终止告警",
		Description:     "你的计费账号因欠费拦截等原因被终止进程时立即通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityCritical,
	},
	{
		Key:             NotifyEventUserGPUAvailable,
		Label:           "空卡提醒",
		Description:     "你订阅的节点或 GPU 型号空出足够的 GPU 时通知，每条订阅发送一次",
		Category:        "user",
		DefaultPriority: NotifyPriorityNormal,
	},
	{
		Key:             NotifyEventUserGPUIdleReminder,
		Label:           "GPU 空转提醒",
		Description:     "你的进程占用显存但所在 GPU 长时间空闲时提醒（不会结束进程）",
		Category:        "user",
		DefaultPriority: NotifyPriorityNormal,
	},
	{
		Key:             NotifyEventUserAnnouncementPublished,
		Label:           "平台新公告发布",
		Description:     "管理员发布新的平台公告时通知",
		Category:        "user",
		DefaultPriority: NotifyPriorityLow,
	},
}

func findNotificationEventDef(eventType string) (AdminNotificationEventDef, bool) {
	eventType = strings.TrimSpace(eventType)
	for _, def := range allAdminNotificationEvents {
		if def.Key == eventType {
			return def, true
		}
	}
	return AdminNotificationEventDef{}, false
}

func isValidNotificationEvent(eventType string) bool {
	_, ok := findNotificationEventDef(eventType)
	return ok
}

func isValidNotificationPriority(p string) bool {
	switch strings.TrimSpace(strings.ToLower(p)) {
	case NotifyPriorityLow, NotifyPriorityNormal, NotifyPriorityHigh, NotifyPriorityCritical:
		return true
	default:
		return false
	}
}

func normalizeNotificationPriority(p string, fallback string) string {
	p = strings.TrimSpace(strings.ToLower(p))
	if isValidNotificationPriority(p) {
		return p
	}
	if isValidNotificationPriority(fallback) {
		return fallback
	}
	return NotifyPriorityNormal
}

func defaultPriorityForEvent(eventType string) string {
	if def, ok := findNotificationEventDef(eventType); ok {
		return def.DefaultPriority
	}
	return NotifyPriorityNormal
}

func isWithinQuietHours(hour int, startHour int, endHour int) bool {
	if hour < 0 || hour > 23 || startHour < 0 || startHour > 23 || endHour < 0 || endHour > 23 {
		return false
	}
	if startHour == endHour {
		return false
	}
	if startHour < endHour {
		return hour >= startHour && hour < endHour
	}
	// 跨午夜，例如 23:00 - 08:00
	return hour >= startHour || hour < endHour
}

func resolveEffectivePriority(ch AdminNotificationChannel, eventType string, now time.Time) string {
	return resolveEffectivePriorityWithBase(ch, eventType, "", now)
}

// resolveEffectivePriorityWithBase 与 resolveEffectivePriority 相同，但事件可带基础优先级（例如磁盘
// 严重级别为 high、预警级别为 normal）；通道为该事件单独设置的优先级仍然优先，静默时段规则不变。
func resolveEffectivePriorityWithBase(ch AdminNotificationChannel, eventType string, base string, now time.Time) string {
	prio := defaultPriorityForEvent(eventType)
	if isValidNotificationPriority(base) {
		prio = strings.ToLower(strings.TrimSpace(base))
	}
	if ch.EventPriorities != nil {
		if custom, ok := ch.EventPriorities[eventType]; ok && isValidNotificationPriority(custom) {
			prio = strings.ToLower(strings.TrimSpace(custom))
		}
	}
	if ch.QuietHoursEnabled && prio != NotifyPriorityCritical {
		bjHour := now.In(beijingLocation).Hour()
		if isWithinQuietHours(bjHour, ch.QuietStartHour, ch.QuietEndHour) {
			return NotifyPriorityLow
		}
	}
	return prio
}

func barkLevelForPriority(priority string, fallback string) string {
	switch strings.TrimSpace(strings.ToLower(priority)) {
	case NotifyPriorityLow:
		return "passive"
	case NotifyPriorityNormal:
		return "active"
	case NotifyPriorityHigh:
		return "timeSensitive"
	case NotifyPriorityCritical:
		return "critical"
	default:
		if strings.TrimSpace(fallback) != "" {
			return strings.TrimSpace(fallback)
		}
		return "active"
	}
}

func canReceiveNotificationEvent(role string, perms uint32, eventType string) bool {
	def, ok := findNotificationEventDef(eventType)
	if !ok {
		return false
	}
	role = strings.TrimSpace(role)
	if def.Category == "user" {
		return role == "user" || role == "power_user"
	}
	switch role {
	case "admin":
		return true
	case "power_user":
		switch eventType {
		case NotifyEventRegistrationCreated, NotifyEventProfileChangeCreated:
			return perms&permReviewRequests != 0
		case NotifyEventPointsRequestCreated:
			return perms&(permPointsUsers|permManagePoints) != 0
		case NotifyEventAccountRequestOpen, NotifyEventAccountRequestUnbind:
			return false
		case NotifyEventNodeAlert, NotifyEventSecurityAlert:
			return perms&permManageNodes != 0
		default:
			return false
		}
	default:
		return false
	}
}

func hasAnyNotificationAccess(role string, perms uint32) bool {
	if strings.TrimSpace(role) == "admin" {
		return true
	}
	if strings.TrimSpace(role) == "power_user" {
		return perms&(permReviewRequests|permPointsUsers|permManagePoints|permManageNodes) != 0
	}
	return false
}

func allowedNotificationEventsFor(role string, perms uint32, categoryFilter string) []AdminNotificationEventDef {
	out := make([]AdminNotificationEventDef, 0, len(allAdminNotificationEvents))
	for _, def := range allAdminNotificationEvents {
		if categoryFilter != "" && def.Category != categoryFilter {
			continue
		}
		if canReceiveNotificationEvent(role, perms, def.Key) {
			out = append(out, def)
		}
	}
	return out
}

type AdminNotificationChannelConfig struct {
	// Telegram
	BotToken        string `json:"bot_token,omitempty"`
	ChatID          string `json:"chat_id,omitempty"`
	MessageThreadID int64  `json:"message_thread_id,omitempty"`
	APIBaseURL      string `json:"api_base_url,omitempty"`

	// Bark
	ServerURL string `json:"server_url,omitempty"`
	DeviceKey string `json:"device_key,omitempty"`
	Group     string `json:"group,omitempty"`
	Sound     string `json:"sound,omitempty"`
	Level     string `json:"level,omitempty"`

	// Generic Webhook
	URL     string            `json:"url,omitempty"`
	Secret  string            `json:"secret,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type AdminNotificationChannelConfigView struct {
	// Telegram
	HasBotToken     bool   `json:"has_bot_token,omitempty"`
	BotTokenMask    string `json:"bot_token_mask,omitempty"`
	ChatID          string `json:"chat_id,omitempty"`
	MessageThreadID int64  `json:"message_thread_id,omitempty"`
	APIBaseURL      string `json:"api_base_url,omitempty"`

	// Bark
	ServerURL     string `json:"server_url,omitempty"`
	HasDeviceKey  bool   `json:"has_device_key,omitempty"`
	DeviceKeyMask string `json:"device_key_mask,omitempty"`
	Group         string `json:"group,omitempty"`
	Sound         string `json:"sound,omitempty"`
	Level         string `json:"level,omitempty"`

	// Generic Webhook
	URL        string            `json:"url,omitempty"`
	HasSecret  bool              `json:"has_secret,omitempty"`
	SecretMask string            `json:"secret_mask,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
}

type AdminNotificationChannel struct {
	ChannelID         int64                          `json:"channel_id"`
	Name              string                         `json:"name"`
	ChannelType       string                         `json:"channel_type"`
	Scope             string                         `json:"scope"`
	OwnerRole         string                         `json:"owner_role"`
	OwnerUsername     string                         `json:"owner_username"`
	Enabled           bool                           `json:"enabled"`
	SubscribedEvents  []string                       `json:"subscribed_events"`
	EventPriorities   map[string]string              `json:"event_priorities"`
	QuietHoursEnabled bool                           `json:"quiet_hours_enabled"`
	QuietStartHour    int                            `json:"quiet_start_hour"`
	QuietEndHour      int                            `json:"quiet_end_hour"`
	Config            AdminNotificationChannelConfig `json:"-"`
	CreatedAt         time.Time                      `json:"created_at"`
	UpdatedAt         time.Time                      `json:"updated_at"`
}

type AdminNotificationChannelView struct {
	ChannelID         int64                              `json:"channel_id"`
	Name              string                             `json:"name"`
	ChannelType       string                             `json:"channel_type"`
	Scope             string                             `json:"scope"`
	OwnerRole         string                             `json:"owner_role"`
	OwnerUsername     string                             `json:"owner_username"`
	Enabled           bool                               `json:"enabled"`
	SubscribedEvents  []string                           `json:"subscribed_events"`
	EventPriorities   map[string]string                  `json:"event_priorities"`
	QuietHoursEnabled bool                               `json:"quiet_hours_enabled"`
	QuietStartHour    int                                `json:"quiet_start_hour"`
	QuietEndHour      int                                `json:"quiet_end_hour"`
	Config            AdminNotificationChannelConfigView `json:"config"`
	CreatedAt         time.Time                          `json:"created_at"`
	UpdatedAt         time.Time                          `json:"updated_at"`
}

type AdminNotificationDelivery struct {
	DeliveryID    int64      `json:"delivery_id"`
	ChannelID     int64      `json:"channel_id"`
	ChannelName   string     `json:"channel_name"`
	ChannelType   string     `json:"channel_type"`
	OwnerUsername string     `json:"owner_username"`
	EventType     string     `json:"event_type"`
	Priority      string     `json:"priority"`
	DedupeKey     string     `json:"dedupe_key"`
	Title         string     `json:"title"`
	Body          string     `json:"body"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	HTTPStatus    int        `json:"http_status"`
	LastError     string     `json:"last_error"`
	CreatedAt     time.Time  `json:"created_at"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type UserNotificationPreferences struct {
	Username           string    `json:"username"`
	PointsLowThreshold float64   `json:"points_low_threshold"`
	PointsLowArmed     bool      `json:"points_low_armed"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type AdminNotificationEvent struct {
	EventType      string
	TargetUsername string // 非空时仅路由到该用户的个人通道
	DedupeKey      string
	Title          string
	Body           string
	LinkPath       string
	Data           map[string]any
	// Priority 为空时使用事件默认优先级；非空时作为基础优先级（通道自定义优先级仍然优先）。
	Priority string
}

func maskSecretValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) <= 4 {
		return "****"
	}
	return "****" + raw[len(raw)-4:]
}

func maskHeaderValue(key, val string) string {
	lk := strings.ToLower(strings.TrimSpace(key))
	if strings.Contains(lk, "auth") || strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "key") {
		return maskSecretValue(val)
	}
	return val
}

func (ch AdminNotificationChannel) ToView() AdminNotificationChannelView {
	cfgView := AdminNotificationChannelConfigView{}
	switch ch.ChannelType {
	case notifyChannelTypeTelegram:
		cfgView.HasBotToken = strings.TrimSpace(ch.Config.BotToken) != ""
		cfgView.BotTokenMask = maskSecretValue(ch.Config.BotToken)
		cfgView.ChatID = ch.Config.ChatID
		cfgView.MessageThreadID = ch.Config.MessageThreadID
		cfgView.APIBaseURL = ch.Config.APIBaseURL
	case notifyChannelTypeBark:
		cfgView.ServerURL = ch.Config.ServerURL
		cfgView.HasDeviceKey = strings.TrimSpace(ch.Config.DeviceKey) != ""
		cfgView.DeviceKeyMask = maskSecretValue(ch.Config.DeviceKey)
		cfgView.Group = ch.Config.Group
		cfgView.Sound = ch.Config.Sound
		cfgView.Level = ch.Config.Level
	case notifyChannelTypeWebhook:
		cfgView.URL = ch.Config.URL
		cfgView.HasSecret = strings.TrimSpace(ch.Config.Secret) != ""
		cfgView.SecretMask = maskSecretValue(ch.Config.Secret)
		if len(ch.Config.Headers) > 0 {
			cfgView.Headers = make(map[string]string, len(ch.Config.Headers))
			for k, v := range ch.Config.Headers {
				cfgView.Headers[k] = maskHeaderValue(k, v)
			}
		}
	}
	events := ch.SubscribedEvents
	if events == nil {
		events = []string{}
	}
	prios := ch.EventPriorities
	if prios == nil {
		prios = map[string]string{}
	}
	return AdminNotificationChannelView{
		ChannelID:         ch.ChannelID,
		Name:              ch.Name,
		ChannelType:       ch.ChannelType,
		Scope:             ch.Scope,
		OwnerRole:         ch.OwnerRole,
		OwnerUsername:     ch.OwnerUsername,
		Enabled:           ch.Enabled,
		SubscribedEvents:  events,
		EventPriorities:   prios,
		QuietHoursEnabled: ch.QuietHoursEnabled,
		QuietStartHour:    ch.QuietStartHour,
		QuietEndHour:      ch.QuietEndHour,
		Config:            cfgView,
		CreatedAt:         ch.CreatedAt,
		UpdatedAt:         ch.UpdatedAt,
	}
}

func allowPrivateWebhookURLForRole(role string) bool {
	if strings.TrimSpace(role) != "admin" {
		return false
	}
	v := strings.TrimSpace(strings.ToLower(os.Getenv("GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL")))
	return v == "1" || v == "true" || v == "yes"
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func validateExternalEndpointURL(raw string, label string, resolveDNS bool, allowPrivate bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%s不能为空", label)
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return "", fmt.Errorf("%s格式无效", label)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s仅支持 http 或 https 协议", label)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("%s缺少主机名", label)
	}
	if !allowPrivate {
		lowerHost := strings.ToLower(host)
		if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".local") || strings.HasSuffix(lowerHost, ".internal") {
			return "", fmt.Errorf("%s不允许指向本机或内网域名", label)
		}
		if ip := net.ParseIP(host); ip != nil {
			if isPrivateOrLocalIP(ip) {
				return "", fmt.Errorf("%s不允许指向本机或内网 IP", label)
			}
		} else if resolveDNS {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			addrs, lookupErr := net.DefaultResolver.LookupIPAddr(ctx, host)
			if lookupErr == nil {
				for _, addr := range addrs {
					if isPrivateOrLocalIP(addr.IP) {
						return "", fmt.Errorf("%s解析到了内网或本机 IP，已拦截", label)
					}
				}
			}
		}
	}
	return strings.TrimRight(raw, "/"), nil
}

func normalizeAndValidateChannelConfig(
	channelType string,
	incoming AdminNotificationChannelConfig,
	existing *AdminNotificationChannelConfig,
	allowPrivate bool,
) (AdminNotificationChannelConfig, error) {
	var out AdminNotificationChannelConfig
	switch channelType {
	case notifyChannelTypeTelegram:
		token := strings.TrimSpace(incoming.BotToken)
		if token == "" && existing != nil {
			token = strings.TrimSpace(existing.BotToken)
		}
		if token == "" {
			return out, errors.New("Telegram Bot Token 不能为空")
		}
		chatID := strings.TrimSpace(incoming.ChatID)
		if chatID == "" {
			return out, errors.New("Telegram Chat ID 不能为空")
		}
		apiBase := strings.TrimSpace(incoming.APIBaseURL)
		if apiBase != "" {
			cleaned, err := validateExternalEndpointURL(apiBase, "Telegram API 地址", false, allowPrivate)
			if err != nil {
				return out, err
			}
			apiBase = cleaned
		}
		out = AdminNotificationChannelConfig{
			BotToken:        token,
			ChatID:          chatID,
			MessageThreadID: incoming.MessageThreadID,
			APIBaseURL:      apiBase,
		}
		return out, nil

	case notifyChannelTypeBark:
		deviceKey := strings.TrimSpace(incoming.DeviceKey)
		if deviceKey == "" && existing != nil {
			deviceKey = strings.TrimSpace(existing.DeviceKey)
		}
		if deviceKey == "" {
			return out, errors.New("Bark Device Key 不能为空")
		}
		serverURL := strings.TrimSpace(incoming.ServerURL)
		if serverURL == "" {
			serverURL = "https://api.day.app"
		}
		cleaned, err := validateExternalEndpointURL(serverURL, "Bark 服务器地址", false, allowPrivate)
		if err != nil {
			return out, err
		}
		level := strings.TrimSpace(incoming.Level)
		if level != "" {
			switch level {
			case "active", "timeSensitive", "passive", "critical":
			default:
				return out, errors.New("Bark 通知级别仅支持 active / timeSensitive / passive / critical")
			}
		}
		group := strings.TrimSpace(incoming.Group)
		if group == "" {
			group = "Bursar"
		}
		out = AdminNotificationChannelConfig{
			ServerURL: cleaned,
			DeviceKey: deviceKey,
			Group:     group,
			Sound:     strings.TrimSpace(incoming.Sound),
			Level:     level,
		}
		return out, nil

	case notifyChannelTypeWebhook:
		cleaned, err := validateExternalEndpointURL(incoming.URL, "Webhook URL", false, allowPrivate)
		if err != nil {
			return out, err
		}
		secret := strings.TrimSpace(incoming.Secret)
		if secret == "" && existing != nil {
			secret = strings.TrimSpace(existing.Secret)
		}
		headers := make(map[string]string)
		for k, v := range incoming.Headers {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "" || len(k) > 80 || len(v) > 500 {
				continue
			}
			if strings.HasPrefix(v, "****") && existing != nil {
				if prev, ok := existing.Headers[k]; ok && maskHeaderValue(k, prev) == v {
					v = prev
				}
			}
			headers[k] = v
		}
		if len(headers) == 0 {
			headers = nil
		}
		out = AdminNotificationChannelConfig{
			URL:     cleaned,
			Secret:  secret,
			Headers: headers,
		}
		return out, nil

	default:
		return out, errors.New("不支持的通知通道类型，仅支持 telegram / bark / webhook")
	}
}

func normalizeSubscribedEvents(events []string, role string, perms uint32) ([]string, error) {
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, raw := range events {
		ev := strings.TrimSpace(raw)
		if ev == "" {
			continue
		}
		if !isValidNotificationEvent(ev) {
			return nil, fmt.Errorf("未知通知事件类型: %s", ev)
		}
		if !canReceiveNotificationEvent(role, perms, ev) {
			return nil, fmt.Errorf("当前账号无权订阅事件: %s", ev)
		}
		if _, ok := seen[ev]; ok {
			continue
		}
		seen[ev] = struct{}{}
		out = append(out, ev)
	}
	if len(out) == 0 {
		return nil, errors.New("请至少选择一个订阅事件")
	}
	sort.Strings(out)
	return out, nil
}

func normalizeEventPriorities(subscribed []string, incoming map[string]string) (map[string]string, error) {
	allowed := make(map[string]struct{}, len(subscribed))
	for _, ev := range subscribed {
		allowed[ev] = struct{}{}
	}
	out := make(map[string]string)
	for rawEv, rawPrio := range incoming {
		ev := strings.TrimSpace(rawEv)
		if _, ok := allowed[ev]; !ok {
			continue
		}
		p := strings.TrimSpace(strings.ToLower(rawPrio))
		if p == "" {
			continue
		}
		if !isValidNotificationPriority(p) {
			return nil, fmt.Errorf("事件 %s 的优先级无效（仅支持 low / normal / high / critical）", ev)
		}
		out[ev] = p
	}
	return out, nil
}

func normalizeQuietHours(startPtr *int, endPtr *int, fallbackStart int, fallbackEnd int) (int, int, error) {
	start := fallbackStart
	end := fallbackEnd
	if startPtr != nil {
		start = *startPtr
	}
	if endPtr != nil {
		end = *endPtr
	}
	if start < 0 || start > 23 || end < 0 || end > 23 {
		return 0, 0, errors.New("免打扰时间须在 0~23 点之间")
	}
	return start, end, nil
}

func scanAdminNotificationChannel(scanner interface {
	Scan(dest ...any) error
}) (AdminNotificationChannel, error) {
	var ch AdminNotificationChannel
	var events pq.StringArray
	var priosRaw []byte
	var cfgRaw []byte
	err := scanner.Scan(
		&ch.ChannelID,
		&ch.Name,
		&ch.ChannelType,
		&ch.Scope,
		&ch.OwnerRole,
		&ch.OwnerUsername,
		&ch.Enabled,
		&events,
		&priosRaw,
		&ch.QuietHoursEnabled,
		&ch.QuietStartHour,
		&ch.QuietEndHour,
		&cfgRaw,
		&ch.CreatedAt,
		&ch.UpdatedAt,
	)
	if err != nil {
		return ch, err
	}
	ch.SubscribedEvents = []string(events)
	ch.EventPriorities = map[string]string{}
	if len(priosRaw) > 0 {
		_ = json.Unmarshal(priosRaw, &ch.EventPriorities)
	}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &ch.Config)
	}
	return ch, nil
}

const notificationChannelSelectCols = `
channel_id, name, channel_type, scope, owner_role, owner_username,
enabled, subscribed_events, event_priorities, quiet_hours_enabled,
quiet_start_hour, quiet_end_hour, config_json, created_at, updated_at`

func (s *Store) ListAdminNotificationChannels(ctx context.Context, role string, username string, personalOnly bool) ([]AdminNotificationChannel, error) {
	role = strings.TrimSpace(role)
	username = strings.TrimSpace(username)
	var rows *sql.Rows
	var err error
	if role == "admin" && !personalOnly {
		rows, err = s.db.QueryContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE owner_role IN ('admin', 'power_user') OR scope = 'global'
ORDER BY CASE WHEN scope = 'global' THEN 0 ELSE 1 END, channel_id DESC`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE scope = 'personal' AND owner_role = $1 AND owner_username = $2
ORDER BY channel_id DESC`, role, username)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminNotificationChannel, 0)
	for rows.Next() {
		ch, scanErr := scanAdminNotificationChannel(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (s *Store) CountPersonalNotificationChannels(ctx context.Context, role string, username string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM admin_notification_channels
WHERE scope = 'personal' AND owner_role = $1 AND owner_username = $2`,
		strings.TrimSpace(role), strings.TrimSpace(username)).Scan(&count)
	return count, err
}

func (s *Store) GetAdminNotificationChannelByID(ctx context.Context, channelID int64) (AdminNotificationChannel, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE channel_id = $1`, channelID)
	return scanAdminNotificationChannel(row)
}

func (s *Store) CreateAdminNotificationChannel(ctx context.Context, ch AdminNotificationChannel) (AdminNotificationChannel, error) {
	cfgBytes, err := json.Marshal(ch.Config)
	if err != nil {
		return AdminNotificationChannel{}, err
	}
	if ch.EventPriorities == nil {
		ch.EventPriorities = map[string]string{}
	}
	priosBytes, err := json.Marshal(ch.EventPriorities)
	if err != nil {
		return AdminNotificationChannel{}, err
	}
	row := s.db.QueryRowContext(ctx, `
INSERT INTO admin_notification_channels(
  name, channel_type, scope, owner_role, owner_username, enabled,
  subscribed_events, event_priorities, quiet_hours_enabled, quiet_start_hour, quiet_end_hour, config_json
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12::jsonb)
RETURNING `+notificationChannelSelectCols,
		ch.Name,
		ch.ChannelType,
		ch.Scope,
		ch.OwnerRole,
		ch.OwnerUsername,
		ch.Enabled,
		pq.Array(ch.SubscribedEvents),
		string(priosBytes),
		ch.QuietHoursEnabled,
		ch.QuietStartHour,
		ch.QuietEndHour,
		string(cfgBytes),
	)
	return scanAdminNotificationChannel(row)
}

func (s *Store) UpdateAdminNotificationChannel(ctx context.Context, ch AdminNotificationChannel) (AdminNotificationChannel, error) {
	cfgBytes, err := json.Marshal(ch.Config)
	if err != nil {
		return AdminNotificationChannel{}, err
	}
	if ch.EventPriorities == nil {
		ch.EventPriorities = map[string]string{}
	}
	priosBytes, err := json.Marshal(ch.EventPriorities)
	if err != nil {
		return AdminNotificationChannel{}, err
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE admin_notification_channels
SET name = $2,
    channel_type = $3,
    scope = $4,
    enabled = $5,
    subscribed_events = $6,
    event_priorities = $7::jsonb,
    quiet_hours_enabled = $8,
    quiet_start_hour = $9,
    quiet_end_hour = $10,
    config_json = $11::jsonb,
    updated_at = NOW()
WHERE channel_id = $1
RETURNING `+notificationChannelSelectCols,
		ch.ChannelID,
		ch.Name,
		ch.ChannelType,
		ch.Scope,
		ch.Enabled,
		pq.Array(ch.SubscribedEvents),
		string(priosBytes),
		ch.QuietHoursEnabled,
		ch.QuietStartHour,
		ch.QuietEndHour,
		string(cfgBytes),
	)
	return scanAdminNotificationChannel(row)
}

func (s *Store) DeleteAdminNotificationChannel(ctx context.Context, channelID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM admin_notification_channels WHERE channel_id = $1`, channelID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) ListAdminNotificationDeliveries(ctx context.Context, role string, username string, channelID int64, limit int, personalOnly bool) ([]AdminNotificationDelivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `
SELECT d.delivery_id, d.channel_id, c.name, c.channel_type, c.owner_username,
       d.event_type, d.priority, d.dedupe_key, d.title, d.body, d.status, d.attempts,
       d.http_status, d.last_error, d.created_at, d.sent_at, d.updated_at
FROM admin_notification_deliveries d
JOIN admin_notification_channels c ON c.channel_id = d.channel_id
WHERE 1=1`
	args := make([]any, 0, 4)
	if strings.TrimSpace(role) != "admin" || personalOnly {
		args = append(args, strings.TrimSpace(role), strings.TrimSpace(username))
		query += fmt.Sprintf(" AND c.scope = 'personal' AND c.owner_role = $%d AND c.owner_username = $%d", len(args)-1, len(args))
	} else {
		query += " AND (c.owner_role IN ('admin', 'power_user') OR c.scope = 'global')"
	}
	if channelID > 0 {
		args = append(args, channelID)
		query += fmt.Sprintf(" AND d.channel_id = $%d", len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY d.delivery_id DESC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminNotificationDelivery, 0)
	for rows.Next() {
		var d AdminNotificationDelivery
		var sentAt sql.NullTime
		if err := rows.Scan(
			&d.DeliveryID,
			&d.ChannelID,
			&d.ChannelName,
			&d.ChannelType,
			&d.OwnerUsername,
			&d.EventType,
			&d.Priority,
			&d.DedupeKey,
			&d.Title,
			&d.Body,
			&d.Status,
			&d.Attempts,
			&d.HTTPStatus,
			&d.LastError,
			&d.CreatedAt,
			&sentAt,
			&d.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if sentAt.Valid {
			t := sentAt.Time
			d.SentAt = &t
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) GetUserNotificationPreferences(ctx context.Context, username string) (UserNotificationPreferences, error) {
	username = strings.TrimSpace(username)
	out := UserNotificationPreferences{
		Username:           username,
		PointsLowThreshold: defaultUserPointsLowThresh,
		PointsLowArmed:     true,
	}
	if username == "" {
		return out, errors.New("username 不能为空")
	}
	err := s.db.QueryRowContext(ctx, `
SELECT username, points_low_threshold, points_low_armed, updated_at
FROM user_notification_preferences
WHERE username = $1`, username).Scan(
		&out.Username,
		&out.PointsLowThreshold,
		&out.PointsLowArmed,
		&out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	return out, err
}

func (s *Store) UpsertUserNotificationPreferences(ctx context.Context, username string, threshold float64) (UserNotificationPreferences, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return UserNotificationPreferences{}, errors.New("username 不能为空")
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1000000 {
		return UserNotificationPreferences{}, errors.New("积分预警阈值须在 0~1000000 之间")
	}
	var out UserNotificationPreferences
	err := s.db.QueryRowContext(ctx, `
INSERT INTO user_notification_preferences(username, points_low_threshold, points_low_armed, updated_at)
VALUES ($1, $2, TRUE, NOW())
ON CONFLICT (username) DO UPDATE
SET points_low_threshold = EXCLUDED.points_low_threshold,
    points_low_armed = TRUE,
    updated_at = NOW()
RETURNING username, points_low_threshold, points_low_armed, updated_at`,
		username, threshold).Scan(
		&out.Username,
		&out.PointsLowThreshold,
		&out.PointsLowArmed,
		&out.UpdatedAt,
	)
	return out, err
}

// queueUserPointsLowBalanceNotificationTx 在用户积分扣减/变更事务中检查用户自定义低余额预警阈值，
// 仅在余额从阈值以上跌破到阈值及以下时入队一次，余额恢复高于阈值后重新布防。
func (s *Store) queueUserPointsLowBalanceNotificationTx(
	ctx context.Context,
	tx *sql.Tx,
	username string,
	prevBalance float64,
	nextBalance float64,
) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil
	}
	// 先检查该用户是否至少有一条启用了 user.points.low_balance 的个人通道，避免给未配置通道的用户白写状态行。
	var hasChannel bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1
  FROM admin_notification_channels
  WHERE enabled = TRUE
    AND scope = 'personal'
    AND owner_username = $1
    AND $2 = ANY(subscribed_events)
)`, username, NotifyEventUserPointsLowBalance).Scan(&hasChannel); err != nil {
		return err
	}
	if !hasChannel {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO user_notification_preferences(username, points_low_threshold, points_low_armed, updated_at)
VALUES ($1, $2, TRUE, NOW())
ON CONFLICT (username) DO NOTHING`, username, defaultUserPointsLowThresh); err != nil {
		return err
	}
	var threshold float64
	var armed bool
	if err := tx.QueryRowContext(ctx, `
SELECT points_low_threshold, points_low_armed
FROM user_notification_preferences
WHERE username = $1
FOR UPDATE`, username).Scan(&threshold, &armed); err != nil {
		return err
	}
	nextState, shouldQueue := advancePointsBalanceEmailAlertState(
		pointsBalanceEmailAlertState{Armed: armed},
		prevBalance,
		nextBalance,
		threshold,
	)
	if nextState.Armed != armed {
		if _, err := tx.ExecContext(ctx, `
UPDATE user_notification_preferences
SET points_low_armed = $2, updated_at = NOW()
WHERE username = $1`, username, nextState.Armed); err != nil {
			return err
		}
	}
	if !shouldQueue {
		return nil
	}

	// 直接在事务内为该用户订阅了低余额预警的个人通道入队，保证与余额扣减一致。
	rows, err := tx.QueryContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE enabled = TRUE
  AND scope = 'personal'
  AND owner_username = $1
  AND $2 = ANY(subscribed_events)`, username, NotifyEventUserPointsLowBalance)
	if err != nil {
		return err
	}
	channels := make([]AdminNotificationChannel, 0)
	for rows.Next() {
		ch, scanErr := scanAdminNotificationChannel(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		channels = append(channels, ch)
	}
	rows.Close()

	now := time.Now()
	title := fmt.Sprintf("[积分不足预警] 当前余额 %.2f（阈值 %.2f）", nextBalance, threshold)
	body := fmt.Sprintf(
		"账号：%s\n当前可用余额（通用+结转）：%.2f\n你的预警阈值：%.2f\n请及时申请积分或留意运行中的任务，避免欠费被系统拦截。",
		username, nextBalance, threshold,
	)
	for _, ch := range channels {
		effPrio := resolveEffectivePriority(ch, NotifyEventUserPointsLowBalance, now)
		payloadBytes, _ := json.Marshal(map[string]any{
			"event_type": NotifyEventUserPointsLowBalance,
			"priority":   effPrio,
			"title":      title,
			"body":       body,
			"link_path":  "/user/balance",
			"timestamp":  now.Format(time.RFC3339),
			"data": map[string]any{
				"username":  username,
				"balance":   round4(nextBalance),
				"threshold": round4(threshold),
			},
		})
		if _, err := tx.ExecContext(ctx, `
INSERT INTO admin_notification_deliveries(
  channel_id, event_type, dedupe_key, priority, title, body, payload_json, status, attempts, next_retry_at
)
VALUES ($1, $2, '', $3, $4, $5, $6::jsonb, 'pending', 0, NOW())`,
			ch.ChannelID, NotifyEventUserPointsLowBalance, effPrio, title, body, string(payloadBytes)); err != nil {
			return err
		}
	}
	// 此时事务还没提交，被唤醒的那次轮询通常读不到这些行；但唤醒会把轮询间隔重置为最短一档，提交后即可取到。
	if len(channels) > 0 && s.notificationQueued != nil {
		s.notificationQueued()
	}
	return nil
}

func (s *Store) EnqueueAdminNotification(ctx context.Context, ev AdminNotificationEvent) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	ev.EventType = strings.TrimSpace(ev.EventType)
	def, ok := findNotificationEventDef(ev.EventType)
	if !ok {
		return 0, nil
	}
	ev.Title = strings.TrimSpace(ev.Title)
	ev.Body = strings.TrimSpace(ev.Body)
	if ev.Title == "" {
		ev.Title = "Bursar 平台通知"
	}

	targetUser := strings.TrimSpace(ev.TargetUsername)
	var rows *sql.Rows
	var err error
	if targetUser != "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE enabled = TRUE
  AND scope = 'personal'
  AND owner_username = $2
  AND $1 = ANY(subscribed_events)`, ev.EventType, targetUser)
	} else {
		// 非广播型用户事件必须指定 TargetUsername，防止误广播。
		if def.Category == "user" && ev.EventType != NotifyEventUserAnnouncementPublished {
			return 0, nil
		}
		rows, err = s.db.QueryContext(ctx, `
SELECT `+notificationChannelSelectCols+`
FROM admin_notification_channels
WHERE enabled = TRUE AND $1 = ANY(subscribed_events)`, ev.EventType)
	}
	if err != nil {
		return 0, err
	}
	channels := make([]AdminNotificationChannel, 0)
	for rows.Next() {
		ch, scanErr := scanAdminNotificationChannel(rows)
		if scanErr != nil {
			rows.Close()
			return 0, scanErr
		}
		channels = append(channels, ch)
	}
	rows.Close()
	if len(channels) == 0 {
		return 0, nil
	}

	now := time.Now()
	enqueued := 0
	for _, ch := range channels {
		if !s.channelOwnerStillAuthorized(ctx, ch, ev.EventType) {
			continue
		}
		effPrio := resolveEffectivePriorityWithBase(ch, ev.EventType, ev.Priority, now)
		payloadMap := map[string]any{
			"event_type": ev.EventType,
			"priority":   effPrio,
			"title":      ev.Title,
			"body":       ev.Body,
			"link_path":  ev.LinkPath,
			"timestamp":  now.Format(time.RFC3339),
		}
		if len(ev.Data) > 0 {
			payloadMap["data"] = ev.Data
		}
		payloadBytes, _ := json.Marshal(payloadMap)

		dedupeKey := strings.TrimSpace(ev.DedupeKey)
		if len(dedupeKey) > 160 {
			dedupeKey = dedupeKey[:160]
		}
		title := ev.Title
		if len(title) > 240 {
			title = title[:240]
		}
		var res sql.Result
		if dedupeKey != "" {
			res, err = s.db.ExecContext(ctx, `
INSERT INTO admin_notification_deliveries(
  channel_id, event_type, dedupe_key, priority, title, body, payload_json, status, attempts, next_retry_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, 'pending', 0, NOW())
ON CONFLICT (channel_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING`,
				ch.ChannelID, ev.EventType, dedupeKey, effPrio, title, ev.Body, string(payloadBytes))
		} else {
			res, err = s.db.ExecContext(ctx, `
INSERT INTO admin_notification_deliveries(
  channel_id, event_type, dedupe_key, priority, title, body, payload_json, status, attempts, next_retry_at
)
VALUES ($1, $2, '', $3, $4, $5, $6::jsonb, 'pending', 0, NOW())`,
				ch.ChannelID, ev.EventType, effPrio, title, ev.Body, string(payloadBytes))
		}
		if err != nil {
			log.Printf("notification enqueue failed: channel=%d event=%s err=%v", ch.ChannelID, ev.EventType, err)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			enqueued++
		}
	}
	return enqueued, nil
}

func (s *Store) channelOwnerStillAuthorized(ctx context.Context, ch AdminNotificationChannel, eventType string) bool {
	if ch.Scope == notifyScopeGlobal && ch.OwnerRole == "admin" {
		return canReceiveNotificationEvent("admin", ^uint32(0), eventType)
	}
	role, perms, ok, err := s.ResolveSessionRolePerms(ctx, ch.OwnerUsername)
	if err != nil || !ok {
		return false
	}
	if role != ch.OwnerRole {
		return false
	}
	return canReceiveNotificationEvent(role, perms, eventType)
}

func notifyRetryDelay(attempts int) time.Duration {
	switch attempts {
	case 1:
		return 30 * time.Second
	case 2:
		return 2 * time.Minute
	case 3:
		return 10 * time.Minute
	default:
		return 30 * time.Minute
	}
}

func sendTelegramNotification(ctx context.Context, client *http.Client, cfg AdminNotificationChannelConfig, priority, title, body string, allowPrivate bool) (int, error) {
	apiBase := strings.TrimSpace(cfg.APIBaseURL)
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}
	cleanedBase, err := validateExternalEndpointURL(apiBase, "Telegram API 地址", true, allowPrivate)
	if err != nil {
		return 0, err
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", cleanedBase, strings.TrimSpace(cfg.BotToken))
	text := title
	if strings.TrimSpace(body) != "" {
		text = title + "\n\n" + body
	}
	payload := map[string]any{
		"chat_id":                  strings.TrimSpace(cfg.ChatID),
		"text":                     text,
		"disable_web_page_preview": true,
	}
	if strings.TrimSpace(strings.ToLower(priority)) == NotifyPriorityLow {
		payload["disable_notification"] = true
	}
	if cfg.MessageThreadID > 0 {
		payload["message_thread_id"] = cfg.MessageThreadID
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("telegram http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var tgResp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(respBytes, &tgResp); err == nil && !tgResp.OK {
		return resp.StatusCode, fmt.Errorf("telegram api error: %s", tgResp.Description)
	}
	return resp.StatusCode, nil
}

func sendBarkNotification(ctx context.Context, client *http.Client, cfg AdminNotificationChannelConfig, priority, title, body string, allowPrivate bool) (int, error) {
	serverURL := strings.TrimSpace(cfg.ServerURL)
	if serverURL == "" {
		serverURL = "https://api.day.app"
	}
	cleanedBase, err := validateExternalEndpointURL(serverURL, "Bark 服务器地址", true, allowPrivate)
	if err != nil {
		return 0, err
	}
	endpoint := cleanedBase + "/push"
	group := strings.TrimSpace(cfg.Group)
	if group == "" {
		group = "AIOT-OPS"
	}
	payload := map[string]any{
		"device_key": strings.TrimSpace(cfg.DeviceKey),
		"title":      title,
		"body":       body,
		"group":      group,
		"level":      barkLevelForPriority(priority, cfg.Level),
	}
	if strings.TrimSpace(cfg.Sound) != "" && strings.TrimSpace(strings.ToLower(priority)) != NotifyPriorityLow {
		payload["sound"] = strings.TrimSpace(cfg.Sound)
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("bark http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var barkResp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(respBytes, &barkResp); err == nil && barkResp.Code != 0 && barkResp.Code != 200 {
		return resp.StatusCode, fmt.Errorf("bark error %d: %s", barkResp.Code, barkResp.Message)
	}
	return resp.StatusCode, nil
}

func computeWebhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func sendWebhookNotification(ctx context.Context, client *http.Client, cfg AdminNotificationChannelConfig, eventType, priority, title, body string, rawPayload []byte, allowPrivate bool) (int, error) {
	cleanedURL, err := validateExternalEndpointURL(cfg.URL, "Webhook URL", true, allowPrivate)
	if err != nil {
		return 0, err
	}
	if len(rawPayload) == 0 {
		rawPayload, _ = json.Marshal(map[string]any{
			"event_type": eventType,
			"priority":   normalizeNotificationPriority(priority, NotifyPriorityNormal),
			"title":      title,
			"body":       body,
			"timestamp":  time.Now().Format(time.RFC3339),
		})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cleanedURL, bytes.NewReader(rawPayload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "Bursar-Notifier/1.0")
	req.Header.Set("X-Bursar-Event", eventType)
	req.Header.Set("X-Bursar-Priority", normalizeNotificationPriority(priority, NotifyPriorityNormal))
	for k, v := range cfg.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	if strings.TrimSpace(cfg.Secret) != "" {
		req.Header.Set("X-Bursar-Signature", computeWebhookSignature(strings.TrimSpace(cfg.Secret), rawPayload))
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("webhook http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return resp.StatusCode, nil
}

func dispatchAdminNotificationChannel(
	ctx context.Context,
	client *http.Client,
	ch AdminNotificationChannel,
	eventType string,
	priority string,
	title string,
	body string,
	rawPayload []byte,
) (int, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	allowPrivate := allowPrivateWebhookURLForRole(ch.OwnerRole)
	switch ch.ChannelType {
	case notifyChannelTypeTelegram:
		return sendTelegramNotification(ctx, client, ch.Config, priority, title, body, allowPrivate)
	case notifyChannelTypeBark:
		return sendBarkNotification(ctx, client, ch.Config, priority, title, body, allowPrivate)
	case notifyChannelTypeWebhook:
		return sendWebhookNotification(ctx, client, ch.Config, eventType, priority, title, body, rawPayload, allowPrivate)
	default:
		return 0, fmt.Errorf("unsupported channel type: %s", ch.ChannelType)
	}
}

func (s *Server) notifyAdminsAsync(ev AdminNotificationEvent) {
	if s == nil || s.store == nil || s.store.db == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n, err := s.store.EnqueueAdminNotification(ctx, ev)
		if err != nil {
			log.Printf("入队通知失败: event=%s target=%s err=%v", ev.EventType, ev.TargetUsername, err)
			return
		}
		if n > 0 {
			s.wakeAdminNotificationWorker()
		}
	}()
}

func (s *Server) notifyNodeSecurityEvent(nodeID, reportID, eventType, severity, reason string) {
	notifyType := NotifyEventSecurityAlert
	tag := "节点安全告警"
	if eventType == "disk_full_risk" {
		notifyType = NotifyEventNodeAlert
		tag = "节点磁盘告警"
	}
	s.notifyAdminsAsync(AdminNotificationEvent{
		EventType: notifyType,
		DedupeKey: fmt.Sprintf("node_event:%s:%s:%s", nodeID, eventType, reportID),
		Title:     fmt.Sprintf("[%s] %s", tag, nodeID),
		Body: fmt.Sprintf(
			"节点：%s\n事件：%s（%s）\n详情：%s",
			nodeID, eventType, severity, reason,
		),
		LinkPath: "/admin/nodes",
		Data: map[string]any{
			"node_id":    nodeID,
			"report_id":  reportID,
			"event_type": eventType,
			"severity":   severity,
			"reason":     reason,
		},
	})
}

func (s *Server) wakeAdminNotificationWorker() {
	if s == nil || s.notifyWakeCh == nil {
		return
	}
	select {
	case s.notifyWakeCh <- struct{}{}:
	default:
	}
}

// processPendingAdminNotifications 投递一批到期的通知，返回取出的条数（不论投递成败）。
func (s *Server) processPendingAdminNotifications(ctx context.Context, limit int) int {
	if s == nil || s.store == nil || s.store.db == nil {
		return 0
	}
	if limit <= 0 {
		limit = 20
	}
	type pendingItem struct {
		deliveryID  int64
		channelID   int64
		eventType   string
		priority    string
		title       string
		body        string
		payloadJSON []byte
		attempts    int
	}
	rows, err := s.store.db.QueryContext(ctx, `
SELECT delivery_id, channel_id, event_type, priority, title, body, payload_json, attempts
FROM admin_notification_deliveries
WHERE status = 'pending' AND next_retry_at <= NOW()
ORDER BY CASE priority WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END, delivery_id ASC
LIMIT $1`, limit)
	if err != nil {
		log.Printf("查询待发送通知失败: %v", err)
		return 0
	}
	items := make([]pendingItem, 0)
	for rows.Next() {
		var it pendingItem
		if scanErr := rows.Scan(&it.deliveryID, &it.channelID, &it.eventType, &it.priority, &it.title, &it.body, &it.payloadJSON, &it.attempts); scanErr != nil {
			rows.Close()
			return 0
		}
		items = append(items, it)
	}
	rows.Close()

	httpClient := s.notifyHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	for _, it := range items {
		ch, chErr := s.store.GetAdminNotificationChannelByID(ctx, it.channelID)
		if chErr != nil || !ch.Enabled || !s.store.channelOwnerStillAuthorized(ctx, ch, it.eventType) {
			reason := "通道已停用或账号权限已变更，跳过发送"
			if chErr != nil {
				reason = "通道不存在，跳过发送"
			}
			_, _ = s.store.db.ExecContext(ctx, `
UPDATE admin_notification_deliveries
SET status = 'skipped', last_error = $2, updated_at = NOW()
WHERE delivery_id = $1`, it.deliveryID, reason)
			continue
		}

		sendCtx, sendCancel := context.WithTimeout(ctx, 12*time.Second)
		httpStatus, sendErr := dispatchAdminNotificationChannel(sendCtx, httpClient, ch, it.eventType, it.priority, it.title, it.body, it.payloadJSON)
		sendCancel()

		nextAttempts := it.attempts + 1
		if sendErr == nil {
			_, _ = s.store.db.ExecContext(ctx, `
UPDATE admin_notification_deliveries
SET status = 'sent', attempts = $2, http_status = $3, last_error = '', sent_at = NOW(), updated_at = NOW()
WHERE delivery_id = $1`, it.deliveryID, nextAttempts, httpStatus)
			continue
		}

		errText := strings.TrimSpace(sendErr.Error())
		if len(errText) > 500 {
			errText = errText[:500]
		}
		if nextAttempts >= notifyMaxAttempts {
			_, _ = s.store.db.ExecContext(ctx, `
UPDATE admin_notification_deliveries
SET status = 'failed', attempts = $2, http_status = $3, last_error = $4, updated_at = NOW()
WHERE delivery_id = $1`, it.deliveryID, nextAttempts, httpStatus, errText)
		} else {
			delay := notifyRetryDelay(nextAttempts)
			_, _ = s.store.db.ExecContext(ctx, `
UPDATE admin_notification_deliveries
SET attempts = $2, http_status = $3, last_error = $4, next_retry_at = NOW() + ($5 * INTERVAL '1 second'), updated_at = NOW()
WHERE delivery_id = $1`, it.deliveryID, nextAttempts, httpStatus, errText, int(delay.Seconds()))
		}
	}
	return len(items)
}

// notifyPollIntervals 是通知投递的轮询间隔：取到通知或被唤醒后用第一档，之后每次空轮询放慢一档。
// 新通知入队时会唤醒投递，轮询只负责到期的重试，因此放慢轮询不影响新通知的时延。
var notifyPollIntervals = [...]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}

// notifyPollBackoff 记录当前所在的档位，零值为第一档。
type notifyPollBackoff struct{ step int }

// next 返回下一次轮询前的等待时间。dueIn > 0 是最早一条待重试通知距到期的时间，等待不会越过它。
func (b *notifyPollBackoff) next(processed int, woken bool, dueIn time.Duration) time.Duration {
	if processed > 0 || woken {
		b.step = 0
	} else if b.step < len(notifyPollIntervals)-1 {
		b.step++
	}
	wait := notifyPollIntervals[b.step]
	switch {
	case dueIn <= 0 || dueIn >= wait:
		return wait
	case dueIn < time.Second:
		return time.Second
	}
	return dueIn
}

// pendingNotificationDueIn 返回最早一条待投递通知距到期的时间；没有待投递通知或查询失败时返回 0。
func (s *Server) pendingNotificationDueIn(ctx context.Context) time.Duration {
	if s == nil || s.store == nil || s.store.db == nil {
		return 0
	}
	var seconds sql.NullFloat64
	if err := s.store.db.QueryRowContext(ctx, `
SELECT EXTRACT(EPOCH FROM MIN(next_retry_at) - NOW()::timestamp)::double precision
FROM admin_notification_deliveries
WHERE status = 'pending'`).Scan(&seconds); err != nil || !seconds.Valid {
		return 0
	}
	if seconds.Float64 <= 0 {
		return time.Nanosecond // 已到期：尽快再取一次
	}
	return time.Duration(seconds.Float64 * float64(time.Second))
}

// runAdminNotificationWorker 循环调用 poll 直到 ctx 结束；poll 返回取出的条数与最早一条待重试通知的到期时间。
func (s *Server) runAdminNotificationWorker(ctx context.Context, poll func(context.Context) (int, time.Duration)) {
	var backoff notifyPollBackoff
	timer := time.NewTimer(notifyPollIntervals[0])
	defer timer.Stop()
	for {
		woken := false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.notifyWakeCh:
			woken = true
		}
		processed, dueIn := poll(ctx)
		timer.Reset(backoff.next(processed, woken, dueIn))
	}
}

func (s *Server) StartAdminNotificationWorker(ctx context.Context) {
	if s == nil {
		return
	}
	if s.notifyWakeCh == nil {
		s.notifyWakeCh = make(chan struct{}, 1)
	}
	go s.runAdminNotificationWorker(ctx, func(ctx context.Context) (int, time.Duration) {
		processed := s.processPendingAdminNotifications(ctx, 20)
		if processed > 0 {
			return processed, 0
		}
		return 0, s.pendingNotificationDueIn(ctx)
	})
}

func (s *Server) requireNotificationAccess() gin.HandlerFunc {
	return func(c *gin.Context) {
		role := strings.TrimSpace(c.GetString("auth_role"))
		perms := authPermsFromContext(c)
		if !hasAnyNotificationAccess(role, perms) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "当前账号无管理通知通道配置权限"})
			return
		}
		c.Next()
	}
}

func authPermsFromContext(c *gin.Context) uint32 {
	if v, ok := c.Get("auth_perms"); ok {
		if p, ok := v.(uint32); ok {
			return p
		}
	}
	return 0
}

func canManageNotificationChannel(role string, username string, ch AdminNotificationChannel, personalOnly bool) bool {
	if !personalOnly && strings.TrimSpace(role) == "admin" && (ch.OwnerRole == "admin" || ch.OwnerRole == "power_user" || ch.Scope == notifyScopeGlobal) {
		return true
	}
	return ch.Scope == notifyScopePersonal &&
		ch.OwnerRole == strings.TrimSpace(role) &&
		ch.OwnerUsername == strings.TrimSpace(username)
}

var (
	notifyTestCooldownMu sync.Mutex
	notifyTestLastSentAt = map[string]time.Time{}
)

func checkUserTestCooldown(role, username string) error {
	if strings.TrimSpace(role) == "admin" {
		return nil
	}
	key := strings.TrimSpace(role) + ":" + strings.TrimSpace(username)
	now := time.Now()
	notifyTestCooldownMu.Lock()
	defer notifyTestCooldownMu.Unlock()
	if prev, ok := notifyTestLastSentAt[key]; ok {
		if remain := userTestNotifyCooldown - now.Sub(prev); remain > 0 {
			return fmt.Errorf("测试过于频繁，请 %d 秒后再试", int(math.Ceil(remain.Seconds())))
		}
	}
	notifyTestLastSentAt[key] = now
	return nil
}

func (s *Server) handleAdminNotificationsMeta(c *gin.Context) {
	s.handleNotificationsMetaCommon(c, false)
}

func (s *Server) handleUserNotificationsMeta(c *gin.Context) {
	s.handleNotificationsMetaCommon(c, true)
}

func (s *Server) handleNotificationsMetaCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	perms := authPermsFromContext(c)

	categoryFilter := ""
	if personalOnly && role == "user" {
		categoryFilter = "user"
	} else if !personalOnly && role == "admin" {
		categoryFilter = "admin"
	}

	resp := gin.H{
		"role":              role,
		"username":          username,
		"can_manage_global": !personalOnly && role == "admin",
		"max_channels":      0,
		"events":            allowedNotificationEventsFor(role, perms, categoryFilter),
		"priorities": []gin.H{
			{"key": NotifyPriorityLow, "label": "低（静默）", "description": "Bark 静默入通知栏 / Telegram 静音"},
			{"key": NotifyPriorityNormal, "label": "普通", "description": "默认提醒"},
			{"key": NotifyPriorityHigh, "label": "高（时效性）", "description": "Bark timeSensitive 高优提醒"},
			{"key": NotifyPriorityCritical, "label": "紧急", "description": "Bark critical，可穿透夜间免打扰"},
		},
		"channel_types": []gin.H{
			{"key": notifyChannelTypeTelegram, "label": "Telegram Bot"},
			{"key": notifyChannelTypeBark, "label": "Bark (iOS)"},
			{"key": notifyChannelTypeWebhook, "label": "通用 Webhook"},
		},
	}
	if role == "user" {
		resp["max_channels"] = maxPersonalChannelsForUser
	}
	if role == "user" || role == "power_user" {
		if prefs, err := s.store.GetUserNotificationPreferences(c.Request.Context(), username); err == nil {
			resp["preferences"] = prefs
		}
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleUserNotificationPreferencesGet(c *gin.Context) {
	username := strings.TrimSpace(c.GetString("auth_user"))
	prefs, err := s.store.GetUserNotificationPreferences(c.Request.Context(), username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"preferences": prefs})
}

func (s *Server) handleUserNotificationPreferencesSet(c *gin.Context) {
	username := strings.TrimSpace(c.GetString("auth_user"))
	var req struct {
		PointsLowThreshold float64 `json:"points_low_threshold"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	prefs, err := s.store.UpsertUserNotificationPreferences(c.Request.Context(), username, req.PointsLowThreshold)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "preferences": prefs})
}

func (s *Server) handleAdminNotificationChannelsList(c *gin.Context) {
	s.handleNotificationChannelsListCommon(c, false)
}

func (s *Server) handleUserNotificationChannelsList(c *gin.Context) {
	s.handleNotificationChannelsListCommon(c, true)
}

func (s *Server) handleNotificationChannelsListCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	rows, err := s.store.ListAdminNotificationChannels(c.Request.Context(), role, username, personalOnly)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	views := make([]AdminNotificationChannelView, 0, len(rows))
	for _, ch := range rows {
		views = append(views, ch.ToView())
	}
	c.JSON(http.StatusOK, gin.H{"channels": views})
}

type adminNotificationChannelUpsertReq struct {
	Name              string                         `json:"name"`
	ChannelType       string                         `json:"channel_type"`
	Scope             string                         `json:"scope"`
	Enabled           *bool                          `json:"enabled"`
	SubscribedEvents  []string                       `json:"subscribed_events"`
	EventPriorities   map[string]string              `json:"event_priorities"`
	QuietHoursEnabled *bool                          `json:"quiet_hours_enabled"`
	QuietStartHour    *int                           `json:"quiet_start_hour"`
	QuietEndHour      *int                           `json:"quiet_end_hour"`
	Config            AdminNotificationChannelConfig `json:"config"`
}

func (s *Server) handleAdminNotificationChannelCreate(c *gin.Context) {
	s.handleNotificationChannelCreateCommon(c, false)
}

func (s *Server) handleUserNotificationChannelCreate(c *gin.Context) {
	s.handleNotificationChannelCreateCommon(c, true)
}

func (s *Server) handleNotificationChannelCreateCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	perms := authPermsFromContext(c)

	if role == "user" {
		cnt, err := s.store.CountPersonalNotificationChannels(c.Request.Context(), role, username)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if cnt >= maxPersonalChannelsForUser {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("每个普通用户最多创建 %d 个通知通道", maxPersonalChannelsForUser)})
			return
		}
	}

	var req adminNotificationChannelUpsertReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 120 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "通道名称不能为空且不能超过 120 字符"})
		return
	}
	chType := strings.TrimSpace(strings.ToLower(req.ChannelType))
	scope := strings.TrimSpace(strings.ToLower(req.Scope))
	if scope == "" || personalOnly {
		scope = notifyScopePersonal
	}
	if scope != notifyScopeGlobal && scope != notifyScopePersonal {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scope 仅支持 global 或 personal"})
		return
	}
	if scope == notifyScopeGlobal && role != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "仅超级管理员可创建全局通知通道"})
		return
	}
	events, err := normalizeSubscribedEvents(req.SubscribedEvents, role, perms)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	prios, err := normalizeEventPriorities(events, req.EventPriorities)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	quietEnabled := false
	if req.QuietHoursEnabled != nil {
		quietEnabled = *req.QuietHoursEnabled
	}
	quietStart, quietEnd, err := normalizeQuietHours(req.QuietStartHour, req.QuietEndHour, defaultQuietStartHour, defaultQuietEndHour)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cfg, err := normalizeAndValidateChannelConfig(chType, req.Config, nil, allowPrivateWebhookURLForRole(role))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	created, err := s.store.CreateAdminNotificationChannel(c.Request.Context(), AdminNotificationChannel{
		Name:              name,
		ChannelType:       chType,
		Scope:             scope,
		OwnerRole:         role,
		OwnerUsername:     username,
		Enabled:           enabled,
		SubscribedEvents:  events,
		EventPriorities:   prios,
		QuietHoursEnabled: quietEnabled,
		QuietStartHour:    quietStart,
		QuietEndHour:      quietEnd,
		Config:            cfg,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.After = created.ToView()
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "channel": created.ToView()})
}

func (s *Server) handleAdminNotificationChannelUpdate(c *gin.Context) {
	s.handleNotificationChannelUpdateCommon(c, false)
}

func (s *Server) handleUserNotificationChannelUpdate(c *gin.Context) {
	s.handleNotificationChannelUpdateCommon(c, true)
}

func (s *Server) handleNotificationChannelUpdateCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	perms := authPermsFromContext(c)

	channelID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的通道 ID"})
		return
	}
	existing, err := s.store.GetAdminNotificationChannelByID(c.Request.Context(), channelID)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知通道不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !canManageNotificationChannel(role, username, existing, personalOnly) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权修改该通知通道"})
		return
	}

	var req adminNotificationChannelUpsertReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 120 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "通道名称不能为空且不能超过 120 字符"})
		return
	}
	chType := strings.TrimSpace(strings.ToLower(req.ChannelType))
	if chType == "" {
		chType = existing.ChannelType
	}
	scope := strings.TrimSpace(strings.ToLower(req.Scope))
	if scope == "" {
		scope = existing.Scope
	}
	if personalOnly {
		scope = notifyScopePersonal
	}
	if scope != notifyScopeGlobal && scope != notifyScopePersonal {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scope 仅支持 global 或 personal"})
		return
	}
	if scope == notifyScopeGlobal && role != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "仅超级管理员可设置为全局通道"})
		return
	}

	checkRole, checkPerms := role, perms
	if existing.Scope == notifyScopePersonal && existing.OwnerUsername != username {
		if r, p, ok, rErr := s.store.ResolveSessionRolePerms(c.Request.Context(), existing.OwnerUsername); rErr == nil && ok {
			checkRole, checkPerms = r, p
		}
	}
	events, err := normalizeSubscribedEvents(req.SubscribedEvents, checkRole, checkPerms)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	rawPrios := req.EventPriorities
	if rawPrios == nil {
		rawPrios = existing.EventPriorities
	}
	prios, err := normalizeEventPriorities(events, rawPrios)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	quietEnabled := existing.QuietHoursEnabled
	if req.QuietHoursEnabled != nil {
		quietEnabled = *req.QuietHoursEnabled
	}
	quietStart, quietEnd, err := normalizeQuietHours(req.QuietStartHour, req.QuietEndHour, existing.QuietStartHour, existing.QuietEndHour)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var existingCfg *AdminNotificationChannelConfig
	if chType == existing.ChannelType {
		existingCfg = &existing.Config
	}
	cfg, err := normalizeAndValidateChannelConfig(chType, req.Config, existingCfg, allowPrivateWebhookURLForRole(existing.OwnerRole))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	updated, err := s.store.UpdateAdminNotificationChannel(c.Request.Context(), AdminNotificationChannel{
		ChannelID:         channelID,
		Name:              name,
		ChannelType:       chType,
		Scope:             scope,
		OwnerRole:         existing.OwnerRole,
		OwnerUsername:     existing.OwnerUsername,
		Enabled:           enabled,
		SubscribedEvents:  events,
		EventPriorities:   prios,
		QuietHoursEnabled: quietEnabled,
		QuietStartHour:    quietStart,
		QuietEndHour:      quietEnd,
		Config:            cfg,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before = existing.ToView()
		e.After = updated.ToView()
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "channel": updated.ToView()})
}

func (s *Server) handleAdminNotificationChannelDelete(c *gin.Context) {
	s.handleNotificationChannelDeleteCommon(c, false)
}

func (s *Server) handleUserNotificationChannelDelete(c *gin.Context) {
	s.handleNotificationChannelDeleteCommon(c, true)
}

func (s *Server) handleNotificationChannelDeleteCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	channelID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的通道 ID"})
		return
	}
	existing, err := s.store.GetAdminNotificationChannelByID(c.Request.Context(), channelID)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知通道不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !canManageNotificationChannel(role, username, existing, personalOnly) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权删除该通知通道"})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before = existing.ToView()
	}
	if err := s.store.DeleteAdminNotificationChannel(c.Request.Context(), channelID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleAdminNotificationChannelTest(c *gin.Context) {
	s.handleNotificationChannelTestCommon(c, false)
}

func (s *Server) handleUserNotificationChannelTest(c *gin.Context) {
	s.handleNotificationChannelTestCommon(c, true)
}

func (s *Server) handleNotificationChannelTestCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	channelID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的通道 ID"})
		return
	}
	ch, err := s.store.GetAdminNotificationChannelByID(c.Request.Context(), channelID)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知通道不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !canManageNotificationChannel(role, username, ch, personalOnly) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权测试该通知通道"})
		return
	}
	if err := checkUserTestCooldown(role, username); err != nil {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		return
	}

	var req struct {
		Priority string `json:"priority"`
	}
	_ = c.ShouldBindJSON(&req)
	priority := normalizeNotificationPriority(req.Priority, NotifyPriorityNormal)

	title := fmt.Sprintf("[%s] 通知通道测试（%s）", s.platformName(c.Request.Context()), priority)
	body := fmt.Sprintf("通道：%s\n类型：%s\n优先级：%s\n触发人：%s\n时间：%s", ch.Name, ch.ChannelType, priority, username, nowInBeijing().Format("2006-01-02 15:04:05"))
	rawPayload, _ := json.Marshal(map[string]any{
		"event_type": "test",
		"priority":   priority,
		"title":      title,
		"body":       body,
		"timestamp":  time.Now().Format(time.RFC3339),
		"data": map[string]any{
			"channel_id":   ch.ChannelID,
			"channel_name": ch.Name,
			"triggered_by": username,
		},
	})

	httpClient := s.notifyHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	sendCtx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	httpStatus, sendErr := dispatchAdminNotificationChannel(sendCtx, httpClient, ch, "test", priority, title, body, rawPayload)
	if sendErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"ok":          false,
			"http_status": httpStatus,
			"error":       sendErr.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"http_status": httpStatus,
	})
}

func (s *Server) handleAdminNotificationDeliveriesList(c *gin.Context) {
	s.handleNotificationDeliveriesListCommon(c, false)
}

func (s *Server) handleUserNotificationDeliveriesList(c *gin.Context) {
	s.handleNotificationDeliveriesListCommon(c, true)
}

func (s *Server) handleNotificationDeliveriesListCommon(c *gin.Context, personalOnly bool) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	channelID, _ := strconv.ParseInt(strings.TrimSpace(c.Query("channel_id")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(c.Query("limit")))
	rows, err := s.store.ListAdminNotificationDeliveries(c.Request.Context(), role, username, channelID, limit, personalOnly)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deliveries": rows})
}
