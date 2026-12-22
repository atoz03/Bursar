package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
)

// 主、副 SMTP 的数据库集成测试：真实 PostgreSQL、真实 RouterWeb，邮件由本机的假 SMTP 服务器接收。
// 需要 GPUOPS_TEST_DATABASE_URL。

// isolateMailSettings 清空测试库里保存的邮件设置，用例结束时再清一次：测试库由全部用例共用，
// 其他用例以“没有保存过邮件设置”为前提。
func isolateMailSettings(t *testing.T, store *Store) {
	t.Helper()
	reset := func() {
		if _, err := store.db.Exec(`
DELETE FROM app_settings
WHERE key LIKE 'smtp\_%' OR key LIKE 'backup\_smtp\_%'
   OR key IN ('from_email', 'from_name', 'backup_from_email', 'backup_from_name', 'points_warning_email_threshold')`); err != nil {
			t.Error(err)
		}
	}
	reset()
	t.Cleanup(reset)
}

func saveMailSettings(t *testing.T, store *Store, m MailSettings) {
	t.Helper()
	m.SMTPUser, m.BackupSMTPUser, m.PointsWarningEmailThreshold = "ops@example.com", "backup@example.com", 100
	m.SMTPPass, m.BackupSMTPPass = "primary-test-pass", "backup-test-pass"
	if err := store.UpsertMailSettings(context.Background(), m, true, true); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationMailSettingsRoundTrip(t *testing.T) {
	store := openIntegrationStore(t)
	isolateMailSettings(t, store)
	checkMailSettingsRoundTrip(t, store)
}

func TestIntegrationMailTestEndpointChannels(t *testing.T) {
	w := newWSIntegration(t)
	isolateMailSettings(t, w.store)
	alice, _ := w.platformUser("itmta", "")
	primary, backup := newFakeSMTPServer(t, smtpReject, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
	settings := withBackup(primary, backup, backupSMTPModeFallback)

	// 依次发送测试邮件；主 SMTP 始终拒收，副 SMTP 始终接收。
	for _, tc := range []struct {
		name          string
		backupEnabled bool
		channel       string // 空表示请求不带 channel
		wantCode      int
		wantBody      string
		primaryConns  int32 // 累计连接数
		backupConns   int32
	}{
		{"默认测试主 SMTP", true, "", http.StatusBadRequest, "主 SMTP 发送失败: 550", 1, 0},
		{"指定主 SMTP，不切换", true, "primary", http.StatusBadRequest, "主 SMTP 发送失败: 550", 2, 0},
		{"副 SMTP 启用前就能测试", false, "backup", http.StatusOK, `"channel":"backup"`, 2, 1},
		{"自动，副 SMTP 未启用", false, "auto", http.StatusBadRequest, "SMTP 发送失败: 550", 3, 1},
		{"自动，失败切副", true, "auto", http.StatusOK, `"channel":"auto"`, 4, 2},
		{"未知通道", true, "both", http.StatusBadRequest, "channel", 4, 2},
	} {
		settings.BackupSMTPEnabled = tc.backupEnabled
		saveMailSettings(t, w.store, settings)
		body := map[string]any{"username": alice}
		if tc.channel != "" {
			body["channel"] = tc.channel
		}
		code, raw := w.call(http.MethodPost, "/api/admin/mail/test", wsAuth{bearer: wsIntegrationAdminToken}, body)
		if code != tc.wantCode || !strings.Contains(string(raw), tc.wantBody) {
			t.Fatalf("%s：%d %s，期望 %d %s", tc.name, code, raw, tc.wantCode, tc.wantBody)
		}
		if p, b := primary.conns.Load(), backup.conns.Load(); p != tc.primaryConns || b != tc.backupConns {
			t.Fatalf("%s：主 SMTP 累计 %d 次连接，副 SMTP %d 次，期望 %d 与 %d", tc.name, p, b, tc.primaryConns, tc.backupConns)
		}
		if code != http.StatusOK {
			continue
		}
		var got struct {
			Email string `json:"email"`
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.Email != alice+"@example.com" {
			t.Fatalf("%s：%s", tc.name, raw)
		}
		if message := <-backup.message; !strings.Contains(message, "To: "+alice+"@example.com\n") || (tc.channel == "backup" && !strings.Contains(message, "已成功配置 副 SMTP")) {
			t.Fatalf("%s：邮件\n%s", tc.name, message)
		}
	}
}

// TestIntegrationEmailFallbackUsesBackupSMTP：没有注入 notificationMailer 时，兜底邮件按通知分流的规则发送。
func TestIntegrationEmailFallbackUsesBackupSMTP(t *testing.T) {
	n := newNotifyIntegration(t)
	isolateMailSettings(t, n.store)
	n.srv.notificationMailer = nil
	primary, backup := newFakeSMTPServer(t, smtpAccept, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
	alice, _ := n.platformUser("itmfa", "")
	for _, tc := range []struct {
		mode string
		from *fakeSMTPServer
	}{{backupSMTPModeNotificationsFirst, backup}, {backupSMTPModeFallback, primary}} {
		saveMailSettings(t, n.store, withBackup(primary, backup, tc.mode))
		n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "审批结果 " + tc.mode})
		n.settle(alice)
		if len(primary.message)+len(backup.message) != 1 || len(tc.from.message) != 1 {
			t.Fatalf("%s：主 SMTP 收到 %d 封，副 SMTP %d 封", tc.mode, len(primary.message), len(backup.message))
		}
		if got := parseReceivedMail(t, <-tc.from.message); got.subject != "Bursar 审批结果 "+tc.mode {
			t.Fatalf("%s：邮件 %+v", tc.mode, got)
		}
	}
	n.expectDeliveries(alice, "发出后", "email:sent", "email:sent")
}

// TestIntegrationPointsAlertSentPastDeadlineIsRecorded：主 SMTP 耗尽本轮时限后由副 SMTP 送达的预警邮件必须记为已发送，
// 否则锁过期后会重复发信。
func TestIntegrationPointsAlertSentPastDeadlineIsRecorded(t *testing.T) {
	n := newNotifyIntegration(t)
	isolateMailSettings(t, n.store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if conn, err := ln.Accept(); err == nil {
			cancel() // 本轮时限在等待主 SMTP 时用完
			_ = conn.Close()
		}
	}()
	primary := &fakeSMTPServer{settings: MailSettings{SMTPHost: "127.0.0.1", SMTPPort: ln.Addr().(*net.TCPAddr).Port, FromEmail: "ops@example.com"}}
	backup := newFakeSMTPServer(t, smtpAccept, "221 bye")
	saveMailSettings(t, n.store, withBackup(primary, backup, backupSMTPModeFallback))

	alice, _ := n.platformUser("itmpa", "")
	t.Cleanup(func() { _, _ = n.store.db.Exec(`DELETE FROM points_balance_email_alerts WHERE username=$1`, alice) })
	// 触发时间最早，保证先取到这一条。
	n.exec(`
INSERT INTO points_balance_email_alerts(username, threshold, balance, triggered_at, next_attempt_at)
VALUES ($1, 100, 90, NOW() - INTERVAL '10 years', NOW() - INTERVAL '10 years')`, alice)
	_ = n.srv.deliverPendingPointsBalanceEmailAlerts(ctx) // 时限已过，取下一条时返回错误
	if len(backup.message) != 1 || !strings.Contains(<-backup.message, "To: "+alice+"@example.com\n") {
		t.Fatal("预警邮件应由副 SMTP 送达")
	}
	var status string
	if err := n.store.db.QueryRow(`SELECT status FROM points_balance_email_alerts WHERE username=$1`, alice).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "sent" {
		t.Fatalf("邮件已送达，预警状态却是 %q，稍后会重复发送", status)
	}
}
