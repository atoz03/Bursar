package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// 国内 IM 通道与 ntfy：企业微信 / 飞书 / 钉钉群机器人、PushPlus 与 Server酱（推送到微信）、ntfy。
// 地址校验、密钥掩码、留空保留原密钥、免打扰与重试沿用 admin_notifications.go 的规则。
// 只有 ntfy 支持静音投递；其余平台不区分优先级，免打扰时段内的通知仍会正常提醒。

const (
	pushPlusEndpoint     = "https://www.pushplus.plus/send"
	serverChanEndpoint   = "https://sctapi.ftqq.com/"
	defaultNtfyServerURL = "https://ntfy.sh"

	// 各平台的正文上限，超出会被整条拒收，因此发送前截断。
	wecomMarkdownMaxBytes  = 4096
	imMessageBodyMaxBytes  = 9000 // 飞书、钉钉整个请求体不超过 20 KB；换行与引号转义后长度翻倍
	pushPlusTitleMaxRunes  = 100
	serverChanTitleMaxRune = 32
	ntfyMessageMaxBytes    = 4096
)

var (
	serverChanSendKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	ntfyTopicPattern         = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)
)

// ---------- 配置校验与掩码 ----------

// robotWebhookHosts 是各平台群机器人的官方域名。
var robotWebhookHosts = map[string][]string{
	"企业微信": {"qyapi.weixin.qq.com"},
	"飞书":   {"open.feishu.cn", "open.larksuite.com"},
	"钉钉":   {"oapi.dingtalk.com"},
}

// validateRobotWebhookURL 校验群机器人地址。访问密钥就在地址里，因此只发往平台的官方域名，且只用 https；
// 超级管理员放开内网地址后也是如此，自建服务请用通用 Webhook 或 ntfy。
// 域名是固定的，这里不做解析，连接时由 outboundGuard 校验 IP。
func validateRobotWebhookURL(raw string, platform string) (string, *url.URL, error) {
	label := platform + "机器人 Webhook 地址"
	cleaned, err := validateExternalEndpointURL(raw, label, false, false)
	if err != nil {
		return "", nil, err
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", nil, fmt.Errorf("%s格式无效", label)
	}
	hosts := robotWebhookHosts[platform]
	if u.Scheme != "https" || !slices.Contains(hosts, strings.ToLower(u.Hostname())) || (u.Port() != "" && u.Port() != "443") {
		return "", nil, fmt.Errorf("%s须以 https://%s/ 开头", label, strings.Join(hosts, "/ 或 https://"))
	}
	return cleaned, u, nil
}

// normalizeIMChannelConfig 校验并整理配置。existing 是同类型通道已保存的配置：密钥类字段留空时沿用原值。
func normalizeIMChannelConfig(channelType string, incoming AdminNotificationChannelConfig, existing *AdminNotificationChannelConfig, allowPrivate bool) (AdminNotificationChannelConfig, error) {
	var out, saved AdminNotificationChannelConfig
	if existing != nil {
		saved = *existing
	}
	keep := func(value string, savedValue string) string {
		if v := strings.TrimSpace(value); v != "" {
			return v
		}
		return strings.TrimSpace(savedValue)
	}
	switch channelType {
	case notifyChannelTypeWeCom:
		webhookURL, u, err := validateRobotWebhookURL(keep(incoming.WebhookURL, saved.WebhookURL), "企业微信")
		if err != nil {
			return out, err
		}
		if u.Query().Get("key") == "" {
			return out, errors.New("企业微信机器人 Webhook 地址缺少 key 参数，请复制完整地址")
		}
		out.WebhookURL = webhookURL
	case notifyChannelTypeFeishu:
		webhookURL, u, err := validateRobotWebhookURL(keep(incoming.WebhookURL, saved.WebhookURL), "飞书")
		if err != nil {
			return out, err
		}
		if _, token, ok := strings.Cut(u.Path, "/bot/v2/hook/"); !ok || token == "" {
			return out, errors.New("飞书机器人 Webhook 地址不完整，应形如 https://open.feishu.cn/open-apis/bot/v2/hook/…")
		}
		out.WebhookURL = webhookURL
		out.Secret = keep(incoming.Secret, saved.Secret)
	case notifyChannelTypeDingTalk:
		webhookURL, u, err := validateRobotWebhookURL(keep(incoming.WebhookURL, saved.WebhookURL), "钉钉")
		if err != nil {
			return out, err
		}
		if u.Query().Get("access_token") == "" {
			return out, errors.New("钉钉机器人 Webhook 地址缺少 access_token 参数，请复制完整地址")
		}
		out.WebhookURL = webhookURL
		out.Secret = keep(incoming.Secret, saved.Secret)
	case notifyChannelTypePushPlus:
		out.Token = keep(incoming.Token, saved.Token)
		if out.Token == "" {
			return out, errors.New("PushPlus Token 不能为空")
		}
		out.Topic = strings.TrimSpace(incoming.Topic)
		if utf8.RuneCountInString(out.Topic) > 100 {
			return out, errors.New("PushPlus 群组编码不能超过 100 个字符")
		}
	case notifyChannelTypeServerChan:
		out.SendKey = keep(incoming.SendKey, saved.SendKey)
		switch {
		case out.SendKey == "":
			return out, errors.New("Server酱 SendKey 不能为空")
		case strings.HasPrefix(strings.ToLower(out.SendKey), "sctp"):
			return out, errors.New("不支持 Server酱³ 的 SendKey（sctp 开头），请使用 Turbo 版的 SendKey（SCT 开头）")
		case !serverChanSendKeyPattern.MatchString(out.SendKey):
			return out, errors.New("Server酱 SendKey 格式无效，只应包含字母、数字、下划线与连字符")
		}
	case notifyChannelTypeNtfy:
		serverURL := strings.TrimSpace(incoming.ServerURL)
		if serverURL == "" {
			serverURL = defaultNtfyServerURL
		}
		cleaned, err := validateExternalEndpointURL(serverURL, "ntfy 服务器地址", false, allowPrivate)
		if err != nil {
			return out, err
		}
		out.ServerURL = cleaned
		out.Topic = strings.TrimSpace(incoming.Topic)
		if !ntfyTopicPattern.MatchString(out.Topic) {
			return out, errors.New("ntfy 主题须为 1~64 位字母、数字、下划线或连字符")
		}
		out.Token = keep(incoming.Token, saved.Token)
	default:
		return out, errors.New("不支持的通知通道类型，仅支持 telegram / bark / webhook / wecom / feishu / dingtalk / pushplus / serverchan / ntfy")
	}
	return out, nil
}

// maskRobotWebhookURL 只保留域名与末 4 位，够用来分辨是哪个机器人。
func maskRobotWebhookURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return maskSecretValue(raw)
	}
	return u.Scheme + "://" + u.Host + "/" + maskSecretValue(raw)
}

func imChannelConfigView(channelType string, cfg AdminNotificationChannelConfig) AdminNotificationChannelConfigView {
	var v AdminNotificationChannelConfigView
	switch channelType {
	case notifyChannelTypeWeCom, notifyChannelTypeFeishu, notifyChannelTypeDingTalk:
		v.HasWebhookURL = cfg.WebhookURL != ""
		v.WebhookURLMask = maskRobotWebhookURL(cfg.WebhookURL)
		v.HasSecret = cfg.Secret != ""
		v.SecretMask = maskSecretValue(cfg.Secret)
	case notifyChannelTypePushPlus:
		v.HasToken = cfg.Token != ""
		v.TokenMask = maskSecretValue(cfg.Token)
		v.Topic = cfg.Topic
	case notifyChannelTypeServerChan:
		v.HasSendKey = cfg.SendKey != ""
		v.SendKeyMask = maskSecretValue(cfg.SendKey)
	case notifyChannelTypeNtfy:
		v.ServerURL = cfg.ServerURL
		v.Topic = cfg.Topic
		v.HasToken = cfg.Token != ""
		v.TokenMask = maskSecretValue(cfg.Token)
	}
	return v
}

// ---------- 消息格式 ----------

func notificationPriorityLabel(priority string) string {
	switch priority {
	case NotifyPriorityCritical:
		return "紧急"
	case NotifyPriorityHigh:
		return "高"
	case NotifyPriorityLow:
		return "低"
	default:
		return "普通"
	}
}

// imFooter 固定含有 Bursar：飞书、钉钉机器人的安全设置可以用它作自定义关键词。
func imFooter(priority string) string {
	return "Bursar · 优先级：" + notificationPriorityLabel(priority)
}

// clipUTF8Bytes 按字节上限截断，不切断多字节字符；截断时以省略号结尾。
func clipUTF8Bytes(v string, maxBytes int) string {
	const ellipsis = "…"
	if len(v) <= maxBytes {
		return v
	}
	cut := max(maxBytes-len(ellipsis), 0)
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut] + ellipsis
}

// imMarkdownText 让消息内容按原样显示：尖括号会被解析成标签或 @ 提醒，“](”会变成可点击的链接。
var imMarkdownText = strings.NewReplacer("<", "＜", ">", "＞", "](", "] (")

func wecomPayload(priority, title, body string) map[string]any {
	color := "info"
	switch priority {
	case NotifyPriorityCritical, NotifyPriorityHigh:
		color = "warning"
	case NotifyPriorityLow:
		color = "comment"
	}
	head := fmt.Sprintf("**<font color=\"%s\">%s</font>**", color, imMarkdownText.Replace(title))
	foot := fmt.Sprintf("\n\n<font color=\"comment\">%s</font>", imFooter(priority))
	content := head
	if body != "" {
		content += "\n\n" + clipUTF8Bytes(imMarkdownText.Replace(body), wecomMarkdownMaxBytes-len(head)-len(foot)-2)
	}
	return map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"content": content + foot},
	}
}

// feishuSignature 是飞书自定义机器人的签名：以“时间戳（秒）\n密钥”为 HMAC-SHA256 的 key，对空串签名。
func feishuSignature(secret string, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func feishuPayload(secret, priority, title, body string, now time.Time) map[string]any {
	color := "blue"
	switch priority {
	case NotifyPriorityCritical:
		color = "red"
	case NotifyPriorityHigh:
		color = "orange"
	case NotifyPriorityLow:
		color = "grey"
	}
	// 正文用 plain_text，内容不会被当成 Markdown 解析。
	plain := func(text string) map[string]any {
		return map[string]any{"tag": "plain_text", "content": text}
	}
	elements := make([]any, 0, 2)
	if body != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": plain(clipUTF8Bytes(body, imMessageBodyMaxBytes))})
	}
	elements = append(elements, map[string]any{"tag": "note", "elements": []any{plain(imFooter(priority))}})
	payload := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"config":   map[string]any{"wide_screen_mode": true},
			"header":   map[string]any{"template": color, "title": plain(title)},
			"elements": elements,
		},
	}
	if secret != "" {
		timestamp := strconv.FormatInt(now.Unix(), 10)
		payload["timestamp"] = timestamp
		payload["sign"] = feishuSignature(secret, timestamp)
	}
	return payload
}

// dingtalkSignature 是钉钉机器人的加签：以密钥为 HMAC-SHA256 的 key，对“时间戳（毫秒）\n密钥”签名。
func dingtalkSignature(secret string, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// dingtalkEndpoint 在配置了加签密钥时给地址附上 timestamp 与 sign。
func dingtalkEndpoint(webhookURL string, secret string, now time.Time) (string, error) {
	if secret == "" {
		return webhookURL, nil
	}
	u, err := url.Parse(webhookURL)
	if err != nil {
		return "", errors.New("钉钉机器人 Webhook 地址格式无效")
	}
	timestamp := strconv.FormatInt(now.UnixMilli(), 10)
	q := u.Query()
	q.Set("timestamp", timestamp)
	q.Set("sign", dingtalkSignature(secret, timestamp))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func dingtalkPayload(priority, title, body string) map[string]any {
	text := "#### " + imMarkdownText.Replace(title)
	if body != "" {
		// 钉钉 Markdown 的单个换行不生效，行尾两个空格才换行。
		text += "\n\n" + clipUTF8Bytes(strings.ReplaceAll(imMarkdownText.Replace(body), "\n", "  \n"), imMessageBodyMaxBytes)
	}
	return map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"title": title, "text": text + "\n\n> " + imFooter(priority)},
	}
}

func pushPlusPayload(cfg AdminNotificationChannelConfig, priority, title, body string) map[string]any {
	payload := map[string]any{
		"token":    cfg.Token,
		"title":    clipWorkspaceText(title, pushPlusTitleMaxRunes),
		"content":  strings.TrimSpace(clipUTF8Bytes(body, imMessageBodyMaxBytes) + "\n\n" + imFooter(priority)),
		"template": "txt",
	}
	if cfg.Topic != "" {
		payload["topic"] = cfg.Topic
	}
	return payload
}

func serverChanForm(priority, title, body string) url.Values {
	lines := []string{"**" + imMarkdownText.Replace(title) + "**"} // 标题限 32 字，正文里再给出全文
	for _, line := range strings.Split(clipUTF8Bytes(body, imMessageBodyMaxBytes), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, imMarkdownText.Replace(line))
		}
	}
	lines = append(lines, imFooter(priority))
	return url.Values{
		"title": {clipWorkspaceText(title, serverChanTitleMaxRune)},
		"desp":  {strings.Join(lines, "\n\n")},
	}
}

// ntfyPriorityHeader 把通知优先级映射到 ntfy 的 1~5：2 不响铃、不振动，5 会持续响铃。
func ntfyPriorityHeader(priority string) string {
	switch priority {
	case NotifyPriorityCritical:
		return "5"
	case NotifyPriorityHigh:
		return "4"
	case NotifyPriorityLow:
		return "2"
	default:
		return "3"
	}
}

// ---------- 发送 ----------

func sendIMNotification(ctx context.Context, client *http.Client, channelType string, cfg AdminNotificationChannelConfig, priority, title, body string, allowPrivate bool, now time.Time) (int, error) {
	priority = normalizeNotificationPriority(priority, NotifyPriorityNormal)
	switch channelType {
	case notifyChannelTypeWeCom:
		endpoint, _, err := validateRobotWebhookURL(cfg.WebhookURL, "企业微信")
		if err != nil {
			return 0, err
		}
		return postIMJSON(ctx, client, "企业微信", endpoint, wecomPayload(priority, title, body), 0)
	case notifyChannelTypeFeishu:
		endpoint, _, err := validateRobotWebhookURL(cfg.WebhookURL, "飞书")
		if err != nil {
			return 0, err
		}
		return postIMJSON(ctx, client, "飞书", endpoint, feishuPayload(cfg.Secret, priority, title, body, now), 0)
	case notifyChannelTypeDingTalk:
		endpoint, _, err := validateRobotWebhookURL(cfg.WebhookURL, "钉钉")
		if err != nil {
			return 0, err
		}
		if endpoint, err = dingtalkEndpoint(endpoint, cfg.Secret, now); err != nil {
			return 0, err
		}
		return postIMJSON(ctx, client, "钉钉", endpoint, dingtalkPayload(priority, title, body), 0)
	case notifyChannelTypePushPlus:
		return postIMJSON(ctx, client, "PushPlus", pushPlusEndpoint, pushPlusPayload(cfg, priority, title, body), 200)
	case notifyChannelTypeServerChan:
		endpoint := serverChanEndpoint + url.PathEscape(cfg.SendKey) + ".send"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(serverChanForm(priority, title, body).Encode()))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		return doIMRequest(client, req, "Server酱", 0)
	case notifyChannelTypeNtfy:
		return sendNtfyNotification(ctx, client, cfg, priority, title, body, allowPrivate)
	default:
		return 0, fmt.Errorf("unsupported channel type: %s", channelType)
	}
}

// encodeIMJSON 不转义 < > &：默认的转义会把它们各变成 6 字节，长消息会因此超过平台的请求体上限。
func encodeIMJSON(payload any) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	return &buf, enc.Encode(payload)
}

func postIMJSON(ctx context.Context, client *http.Client, platform string, endpoint string, payload any, okCode int) (int, error) {
	body, err := encodeIMJSON(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	return doIMRequest(client, req, platform, okCode)
}

// imAPIResult 兼容各平台的返回格式：企业微信、钉钉用 errcode / errmsg；飞书用 code / msg（旧版为 StatusCode）；
// PushPlus 用 code / msg，具体原因在 data；Server酱用 code / message。
type imAPIResult struct {
	ErrCode    *int            `json:"errcode"`
	Code       *int            `json:"code"`
	StatusCode *int            `json:"StatusCode"`
	ErrMsg     string          `json:"errmsg"`
	Msg        string          `json:"msg"`
	Message    string          `json:"message"`
	Data       json.RawMessage `json:"data"`
}

func (r imAPIResult) code() (int, bool) {
	for _, v := range []*int{r.ErrCode, r.Code, r.StatusCode} {
		if v != nil {
			return *v, true
		}
	}
	return 0, false
}

func (r imAPIResult) reason() string {
	parts := make([]string, 0, 2)
	for _, v := range []string{r.ErrMsg, r.Msg, r.Message} {
		if v != "" {
			parts = append(parts, v)
			break
		}
	}
	var detail string
	if json.Unmarshal(r.Data, &detail) == nil && detail != "" {
		parts = append(parts, detail)
	}
	return strings.Join(parts, "，")
}

// doIMRequest 发送请求并按业务码判断成败。这些平台出错时多数仍返回 HTTP 200，只看状态码会把失败当成已送达，
// 因此返回内容里读不到业务码时一律按失败处理。
func doIMRequest(client *http.Client, req *http.Request, platform string, okCode int) (int, error) {
	req.Header.Set("User-Agent", "Bursar-Notifier/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var result imAPIResult
	if json.Unmarshal(raw, &result) == nil {
		if code, ok := result.code(); ok {
			if code == okCode && resp.StatusCode < 300 {
				return resp.StatusCode, nil
			}
			return resp.StatusCode, fmt.Errorf("%s返回错误 %d：%s", platform, code, result.reason())
		}
	}
	return resp.StatusCode, fmt.Errorf("%s返回了无法识别的内容（HTTP %d）：%s", platform, resp.StatusCode, clipUTF8Bytes(strings.TrimSpace(string(raw)), 200))
}

func sendNtfyNotification(ctx context.Context, client *http.Client, cfg AdminNotificationChannelConfig, priority, title, body string, allowPrivate bool) (int, error) {
	serverURL := cfg.ServerURL
	if serverURL == "" {
		serverURL = defaultNtfyServerURL
	}
	server, err := validateExternalEndpointURL(serverURL, "ntfy 服务器地址", true, allowPrivate)
	if err != nil {
		return 0, err
	}
	message := clipUTF8Bytes(body, ntfyMessageMaxBytes)
	if message == "" {
		message = title // ntfy 会把空正文显示成 “triggered”
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/"+url.PathEscape(cfg.Topic), strings.NewReader(message))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", "Bursar-Notifier/1.0")
	req.Header.Set("Title", mime.BEncoding.Encode("UTF-8", title)) // 请求头只能是 ASCII
	req.Header.Set("Priority", ntfyPriorityHeader(priority))
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		reason := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &failure) == nil && failure.Error != "" {
			reason = failure.Error
		}
		return resp.StatusCode, fmt.Errorf("ntfy http %d: %s", resp.StatusCode, clipUTF8Bytes(reason, 200))
	}
	return resp.StatusCode, nil
}
