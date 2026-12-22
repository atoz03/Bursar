package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestNormalizeNotificationEmail(t *testing.T) {
	longLocal := strings.Repeat("a", notificationEmailLocalMaxLen)
	label := strings.Repeat("b", 63)
	// 64 + 1 + 189 = 254 个字符，恰好到上限。
	longest := longLocal + "@" + label + "." + label + "." + strings.Repeat("c", 57) + ".com"
	if len(longest) != notificationEmailMaxLen {
		t.Fatalf("用例长度 %d", len(longest))
	}
	for raw, want := range map[string]string{
		"student@qq.com":               "student@qq.com",
		"123456789@qq.com":             "123456789@qq.com",
		"student@163.com":              "student@163.com",
		"student.name+gpu@gmail.com":   "student.name+gpu@gmail.com",
		"student@outlook.com":          "student@outlook.com",
		"student@icloud.com":           "student@icloud.com",
		"s2100000@stu.example.edu.cn":  "s2100000@stu.example.edu.cn", // 校内邮箱同样可以
		"  Student.Name@GMAIL.Com ":    "Student.Name@gmail.com",      // 只有域名不区分大小写
		"o'brien_1-2@mail.example.org": "o'brien_1-2@mail.example.org",
		"a@xn--fiqs8s.xn--fiqs8s":      "a@xn--fiqs8s.xn--fiqs8s",
		longest:                        longest,
	} {
		if got, err := normalizeNotificationEmail(raw); err != nil || got != want {
			t.Errorf("normalizeNotificationEmail(%q)=%q err=%v，期望 %q", raw, got, err, want)
		}
	}
	for name, raw := range map[string]string{
		"空":           "",
		"只有空格":        "   ",
		"没有 @":        "student.qq.com",
		"没有用户名":       "@qq.com",
		"没有域名":        "student@",
		"两个 @":        "a@b@qq.com",
		"单段域名":        "root@localhost",
		"IP 地址":       "root@127.0.0.1",
		"方括号 IP":      "root@[127.0.0.1]",
		"域名以点结尾":      "a@qq.com.",
		"域名有空段":       "a@qq..com",
		"域名以连字符开头":    "a@-qq.com",
		"连续的点":        "a..b@qq.com",
		"以点开头":        ".a@qq.com",
		"中间有空格":       "a b@qq.com",
		"@ 旁边有空格":     "a @qq.com",
		"显示名称":        "Student <a@qq.com>",
		"尖括号":         "<a@qq.com>",
		"注释":          "a@qq.com (me)",
		"引号":          `"a b"@qq.com`,
		"多个地址":        "a@qq.com,b@qq.com",
		"全角符号":        "a＠qq.com",
		"中文用户名":       "学生@qq.com",
		"注入邮件头":       "a@qq.com\r\nBcc: b@qq.com",
		"注入到 @ 之前":    "a\r\nBcc: b@qq.com",
		"结尾的换行":       "a@qq.com\n",
		"开头的回车":       "\ra@qq.com",
		"制表符":         "a@qq.com\t",
		"NUL":         "a@qq.com\x00",
		"DEL":         "a\x7f@qq.com",
		"C1 控制符":      "a@qq.com\u0085",
		"行分隔符":        "a@qq.com\u2028",
		"非法 UTF-8":    "a@qq.com\xff",
		"用户名超过 64 字符": longLocal + "a@qq.com",
		"总长超过 254":    "a" + longest,
	} {
		got, err := normalizeNotificationEmail(raw)
		var rejected *workspaceError
		if !errors.As(err, &rejected) || rejected.Status != 400 || rejected.Reason != "invalid_email" || got != "" {
			t.Errorf("%s：normalizeNotificationEmail(%q)=%q err=%v，应拒绝", name, raw, got, err)
		}
	}
}

func TestNotificationEmailCode(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		code, err := newNotificationEmailCode()
		if err != nil || !notificationEmailCodePattern.MatchString(code) {
			t.Fatalf("验证码 %q err=%v", code, err)
		}
		seen[code] = true
	}
	if len(seen) < 45 {
		t.Fatalf("50 个验证码只有 %d 个不同", len(seen))
	}

	hash := notificationEmailCodeHash("alice", "a@qq.com", "012345")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(hash) || hash != notificationEmailCodeHash("alice", "a@qq.com", "012345") {
		t.Fatalf("哈希 %q", hash)
	}
	for name, other := range map[string]string{
		"别的用户":  notificationEmailCodeHash("bob", "a@qq.com", "012345"),
		"别的邮箱":  notificationEmailCodeHash("alice", "b@qq.com", "012345"),
		"别的验证码": notificationEmailCodeHash("alice", "a@qq.com", "012346"),
	} {
		if other == hash {
			t.Fatalf("%s的哈希不应相同", name)
		}
	}
}

func TestNotificationEmailSendWait(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		ages []time.Duration // 每次发送距今多久，最新的在前
		want time.Duration
	}{
		{"从未发送", nil, 0},
		{"刚刚发送", []time.Duration{0}, time.Minute},
		{"59 秒前", []time.Duration{59 * time.Second}, time.Second},
		{"满 60 秒", []time.Duration{time.Minute}, 0},
		{"一小时内 4 次", []time.Duration{2 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}, 0},
		{"一小时内 5 次", []time.Duration{2 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 45 * time.Minute}, 15 * time.Minute},
		{"两个限制取较长的", []time.Duration{10 * time.Second, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 59*time.Minute + 50*time.Second}, 50 * time.Second},
	} {
		recent := make([]time.Time, 0, len(tc.ages))
		for _, age := range tc.ages {
			recent = append(recent, now.Add(-age))
		}
		if got := notificationEmailSendWait(recent, now); got != tc.want {
			t.Errorf("%s：还要等 %s，期望 %s", tc.name, got, tc.want)
		}
	}
}

// 告诉用户加入白名单的地址必须就是通知邮件实际的发件地址：对每种设置都真正发一封，比较 From。
func TestNotificationSenderEmailMatchesMailer(t *testing.T) {
	primary, backup := newFakeSMTPServer(t, smtpAccept, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
	change := func(mode string, edit func(*MailSettings)) MailSettings {
		m := withBackup(primary, backup, mode)
		if edit != nil {
			edit(&m)
		}
		return m
	}
	for _, tc := range []struct {
		name     string
		settings MailSettings
		want     string
	}{
		{"只有主 SMTP", primary.settings, "ops@example.com"},
		{"通知分流", change(backupSMTPModeNotificationsFirst, nil), "backup@example.com"},
		{"仅故障切换", change(backupSMTPModeFallback, nil), "ops@example.com"},
		{"通知分流但副 SMTP 未启用", change(backupSMTPModeNotificationsFirst, func(m *MailSettings) { m.BackupSMTPEnabled = false }), "ops@example.com"},
		{"通知分流但副 SMTP 不完整", change(backupSMTPModeNotificationsFirst, func(m *MailSettings) { m.BackupSMTPHost = "" }), "ops@example.com"},
		{"只有副 SMTP 可用", change(backupSMTPModeFallback, func(m *MailSettings) { m.SMTPHost = "" }), "backup@example.com"},
		{"副 SMTP 发件邮箱留空时用用户名", change(backupSMTPModeNotificationsFirst, func(m *MailSettings) {
			m.BackupFromEmail, m.BackupSMTPUser, m.BackupSMTPPass = "", "user@example.com", "x"
		}), "user@example.com"},
	} {
		if got := notificationSenderEmail(tc.settings); got != tc.want {
			t.Fatalf("%s：发件地址 %q，期望 %q", tc.name, got, tc.want)
		}
		if err := sendNotificationMail(tc.settings, "student@qq.com", "主题", "正文"); err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		var message string
		select {
		case message = <-primary.message:
		case message = <-backup.message:
		}
		if !strings.Contains(message, "<"+tc.want+">\n") {
			t.Fatalf("%s：实际的邮件头\n%s", tc.name, message)
		}
	}
	for name, settings := range map[string]MailSettings{
		"没有配置":        {},
		"副 SMTP 没有启用": change(backupSMTPModeNotificationsFirst, func(m *MailSettings) { m.SMTPHost, m.BackupSMTPEnabled = "", false }),
	} {
		if got := notificationSenderEmail(settings); got != "" || mailSettingsReady(settings) {
			t.Fatalf("%s：不能发信时应为空，得到 %q", name, got)
		}
	}
}

func TestNotificationEmailMails(t *testing.T) {
	subject, body := notificationEmailCodeMail("Bursar", "alice", "012345", "postmaster@example.com")
	if subject != "Bursar 验证码 012345（10 分钟内有效）" {
		t.Fatalf("验证码邮件标题：%q", subject)
	}
	for _, want := range []string{"你好 alice", "\n012345\n", "10 分钟内有效", "垃圾", "不是垃圾邮件", "postmaster@example.com", "白名单", "通讯录", "余额不足", "进程被终止", "约卡请求"} {
		if !strings.Contains(body, want) {
			t.Fatalf("验证码邮件缺少 %q：\n%s", want, body)
		}
	}
	subject, body = notificationEmailTestMail("Bursar", "alice", "postmaster@example.com", time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC))
	if strings.ContainsAny(subject, "\r\n") || !strings.Contains(body, "2026-12-22 09:02:03") || !strings.Contains(body, "postmaster@example.com 加入白名单") {
		t.Fatalf("测试邮件：%q\n%s", subject, body)
	}
}

func TestTakeNotifyTestCooldown(t *testing.T) {
	key := fmt.Sprintf("test:%d", time.Now().UnixNano())
	if wait := takeNotifyTestCooldown(key, time.Minute); wait != 0 {
		t.Fatalf("第一次应可以发送，得到 %s", wait)
	}
	if wait := takeNotifyTestCooldown(key, time.Minute); wait <= 0 || wait > time.Minute {
		t.Fatalf("冷却时间内应返回剩余时间，得到 %s", wait)
	}
	if wait := takeNotifyTestCooldown(key+":other", time.Minute); wait != 0 {
		t.Fatalf("不同的键互不影响，得到 %s", wait)
	}
	if wait := takeNotifyTestCooldown(key, 0); wait != 0 {
		t.Fatalf("超过冷却时间后可以再次发送，得到 %s", wait)
	}
}
