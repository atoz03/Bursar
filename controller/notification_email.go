package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
)

// 常用通知邮箱（迁移 0102）：用户自己绑定的收信地址，不限校内邮箱，填对验证码后生效。
//   - POST   /api/user/notifications/email/send-code
//   - POST   /api/user/notifications/email/verify
//   - POST   /api/user/notifications/email/test
//   - DELETE /api/user/notifications/email
//
// 邮件兜底与积分余额预警优先发到这里，没有绑定时仍发到注册邮箱。注册邮箱另外用于找回密码与开户，两者互不影响。
// 发往常用通知邮箱的邮件都经 sendNotificationMail 发出，发件地址与绑定时请用户加入白名单的那一个一致。

const (
	notificationEmailMaxLen      = 254
	notificationEmailLocalMaxLen = 64

	notificationEmailCodeTTL      = 10 * time.Minute
	notificationEmailCodeCooldown = 60 * time.Second // 同一用户两次发送验证码的最短间隔
	notificationEmailCodesPerHour = 5
	notificationEmailMaxAttempts  = 5 // 每个验证码最多输错的次数
	notificationEmailTestCooldown = 30 * time.Second

	// 验证码记录只用于核对与限制发送频率，过后没有用处；其中有用户填写过的邮箱，不长期保留。
	notificationEmailCodeRetention = 24 * time.Hour

	advisoryLockNotificationEmail = 102001
)

var (
	errNotificationEmailInvalid     = workspaceBadRequest("invalid_email", "邮箱格式不正确，请检查后重新填写")
	errNotificationEmailCodeFormat  = workspaceBadRequest("invalid_code", "请输入邮件中的 6 位数字验证码")
	errNotificationEmailCodeMissing = workspaceBadRequest("code_not_found", "该邮箱没有可用的验证码，请先获取验证码")
	errNotificationEmailCodeExpired = workspaceBadRequest("code_expired", "验证码已过期，请重新获取")
	errNotificationEmailCodeLocked  = workspaceBadRequest("code_locked", fmt.Sprintf("验证码已输错 %d 次，请重新获取", notificationEmailMaxAttempts))
	errNotificationEmailUnbound     = workspaceBadRequest("email_not_bound", "还没有绑定常用通知邮箱")
	errNotificationEmailNoSMTP      = newWorkspaceError(http.StatusServiceUnavailable, "smtp_not_configured", "平台尚未配置发信邮箱，请联系管理员")
)

// ---------- 纯函数 ----------

// notificationEmailDomainPattern 要求至少两段、末段以字母开头：排除主机名、IP 与 user@[127.0.0.1] 这类写法。
var notificationEmailDomainPattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

var notificationEmailCodePattern = regexp.MustCompile(`^[0-9]{6}$`)

// normalizeNotificationEmail 检查并规范化用户填写的邮箱，不限制是哪家的邮箱。
// 控制字符在去除首尾空白之前检查，换行可以伪造邮件头。域名转为小写；@ 之前的部分由对方邮箱服务解释，保持原样。
func normalizeNotificationEmail(raw string) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || r > unicode.MaxASCII }) {
		return "", errNotificationEmailInvalid
	}
	email := strings.TrimSpace(raw)
	if len(email) > notificationEmailMaxLen {
		return "", workspaceBadRequest("invalid_email", fmt.Sprintf("邮箱不能超过 %d 个字符", notificationEmailMaxLen))
	}
	// 解析结果与输入不同，说明带有显示名称、尖括号、引号或注释。
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return "", errNotificationEmailInvalid
	}
	local, domain, _ := strings.Cut(email, "@")
	domain = strings.ToLower(domain)
	if len(local) > notificationEmailLocalMaxLen || !notificationEmailDomainPattern.MatchString(domain) {
		return "", errNotificationEmailInvalid
	}
	return local + "@" + domain, nil
}

// newNotificationEmailCode 返回 6 位随机数字验证码。
func newNotificationEmailCode() (string, error) {
	n, err := randomInt(0, 999999)
	return fmt.Sprintf("%06d", n), err
}

// notificationEmailCodeHash 把用户名与邮箱一起计入，保存的哈希不能用来验证别的用户或邮箱。
func notificationEmailCodeHash(username string, email string, code string) string {
	sum := sha256.Sum256([]byte(username + "\n" + email + "\n" + code))
	return hex.EncodeToString(sum[:])
}

// notificationEmailSendWait 返回还要等多久才能再次发送验证码。recent 是最近一小时内的发送时间，最新的在前。
func notificationEmailSendWait(recent []time.Time, now time.Time) time.Duration {
	var wait time.Duration
	require := func(sentAt time.Time, interval time.Duration) {
		if remain := sentAt.Add(interval).Sub(now); remain > wait {
			wait = remain
		}
	}
	if len(recent) > 0 {
		require(recent[0], notificationEmailCodeCooldown)
	}
	if len(recent) >= notificationEmailCodesPerHour {
		require(recent[notificationEmailCodesPerHour-1], time.Hour)
	}
	return wait
}

// notificationSenderEmail 返回通知邮件的发件地址，选择顺序与 sendNotificationMail 相同；不能发信时为空。
// 首选的服务器发送失败而改用另一台时，实际发件地址会是另一台的。
func notificationSenderEmail(m MailSettings) string {
	primary, backup := primarySMTPEndpoint(m), backupSMTPEndpoint(m)
	backupReady := m.BackupSMTPEnabled && backup.ready()
	switch {
	case backupReady && (m.BackupSMTPMode == backupSMTPModeNotificationsFirst || !primary.ready()):
		return backup.FromEmail
	case primary.ready():
		return primary.FromEmail
	default:
		return ""
	}
}

func notificationSenderTip(sender string) string {
	return fmt.Sprintf("如果这封邮件出现在垃圾箱，请标记为「不是垃圾邮件」，并把发件地址 %s 加入白名单或通讯录，避免错过余额不足、进程被终止、约卡请求等紧急提醒。", sender)
}

func notificationEmailCodeMail(platform string, username string, code string, sender string) (subject string, body string) {
	minutes := int(notificationEmailCodeTTL / time.Minute)
	return fmt.Sprintf("%s 验证码 %s（%d 分钟内有效）", platform, code, minutes),
		fmt.Sprintf(
			"你好 %s，\n\n你正在绑定常用通知邮箱，验证码：\n\n%s\n\n验证码 %d 分钟内有效，请勿告诉他人。若非本人操作，请忽略此邮件。\n\n%s\n\n%s 团队",
			username, code, minutes, notificationSenderTip(sender), platform,
		)
}

func notificationEmailTestMail(platform string, username string, sender string, now time.Time) (subject string, body string) {
	return platform + " 通知邮箱测试",
		fmt.Sprintf(
			"你好 %s，\n\n这是一封测试邮件，平台的通知邮件会发到这个邮箱。\n发送时间：%s\n\n%s\n\n%s 团队",
			username, inBeijing(now).Format("2006-01-02 15:04:05"), notificationSenderTip(sender), platform,
		)
}

// ---------- 存储 ----------

// notificationEmailBoundSQL 返回判断账号有没有绑定常用通知邮箱的 SQL 表达式。username 是占位符或带表名的列。
func notificationEmailBoundSQL(username string) string {
	return `EXISTS(
    SELECT 1 FROM user_notification_preferences
    WHERE user_notification_preferences.username = ` + username + `
      AND notification_email <> '' AND notification_email_verified_at IS NOT NULL
  )`
}

// GetVerifiedNotificationEmail 返回用户已验证的常用通知邮箱，没有绑定时为空。
func (s *Store) GetVerifiedNotificationEmail(ctx context.Context, username string) (string, error) {
	var email string
	err := s.db.QueryRowContext(ctx, `
SELECT notification_email
FROM user_notification_preferences
WHERE username = $1 AND notification_email_verified_at IS NOT NULL`, strings.TrimSpace(username)).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// notificationRecipient 返回用户的通知邮件发往哪里：常用通知邮箱优先，其次是注册邮箱，都没有时为空。
func (s *Store) notificationRecipient(ctx context.Context, username string) (string, error) {
	email, err := s.GetVerifiedNotificationEmail(ctx, username)
	if err != nil || email != "" {
		return email, err
	}
	email, err = s.GetUserEmailByUsername(ctx, username)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// CreateNotificationEmailVerification 登记一个新验证码。发送过于频繁时不登记，wait 是还要等待的时间。
func (s *Store) CreateNotificationEmailVerification(ctx context.Context, username string, email string, codeHash string) (id int64, wait time.Duration, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		// 同一用户的发送与核对排队执行，并发请求绕不过频率与次数限制。
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockNotificationEmail, username); err != nil {
			return err
		}
		now := time.Now()
		recent, err := recentNotificationEmailSendsTx(ctx, tx, username, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if wait = notificationEmailSendWait(recent, now); wait > 0 {
			return nil
		}
		return tx.QueryRowContext(ctx, `
INSERT INTO user_notification_email_verifications(username, email, code_hash, expires_at, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id`, username, email, codeHash, now.Add(notificationEmailCodeTTL), now).Scan(&id)
	})
	return id, wait, err
}

func recentNotificationEmailSendsTx(ctx context.Context, tx *sql.Tx, username string, since time.Time) ([]time.Time, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT created_at
FROM user_notification_email_verifications
WHERE username = $1 AND created_at > $2
ORDER BY created_at DESC
LIMIT $3`, username, since, notificationEmailCodesPerHour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]time.Time, 0, notificationEmailCodesPerHour)
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		out = append(out, at)
	}
	return out, rows.Err()
}

// voidNotificationEmailVerification 作废没能发出的验证码。这一行仍计入发送频率；之前收到的验证码继续有效。
func (s *Store) voidNotificationEmailVerification(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE user_notification_email_verifications SET used_at = NOW() WHERE id = $1 AND used_at IS NULL`, id)
	return err
}

// VerifyNotificationEmail 与该邮箱最近一个未使用的验证码核对，一致时绑定。核对不通过时返回 *workspaceError，
// 输错次数同样写入数据库；一个验证码输错到上限后作废，不会退回更早的验证码。
//
// 由未绑定变为绑定时，邮件兜底的最低优先级从默认的 high 降为 normal，全部个人提醒都能收到；
// 用户关闭了邮件兜底，或选过其他优先级的，保持不变。
func (s *Store) VerifyNotificationEmail(ctx context.Context, username string, email string, code string) error {
	var rejected error
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockNotificationEmail, username); err != nil {
			return err
		}
		now := time.Now()
		var id int64
		var hash string
		var attempts int
		var expiresAt time.Time
		err := tx.QueryRowContext(ctx, `
SELECT id, code_hash, attempts, expires_at
FROM user_notification_email_verifications
WHERE username = $1 AND email = $2 AND used_at IS NULL
ORDER BY id DESC
LIMIT 1`, username, email).Scan(&id, &hash, &attempts, &expiresAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			rejected = errNotificationEmailCodeMissing
			return nil
		case err != nil:
			return err
		case attempts >= notificationEmailMaxAttempts:
			rejected = errNotificationEmailCodeLocked
			return nil
		case !now.Before(expiresAt):
			rejected = errNotificationEmailCodeExpired
			return nil
		}
		if subtle.ConstantTimeCompare([]byte(hash), []byte(notificationEmailCodeHash(username, email, code))) != 1 {
			rejected = errNotificationEmailCodeLocked
			if left := notificationEmailMaxAttempts - attempts - 1; left > 0 {
				rejected = workspaceBadRequest("code_mismatch", fmt.Sprintf("验证码不正确，还可以再试 %d 次", left))
			}
			_, err := tx.ExecContext(ctx, `UPDATE user_notification_email_verifications SET attempts = attempts + 1 WHERE id = $1`, id)
			return err
		}
		if err := voidNotificationEmailCodesTx(ctx, tx, username, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO user_notification_preferences AS p (
  username, points_low_threshold, email_fallback_enabled, email_fallback_min_priority,
  notification_email, notification_email_verified_at
)
VALUES ($1, $2, TRUE, $3, $4, $5)
ON CONFLICT (username) DO UPDATE
SET notification_email = EXCLUDED.notification_email,
    notification_email_verified_at = EXCLUDED.notification_email_verified_at,
    email_fallback_min_priority = CASE
      WHEN (p.notification_email = '' OR p.notification_email_verified_at IS NULL)
        AND p.email_fallback_enabled AND p.email_fallback_min_priority = $6
      THEN EXCLUDED.email_fallback_min_priority
      ELSE p.email_fallback_min_priority
    END,
    updated_at = NOW()`, username, defaultUserPointsLowThresh, NotifyPriorityNormal, email, now, defaultEmailFallbackMinPriority)
		return err
	})
	if err != nil {
		return err
	}
	return rejected
}

func voidNotificationEmailCodesTx(ctx context.Context, tx *sql.Tx, username string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE user_notification_email_verifications SET used_at = $2 WHERE username = $1 AND used_at IS NULL`, username, now)
	return err
}

// clearNotificationEmailTx 解绑常用通知邮箱，并作废还没有使用的验证码。
func clearNotificationEmailTx(ctx context.Context, tx *sql.Tx, username string) error {
	if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockNotificationEmail, username); err != nil {
		return err
	}
	if err := voidNotificationEmailCodesTx(ctx, tx, username, time.Now()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
UPDATE user_notification_preferences
SET notification_email = '', notification_email_verified_at = NULL, updated_at = NOW()
WHERE username = $1 AND (notification_email <> '' OR notification_email_verified_at IS NOT NULL)`, username)
	return err
}

// ---------- 接口 ----------

func (s *Server) registerNotificationEmailRoutes(user *gin.RouterGroup) {
	email := user.Group("/notifications/email", requireNotificationEmailRole)
	email.POST("/send-code", s.handleNotificationEmailSendCode)
	email.POST("/verify", s.handleNotificationEmailVerify)
	email.POST("/test", s.handleNotificationEmailTest)
	email.DELETE("", s.handleNotificationEmailDelete)
}

// requireNotificationEmailRole 与浏览器推送一致：超级管理员不接收个人消息，绑定了也不会有邮件。
func requireNotificationEmailRole(c *gin.Context) {
	if role := getAuthRole(c); role != "user" && role != "power_user" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "超级管理员不接收个人消息，无需绑定通知邮箱"})
	}
}

// sendNotification 发送通知邮件；测试可以用 notificationMailer 代替。
func (s *Server) sendNotification(settings MailSettings, toEmail string, subject string, body string) error {
	if s.notificationMailer != nil {
		return s.notificationMailer(settings, toEmail, subject, body)
	}
	return sendNotificationMail(settings, toEmail, subject, body)
}

// notificationMailSender 读取邮件设置与通知邮件的发件地址；平台不能发信时返回 errNotificationEmailNoSMTP。
func (s *Server) notificationMailSender(ctx context.Context) (MailSettings, string, error) {
	settings, err := s.store.GetMailSettings(ctx, s.cfg)
	if err != nil {
		return settings, "", err
	}
	sender := notificationSenderEmail(settings)
	if sender == "" {
		return settings, "", errNotificationEmailNoSMTP
	}
	return settings, sender, nil
}

func writeNotificationEmailThrottled(c *gin.Context, message string, wait time.Duration) {
	seconds := int(math.Ceil(wait.Seconds()))
	retry := fmt.Sprintf("%d 秒", seconds)
	if seconds > 60 {
		retry = fmt.Sprintf("%d 分钟", int(math.Ceil(wait.Minutes())))
	}
	c.Header("Retry-After", strconv.Itoa(seconds))
	c.JSON(http.StatusTooManyRequests, gin.H{
		"error":               fmt.Sprintf("%s，请 %s后再试", message, retry),
		"reason":              "rate_limited",
		"retry_after_seconds": seconds,
	})
}

// handleNotificationEmailSendCode：POST /api/user/notifications/email/send-code
func (s *Server) handleNotificationEmailSendCode(c *gin.Context) {
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	var req struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	email, err := normalizeNotificationEmail(req.Email)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	settings, sender, err := s.notificationMailSender(ctx)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	code, err := newNotificationEmailCode()
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	id, wait, err := s.store.CreateNotificationEmailVerification(ctx, username, email, notificationEmailCodeHash(username, email, code))
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	if wait > 0 {
		writeNotificationEmailThrottled(c, "验证码发送过于频繁", wait)
		return
	}
	subject, body := notificationEmailCodeMail(s.platformName(ctx), username, code, sender)
	if err := s.sendNotification(settings, email, subject, body); err != nil {
		log.Printf("通知邮箱验证码发送失败：username=%s err=%v", username, err)
		if err := s.store.voidNotificationEmailVerification(context.WithoutCancel(ctx), id); err != nil {
			log.Printf("作废未发出的验证码失败：username=%s err=%v", username, err)
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"error":               "验证码邮件发送失败，请检查邮箱地址，或稍后再试",
			"reason":              "send_failed",
			"retry_after_seconds": int(notificationEmailCodeCooldown.Seconds()), // 没有发出的也计入发送频率
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":                 true,
		"email":              email,
		"sender_email":       sender,
		"expires_in_seconds": int(notificationEmailCodeTTL.Seconds()),
	})
}

// handleNotificationEmailVerify：POST /api/user/notifications/email/verify
func (s *Server) handleNotificationEmailVerify(c *gin.Context) {
	username := strings.TrimSpace(c.GetString("auth_user"))
	var req struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	email, err := normalizeNotificationEmail(req.Email)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	code := strings.TrimSpace(req.Code)
	if !notificationEmailCodePattern.MatchString(code) {
		writeWorkspaceError(c, errNotificationEmailCodeFormat, "")
		return
	}
	if err := s.store.VerifyNotificationEmail(c.Request.Context(), username, email, code); err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	s.handleUserNotificationPreferencesGet(c)
}

// handleNotificationEmailDelete：DELETE /api/user/notifications/email，没有绑定时同样返回成功。
func (s *Server) handleNotificationEmailDelete(c *gin.Context) {
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	if err := s.store.WithTx(ctx, func(tx *sql.Tx) error { return clearNotificationEmailTx(ctx, tx, username) }); err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	s.handleUserNotificationPreferencesGet(c)
}

// handleNotificationEmailTest：POST /api/user/notifications/email/test
func (s *Server) handleNotificationEmailTest(c *gin.Context) {
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	email, err := s.store.GetVerifiedNotificationEmail(ctx, username)
	if err == nil && email == "" {
		err = errNotificationEmailUnbound
	}
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	settings, sender, err := s.notificationMailSender(ctx)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	if wait := takeNotifyTestCooldown("email:"+username, notificationEmailTestCooldown); wait > 0 {
		writeNotificationEmailThrottled(c, "测试过于频繁", wait)
		return
	}
	subject, body := notificationEmailTestMail(s.platformName(ctx), username, sender, time.Now())
	if err := s.sendNotification(settings, email, subject, body); err != nil {
		log.Printf("通知邮箱测试邮件发送失败：username=%s err=%v", username, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "测试邮件发送失败，请稍后再试或联系管理员", "reason": "send_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "email": email, "sender_email": sender})
}
