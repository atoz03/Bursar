package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// 常用通知邮箱的数据库集成测试：真实 PostgreSQL、真实 RouterWeb，邮件由测试接住。需要 GPUOPS_TEST_DATABASE_URL。

const notificationEmailPath = "/api/user/notifications/email"

var testEmailCodePattern = regexp.MustCompile(`\b[0-9]{6}\b`)

type testEmailCodeSent struct {
	OK               bool   `json:"ok"`
	Email            string `json:"email"`
	SenderEmail      string `json:"sender_email"`
	ExpiresInSeconds int    `json:"expires_in_seconds"`
}

type testNotificationPreferences struct {
	OK            bool                        `json:"ok"`
	Preferences   UserNotificationPreferences `json:"preferences"`
	EmailFallback emailFallbackStatus         `json:"email_fallback"`
	SenderEmail   string                      `json:"notification_sender_email"`
}

type testThrottled struct {
	Error             string `json:"error"`
	RetryAfterSeconds int    `json:"retry_after_seconds"`
}

// sendEmailCode 经接口发送验证码，返回邮件里的验证码。
func (n *notifyIntegration) sendEmailCode(auth wsAuth, email string) string {
	n.t.Helper()
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", auth, map[string]any{"email": email}, http.StatusOK, "", nil)
	mails := n.takeMailsTo(email)
	if len(mails) != 1 {
		n.t.Fatalf("应向 %s 发出 1 封验证码邮件，得到 %d 封", email, len(mails))
	}
	return testEmailCodePattern.FindString(mails[0].subject)
}

func (n *notifyIntegration) verifyEmailCode(auth wsAuth, email string, code string, wantCode int, wantReason string) testNotificationPreferences {
	n.t.Helper()
	var out testNotificationPreferences
	n.mustCall(http.MethodPost, notificationEmailPath+"/verify", auth, map[string]any{"email": email, "code": code}, wantCode, wantReason, &out)
	return out
}

func (n *notifyIntegration) bindEmail(auth wsAuth, email string) {
	n.t.Helper()
	n.verifyEmailCode(auth, email, n.sendEmailCode(auth, email), http.StatusOK, "")
}

// ageEmailCodes 把该用户的验证码记录整体提前，代替等待。
func (n *notifyIntegration) ageEmailCodes(username string, by time.Duration) {
	n.t.Helper()
	n.exec(`
UPDATE user_notification_email_verifications
SET created_at = created_at - $2 * INTERVAL '1 second', expires_at = expires_at - $2 * INTERVAL '1 second'
WHERE username = $1`, username, by.Seconds())
}

// callDuringChange 在同一用户的另一个请求（持有锁、改动还没有提交）进行时调用接口，返回改动提交之后的结果。
// 真正并发的请求很少恰好重叠，这里固定成最坏的先后顺序。
func (n *notifyIntegration) callDuringChange(username string, change string, path string, auth wsAuth, body any) (int, string) {
	n.t.Helper()
	tx, err := n.store.db.Begin()
	if err != nil {
		n.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockWorkspaceKeyTx(context.Background(), tx, advisoryLockNotificationEmail, username); err != nil {
		n.t.Fatal(err)
	}
	if _, err := tx.Exec(change, username); err != nil {
		n.t.Fatal(err)
	}
	var code int
	var raw []byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, raw = n.call(http.MethodPost, notificationEmailPath+path, auth, body)
	}()
	select {
	case <-done:
		n.t.Fatalf("%s 没有等待同一用户的另一个请求：%d %s", path, code, raw)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		n.t.Fatal(err)
	}
	<-done
	return code, string(raw)
}

// otherCode 返回与 code 不同的第 i 个验证码。
func otherCode(code string, i int) string {
	var v int
	_, _ = fmt.Sscanf(code, "%d", &v)
	return fmt.Sprintf("%06d", (v+i+1)%1000000)
}

func TestIntegrationMigration0102IsIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0102_user_notification_email.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		if _, err := store.db.Exec(string(raw)); err != nil {
			t.Fatalf("第 %d 次重复执行失败：%v", pass+1, err)
		}
	}
	var columns, indexes int
	if err := store.db.QueryRow(`
SELECT
  (SELECT COUNT(*) FROM information_schema.columns
   WHERE table_name = 'user_notification_preferences' AND column_name IN ('notification_email', 'notification_email_verified_at')),
  (SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'user_notification_email_verifications')`).Scan(&columns, &indexes); err != nil {
		t.Fatal(err)
	}
	if columns != 2 || indexes != 2 {
		t.Fatalf("偏好表新列 %d 个（期望 2），验证码表索引 %d 个（期望 2）", columns, indexes)
	}
}

// 绑定、改投、解绑的完整过程。
func TestIntegrationNotificationEmailBinding(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itqea", "")
	registered := alice + "@example.com"
	const preferences = "/api/user/notifications/preferences"
	level := NotifyPriorityHigh // 邮件兜底实际生效的最低优先级，首次绑定后降为普通

	expect := func(when string, bound string, recipient string) {
		t.Helper()
		var prefs testNotificationPreferences
		n.mustCall(http.MethodGet, preferences, auth, nil, http.StatusOK, "", &prefs)
		var meta testNotificationPreferences
		n.mustCall(http.MethodGet, "/api/user/notifications/meta", auth, nil, http.StatusOK, "", &meta)
		for _, got := range []testNotificationPreferences{prefs, meta} {
			if got.Preferences.NotificationEmail != bound || (got.Preferences.NotificationEmailVerifiedAt != nil) != (bound != "") ||
				got.EmailFallback.Email != recipient || got.EmailFallback.Effective != level || got.SenderEmail != "ops@example.com" {
				t.Fatalf("%s：偏好 %+v，期望最低优先级 %s", when, got, level)
			}
		}
		inbox := n.inbox(auth, "")
		if inbox.NotificationEmail != bound || inbox.HasNotificationEmail != (bound != "") || (inbox.NotificationEmailVerifiedAt != nil) != (bound != "") ||
			inbox.HasRealtimeChannel || inbox.EmailFallback != level || inbox.NotificationSenderEmail != "ops@example.com" {
			t.Fatalf("%s：收件箱 %+v，期望最低优先级 %s", when, inbox, level)
		}
	}
	// 兜底邮件只发到 recipient，另一个地址收不到。
	deliver := func(when string, recipient string, other string) {
		t.Helper()
		n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: when})
		n.settle(alice)
		n.mu.Lock()
		defer n.mu.Unlock()
		counts := map[string]int{}
		for _, m := range n.mails {
			counts[m.to]++
		}
		n.mails = nil
		if counts[recipient] != 1 || counts[other] != 0 {
			t.Fatalf("%s：各地址收到 %v，期望只有 %s 收到 1 封", when, counts, recipient)
		}
	}

	qq, gmail := "student-"+n.suffix+"@qq.com", "student."+n.suffix+"@gmail.com"
	expect("没有绑定", "", registered)
	deliver("没有绑定时发到注册邮箱", registered, qq)

	// 域名大小写与首尾空格不影响；返回的地址是实际绑定的那一个。
	var sent testEmailCodeSent
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", auth, map[string]any{"email": "  " + strings.Replace(qq, "@qq.com", "@QQ.com", 1) + " "}, http.StatusOK, "", &sent)
	if sent != (testEmailCodeSent{OK: true, Email: qq, SenderEmail: "ops@example.com", ExpiresInSeconds: 600}) {
		t.Fatalf("发送验证码：%+v", sent)
	}
	mails := n.takeMailsTo(qq)
	if len(mails) != 1 || !strings.Contains(mails[0].body, "ops@example.com 加入白名单") {
		t.Fatalf("验证码邮件：%+v", mails)
	}
	code := testEmailCodePattern.FindString(mails[0].subject)
	if code == "" || !strings.Contains(mails[0].body, "\n"+code+"\n") {
		t.Fatalf("标题与正文都应有验证码：%+v", mails[0])
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1 AND code_hash LIKE '%' || $2 || '%'`, alice, code); got != 0 {
		t.Fatal("数据库不应保存验证码原文")
	}
	expect("验证之前", "", registered)
	deliver("验证之前仍发到注册邮箱", registered, qq)

	got := n.verifyEmailCode(auth, qq, code, http.StatusOK, "")
	if !got.OK || got.Preferences.NotificationEmail != qq || got.Preferences.NotificationEmailVerifiedAt == nil ||
		time.Since(*got.Preferences.NotificationEmailVerifiedAt).Abs() > time.Minute || got.EmailFallback.Email != qq || got.SenderEmail != "ops@example.com" {
		t.Fatalf("验证结果：%+v", got)
	}
	if p := got.Preferences; p.PointsLowThreshold != defaultUserPointsLowThresh || !p.PointsLowArmed || !p.EmailFallbackEnabled || p.EmailFallbackMinPriority != NotifyPriorityNormal {
		t.Fatalf("首次绑定邮箱应默认开启普通及以上兜底且不改阈值：%+v", p)
	}
	level = NotifyPriorityNormal
	expect("绑定 QQ 邮箱", qq, qq)
	deliver("绑定后发到常用邮箱", qq, registered)

	// 更换：新地址验证之前仍用旧地址。
	n.ageEmailCodes(alice, 2*time.Minute)
	code = n.sendEmailCode(auth, gmail)
	expect("更换到一半", qq, qq)
	n.verifyEmailCode(auth, gmail, code, http.StatusOK, "")
	expect("换成 Gmail", gmail, gmail)
	deliver("更换后", gmail, qq)

	// 偏好接口改不了邮箱，否则可以绕过验证。
	n.mustCall(http.MethodPut, preferences, auth, map[string]any{"notification_email": qq}, http.StatusBadRequest, "", nil)
	n.mustCall(http.MethodPut, preferences, auth, map[string]any{"points_low_threshold": 100, "notification_email": qq, "notification_email_verified_at": time.Now()}, http.StatusOK, "", nil)
	expect("保存其他设置", gmail, gmail)

	// 有地址但没有验证时间，视为没有绑定。
	n.exec(`UPDATE user_notification_preferences SET notification_email_verified_at = NULL WHERE username=$1`, alice)
	if inbox := n.inbox(auth, ""); inbox.HasNotificationEmail {
		t.Fatalf("没有验证的地址不算绑定：%+v", inbox)
	}
	deliver("没有验证的地址不收信", registered, gmail)

	n.exec(`UPDATE user_notification_preferences SET notification_email_verified_at = NOW() WHERE username=$1`, alice)
	expect("恢复绑定", gmail, gmail)
	n.ageEmailCodes(alice, 2*time.Minute)
	unused := n.sendEmailCode(auth, qq)
	var cleared testNotificationPreferences
	n.mustCall(http.MethodDelete, notificationEmailPath, auth, nil, http.StatusOK, "", &cleared)
	if cleared.Preferences.NotificationEmail != "" || cleared.Preferences.NotificationEmailVerifiedAt != nil || cleared.EmailFallback.Email != registered {
		t.Fatalf("解绑：%+v", cleared)
	}
	expect("解绑", "", registered)
	deliver("解绑后发回注册邮箱", registered, gmail)
	n.verifyEmailCode(auth, qq, unused, http.StatusBadRequest, "code_not_found") // 解绑时未用的验证码一并作废
	n.mustCall(http.MethodDelete, notificationEmailPath, auth, nil, http.StatusOK, "", nil)
}

// 首次绑定只把默认的“高及以上”降为“普通及以上”；用户自己关闭邮件兜底或选过其他优先级的，绑定不能替他改回来。
func TestIntegrationNotificationEmailBindingKeepsFallbackChoice(t *testing.T) {
	n := newNotifyIntegration(t)
	const preferences = "/api/user/notifications/preferences"
	for i, tc := range []struct {
		name      string
		saved     map[string]any // 绑定之前保存过的设置
		enabled   bool
		level     string
		effective string
		mails     []string // 绑定后普通、紧急各来一条，邮箱收到的标题
	}{
		{"没有保存过设置", nil, true, "normal", "normal", []string{"普通", "紧急"}},
		{"只改过积分阈值", map[string]any{"points_low_threshold": 50}, true, "normal", "normal", []string{"普通", "紧急"}},
		{"选了普通及以上", map[string]any{"email_fallback_min_priority": "normal"}, true, "normal", "normal", []string{"普通", "紧急"}},
		{"选了仅紧急", map[string]any{"email_fallback_min_priority": "critical"}, true, "critical", "critical", []string{"紧急"}},
		{"最低优先级选了 off", map[string]any{"email_fallback_min_priority": "off"}, true, "off", "off", nil},
		{"关闭了邮件兜底", map[string]any{"email_fallback_enabled": false}, false, "high", "off", nil},
	} {
		username, auth := n.platformUser(fmt.Sprintf("itqk%c", 'a'+i), "")
		email := fmt.Sprintf("keep-%d-%s@qq.com", i, n.suffix)
		if tc.saved != nil {
			n.mustCall(http.MethodPut, preferences, auth, tc.saved, http.StatusOK, "", nil)
		}
		n.bindEmail(auth, email)
		var got testNotificationPreferences
		n.mustCall(http.MethodGet, preferences, auth, nil, http.StatusOK, "", &got)
		if p := got.Preferences; p.NotificationEmail != email || p.EmailFallbackEnabled != tc.enabled || p.EmailFallbackMinPriority != tc.level || got.EmailFallback.Effective != tc.effective {
			t.Fatalf("%s：%+v，期望 enabled=%v level=%s effective=%s", tc.name, got, tc.enabled, tc.level, tc.effective)
		}
		if want, ok := tc.saved["points_low_threshold"]; ok && got.Preferences.PointsLowThreshold != float64(want.(int)) {
			t.Fatalf("%s：绑定不应改动积分阈值：%+v", tc.name, got.Preferences)
		}

		mails := make([]string, 0)
		for _, ev := range []AdminNotificationEvent{{EventType: NotifyEventUserGPUAvailable, Title: "普通"}, {EventType: NotifyEventUserProcessKilled, Title: "紧急"}} {
			ev.TargetUsername = username
			n.enqueue(ev)
			n.settle(username)
			for _, m := range n.takeMailsTo(email) {
				mails = append(mails, strings.TrimPrefix(m.subject, "Bursar "))
			}
		}
		if !slices.Equal(mails, tc.mails) {
			t.Fatalf("%s：邮箱收到 %q，期望 %q", tc.name, mails, tc.mails)
		}
	}

	// 绑定之后改回“高及以上”，再更换邮箱：不是首次绑定，不再降低。
	username, auth := n.platformUser("itqkz", "")
	n.bindEmail(auth, "first-"+n.suffix+"@qq.com")
	n.mustCall(http.MethodPut, preferences, auth, map[string]any{"email_fallback_min_priority": "high"}, http.StatusOK, "", nil)
	n.ageEmailCodes(username, 2*time.Minute)
	n.bindEmail(auth, "second-"+n.suffix+"@qq.com")
	if got := n.inbox(auth, ""); got.EmailFallback != NotifyPriorityHigh || got.NotificationEmail != "second-"+n.suffix+"@qq.com" {
		t.Fatalf("更换邮箱不应改动最低优先级：%+v", got)
	}
}

func TestIntegrationNotificationEmailAddressValidation(t *testing.T) {
	n := newNotifyIntegration(t)
	for i, address := range []string{"student@qq.com", "student@163.com", "student@gmail.com", "student@outlook.com", "student@icloud.com", "student@stu.example.edu.cn"} {
		_, auth := n.platformUser(fmt.Sprintf("itqv%c", 'a'+i), "")
		n.bindEmail(auth, address)
		if got := n.inbox(auth, ""); got.NotificationEmail != address {
			t.Fatalf("%s 应可以绑定：%+v", address, got)
		}
	}

	mallory, auth := n.platformUser("itqvz", "")
	for _, address := range []any{
		"", "student", "root@localhost", "a@qq.com\r\nBcc: victim@example.com", "a@qq.com\nSubject: x", "a@qq.com\x00",
		"Student <a@qq.com>", "a@qq.com,b@qq.com", strings.Repeat("a", 250) + "@qq.com", 123, nil,
	} {
		for _, action := range []string{"/send-code", "/verify"} {
			n.mustCall(http.MethodPost, notificationEmailPath+action, auth, map[string]any{"email": address, "code": "123456"}, http.StatusBadRequest, "", nil)
		}
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1`, mallory); got != 0 {
		t.Fatalf("不合法的地址不应登记验证码，得到 %d 行", got)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.mails) != 0 {
		t.Fatalf("不合法的地址不应发信：%+v", n.mails)
	}
}

func TestIntegrationNotificationEmailSendLimits(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itqla", "")
	_, bobAuth := n.platformUser("itqlb", "")
	send := func(email string) testThrottled {
		t.Helper()
		var out testThrottled
		n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", auth, map[string]any{"email": email}, http.StatusTooManyRequests, "rate_limited", &out)
		return out
	}

	// 60 秒冷却按用户计算，换一个地址也不能绕过；别的用户不受影响。
	n.sendEmailCode(auth, "limit1@qq.com")
	for _, email := range []string{"limit1@qq.com", "limit2@gmail.com"} {
		if got := send(email); got.RetryAfterSeconds < 55 || got.RetryAfterSeconds > 60 || !strings.Contains(got.Error, "秒后再试") {
			t.Fatalf("冷却时间内：%+v", got)
		}
	}
	n.sendEmailCode(bobAuth, "limit1@qq.com")

	// 每小时最多 5 次；被拒绝的请求不计数。
	for range notificationEmailCodesPerHour - 1 {
		n.ageEmailCodes(alice, 61*time.Second)
		n.sendEmailCode(auth, "limit1@qq.com")
	}
	n.ageEmailCodes(alice, 61*time.Second)
	if got := send("limit1@qq.com"); got.RetryAfterSeconds < 3600-5*61-10 || got.RetryAfterSeconds > 3600-5*61 || !strings.Contains(got.Error, "55 分钟后再试") {
		t.Fatalf("超过每小时上限：%+v", got)
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1`, alice); got != notificationEmailCodesPerHour {
		t.Fatalf("应登记 %d 个验证码，得到 %d", notificationEmailCodesPerHour, got)
	}
	n.ageEmailCodes(alice, time.Hour-5*61*time.Second)
	n.sendEmailCode(auth, "limit1@qq.com") // 最早的一次已超过一小时

	// 同时发出的两个请求只有一个成功。
	carol, carolAuth := n.platformUser("itqlc", "")
	code, raw := n.callDuringChange(carol, `
INSERT INTO user_notification_email_verifications(username, email, code_hash, expires_at)
VALUES ($1, 'limit3@qq.com', 'x', NOW() + INTERVAL '10 minutes')`, "/send-code", carolAuth, map[string]any{"email": "limit3@qq.com"})
	if code != http.StatusTooManyRequests || !strings.Contains(raw, "rate_limited") || len(n.takeMailsTo("limit3@qq.com")) != 0 {
		t.Fatalf("同时发出的第二个请求应被拒绝：%d %s", code, raw)
	}
}

func TestIntegrationNotificationEmailCodeChecks(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itqca", "")
	bob, bobAuth := n.platformUser("itqcb", "")
	qq, gmail := "check-"+n.suffix+"@qq.com", "check-"+n.suffix+"@gmail.com"
	bound := func(username string) string {
		t.Helper()
		email, err := n.store.GetVerifiedNotificationEmail(context.Background(), username)
		if err != nil {
			t.Fatal(err)
		}
		return email
	}

	// 没有发送过，或格式不对。
	n.verifyEmailCode(auth, qq, "123456", http.StatusBadRequest, "code_not_found")
	code := n.sendEmailCode(auth, qq)
	for _, bad := range []string{"", "12345", "1234567", "12345a", "１２３４５６"} {
		n.verifyEmailCode(auth, qq, bad, http.StatusBadRequest, "invalid_code")
	}
	// 验证码只对请求它的用户和地址有效。
	n.verifyEmailCode(auth, gmail, code, http.StatusBadRequest, "code_not_found")
	n.verifyEmailCode(bobAuth, qq, code, http.StatusBadRequest, "code_not_found")
	if attempts := n.count(`SELECT attempts FROM user_notification_email_verifications WHERE username=$1`, alice); attempts != 0 {
		t.Fatalf("以上都不应计入输错次数，得到 %d", attempts)
	}

	// 输错 5 次后作废，之后填对也不行。
	for i := range notificationEmailMaxAttempts - 1 {
		var got testThrottled
		n.mustCall(http.MethodPost, notificationEmailPath+"/verify", auth, map[string]any{"email": qq, "code": otherCode(code, i)}, http.StatusBadRequest, "code_mismatch", &got)
		if want := fmt.Sprintf("还可以再试 %d 次", notificationEmailMaxAttempts-1-i); !strings.Contains(got.Error, want) {
			t.Fatalf("第 %d 次输错：%q，期望包含 %q", i+1, got.Error, want)
		}
	}
	n.verifyEmailCode(auth, qq, otherCode(code, 9), http.StatusBadRequest, "code_locked")
	n.verifyEmailCode(auth, qq, code, http.StatusBadRequest, "code_locked")

	// 重新获取后可以绑定；更早的验证码不能再用，用过的也不能再用。
	n.ageEmailCodes(alice, 61*time.Second)
	second := n.sendEmailCode(auth, qq)
	n.ageEmailCodes(alice, 61*time.Second)
	third := n.sendEmailCode(auth, qq)
	if second != third {
		n.verifyEmailCode(auth, qq, second, http.StatusBadRequest, "code_mismatch")
	}
	if bound(alice) != "" {
		t.Fatal("验证通过之前不应绑定")
	}
	n.verifyEmailCode(auth, qq, " "+third+" ", http.StatusOK, "")
	n.verifyEmailCode(auth, qq, third, http.StatusBadRequest, "code_not_found")
	if bound(alice) != qq {
		t.Fatalf("应已绑定 %s，得到 %q", qq, bound(alice))
	}

	// 10 分钟过期；过期后输错不再计次。
	code = n.sendEmailCode(bobAuth, gmail)
	n.ageEmailCodes(bob, notificationEmailCodeTTL-5*time.Second)
	n.verifyEmailCode(bobAuth, gmail, otherCode(code, 0), http.StatusBadRequest, "code_mismatch")
	n.ageEmailCodes(bob, 6*time.Second)
	n.verifyEmailCode(bobAuth, gmail, code, http.StatusBadRequest, "code_expired")
	if bound(bob) != "" {
		t.Fatal("过期的验证码不能绑定")
	}

	// 同时猜测也不能超过次数上限：另一个请求刚用完最后一次机会，填对也不行。
	carol, carolAuth := n.platformUser("itqcc", "")
	code = n.sendEmailCode(carolAuth, qq)
	n.exec(`UPDATE user_notification_email_verifications SET attempts = $2 WHERE username = $1`, carol, notificationEmailMaxAttempts-1)
	status, raw := n.callDuringChange(carol, `UPDATE user_notification_email_verifications SET attempts = attempts + 1 WHERE username = $1`,
		"/verify", carolAuth, map[string]any{"email": qq, "code": code})
	if status != http.StatusBadRequest || !strings.Contains(raw, "code_locked") || bound(carol) != "" {
		t.Fatalf("次数已用完时不应绑定：%d %s", status, raw)
	}
}

// 发送失败时返回笼统的原因，不外露 SMTP 细节；之前收到的验证码仍然可用。
func TestIntegrationNotificationEmailSendFailure(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itqfa", "")
	email := "failure-" + n.suffix + "@qq.com"
	delivered := n.sendEmailCode(auth, email)
	n.ageEmailCodes(alice, 61*time.Second)

	n.setMailError(errors.New("550 mailbox unavailable at smtp.internal"))
	var code int
	var raw []byte
	logs := captureLog(func() {
		code, raw = n.call(http.MethodPost, notificationEmailPath+"/send-code", auth, map[string]any{"email": email})
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "send_failed") || !strings.Contains(string(raw), `"retry_after_seconds":60`) ||
		strings.Contains(string(raw), "smtp.internal") {
		t.Fatalf("发送失败：%d %s", code, raw)
	}
	if !strings.Contains(logs, "550 mailbox unavailable") || !strings.Contains(logs, alice) || strings.Contains(logs, "验证码 ") {
		t.Fatalf("日志应有失败原因、没有验证码：%s", logs)
	}
	n.setMailError(nil)
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", auth, map[string]any{"email": email}, http.StatusTooManyRequests, "rate_limited", nil)
	n.verifyEmailCode(auth, email, delivered, http.StatusOK, "")

	// 平台没有配置 SMTP：不登记验证码。
	bob, bobAuth := n.platformUser("itqfb", "")
	n.exec(`
INSERT INTO user_notification_preferences(username, notification_email, notification_email_verified_at)
VALUES ($1, 'bob@qq.com', NOW())`, bob)
	n.srv.cfg.FromEmail = ""
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", bobAuth, map[string]any{"email": email}, http.StatusServiceUnavailable, "smtp_not_configured", nil)
	n.mustCall(http.MethodPost, notificationEmailPath+"/test", bobAuth, nil, http.StatusServiceUnavailable, "smtp_not_configured", nil)
	if got := n.inbox(bobAuth, ""); got.NotificationSenderEmail != "" || got.EmailFallback != "off" || !got.HasNotificationEmail {
		t.Fatalf("没有配置 SMTP 时：%+v", got)
	}
	if got := n.count(`SELECT COUNT(*) FROM user_notification_email_verifications WHERE username=$1`, bob); got != 0 {
		t.Fatalf("没有配置 SMTP 时不应登记验证码，得到 %d 行", got)
	}
}

func TestIntegrationNotificationEmailTestMail(t *testing.T) {
	n := newNotifyIntegration(t)
	alice, auth := n.platformUser("itqta", "")
	email := "test-" + n.suffix + "@gmail.com"
	const path = notificationEmailPath + "/test"

	n.mustCall(http.MethodPost, path, auth, nil, http.StatusBadRequest, "email_not_bound", nil) // 不占用冷却时间
	n.bindEmail(auth, email)
	var sent testEmailCodeSent
	n.mustCall(http.MethodPost, path, auth, nil, http.StatusOK, "", &sent)
	if sent != (testEmailCodeSent{OK: true, Email: email, SenderEmail: "ops@example.com"}) {
		t.Fatalf("测试邮件：%+v", sent)
	}
	if mails := n.takeMailsTo(email); len(mails) != 1 || !strings.Contains(mails[0].subject, "测试") || !strings.Contains(mails[0].body, alice) {
		t.Fatalf("测试邮件：%+v", mails)
	}
	var throttled testThrottled
	n.mustCall(http.MethodPost, path, auth, nil, http.StatusTooManyRequests, "rate_limited", &throttled)
	if throttled.RetryAfterSeconds < 25 || throttled.RetryAfterSeconds > 30 {
		t.Fatalf("应有 30 秒冷却：%+v", throttled)
	}

	bobAuth := func() wsAuth {
		_, bobAuth := n.platformUser("itqtb", "")
		n.bindEmail(bobAuth, email)
		return bobAuth
	}()
	n.setMailError(errors.New("smtp unavailable"))
	n.mustCall(http.MethodPost, path, bobAuth, nil, http.StatusBadRequest, "send_failed", nil) // alice 的冷却不影响 bob
}

func TestIntegrationNotificationEmailAccess(t *testing.T) {
	n := newNotifyIntegration(t)
	_, auth := n.platformUser("itqaa", "")
	admin := "itqaz" + n.suffix
	n.exec(`INSERT INTO admin_accounts(username, password_hash) VALUES ($1, 'x')`, admin)
	t.Cleanup(func() { _, _ = n.store.db.Exec(`DELETE FROM admin_accounts WHERE username=$1`, admin) })
	body := map[string]any{"email": "a@qq.com", "code": "123456"}
	for _, route := range [][2]string{
		{http.MethodPost, "/send-code"}, {http.MethodPost, "/verify"}, {http.MethodPost, "/test"}, {http.MethodDelete, ""},
	} {
		method, path := route[0], notificationEmailPath+route[1]
		n.mustCall(method, path, wsAuth{}, body, http.StatusUnauthorized, "", nil)
		n.mustCall(method, path, wsAuth{cookie: auth.cookie}, body, http.StatusForbidden, "", nil) // 缺 CSRF
		n.mustCall(method, path, n.sessionFor(admin, "admin"), body, http.StatusForbidden, "", nil)
	}
	if got := n.takeMailsTo("a@qq.com"); len(got) != 0 {
		t.Fatalf("无权访问时不应发信：%+v", got)
	}
}

// 高级用户没有注册邮箱，绑定后才能收到邮件；账号删除后绑定随之清除，同名新账号不会继承。
func TestIntegrationNotificationEmailPowerUser(t *testing.T) {
	n := newNotifyIntegration(t)
	ctx := context.Background()
	power, auth := n.powerUser("itqpa", false, false)
	email := "power-" + n.suffix + "@163.com"
	if got := n.inbox(auth, ""); got.EmailFallback != "off" {
		t.Fatalf("没有任何邮箱时兜底不可用：%+v", got)
	}
	n.bindEmail(auth, email)
	if got := n.inbox(auth, ""); got.EmailFallback != NotifyPriorityNormal || got.NotificationEmail != email {
		t.Fatalf("绑定后：%+v", got)
	}
	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: power, Title: "高级用户的消息"})
	n.settle(power)
	if mails := n.takeMailsTo(email); len(mails) != 1 {
		t.Fatalf("应发到绑定的邮箱：%+v", mails)
	}

	if err := n.store.DeletePowerUser(ctx, power); err != nil {
		t.Fatal(err)
	}
	if got, err := n.store.GetVerifiedNotificationEmail(ctx, power); err != nil || got != "" {
		t.Fatalf("删除高级用户后仍绑定着 %q err=%v", got, err)
	}

	// 由平台用户提升的高级用户还有平台账号，撤销高级身份不影响绑定。
	alice, aliceAuth := n.platformUser("itqpb", "")
	n.bindEmail(aliceAuth, email)
	n.exec(`INSERT INTO power_users(username, password_hash) VALUES ($1, 'x')`, alice)
	if err := n.store.DeletePowerUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if got, err := n.store.GetVerifiedNotificationEmail(ctx, alice); err != nil || got != email {
		t.Fatalf("平台账号仍在，绑定应保留，得到 %q err=%v", got, err)
	}
}

// 没有注入 notificationMailer 时走真实的发送路径：通知分流模式下，发往常用邮箱的邮件都由副 SMTP 发出，
// 发件地址与请用户加入白名单的一致；发到注册邮箱的积分预警仍先走主 SMTP。
func TestIntegrationNotificationEmailUsesBackupSMTP(t *testing.T) {
	n := newNotifyIntegration(t)
	isolateMailSettings(t, n.store)
	n.srv.notificationMailer = nil
	primary, backup := newFakeSMTPServer(t, smtpAccept, "221 bye"), newFakeSMTPServer(t, smtpAccept, "221 bye")
	alice, aliceAuth := n.platformUser("itqsa", "")
	bob, _ := n.platformUser("itqsb", "")
	email := "smtp-" + n.suffix + "@qq.com"
	t.Cleanup(func() {
		_, _ = n.store.db.Exec(`DELETE FROM points_balance_email_alerts WHERE username IN ($1, $2)`, alice, bob)
	})
	receive := func(when string, from *fakeSMTPServer, sender string, to string) receivedMail {
		t.Helper()
		if len(primary.message)+len(backup.message) != 1 || len(from.message) != 1 {
			t.Fatalf("%s：主 SMTP 收到 %d 封，副 SMTP %d 封", when, len(primary.message), len(backup.message))
		}
		got := parseReceivedMail(t, <-from.message)
		if got.fromEmail != sender || got.header.Get("To") != to {
			t.Fatalf("%s：邮件 %+v", when, got)
		}
		return got
	}

	saveMailSettings(t, n.store, withBackup(primary, backup, backupSMTPModeNotificationsFirst))
	var sent testEmailCodeSent
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", aliceAuth, map[string]any{"email": email}, http.StatusOK, "", &sent)
	message := receive("验证码", backup, "backup@example.com", email)
	if sent.SenderEmail != "backup@example.com" || !strings.Contains(message.body, "backup@example.com 加入白名单") {
		t.Fatalf("应提示把副 SMTP 的发件地址加入白名单：%+v\n%+v", sent, message)
	}
	if got := n.verifyEmailCode(aliceAuth, email, testEmailCodePattern.FindString(message.subject), http.StatusOK, ""); got.SenderEmail != "backup@example.com" {
		t.Fatalf("验证结果：%+v", got)
	}
	if got := n.inbox(aliceAuth, ""); got.NotificationSenderEmail != "backup@example.com" {
		t.Fatalf("收件箱：%+v", got)
	}

	n.mustCall(http.MethodPost, notificationEmailPath+"/test", aliceAuth, nil, http.StatusOK, "", nil)
	receive("测试邮件", backup, "backup@example.com", email)

	n.enqueue(AdminNotificationEvent{EventType: NotifyEventUserPointsRequestReviewed, TargetUsername: alice, Title: "审批结果"})
	n.settle(alice)
	receive("兜底邮件", backup, "backup@example.com", email)

	// 积分余额预警：绑定了常用邮箱的发到那里，没有绑定的照旧。
	for _, tc := range []struct {
		username string
		from     *fakeSMTPServer
		sender   string
		to       string
	}{{alice, backup, "backup@example.com", email}, {bob, primary, "ops@example.com", bob + "@example.com"}} {
		// 触发时间最早，保证立即到期且先取到这一条。
		n.exec(`
INSERT INTO points_balance_email_alerts(username, threshold, balance, triggered_at, next_attempt_at)
VALUES ($1, 100, 90, NOW() - INTERVAL '10 years', NOW() - INTERVAL '10 years')`, tc.username)
		if err := n.srv.deliverPendingPointsBalanceEmailAlerts(context.Background()); err != nil {
			t.Fatal(err)
		}
		receive("积分余额预警 "+tc.username, tc.from, tc.sender, tc.to)
		if n.count(`SELECT COUNT(*) FROM points_balance_email_alerts WHERE username=$1 AND status='sent'`, tc.username) != 1 {
			t.Fatalf("%s 的预警没有记为已发送", tc.username)
		}
	}

	// 仅故障切换模式：通知邮件先走主 SMTP，提示的地址随之改变。
	saveMailSettings(t, n.store, withBackup(primary, backup, backupSMTPModeFallback))
	n.ageEmailCodes(alice, 61*time.Second)
	n.mustCall(http.MethodPost, notificationEmailPath+"/send-code", aliceAuth, map[string]any{"email": email}, http.StatusOK, "", &sent)
	receive("仅故障切换", primary, "ops@example.com", email)
	if sent.SenderEmail != "ops@example.com" {
		t.Fatalf("仅故障切换模式的发件地址：%+v", sent)
	}
}

func TestIntegrationSSHNoticesNotificationEmail(t *testing.T) {
	n := newNotifyIntegration(t)
	node := "it-ssn6-" + n.suffix
	alice, auth := n.platformUser("itsnj", "")
	_, bobAuth := n.platformUser("itsnk", "")
	n.mapNode(node, "alice_l", alice)
	n.addMessage(alice, NotifyPriorityHigh, "未读", time.Minute, false)

	// 每一步都与网页收件箱给出的判断一致；绑定邮箱不算实时通道。
	expect := func(when string, want bool) {
		t.Helper()
		got, _, _ := n.sshNotices(node, "")
		if len(got.Users) != 1 || got.Users[0].HasNotificationEmail != want || got.Users[0].HasRealtimeChannel {
			t.Fatalf("%s：%+v，期望 has_notification_email=%v", when, got.Users, want)
		}
		if web := n.inbox(auth, ""); web.HasNotificationEmail != want || web.HasRealtimeChannel {
			t.Fatalf("%s：网页收件箱 %+v，期望 %v", when, web, want)
		}
	}
	expect("没有绑定", false)
	n.bindEmail(bobAuth, "ssh-bob-"+n.suffix+"@qq.com")
	expect("只有别人绑定了", false)
	email := "ssh-" + n.suffix + "@qq.com"
	code := n.sendEmailCode(auth, email)
	expect("还没有验证", false)
	_, _, before := n.sshNotices(node, "")
	n.verifyEmailCode(auth, email, code, http.StatusOK, "")
	expect("已绑定", true)
	if _, status, after := n.sshNotices(node, before); status != http.StatusOK || after == before {
		t.Fatalf("绑定后 ETag 应变化，Agent 才会更新横幅：状态码 %d", status)
	}
	n.mustCall(http.MethodDelete, notificationEmailPath, auth, nil, http.StatusOK, "", nil)
	expect("已解绑", false)
}
