package main

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestShouldQueueEmailFallback(t *testing.T) {
	on := func(min string) emailFallbackPreference {
		return emailFallbackPreference{Enabled: true, MinPriority: min}
	}
	for _, tc := range []struct {
		name     string
		pref     emailFallbackPreference
		priority string
		realtime int
		want     bool
	}{
		{"默认设置，没有通道，紧急", on(defaultEmailFallbackMinPriority), NotifyPriorityCritical, 0, true},
		{"默认设置，没有通道，高", on(defaultEmailFallbackMinPriority), NotifyPriorityHigh, 0, true},
		{"默认设置，没有通道，普通", on(defaultEmailFallbackMinPriority), NotifyPriorityNormal, 0, false},
		{"默认设置，没有通道，低", on(defaultEmailFallbackMinPriority), NotifyPriorityLow, 0, false},
		{"已有实时通道", on(defaultEmailFallbackMinPriority), NotifyPriorityCritical, 1, false},
		{"只收紧急，高优先级不发", on(NotifyPriorityCritical), NotifyPriorityHigh, 0, false},
		{"只收紧急，紧急照发", on(NotifyPriorityCritical), NotifyPriorityCritical, 0, true},
		{"放宽到普通", on(NotifyPriorityNormal), NotifyPriorityNormal, 0, true},
		{"放宽到普通，低优先级仍不发", on(NotifyPriorityNormal), NotifyPriorityLow, 0, false},
		{"最低优先级设为 off", on(emailFallbackOff), NotifyPriorityCritical, 0, false},
		{"关闭开关", emailFallbackPreference{Enabled: false, MinPriority: NotifyPriorityNormal}, NotifyPriorityCritical, 0, false},
		{"无法识别的设置按关闭处理", on("everything"), NotifyPriorityCritical, 0, false},
	} {
		if got := shouldQueueEmailFallback(tc.pref, tc.priority, tc.realtime); got != tc.want {
			t.Fatalf("%s：%v，期望 %v", tc.name, got, tc.want)
		}
	}
	for v, want := range map[string]bool{"critical": true, "high": true, "normal": true, "off": true, "low": false, "": false, "High": false} {
		if got := isValidEmailFallbackMinPriority(v); got != want {
			t.Fatalf("isValidEmailFallbackMinPriority(%q)=%v", v, got)
		}
	}
}

func TestMailSettingsReady(t *testing.T) {
	ready := MailSettings{SMTPHost: "smtp.example.com", SMTPPort: 465, FromEmail: "ops@example.com"}
	if !mailSettingsReady(ready) {
		t.Fatal("完整的配置应可用")
	}
	for name, broken := range map[string]MailSettings{
		"没有服务器":  {SMTPPort: 465, FromEmail: "ops@example.com"},
		"没有端口":   {SMTPHost: "smtp.example.com", FromEmail: "ops@example.com"},
		"没有发件地址": {SMTPHost: "smtp.example.com", SMTPPort: 465, FromEmail: " "},
	} {
		if mailSettingsReady(broken) {
			t.Fatalf("%s：不应视为可用", name)
		}
		// 主 SMTP 不完整时，只要已启用的副 SMTP 完整就能发信；发件邮箱留空时用副 SMTP 用户名。
		broken.BackupSMTPHost, broken.BackupSMTPPort, broken.BackupSMTPUser = "relay.example.org", 465, "relay@example.org"
		if mailSettingsReady(broken) {
			t.Fatalf("%s：副 SMTP 未启用，不应视为可用", name)
		}
		broken.BackupSMTPEnabled = true
		if !mailSettingsReady(broken) {
			t.Fatalf("%s：已启用的副 SMTP 完整，应可用", name)
		}
		broken.BackupSMTPUser = ""
		if mailSettingsReady(broken) {
			t.Fatalf("%s：副 SMTP 没有发件地址，不应视为可用", name)
		}
	}
	ready.BackupSMTPEnabled = true
	if !mailSettingsReady(ready) {
		t.Fatal("副 SMTP 不完整不影响主 SMTP 可用")
	}
}

func TestSendNotificationMailRouting(t *testing.T) {
	for _, r := range []mailRoute{
		{"通知分流：先走副", sendNotificationMail, backupSMTPModeNotificationsFirst, smtpAccept, smtpAccept, 0, 1, "backup@example.com"},
		{"通知分流：副失败，改用主", sendNotificationMail, backupSMTPModeNotificationsFirst, smtpAccept, smtpReject, 1, 1, "ops@example.com"},
		{"通知分流：两台都失败", sendNotificationMail, backupSMTPModeNotificationsFirst, smtpReject, smtpReject, 1, 1, ""},
		{"故障切换：先走主", sendNotificationMail, backupSMTPModeFallback, smtpAccept, smtpAccept, 1, 0, "ops@example.com"},
		{"故障切换：主失败，改用副", sendNotificationMail, backupSMTPModeFallback, smtpReject, smtpAccept, 1, 1, "backup@example.com"},
	} {
		r.check(t)
	}
}

func TestEmailFallbackMail(t *testing.T) {
	at := time.Date(2026, 12, 20, 4, 5, 0, 0, time.UTC) // 北京时间 12:05
	const footer = "\n\n没有实时通道送达以上内容，因此改用邮件发送。登录平台后可在「消息通知」中绑定通道、开启浏览器通知或关闭邮件兜底。\n\nBursar 团队"

	subject, body := emailFallbackMail("Bursar", "alice", []emailFallbackItem{{Title: "[积分不足预警] 当前余额 50.00", Body: "账号：alice", CreatedAt: at}}, false)
	if subject != "Bursar [积分不足预警] 当前余额 50.00" {
		t.Fatalf("标题 %q", subject)
	}
	if want := "你好 alice，\n\n[积分不足预警] 当前余额 50.00\n时间：2026-12-20 12:05\n\n账号：alice" + footer; body != want {
		t.Fatalf("单条邮件正文：\n%s\n期望\n%s", body, want)
	}

	subject, body = emailFallbackMail("Bursar", "alice", []emailFallbackItem{
		{Title: "进程已终止：node-1", Body: "PID 1", CreatedAt: at},
		{Title: "进程已终止：node-2", CreatedAt: at.Add(time.Minute)},
	}, false)
	if subject != "Bursar 你有 2 条新消息" {
		t.Fatalf("合并邮件标题 %q", subject)
	}
	if want := "你好 alice，\n\n你有 2 条新消息：\n\n1. 进程已终止：node-1\n时间：2026-12-20 12:05\nPID 1\n\n2. 进程已终止：node-2\n时间：2026-12-20 12:06" + footer; body != want {
		t.Fatalf("合并邮件正文：\n%s\n期望\n%s", body, want)
	}

	subject, _ = emailFallbackMail("Bursar", "alice", []emailFallbackItem{{Title: strings.Repeat("长", 240), CreatedAt: at}}, false)
	if n := utf8.RuneCountInString(subject); n > 120 || strings.ContainsAny(subject, "\r\n") {
		t.Fatalf("邮件标题 %d 字：%q", n, subject)
	}

	enSubj, enBody := emailFallbackMail("Bursar", "morgan", []emailFallbackItem{{Title: "Low Points Balance: 50.00 pts", Body: "Request points under My Points.", CreatedAt: at}}, true)
	if enSubj != "Bursar Low Points Balance: 50.00 pts" || !strings.Contains(enBody, "Hello morgan,") || containsHan(enBody) {
		t.Fatalf("英文兜底邮件异常：%q / %q", enSubj, enBody)
	}
}
