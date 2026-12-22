package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	testWeComURL    = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=693a91f6-7xxx-4bc4-97a0-0ec2sifa5aaa"
	testFeishuURL   = "https://open.feishu.cn/open-apis/bot/v2/hook/0b1c2d3e-aaaa-bbbb-cccc-1234567890ab"
	testDingTalkURL = "https://oapi.dingtalk.com/robot/send?access_token=ding0123456789abcdef"
)

func TestIMChannelConfigValidation(t *testing.T) {
	type config = AdminNotificationChannelConfig
	valid := []struct {
		name        string
		channelType string
		in, want    config
	}{
		{"企业微信", notifyChannelTypeWeCom, config{WebhookURL: " " + testWeComURL + " "}, config{WebhookURL: testWeComURL}},
		{"飞书", notifyChannelTypeFeishu, config{WebhookURL: testFeishuURL, Secret: " s3cret "}, config{WebhookURL: testFeishuURL, Secret: "s3cret"}},
		{"飞书国际版", notifyChannelTypeFeishu, config{WebhookURL: "https://open.larksuite.com/open-apis/bot/v2/hook/abc"}, config{WebhookURL: "https://open.larksuite.com/open-apis/bot/v2/hook/abc"}},
		{"钉钉", notifyChannelTypeDingTalk, config{WebhookURL: testDingTalkURL, Secret: "SECabc"}, config{WebhookURL: testDingTalkURL, Secret: "SECabc"}},
		{"域名大写并写明 443 端口", notifyChannelTypeWeCom, config{WebhookURL: "https://QYAPI.weixin.qq.com:443/cgi-bin/webhook/send?key=a"}, config{WebhookURL: "https://QYAPI.weixin.qq.com:443/cgi-bin/webhook/send?key=a"}},
		{"PushPlus", notifyChannelTypePushPlus, config{Token: " tok ", Topic: " lab "}, config{Token: "tok", Topic: "lab"}},
		{"Server酱", notifyChannelTypeServerChan, config{SendKey: "SCT123_ab-c"}, config{SendKey: "SCT123_ab-c"}},
		{"ntfy 默认服务器", notifyChannelTypeNtfy, config{Topic: "gpu_ops-1"}, config{ServerURL: "https://ntfy.sh", Topic: "gpu_ops-1"}},
		{"ntfy 自建服务器", notifyChannelTypeNtfy, config{ServerURL: "https://ntfy.example.com/", Topic: "ops", Token: "tk_1"}, config{ServerURL: "https://ntfy.example.com", Topic: "ops", Token: "tk_1"}},
		// 其他类型的字段不会混进来。
		{"丢弃无关字段", notifyChannelTypePushPlus, config{Token: "tok", BotToken: "x", WebhookURL: "http://127.0.0.1", SendKey: "y"}, config{Token: "tok"}},
	}
	for _, tc := range valid {
		got, err := normalizeAndValidateChannelConfig(tc.channelType, tc.in, nil, false)
		if err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(tc.want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s：得到 %s，期望 %s", tc.name, gotJSON, wantJSON)
		}
	}

	invalid := []struct {
		name        string
		channelType string
		in          config
		want        string // 错误信息须包含
	}{
		{"企业微信空地址", notifyChannelTypeWeCom, config{}, "不能为空"},
		{"企业微信缺少 key", notifyChannelTypeWeCom, config{WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send"}, "key"},
		{"企业微信明文 http", notifyChannelTypeWeCom, config{WebhookURL: strings.Replace(testWeComURL, "https", "http", 1)}, "https"},
		{"企业微信内网地址", notifyChannelTypeWeCom, config{WebhookURL: "https://10.0.0.8/send?key=a"}, "内网"},
		{"企业微信本机域名", notifyChannelTypeWeCom, config{WebhookURL: "https://localhost/send?key=a"}, "内网"},
		{"企业微信非官方域名", notifyChannelTypeWeCom, config{WebhookURL: "https://hooks.example.com/cgi-bin/webhook/send?key=a"}, "须以 https://qyapi.weixin.qq.com/ 开头"},
		{"企业微信域名只是前缀", notifyChannelTypeWeCom, config{WebhookURL: "https://qyapi.weixin.qq.com.example.com/cgi-bin/webhook/send?key=a"}, "须以"},
		{"企业微信域名写在用户名里", notifyChannelTypeWeCom, config{WebhookURL: "https://qyapi.weixin.qq.com@example.com/cgi-bin/webhook/send?key=a"}, "须以"},
		{"企业微信其他端口", notifyChannelTypeWeCom, config{WebhookURL: "https://qyapi.weixin.qq.com:8443/cgi-bin/webhook/send?key=a"}, "须以"},
		{"飞书地址不完整", notifyChannelTypeFeishu, config{WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/"}, "不完整"},
		{"飞书内网地址", notifyChannelTypeFeishu, config{WebhookURL: "https://192.168.1.2/open-apis/bot/v2/hook/abc"}, "内网"},
		{"飞书非官方域名", notifyChannelTypeFeishu, config{WebhookURL: "https://example.com/open-apis/bot/v2/hook/abc"}, "须以 https://open.feishu.cn/ 或 https://open.larksuite.com/ 开头"},
		{"飞书明文 http", notifyChannelTypeFeishu, config{WebhookURL: strings.Replace(testFeishuURL, "https", "http", 1)}, "须以 https"},
		{"钉钉缺少 access_token", notifyChannelTypeDingTalk, config{WebhookURL: "https://oapi.dingtalk.com/robot/send"}, "access_token"},
		{"钉钉非 http 协议", notifyChannelTypeDingTalk, config{WebhookURL: "ftp://oapi.dingtalk.com/robot/send?access_token=a"}, "http"},
		{"钉钉非官方域名", notifyChannelTypeDingTalk, config{WebhookURL: "https://api.dingtalk.com/robot/send?access_token=a"}, "须以 https://oapi.dingtalk.com/ 开头"},
		{"钉钉明文 http", notifyChannelTypeDingTalk, config{WebhookURL: strings.Replace(testDingTalkURL, "https", "http", 1)}, "须以 https"},
		{"PushPlus 空 Token", notifyChannelTypePushPlus, config{Topic: "lab"}, "Token 不能为空"},
		{"PushPlus 群组编码过长", notifyChannelTypePushPlus, config{Token: "t", Topic: strings.Repeat("群", 101)}, "100"},
		{"Server酱空 SendKey", notifyChannelTypeServerChan, config{}, "不能为空"},
		{"Server酱³ 的 SendKey", notifyChannelTypeServerChan, config{SendKey: "sctp123tabc"}, "Turbo"},
		{"Server酱 SendKey 带路径", notifyChannelTypeServerChan, config{SendKey: "SCT1/../x"}, "格式无效"},
		{"ntfy 空主题", notifyChannelTypeNtfy, config{}, "主题"},
		{"ntfy 主题带斜杠", notifyChannelTypeNtfy, config{Topic: "a/b"}, "主题"},
		{"ntfy 主题过长", notifyChannelTypeNtfy, config{Topic: strings.Repeat("a", 65)}, "主题"},
		{"ntfy 内网服务器", notifyChannelTypeNtfy, config{ServerURL: "http://172.16.3.4", Topic: "ops"}, "内网"},
		{"ntfy 指向 Tailscale 节点", notifyChannelTypeNtfy, config{ServerURL: "http://100.64.0.7", Topic: "ops"}, "内网"},
		{"未知类型", "sms", config{}, "不支持的通知通道类型"},
	}
	for _, tc := range invalid {
		_, err := normalizeAndValidateChannelConfig(tc.channelType, tc.in, nil, false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s：err=%v，期望包含 %q", tc.name, err, tc.want)
		}
	}

	// 管理员显式放开内网后可以使用自建的内网服务；群机器人的地址固定，不受影响。
	if _, err := normalizeAndValidateChannelConfig(notifyChannelTypeNtfy, config{ServerURL: "http://10.0.0.8:8080", Topic: "ops"}, nil, true); err != nil {
		t.Fatalf("ntfy 放开内网后仍被拒绝：%v", err)
	}
	for channelType, webhookURL := range map[string]string{
		notifyChannelTypeWeCom:    "https://10.0.0.8/cgi-bin/webhook/send?key=a",
		notifyChannelTypeFeishu:   "http://10.0.0.8/open-apis/bot/v2/hook/abc",
		notifyChannelTypeDingTalk: "https://ding.example.com/robot/send?access_token=a",
	} {
		if _, err := normalizeAndValidateChannelConfig(channelType, config{WebhookURL: webhookURL}, nil, true); err == nil {
			t.Fatalf("%s 放开内网后仍只能使用官方域名：%s", channelType, webhookURL)
		}
	}
}

// TestIMChannelSecretsPreservedAndMasked 覆盖页面的编辑流程：读取时只有掩码，保存时密钥留空表示不改。
func TestIMChannelSecretsPreservedAndMasked(t *testing.T) {
	type config = AdminNotificationChannelConfig
	for _, tc := range []struct {
		channelType string
		saved       config
		blank       config // 只改非密钥字段，密钥留空
		want        config
		secrets     []string // 不能出现在返回给页面的内容里
		view        AdminNotificationChannelConfigView
	}{
		{
			notifyChannelTypeWeCom, config{WebhookURL: testWeComURL}, config{}, config{WebhookURL: testWeComURL},
			[]string{"693a91f6"},
			AdminNotificationChannelConfigView{HasWebhookURL: true, WebhookURLMask: "https://qyapi.weixin.qq.com/****5aaa"},
		},
		{
			notifyChannelTypeFeishu, config{WebhookURL: testFeishuURL, Secret: "feishu-secret-9999"}, config{},
			config{WebhookURL: testFeishuURL, Secret: "feishu-secret-9999"}, []string{"0b1c2d3e", "feishu-secret"},
			AdminNotificationChannelConfigView{HasWebhookURL: true, WebhookURLMask: "https://open.feishu.cn/****90ab", HasSecret: true, SecretMask: "****9999"},
		},
		{
			notifyChannelTypeDingTalk, config{WebhookURL: testDingTalkURL}, config{Secret: "SEC-added-1234"},
			config{WebhookURL: testDingTalkURL, Secret: "SEC-added-1234"}, []string{"ding0123", "SEC-added"},
			AdminNotificationChannelConfigView{HasWebhookURL: true, WebhookURLMask: "https://oapi.dingtalk.com/****cdef", HasSecret: true, SecretMask: "****1234"},
		},
		{
			notifyChannelTypePushPlus, config{Token: "pushplus-token-abcd", Topic: "old"}, config{Topic: "new"},
			config{Token: "pushplus-token-abcd", Topic: "new"}, []string{"pushplus-token"},
			AdminNotificationChannelConfigView{HasToken: true, TokenMask: "****abcd", Topic: "new"},
		},
		{
			notifyChannelTypeServerChan, config{SendKey: "SCT0001secret7890"}, config{}, config{SendKey: "SCT0001secret7890"},
			[]string{"SCT0001"}, AdminNotificationChannelConfigView{HasSendKey: true, SendKeyMask: "****7890"},
		},
		{
			notifyChannelTypeNtfy, config{ServerURL: "https://ntfy.example.com", Topic: "ops", Token: "tk_secretWXYZ"}, config{ServerURL: "https://ntfy.sh", Topic: "ops2"},
			config{ServerURL: "https://ntfy.sh", Topic: "ops2", Token: "tk_secretWXYZ"}, []string{"tk_secret"},
			AdminNotificationChannelConfigView{ServerURL: "https://ntfy.sh", Topic: "ops2", HasToken: true, TokenMask: "****WXYZ"},
		},
	} {
		got, err := normalizeAndValidateChannelConfig(tc.channelType, tc.blank, &tc.saved, false)
		if err != nil {
			t.Fatalf("%s 留空密钥保存失败：%v", tc.channelType, err)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(tc.want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s 留空密钥后：%s，期望 %s", tc.channelType, gotJSON, wantJSON)
		}
		view := AdminNotificationChannel{ChannelType: tc.channelType, Config: got}.ToView()
		viewJSON, _ := json.Marshal(view)
		wantView, _ := json.Marshal(tc.view)
		if gotView, _ := json.Marshal(view.Config); string(gotView) != string(wantView) {
			t.Fatalf("%s 的掩码：%s，期望 %s", tc.channelType, gotView, wantView)
		}
		for _, secret := range tc.secrets {
			if strings.Contains(string(viewJSON), secret) {
				t.Fatalf("%s 的返回内容泄露了密钥 %q：%s", tc.channelType, secret, viewJSON)
			}
		}
		// 新建通道时没有可沿用的密钥。
		if len(tc.blank.Secret) == 0 {
			if _, err := normalizeAndValidateChannelConfig(tc.channelType, tc.blank, nil, false); err == nil && tc.channelType != notifyChannelTypeNtfy {
				t.Fatalf("%s 新建时密钥为空应当报错", tc.channelType)
			}
		}
	}
}

// TestIMSignatures 的期望值由飞书、钉钉开放平台文档中的 Python 示例算法算出。
func TestIMSignatures(t *testing.T) {
	if got := feishuSignature("demo-secret", "1599360473"); got != "3/MaVZ8JLIy4TUG+7KSFJqvUkTKd+HWY8g+56DZWq8s=" {
		t.Fatalf("飞书签名 %s", got)
	}
	if got := dingtalkSignature("SEC-demo-secret", "1599360473004"); got != "435t/DCVkAosDjJAoOIe5Tc75FtnPF2zeoX+b/QgY7s=" {
		t.Fatalf("钉钉签名 %s", got)
	}

	endpoint, err := dingtalkEndpoint(testDingTalkURL, "SEC-demo-secret", time.UnixMilli(1599360473004))
	if err != nil {
		t.Fatal(err)
	}
	// 签名里的 + / = 必须转义，否则 + 会被对方当成空格。
	if !strings.Contains(endpoint, "sign=435t%2FDCVkAosDjJAoOIe5Tc75FtnPF2zeoX%2Bb%2FQgY7s%3D") ||
		!strings.Contains(endpoint, "timestamp=1599360473004") || !strings.Contains(endpoint, "access_token=ding0123456789abcdef") {
		t.Fatalf("钉钉加签后的地址 %s", endpoint)
	}
	if plain, err := dingtalkEndpoint(testDingTalkURL, "", time.Now()); err != nil || plain != testDingTalkURL {
		t.Fatalf("没有加签密钥时地址不应变化：%s err=%v", plain, err)
	}
}

func TestIMPayloads(t *testing.T) {
	now := time.Unix(1599360473, 0)
	const title, body = "[进程终止] <node-1>", "账号：alice\n[详情](https://evil.example)"
	encode := func(v any) string {
		t.Helper()
		raw, err := encodeIMJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(raw.String())
	}

	if got, want := encode(wecomPayload(NotifyPriorityCritical, title, body)),
		`{"markdown":{"content":"**<font color=\"warning\">[进程终止] ＜node-1＞</font>**\n\n账号：alice\n[详情] (https://evil.example)\n\n<font color=\"comment\">Bursar · 优先级：紧急</font>"},"msgtype":"markdown"}`; got != want {
		t.Fatalf("企业微信：\n%s\n期望\n%s", got, want)
	}
	if got, want := encode(dingtalkPayload(NotifyPriorityHigh, title, body)),
		`{"markdown":{"text":"#### [进程终止] ＜node-1＞\n\n账号：alice  \n[详情] (https://evil.example)\n\n> Bursar · 优先级：高","title":"[进程终止] <node-1>"},"msgtype":"markdown"}`; got != want {
		t.Fatalf("钉钉：\n%s\n期望\n%s", got, want)
	}

	card := `"card":{"config":{"wide_screen_mode":true},"elements":[{"tag":"div","text":{"content":"账号：alice\n[详情](https://evil.example)","tag":"plain_text"}},{"elements":[{"content":"Bursar · 优先级：紧急","tag":"plain_text"}],"tag":"note"}],"header":{"template":"red","title":{"content":"[进程终止] <node-1>","tag":"plain_text"}}},"msg_type":"interactive"`
	if got, want := encode(feishuPayload("", NotifyPriorityCritical, title, body, now)), "{"+card+"}"; got != want {
		t.Fatalf("飞书（未加签）：\n%s\n期望\n%s", got, want)
	}
	if got, want := encode(feishuPayload("demo-secret", NotifyPriorityCritical, title, body, now)),
		"{"+card+`,"sign":"3/MaVZ8JLIy4TUG+7KSFJqvUkTKd+HWY8g+56DZWq8s=","timestamp":"1599360473"}`; got != want {
		t.Fatalf("飞书（加签）：\n%s\n期望\n%s", got, want)
	}

	if got, want := encode(pushPlusPayload(AdminNotificationChannelConfig{Token: "tok", Topic: "lab"}, NotifyPriorityNormal, title, body)),
		`{"content":"账号：alice\n[详情](https://evil.example)\n\nBursar · 优先级：普通","template":"txt","title":"[进程终止] <node-1>","token":"tok","topic":"lab"}`; got != want {
		t.Fatalf("PushPlus：\n%s\n期望\n%s", got, want)
	}
	if got := pushPlusPayload(AdminNotificationChannelConfig{Token: "tok"}, NotifyPriorityNormal, title, ""); got["topic"] != nil || got["content"] != "Bursar · 优先级：普通" {
		t.Fatalf("PushPlus 没有群组和正文时：%v", got)
	}

	form := serverChanForm(NotifyPriorityLow, strings.Repeat("长", 40), body)
	if got := utf8.RuneCountInString(form.Get("title")); got != serverChanTitleMaxRune {
		t.Fatalf("Server酱标题 %d 字", got)
	}
	if got, want := form.Get("desp"), "**"+strings.Repeat("长", 40)+"**\n\n账号：alice\n\n[详情] (https://evil.example)\n\nBursar · 优先级：低"; got != want {
		t.Fatalf("Server酱正文：%q", got)
	}

	// 飞书、钉钉可以用 Bursar 作安全关键词：每种格式、每个优先级都必须带上。
	for _, priority := range []string{NotifyPriorityLow, NotifyPriorityNormal, NotifyPriorityHigh, NotifyPriorityCritical} {
		for name, payload := range map[string]any{
			"wecom": wecomPayload(priority, "t", ""), "feishu": feishuPayload("", priority, "t", "", now), "dingtalk": dingtalkPayload(priority, "t", ""),
		} {
			if !strings.Contains(encode(payload), "Bursar") {
				t.Fatalf("%s 的 %s 消息缺少 Bursar", name, priority)
			}
		}
	}
}

func TestIMPayloadLimits(t *testing.T) {
	title := strings.Repeat("标", notificationTitleMaxRunes)
	for name, body := range map[string]string{
		"汉字":     strings.Repeat("<正文>\n", 5000),
		"换行":     strings.Repeat("\n", 30000), // JSON 与钉钉的换行写法都会把它变长
		"引号与尖括号": strings.Repeat(`"<&>`, 9000),
	} {
		content := wecomPayload(NotifyPriorityHigh, title, body)["markdown"].(map[string]any)["content"].(string)
		if len(content) > wecomMarkdownMaxBytes || !utf8.ValidString(content) || !strings.HasSuffix(content, "</font>") {
			t.Fatalf("%s：企业微信内容 %d 字节（上限 %d），有效 UTF-8=%v", name, len(content), wecomMarkdownMaxBytes, utf8.ValidString(content))
		}
		for platform, payload := range map[string]any{
			"飞书": feishuPayload("s", NotifyPriorityHigh, title, body, time.Now()),
			"钉钉": dingtalkPayload(NotifyPriorityHigh, title, body),
		} {
			raw, err := encodeIMJSON(payload)
			if err != nil {
				t.Fatal(err)
			}
			if raw.Len() > 20<<10 {
				t.Fatalf("%s：%s请求体 %d 字节，超过 20 KB 的限制", name, platform, raw.Len())
			}
		}
	}

	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"短文本", 9, "短文本"},
		{"短文本", 8, "短…"},
		{"abcdef", 5, "ab…"},
		{"卡卡", 2, "…"},
	} {
		if got := clipUTF8Bytes(tc.in, tc.max); got != tc.want {
			t.Fatalf("clipUTF8Bytes(%q, %d)=%q，期望 %q", tc.in, tc.max, got, tc.want)
		}
	}
}

// roundTripFunc 直接截获请求，用来测试地址固定、不能指向测试服务器的平台。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func stubResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func dispatchIMForTest(client *http.Client, ownerRole, channelType string, cfg AdminNotificationChannelConfig, priority string) (int, error) {
	return dispatchAdminNotificationChannel(context.Background(), client, AdminNotificationChannel{
		ChannelType: channelType, OwnerRole: ownerRole, Config: cfg,
	}, NotifyEventUserProcessKilled, priority, "标题", "正文", nil)
}

func TestDispatchFixedHostIMChannels(t *testing.T) {
	var got *http.Request
	var body, reply string
	status := http.StatusOK
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		got, body = r, string(raw)
		return stubResponse(status, reply), nil
	})}

	reply = `{"code":200,"msg":"请求成功","data":"流水号"}`
	if code, err := dispatchIMForTest(client, "user", notifyChannelTypePushPlus, AdminNotificationChannelConfig{Token: "tok"}, NotifyPriorityHigh); err != nil || code != 200 {
		t.Fatalf("PushPlus：status=%d err=%v", code, err)
	}
	if got.URL.String() != "https://www.pushplus.plus/send" || !strings.HasPrefix(got.Header.Get("Content-Type"), "application/json") || !strings.Contains(body, `"token":"tok"`) {
		t.Fatalf("PushPlus 请求：%s %s", got.URL, body)
	}
	reply = `{"code":903,"data":"无效的用户token","msg":"用户令牌不正确"}`
	if _, err := dispatchIMForTest(client, "user", notifyChannelTypePushPlus, AdminNotificationChannelConfig{Token: "bad"}, NotifyPriorityHigh); err == nil || err.Error() != "PushPlus返回错误 903：用户令牌不正确，无效的用户token" {
		t.Fatalf("HTTP 200 的业务错误应视为失败：%v", err)
	}

	reply = `{"code":0,"message":"","data":{"pushid":"1","errno":0}}`
	if code, err := dispatchIMForTest(client, "user", notifyChannelTypeServerChan, AdminNotificationChannelConfig{SendKey: "SCT123"}, NotifyPriorityHigh); err != nil || code != 200 {
		t.Fatalf("Server酱：status=%d err=%v", code, err)
	}
	form, err := url.ParseQuery(body)
	if err != nil || got.URL.String() != "https://sctapi.ftqq.com/SCT123.send" || form.Get("title") != "标题" || !strings.Contains(form.Get("desp"), "正文") {
		t.Fatalf("Server酱请求：%s %s", got.URL, body)
	}
	status, reply = http.StatusBadRequest, `{"message":"[AUTH]错误的Key","code":40001,"info":"错误的Key"}`
	if code, err := dispatchIMForTest(client, "user", notifyChannelTypeServerChan, AdminNotificationChannelConfig{SendKey: "SCTbad"}, NotifyPriorityHigh); code != 400 || err == nil || err.Error() != "Server酱返回错误 40001：[AUTH]错误的Key" {
		t.Fatalf("Server酱错误：status=%d err=%v", code, err)
	}

	// Server酱的 SendKey 在地址里，网络错误会带上完整地址，写库前必须去掉。
	failing := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	if _, err := dispatchIMForTest(failing, "user", notifyChannelTypeServerChan, AdminNotificationChannelConfig{SendKey: "SCTprivate"}, NotifyPriorityHigh); err == nil || strings.Contains(err.Error(), "SCTprivate") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("网络错误：%v", err)
	}
	if _, err := dispatchIMForTest(failing, "user", notifyChannelTypeTelegram, AdminNotificationChannelConfig{BotToken: "123:private", ChatID: "1", APIBaseURL: "https://8.8.8.8"}, NotifyPriorityHigh); err == nil || strings.Contains(err.Error(), "123:private") {
		t.Fatalf("Telegram 网络错误带出了 Bot Token：%v", err)
	}
}

func TestDispatchRobotAndNtfyChannels(t *testing.T) {
	t.Setenv("GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL", "true")
	var got *http.Request
	var body string
	status, reply := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got, body = r, string(raw)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	// 群机器人只能发往官方域名：把请求转给测试服务器，Host 保持不变。
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", srv.Listener.Addr().String()
		return srv.Client().Transport.RoundTrip(r)
	})}
	send := func(channelType string, cfg AdminNotificationChannelConfig, priority string) (int, error) {
		return dispatchIMForTest(client, "admin", channelType, cfg, priority)
	}
	robots := map[string]AdminNotificationChannelConfig{
		notifyChannelTypeWeCom:    {WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k1"},
		notifyChannelTypeFeishu:   {WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/h1", Secret: "s1"},
		notifyChannelTypeDingTalk: {WebhookURL: "https://oapi.dingtalk.com/robot/send?access_token=a1", Secret: "s1"},
	}

	for channelType, okReply := range map[string]string{
		notifyChannelTypeWeCom:    `{"errcode":0,"errmsg":"ok"}`,
		notifyChannelTypeFeishu:   `{"code":0,"msg":"success","data":{}}`,
		notifyChannelTypeDingTalk: `{"errcode":0,"errmsg":"ok"}`,
	} {
		reply = okReply
		if code, err := send(channelType, robots[channelType], NotifyPriorityHigh); err != nil || code != 200 {
			t.Fatalf("%s：status=%d err=%v", channelType, code, err)
		}
		if got.Method != http.MethodPost || !strings.HasPrefix(robots[channelType].WebhookURL, "https://"+got.Host+"/") || !json.Valid([]byte(body)) || !strings.Contains(body, "正文") {
			t.Fatalf("%s 请求：%s %s %s", channelType, got.Method, got.Host, body)
		}
		switch q := got.URL.Query(); channelType {
		case notifyChannelTypeWeCom:
			if q.Get("key") != "k1" {
				t.Fatalf("企业微信地址参数：%v", q)
			}
		case notifyChannelTypeFeishu:
			var signed struct{ Timestamp, Sign string }
			if err := json.Unmarshal([]byte(body), &signed); err != nil || signed.Sign != feishuSignature("s1", signed.Timestamp) {
				t.Fatalf("飞书签名：%+v err=%v", signed, err)
			}
		case notifyChannelTypeDingTalk:
			if q.Get("access_token") != "a1" || q.Get("sign") != dingtalkSignature("s1", q.Get("timestamp")) {
				t.Fatalf("钉钉地址参数：%v", q)
			}
		}
	}

	// 飞书旧版返回 StatusCode；各平台出错时仍是 HTTP 200，读不到业务码也不能当成已送达。
	for _, tc := range []struct{ channelType, reply, want string }{
		{notifyChannelTypeFeishu, `{"StatusCode":0,"StatusMessage":"success"}`, ""},
		{notifyChannelTypeWeCom, `{"errcode":93000,"errmsg":"invalid webhook url"}`, "企业微信返回错误 93000：invalid webhook url"},
		{notifyChannelTypeFeishu, `{"code":19021,"data":{},"msg":"sign match fail"}`, "飞书返回错误 19021：sign match fail"},
		{notifyChannelTypeDingTalk, `{"errcode":310000,"errmsg":"keywords not in content"}`, "钉钉返回错误 310000：keywords not in content"},
		{notifyChannelTypeWeCom, `<html>login</html>`, "企业微信返回了无法识别的内容（HTTP 200）：<html>login</html>"},
		{notifyChannelTypeDingTalk, ``, "钉钉返回了无法识别的内容（HTTP 200）："},
	} {
		reply = tc.reply
		_, err := send(tc.channelType, robots[tc.channelType], NotifyPriorityNormal)
		if (tc.want == "") != (err == nil) || (err != nil && err.Error() != tc.want) {
			t.Fatalf("%s 返回 %s：err=%v，期望 %q", tc.channelType, tc.reply, err, tc.want)
		}
	}
	// 业务码为成功但 HTTP 状态是错误（例如中间的网关），同样按失败处理。
	status, reply = http.StatusBadGateway, `{"errcode":0}`
	if code, err := send(notifyChannelTypeWeCom, robots[notifyChannelTypeWeCom], NotifyPriorityNormal); code != 502 || err == nil {
		t.Fatalf("HTTP 502：status=%d err=%v", code, err)
	}

	status, reply = http.StatusOK, `{"id":"x"}`
	for priority, want := range map[string]string{NotifyPriorityLow: "2", NotifyPriorityNormal: "3", NotifyPriorityHigh: "4", NotifyPriorityCritical: "5"} {
		if _, err := send(notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: srv.URL, Topic: "ops", Token: "tk_1"}, priority); err != nil {
			t.Fatal(err)
		}
		title, err := new(mime.WordDecoder).DecodeHeader(got.Header.Get("Title"))
		if err != nil || title != "标题" || got.URL.Path != "/ops" || body != "正文" ||
			got.Header.Get("Priority") != want || got.Header.Get("Authorization") != "Bearer tk_1" {
			t.Fatalf("ntfy %s：path=%s title=%q header=%v body=%q", priority, got.URL.Path, title, got.Header, body)
		}
	}
	if _, err := send(notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: srv.URL, Topic: "ops"}, NotifyPriorityNormal); err != nil || got.Header.Get("Authorization") != "" {
		t.Fatalf("没有 Token 时不应带 Authorization：%v err=%v", got.Header, err)
	}
	status, reply = http.StatusForbidden, `{"code":40301,"http":403,"error":"forbidden"}`
	if code, err := send(notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: srv.URL, Topic: "ops"}, NotifyPriorityNormal); code != 403 || err == nil || err.Error() != "ntfy http 403: forbidden" {
		t.Fatalf("ntfy 错误：status=%d err=%v", code, err)
	}
}

func TestDispatchBlocksPrivateTargets(t *testing.T) {
	t.Setenv("GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL", "true")
	reached := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reached++
		if r.URL.Hostname() == "qyapi.weixin.qq.com" { // 外部服务把请求重定向到内网
			resp := stubResponse(http.StatusTemporaryRedirect, "")
			resp.Header.Set("Location", "http://169.254.169.254/latest/meta-data")
			resp.Request = r
			return resp, nil
		}
		return stubResponse(http.StatusOK, `{"errcode":0}`), nil
	})}

	// 普通用户的通道即使配置里已经是内网地址（例如曾由管理员写入），发送时仍会拒绝。
	for _, tc := range []struct {
		channelType string
		cfg         AdminNotificationChannelConfig
	}{
		{notifyChannelTypeWeCom, AdminNotificationChannelConfig{WebhookURL: "https://127.0.0.1/send?key=a"}},
		{notifyChannelTypeFeishu, AdminNotificationChannelConfig{WebhookURL: "https://10.1.1.1/open-apis/bot/v2/hook/a"}},
		{notifyChannelTypeDingTalk, AdminNotificationChannelConfig{WebhookURL: "https://192.168.0.1/robot/send?access_token=a"}},
		{notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: "http://172.16.0.1", Topic: "ops"}},
		{notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: "http://100.64.0.7", Topic: "ops"}},
		{notifyChannelTypeNtfy, AdminNotificationChannelConfig{ServerURL: "https://ntfy.example.invalid", Topic: "ops"}}, // 解析不了的域名
		{notifyChannelTypeBark, AdminNotificationChannelConfig{ServerURL: "http://198.18.0.1", DeviceKey: "k"}},
		{notifyChannelTypeTelegram, AdminNotificationChannelConfig{APIBaseURL: "https://tg.example.ts.net", BotToken: "1:a", ChatID: "1"}},
		{notifyChannelTypeWebhook, AdminNotificationChannelConfig{URL: "https://[fd7a:115c:a1e0::7]/hook"}},
	} {
		if _, err := dispatchIMForTest(client, "user", tc.channelType, tc.cfg, NotifyPriorityHigh); err == nil || reached != 0 {
			t.Fatalf("%s %+v：请求已发出 %d 次，err=%v", tc.channelType, tc.cfg, reached, err)
		}
	}

	// 早先保存的非官方群机器人地址不再发送，超级管理员放开内网后也一样。
	for _, role := range []string{"user", "admin"} {
		for channelType, webhookURL := range map[string]string{
			notifyChannelTypeWeCom:    "https://1.1.1.1/cgi-bin/webhook/send?key=a",
			notifyChannelTypeFeishu:   "https://feishu.example.com/open-apis/bot/v2/hook/a",
			notifyChannelTypeDingTalk: "http://oapi.dingtalk.com/robot/send?access_token=a",
		} {
			if _, err := dispatchIMForTest(client, role, channelType, AdminNotificationChannelConfig{WebhookURL: webhookURL}, NotifyPriorityHigh); err == nil || !strings.Contains(err.Error(), "须以 https://") || reached != 0 {
				t.Fatalf("%s %s：请求已发出 %d 次，err=%v", role, webhookURL, reached, err)
			}
		}
	}

	if _, err := dispatchIMForTest(client, "user", notifyChannelTypeWeCom, AdminNotificationChannelConfig{WebhookURL: testWeComURL}, NotifyPriorityHigh); err == nil || !strings.Contains(err.Error(), "内网") || reached != 1 {
		t.Fatalf("重定向到内网应在第二次请求前拦截：请求 %d 次，err=%v", reached, err)
	}
}
