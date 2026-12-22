package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
)

// 首次 Setup 保存邮件设置的数据库集成测试：向导只管主 SMTP。需要 GPUOPS_TEST_DATABASE_URL。

// restoreAppSettings 在测试结束时把 app_settings 恢复原状：Setup 保存会改写平台、准则、邮件与容灾设置。
func restoreAppSettings(t *testing.T, store *Store) {
	t.Helper()
	saved := map[string]string{}
	rows, err := store.db.Query(`SELECT key, value FROM app_settings`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			t.Fatal(err)
		}
		saved[key] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := store.db.Exec(`DELETE FROM app_settings`); err != nil {
			t.Error(err)
		}
		for key, value := range saved {
			if _, err := store.db.Exec(`INSERT INTO app_settings(key, value, updated_at) VALUES($1,$2,NOW())`, key, value); err != nil {
				t.Error(err)
			}
		}
	})
}

func TestIntegrationSetupSaveKeepsBackupSMTP(t *testing.T) {
	store := openIntegrationStore(t)
	restoreAppSettings(t, store)
	isolateMailSettings(t, store)
	ctx := context.Background()

	before := MailSettings{
		SMTPHost: "smtp.example.com", SMTPPort: 587, SMTPUser: "ops@example.com", SMTPPass: "primary-test-pass",
		FromEmail: "ops@example.com", FromName: "运维", PointsWarningEmailThreshold: 40,
		BackupSMTPEnabled: true, BackupSMTPMode: backupSMTPModeNotificationsFirst, BackupSMTPHost: "relay.example.org",
		BackupSMTPPort: 465, BackupSMTPUser: "relay@example.org", BackupSMTPPass: "backup-test-pass",
	}
	if err := store.UpsertMailSettings(ctx, before, true, true); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	s := NewServer(Config{
		AdminToken: "it-setup-admin-0123456789", AgentToken: "it-setup-agent-0123456789",
		AuthSecret: "it-setup-session-0123456789", WarningThreshold: 100,
	}, store)
	s.auditSink = (&auditRecorder{}).record
	web := s.RouterWeb()
	auth := map[string]string{"Authorization": "Bearer it-setup-admin-0123456789"}

	// 和向导页面一样：读出当前状态，改掉邮件部分后整份提交。
	save := func(mail map[string]any) MailSettings {
		t.Helper()
		w := doAuditRequest(t, web, http.MethodGet, "/api/admin/setup", "", auth)
		var state map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil || w.Code != http.StatusOK {
			t.Fatalf("读取向导：%d %s", w.Code, w.Body)
		}
		state["mail"] = mail
		body, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if w := doAuditRequest(t, web, http.MethodPost, "/api/admin/setup", string(body), auth); w.Code != http.StatusOK {
			t.Fatalf("保存向导：%d %s", w.Code, w.Body)
		}
		got, err := store.GetMailSettings(ctx, s.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	want := before
	want.SMTPHost, want.SMTPPort, want.SMTPUser, want.FromEmail = "smtp2.example.com", 465, "ops2@example.com", "ops2@example.com"
	got := save(map[string]any{
		"enabled": true, "smtp_host": want.SMTPHost, "smtp_port": want.SMTPPort, "smtp_user": want.SMTPUser,
		"smtp_pass": "", "smtp_password_set": true, "from_email": want.FromEmail, "from_name": want.FromName,
	})
	if got != want {
		t.Fatalf("启用邮件时只应改主 SMTP：\n%+v\n期望\n%+v", got, want)
	}

	got = save(map[string]any{"enabled": false})
	if got.BackupSMTPEnabled || got.BackupSMTPHost != before.BackupSMTPHost || got.BackupSMTPPass != before.BackupSMTPPass ||
		got.PointsWarningEmailThreshold != before.PointsWarningEmailThreshold || got.SMTPUser != "" {
		t.Fatalf("关闭邮件时副 SMTP 应停用但保留配置：%+v", got)
	}
}
