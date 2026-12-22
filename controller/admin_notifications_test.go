package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNotificationPermissionMatrix(t *testing.T) {
	if !hasAnyNotificationAccess("admin", 0) {
		t.Fatalf("admin should always have notification access")
	}
	for _, ev := range allAdminNotificationEvents {
		if ev.Category == "admin" && !canReceiveNotificationEvent("admin", 0, ev.Key) {
			t.Fatalf("admin should receive admin event %s", ev.Key)
		}
	}

	if hasAnyNotificationAccess("user", permReviewRequests) {
		t.Fatalf("regular user should not have admin notification access")
	}
	if !canReceiveNotificationEvent("user", 0, NotifyEventUserPointsLowBalance) {
		t.Fatalf("regular user should receive user.points.low_balance")
	}
	if canReceiveNotificationEvent("user", 0, NotifyEventRegistrationCreated) {
		t.Fatalf("regular user should NOT receive admin event registration.created")
	}
	if hasAnyNotificationAccess("power_user", permViewBoard|permViewNodes) {
		t.Fatalf("read-only power_user should not have admin notification access")
	}
	if !canReceiveNotificationEvent("power_user", 0, NotifyEventUserGPURequestIncoming) {
		t.Fatalf("power_user should receive personal user events")
	}

	// Reviewer power_user
	if !canReceiveNotificationEvent("power_user", permReviewRequests, NotifyEventRegistrationCreated) {
		t.Fatalf("reviewer power_user should receive registration.created")
	}
	if !canReceiveNotificationEvent("power_user", permReviewRequests, NotifyEventProfileChangeCreated) {
		t.Fatalf("reviewer power_user should receive profile_change.created")
	}
	if canReceiveNotificationEvent("power_user", permReviewRequests, NotifyEventPointsRequestCreated) {
		t.Fatalf("reviewer-only power_user should NOT receive points_request.created")
	}
	if canReceiveNotificationEvent("power_user", permReviewRequests, NotifyEventAccountRequestOpen) {
		t.Fatalf("power_user should NOT receive admin-only account_request.open")
	}

	// Points power_user
	if !canReceiveNotificationEvent("power_user", permPointsUsers, NotifyEventPointsRequestCreated) {
		t.Fatalf("points power_user should receive points_request.created")
	}
	if canReceiveNotificationEvent("power_user", permPointsUsers, NotifyEventNodeAlert) {
		t.Fatalf("points-only power_user should NOT receive node.alert")
	}

	// Node manager power_user
	if !canReceiveNotificationEvent("power_user", permManageNodes, NotifyEventNodeAlert) {
		t.Fatalf("node-manager power_user should receive node.alert")
	}
	if !canReceiveNotificationEvent("power_user", permManageNodes, NotifyEventSecurityAlert) {
		t.Fatalf("node-manager power_user should receive security.alert")
	}
}

func TestQuietHoursAndEffectivePriority(t *testing.T) {
	// Midnight wrap: 23:00 - 08:00
	if !isWithinQuietHours(23, 23, 8) || !isWithinQuietHours(2, 23, 8) || !isWithinQuietHours(7, 23, 8) {
		t.Fatalf("expected 23, 2, 7 to be within 23-8 quiet hours")
	}
	if isWithinQuietHours(8, 23, 8) || isWithinQuietHours(14, 23, 8) || isWithinQuietHours(22, 23, 8) {
		t.Fatalf("expected 8, 14, 22 to be outside 23-8 quiet hours")
	}
	// Daytime window: 13:00 - 15:00
	if !isWithinQuietHours(13, 13, 15) || isWithinQuietHours(15, 13, 15) {
		t.Fatalf("daytime quiet hours mismatch")
	}

	ch := AdminNotificationChannel{
		EventPriorities: map[string]string{
			NotifyEventRegistrationCreated: NotifyPriorityHigh,
			NotifyEventUserProcessKilled:   NotifyPriorityCritical,
		},
		QuietHoursEnabled: true,
		QuietStartHour:    23,
		QuietEndHour:      8,
	}
	// 02:00 Beijing time (inside quiet hours)
	night := time.Date(2026, 12, 16, 2, 30, 0, 0, beijingLocation)
	if got := resolveEffectivePriority(ch, NotifyEventRegistrationCreated, night); got != NotifyPriorityLow {
		t.Fatalf("expected high event to downgrade to low during quiet hours, got %s", got)
	}
	if got := resolveEffectivePriority(ch, NotifyEventUserProcessKilled, night); got != NotifyPriorityCritical {
		t.Fatalf("expected critical event to bypass quiet hours, got %s", got)
	}
	// 10:00 Beijing time (outside quiet hours)
	day := time.Date(2026, 12, 16, 10, 0, 0, 0, beijingLocation)
	if got := resolveEffectivePriority(ch, NotifyEventRegistrationCreated, day); got != NotifyPriorityHigh {
		t.Fatalf("expected high event during day, got %s", got)
	}
	if got := resolveEffectivePriority(ch, NotifyEventNodeAlert, day); got != NotifyPriorityLow {
		t.Fatalf("expected default low priority for node.alert, got %s", got)
	}
}

func TestNormalizeSubscribedEventsRejectsUnauthorized(t *testing.T) {
	if _, err := normalizeSubscribedEvents([]string{NotifyEventAccountRequestOpen}, "power_user", permReviewRequests); err == nil {
		t.Fatalf("expected error for unauthorized event")
	}
	got, err := normalizeSubscribedEvents([]string{NotifyEventProfileChangeCreated, NotifyEventRegistrationCreated, NotifyEventRegistrationCreated}, "power_user", permReviewRequests)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(got) != 2 || got[0] != NotifyEventProfileChangeCreated || got[1] != NotifyEventRegistrationCreated {
		t.Fatalf("unexpected normalized events: %v", got)
	}
}

func TestChannelConfigSecretPreservationAndMasking(t *testing.T) {
	tgCfg, err := normalizeAndValidateChannelConfig(notifyChannelTypeTelegram, AdminNotificationChannelConfig{
		BotToken: "123456:ABCDEF_SECRET_9876",
		ChatID:   "-100123456",
	}, nil, false)
	if err != nil {
		t.Fatalf("telegram config failed: %v", err)
	}
	tgUpdated, err := normalizeAndValidateChannelConfig(notifyChannelTypeTelegram, AdminNotificationChannelConfig{
		ChatID: "-100999999",
	}, &tgCfg, false)
	if err != nil {
		t.Fatalf("telegram update failed: %v", err)
	}
	if tgUpdated.BotToken != tgCfg.BotToken {
		t.Fatalf("expected existing bot_token to be preserved")
	}
	view := (AdminNotificationChannel{
		ChannelType: notifyChannelTypeTelegram,
		Config:      tgUpdated,
	}).ToView()
	if !view.Config.HasBotToken || view.Config.BotTokenMask != "****9876" {
		t.Fatalf("unexpected telegram mask view: %+v", view.Config)
	}

	barkCfg, err := normalizeAndValidateChannelConfig(notifyChannelTypeBark, AdminNotificationChannelConfig{
		DeviceKey: "myBarkKeyXYZ1",
	}, nil, false)
	if err != nil {
		t.Fatalf("bark config failed: %v", err)
	}
	if barkCfg.ServerURL != "https://api.day.app" || barkCfg.Group != "Bursar" {
		t.Fatalf("unexpected bark defaults: %+v", barkCfg)
	}
}

func TestValidateExternalEndpointURLSSRFGuard(t *testing.T) {
	t.Setenv("GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL", "true")
	if allowPrivateWebhookURLForRole("user") {
		t.Fatalf("regular user must never be allowed private webhook URLs")
	}
	if !allowPrivateWebhookURLForRole("admin") {
		t.Fatalf("admin should be allowed when env is true")
	}
	for _, bad := range []string{
		"http://127.0.0.1:8080/hook",
		"http://localhost:9000/hook",
		"http://10.0.0.5/hook",
		"http://192.168.1.10/hook",
		"ftp://example.com/hook",
		"http://100.64.0.7/hook",
		"http://198.18.0.1/hook",
		"http://[::ffff:10.0.0.5]/hook",
		"http://[fe80::1%25eth0]/hook",
		"http://LOCALHOST./hook",
		"http://a.localhost/hook",
		"http://store1.example.ts.net/hook",
		"http://Store1.Example.TS.NET./hook",
		"http://nas.local/hook",
		"http://metadata.google.internal/hook",
	} {
		if _, err := validateExternalEndpointURL(bad, "Webhook URL", false, false); err == nil {
			t.Fatalf("expected SSRF/scheme rejection for %s", bad)
		}
	}
	for _, good := range []string{"https://hooks.example.com/notify/", "http://8.8.8.8/hook", "https://notts.net/hook", "https://internal.example.com/hook"} {
		if got, err := validateExternalEndpointURL(good, "Webhook URL", false, false); err != nil || got != strings.TrimRight(good, "/") {
			t.Fatalf("expected %s to pass, got: %q %v", good, got, err)
		}
	}
	// 解析不了的域名同样拒绝；.invalid 永远不会有解析结果（RFC 6761）。
	if _, err := validateExternalEndpointURL("https://hooks.example.invalid/notify", "Webhook URL", true, false); err == nil {
		t.Fatal("expected unresolvable host to be rejected")
	}
}

func TestDispatchTelegramBarkAndWebhookWithPriorities(t *testing.T) {
	t.Setenv("GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL", "true")

	// 1. Telegram mock: low priority sets disable_notification=true
	var tgPath string
	var tgBody map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tgPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&tgBody)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tgSrv.Close()

	status, err := dispatchAdminNotificationChannel(context.Background(), tgSrv.Client(), AdminNotificationChannel{
		ChannelType: notifyChannelTypeTelegram,
		OwnerRole:   "admin",
		Config: AdminNotificationChannelConfig{
			BotToken:        "tok123",
			ChatID:          "999",
			MessageThreadID: 42,
			APIBaseURL:      tgSrv.URL,
		},
	}, NotifyEventNodeAlert, NotifyPriorityLow, "Title", "Body", nil)
	if err != nil || status != 200 {
		t.Fatalf("telegram dispatch failed: status=%d err=%v", status, err)
	}
	if tgPath != "/bottok123/sendMessage" || tgBody["disable_notification"] != true {
		t.Fatalf("unexpected telegram request: path=%s body=%v", tgPath, tgBody)
	}

	// 2. Bark mock: low -> passive, high -> timeSensitive
	var barkBody map[string]any
	barkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&barkBody)
		_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
	}))
	defer barkSrv.Close()

	status, err = dispatchAdminNotificationChannel(context.Background(), barkSrv.Client(), AdminNotificationChannel{
		ChannelType: notifyChannelTypeBark,
		OwnerRole:   "admin",
		Config: AdminNotificationChannelConfig{
			ServerURL: barkSrv.URL,
			DeviceKey: "bark-dev-key",
			Group:     "GPUOPS",
		},
	}, NotifyEventPointsRequestCreated, NotifyPriorityHigh, "Points", "100 pts", nil)
	if err != nil || status != 200 {
		t.Fatalf("bark dispatch failed: status=%d err=%v", status, err)
	}
	if barkBody["level"] != "timeSensitive" {
		t.Fatalf("expected Bark level=timeSensitive for high priority, got %v", barkBody["level"])
	}

	// 3. Webhook mock with HMAC signature & priority header
	var gotSig, gotEvent, gotPriority, gotCustom string
	var gotRaw []byte
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-Bursar-Signature")
		gotEvent = r.Header.Get("X-Bursar-Event")
		gotPriority = r.Header.Get("X-Bursar-Priority")
		gotCustom = r.Header.Get("X-Custom-Test")
		gotRaw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer whSrv.Close()

	payload := []byte(`{"event_type":"node.alert","priority":"low","title":"Disk Full"}`)
	status, err = dispatchAdminNotificationChannel(context.Background(), whSrv.Client(), AdminNotificationChannel{
		ChannelType: notifyChannelTypeWebhook,
		OwnerRole:   "admin",
		Config: AdminNotificationChannelConfig{
			URL:     whSrv.URL,
			Secret:  "super-secret",
			Headers: map[string]string{"X-Custom-Test": "ok"},
		},
	}, NotifyEventNodeAlert, NotifyPriorityLow, "Disk Full", "99%", payload)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("webhook dispatch failed: status=%d err=%v", status, err)
	}
	wantSig := computeWebhookSignature("super-secret", payload)
	if gotSig != wantSig || gotEvent != NotifyEventNodeAlert || gotPriority != NotifyPriorityLow || gotCustom != "ok" || !strings.Contains(string(gotRaw), "Disk Full") {
		t.Fatalf("unexpected webhook delivery: sig=%s prio=%s event=%s custom=%s", gotSig, gotPriority, gotEvent, gotCustom)
	}
}
