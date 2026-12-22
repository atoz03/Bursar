package main

import (
	"strings"
	"testing"
)

func TestPrefersEnglishNotice(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Alex Morgan", true},
		{"Maria Fernanda Silva Costa", true},
		{"Sam Taylor", true},
		{"张伟", false},
		{"王小明", false},
		{"张伟 Alex", false},
		{"", false},
		{"12345", false},
	} {
		if got := prefersEnglishNotice(tc.name); got != tc.want {
			t.Errorf("prefersEnglishNotice(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLocalizeNotificationToEnglish(t *testing.T) {
	title, body := localizeNotificationToEnglish(
		NotifyEventUserPointsBudgetAlert,
		"月度预算预警：2026-12 已达 80% 预警（3600/4500 分）",
		"当前余额 1200.50 分。",
		map[string]any{
			"month":           "2026-12",
			"points_spent":    3600.0,
			"monthly_grant":   4500.0,
			"alert_ratio":     0.8,
			"current_balance": 1200.5,
		},
	)
	if title != "Monthly Budget Alert: 2026-12 reached 80% (3600/4500 pts)" {
		t.Fatalf("unexpected title: %q", title)
	}
	if !strings.Contains(body, "1200.50 pts") || !strings.Contains(body, "My Points") || containsHan(body) {
		t.Fatalf("unexpected body: %q", body)
	}

	lowTitle, lowBody := localizeNotificationToEnglish(
		NotifyEventUserPointsLowBalance,
		"积分不足预警",
		"中文",
		map[string]any{"balance": 42.5, "threshold": 100.0},
	)
	if !strings.Contains(lowTitle, "42.50") || containsHan(lowTitle) || containsHan(lowBody) {
		t.Fatalf("unexpected low balance localization: %q / %q", lowTitle, lowBody)
	}
}

func TestLocalizeProcessKilledToEnglish(t *testing.T) {
	const pointsHint = "My Points"
	for _, tc := range []struct {
		name       string
		data       map[string]any
		want       string
		wantPoints bool // 是否引导用户去看积分
	}{
		{"欠费清理全部进程", map[string]any{"node_id": "n1", "reason": "余额 -120.00 首次超过每月欠费上限 100.00", "pid_count": 0, "maintenance": false},
			"Your processes were terminated by the platform on n1. Check My Points on the web portal for details and self-request points if needed.", true},
		{"按 PID 终止", map[string]any{"node_id": "n1", "reason": "overdraft", "pid_count": 3},
			"3 process(es) terminated on n1 (overdraft). Check My Points on the web portal if caused by overdraft.", true},
		{"维护操作", map[string]any{"node_id": "n1", "reason": "对齐 UID/GID", "pid_count": 0, "maintenance": true},
			"Your processes were terminated on n1 as part of account maintenance. This is not related to your points balance.", false},
		{"维护操作，英文原因", map[string]any{"node_id": "n1", "reason": "UID/GID alignment", "pid_count": 2.0, "maintenance": true}, // 从数据库读回的数字是 float64
			"2 process(es) terminated on n1 as part of account maintenance (UID/GID alignment). This is not related to your points balance.", false},
	} {
		title, body := localizeNotificationToEnglish(NotifyEventUserProcessKilled, "[进程终止告警]", "节点：n1", tc.data)
		if title != "Process Terminated on n1" || body != tc.want || strings.Contains(body, pointsHint) != tc.wantPoints {
			t.Errorf("%s：%q / %q，期望 %q", tc.name, title, body, tc.want)
		}
	}
	// 没有节点信息时保留原文。
	if title, body := localizeNotificationToEnglish(NotifyEventUserProcessKilled, "标题", "正文", map[string]any{"maintenance": true}); title != "标题" || body != "正文" {
		t.Errorf("数据不足时应保留原文：%q / %q", title, body)
	}
}

func TestNormalizeNotificationText(t *testing.T) {
	title, body := normalizeNotificationText(" a\r\n b\x00\xff "+strings.Repeat("字", 300), " 第一行\n第二行\x00 ")
	if !strings.HasPrefix(title, "a b 字") || strings.ContainsAny(title, "\r\n\x00") || len([]rune(title)) != notificationTitleMaxRunes {
		t.Fatalf("标题：%q", title)
	}
	if body != "第一行\n第二行" {
		t.Fatalf("正文应保留换行：%q", body)
	}
	if title, _ := normalizeNotificationText(" \n ", ""); title != "Bursar 平台通知" {
		t.Fatalf("空标题应有默认值：%q", title)
	}
}
