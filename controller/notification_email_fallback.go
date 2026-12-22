package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/lib/pq"
)

// 邮件兜底：个人消息没有任何实时通道（个人通道、浏览器推送）送达时改发邮件，用户不做任何设置即生效。
// 收件地址优先用已验证的常用通知邮箱（notification_email.go），没有绑定时用注册邮箱。
//
// 触发时机有两处：消息入队时没有可用的实时通道；或全部实时投递都已最终失败（finishRealtimeDelivery）。
// 每条消息至多一行 kind='email' 的投递（唯一索引保证），因此不会为同一条消息发两封邮件。
// 同一用户待发的多条消息合并成一封：积分欠费会让多个节点先后各产生一条进程终止消息，逐条发信没有意义。

const (
	defaultEmailFallbackMinPriority = NotifyPriorityHigh
	emailFallbackOff                = "off"

	emailFallbackMergeDelay  = 30 * time.Second // 排队后等待这么久再发；发信时也带上这段时间内将到期的消息
	emailFallbackMaxMerged   = 20               // 一封邮件最多合并的消息数
	emailFallbackMailsPerDay = 10               // 每人每 24 小时最多的兜底邮件封数
	emailFallbackMaxAttempts = 6
	emailFallbackMaxAge      = 24 * time.Hour
	emailFallbackMailsPerRun = 50

	// pointsBalanceEmailOverlap 内已为该用户排过积分余额预警邮件（points_email_alerts.go）时，
	// 个人阈值的低余额提醒不再另发邮件：两处默认阈值相同，会被同一次扣费同时触发。
	pointsBalanceEmailOverlap = time.Hour
)

func isValidEmailFallbackMinPriority(v string) bool {
	switch v {
	case NotifyPriorityCritical, NotifyPriorityHigh, NotifyPriorityNormal, emailFallbackOff:
		return true
	default:
		return false
	}
}

func notificationPriorityRank(priority string) int {
	switch priority {
	case NotifyPriorityCritical:
		return 3
	case NotifyPriorityHigh:
		return 2
	case NotifyPriorityNormal:
		return 1
	default:
		return 0
	}
}

type emailFallbackPreference struct {
	Enabled     bool
	MinPriority string
}

// effective 返回实际生效的最低优先级；关闭时为 off。
func (p emailFallbackPreference) effective() string {
	if !p.Enabled || !isValidEmailFallbackMinPriority(p.MinPriority) {
		return emailFallbackOff
	}
	return p.MinPriority
}

func (p emailFallbackPreference) covers(priority string) bool {
	min := p.effective()
	return min != emailFallbackOff && notificationPriorityRank(priority) >= notificationPriorityRank(min)
}

// shouldQueueEmailFallback 判断一条刚入队的个人消息是否改发邮件。realtime 是会收到它的实时通道数
// （已启用且订阅了该事件的个人通道，加上启用的浏览器推送订阅）。
func shouldQueueEmailFallback(pref emailFallbackPreference, priority string, realtime int) bool {
	return realtime == 0 && pref.covers(priority)
}

func loadEmailFallbackPreference(ctx context.Context, q notificationQueryer, username string) (emailFallbackPreference, error) {
	pref := emailFallbackPreference{Enabled: true, MinPriority: defaultEmailFallbackMinPriority}
	err := q.QueryRowContext(ctx, `
SELECT email_fallback_enabled, email_fallback_min_priority
FROM user_notification_preferences
WHERE username = $1`, username).Scan(&pref.Enabled, &pref.MinPriority)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return pref, err
}

// insertEmailDeliveryTx 为一条消息写入邮件投递；已有时返回 false。
func insertEmailDeliveryTx(ctx context.Context, tx *sql.Tx, notificationID int64, status string, reason string, dueAt time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `
INSERT INTO user_notification_deliveries(notification_id, kind, status, last_error, next_attempt_at)
VALUES ($1, 'email', $2, $3, $4)
ON CONFLICT (notification_id, kind, COALESCE(subscription_id, 0)) DO NOTHING`, notificationID, status, reason, dueAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// queueEmailFallbackAfterFailureTx 在一次实时投递失败或被跳过后调用：该消息没有其他已送达或待发的实时投递，
// 且优先级达到用户设置时补排一封邮件。调用方已锁住消息行。
func queueEmailFallbackAfterFailureTx(ctx context.Context, tx *sql.Tx, n lockedUserNotification, now time.Time) (bool, error) {
	pref, err := loadEmailFallbackPreference(ctx, tx, n.Username)
	if err != nil || !pref.covers(n.Priority) {
		return false, err
	}
	var alive bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1 FROM admin_notification_deliveries
  WHERE user_notification_id = $1 AND status IN ('pending', 'sent')
) OR EXISTS(
  SELECT 1 FROM user_notification_deliveries
  WHERE notification_id = $1 AND kind = 'web_push' AND status IN ('pending', 'sending', 'sent')
)`, n.ID).Scan(&alive); err != nil || alive {
		return false, err
	}
	return insertEmailDeliveryTx(ctx, tx, n.ID, "pending", "", now.Add(emailFallbackMergeDelay))
}

// mailSettingsReady 判断平台能否发信：主 SMTP 与已启用的副 SMTP 至少有一台配置完整。
func mailSettingsReady(m MailSettings) bool {
	return primarySMTPEndpoint(m).ready() || (m.BackupSMTPEnabled && backupSMTPEndpoint(m).ready())
}

// emailFallbackStatus 是某个用户邮件兜底的实际状态。
type emailFallbackStatus struct {
	Email          string `json:"email"` // 实际收件地址：常用通知邮箱，没有绑定时是注册邮箱
	SMTPConfigured bool   `json:"smtp_configured"`
	// Effective 是实际生效的最低优先级；已关闭、没有邮箱或平台未配置 SMTP 时为 off。
	Effective string `json:"effective"`
	// SenderEmail 是通知邮件的发件地址，接口在外层以 notification_sender_email 返回。
	SenderEmail string `json:"-"`
}

func (s *Server) emailFallbackStatus(ctx context.Context, prefs UserNotificationPreferences) (emailFallbackStatus, error) {
	out := emailFallbackStatus{Email: prefs.verifiedNotificationEmail(), Effective: emailFallbackOff}
	if out.Email == "" {
		email, err := s.store.GetUserEmailByUsername(ctx, prefs.Username)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		out.Email = email
	}
	settings, err := s.store.GetMailSettings(ctx, s.cfg)
	if err != nil {
		return out, err
	}
	out.SMTPConfigured = mailSettingsReady(settings)
	out.SenderEmail = notificationSenderEmail(settings)
	if out.Email != "" && out.SMTPConfigured {
		out.Effective = emailFallbackPreference{Enabled: prefs.EmailFallbackEnabled, MinPriority: prefs.EmailFallbackMinPriority}.effective()
	}
	return out, nil
}

// ---------- 投递 ----------

type emailFallbackItem struct {
	DeliveryID int64
	Attempts   int
	Priority   string
	Title      string
	Body       string
	CreatedAt  time.Time
	Read       bool
}

// claimEmailFallbackBatch 取出最早到期的用户，以及该用户已到期和 emailFallbackMergeDelay 内将到期的邮件投递
// （至多 emailFallbackMaxMerged 条，先到期的优先）。只取已到期的，相隔几秒的两条消息就会各发一封。
func (s *Store) claimEmailFallbackBatch(ctx context.Context, now time.Time) (string, []emailFallbackItem, error) {
	const dueBy = `d.kind = 'email' AND (
    (d.status = 'pending' AND d.next_attempt_at <= $1)
    OR (d.status = 'sending' AND d.locked_at <= $2)
  )`
	expired := now.Add(-userDeliveryLockExpiry)
	username := ""
	items := make([]emailFallbackItem, 0, 1)
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
SELECT n.username
FROM user_notification_deliveries d
JOIN user_notifications n ON n.id = d.notification_id
WHERE `+dueBy+`
ORDER BY d.next_attempt_at, d.delivery_id
LIMIT 1
FOR UPDATE OF d SKIP LOCKED`, now, expired).Scan(&username)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
WITH batch AS MATERIALIZED (
  SELECT d.delivery_id
  FROM user_notification_deliveries d
  JOIN user_notifications n ON n.id = d.notification_id
  WHERE n.username = $3 AND `+dueBy+`
  ORDER BY d.next_attempt_at, d.delivery_id
  LIMIT $4
  FOR UPDATE OF d SKIP LOCKED
), claimed AS (
  UPDATE user_notification_deliveries
  SET status = 'sending', attempts = attempts + 1, locked_at = $5, updated_at = $5
  WHERE delivery_id IN (SELECT delivery_id FROM batch)
  RETURNING delivery_id, notification_id, attempts
)
SELECT c.delivery_id, c.attempts, n.priority, n.title, n.body, n.created_at, n.read_at IS NOT NULL
FROM claimed c
JOIN user_notifications n ON n.id = c.notification_id
ORDER BY n.created_at, n.id`, now.Add(emailFallbackMergeDelay), expired, username, emailFallbackMaxMerged, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it emailFallbackItem
			if err := rows.Scan(&it.DeliveryID, &it.Attempts, &it.Priority, &it.Title, &it.Body, &it.CreatedAt, &it.Read); err != nil {
				return err
			}
			items = append(items, it)
		}
		return rows.Err()
	})
	return username, items, err
}

func emailFallbackItemIDs(items []emailFallbackItem) []int64 {
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.DeliveryID)
	}
	return ids
}

// finishEmailFallbacks 写入终态。同一封邮件里的投递用同一个 sent_at，按它可以数出发了几封。
func (s *Store) finishEmailFallbacks(ctx context.Context, items []emailFallbackItem, status string, reason string, now time.Time) error {
	if len(items) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE user_notification_deliveries
SET status = $2::text, last_error = $3, locked_at = NULL, updated_at = $4,
    sent_at = CASE WHEN $2::text = 'sent' THEN $4::timestamptz END
WHERE delivery_id = ANY($1) AND status = 'sending'`, pq.Array(emailFallbackItemIDs(items)), status, reason, now)
	return err
}

func (s *Store) retryEmailFallback(ctx context.Context, it emailFallbackItem, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_notification_deliveries
SET status = 'pending', next_attempt_at = $2, last_error = $3, locked_at = NULL, updated_at = $4
WHERE delivery_id = $1 AND status = 'sending'`, it.DeliveryID, now.Add(pointsBalanceEmailAlertRetryDelay(it.Attempts)), reason, now)
	return err
}

func (s *Store) countEmailFallbacksSentSince(ctx context.Context, username string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT d.sent_at)
FROM user_notification_deliveries d
JOIN user_notifications n ON n.id = d.notification_id
WHERE n.username = $1 AND d.kind = 'email' AND d.status = 'sent' AND d.sent_at > $2`, username, since).Scan(&n)
	return n, err
}

// processPendingEmailFallbacks 发送到期的兜底邮件，返回取出的投递数。
func (s *Server) processPendingEmailFallbacks(ctx context.Context) int {
	processed := 0
	for range emailFallbackMailsPerRun {
		username, items, err := s.store.claimEmailFallbackBatch(ctx, time.Now())
		if err != nil {
			log.Printf("读取待发送的兜底邮件失败：%v", err)
			return processed
		}
		if len(items) == 0 {
			return processed
		}
		processed += len(items)
		if err := s.deliverEmailFallback(ctx, username, items); err != nil {
			log.Printf("兜底邮件处理异常：username=%s err=%v", username, err)
			return processed
		}
	}
	return processed
}

// deliverEmailFallback 把同一用户的一批消息合并成一封邮件发出。没有邮箱、未配置 SMTP、已读、设置已关闭等情况
// 直接标记 skipped，不算错误；发送失败按退避重试。
func (s *Server) deliverEmailFallback(ctx context.Context, username string, items []emailFallbackItem) error {
	now := time.Now()
	skip := func(items []emailFallbackItem, reason string) error {
		return s.store.finishEmailFallbacks(ctx, items, "skipped", reason, now)
	}
	pref, err := loadEmailFallbackPreference(ctx, s.store.db, username)
	if err != nil {
		return err
	}
	var send, read, stale, uncovered []emailFallbackItem
	for _, it := range items {
		switch {
		case it.Read:
			read = append(read, it)
		case now.Sub(it.CreatedAt) > emailFallbackMaxAge:
			stale = append(stale, it)
		case !pref.covers(it.Priority):
			uncovered = append(uncovered, it)
		default:
			send = append(send, it)
		}
	}
	if err := errors.Join(skip(read, "已在站内阅读"), skip(stale, "超过 24 小时未能发出"), skip(uncovered, "邮件兜底已关闭或未达到最低优先级")); err != nil {
		return err
	}
	if len(send) == 0 {
		return nil
	}

	email, err := s.store.notificationRecipient(ctx, username)
	if err != nil {
		return err
	}
	if email == "" {
		return skip(send, "账号没有邮箱")
	}
	settings, err := s.store.GetMailSettings(ctx, s.cfg)
	if err != nil {
		return err
	}
	if !mailSettingsReady(settings) {
		return skip(send, "平台未配置 SMTP")
	}
	sent, err := s.store.countEmailFallbacksSentSince(ctx, username, now.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	if sent >= emailFallbackMailsPerDay {
		return skip(send, fmt.Sprintf("24 小时内已发送 %d 封", sent))
	}

	en := userPrefersEnglish(ctx, s.store.db, username)
	subject, body := emailFallbackMail(s.platformName(ctx), username, send, en)
	sendErr := s.sendNotification(settings, email, subject, body)
	now = time.Now()
	if sendErr == nil {
		return s.store.finishEmailFallbacks(ctx, send, "sent", "", now)
	}
	log.Printf("兜底邮件发送失败：username=%s messages=%d err=%v", username, len(send), sendErr)
	reason := clipDeliveryError(sendErr)
	for _, it := range send {
		if it.Attempts >= emailFallbackMaxAttempts {
			err = errors.Join(err, s.store.finishEmailFallbacks(ctx, []emailFallbackItem{it}, "failed", reason, now))
		} else {
			err = errors.Join(err, s.store.retryEmailFallback(ctx, it, reason, now))
		}
	}
	return err
}

// emailFallbackMail 生成邮件标题与正文。标题入库前已去掉换行，不会破坏邮件头。
func emailFallbackMail(platform string, username string, items []emailFallbackItem, en bool) (subject string, body string) {
	if en {
		footer := "This email was sent as a fallback because no real-time channel delivered the notice. You can manage channels or email fallback under Notifications on the web portal.\n\n" + platform + " Team"
		var b strings.Builder
		fmt.Fprintf(&b, "Hello %s,\n\n", username)
		if len(items) == 1 {
			it := items[0]
			fmt.Fprintf(&b, "%s\nTime: %s\n", it.Title, inBeijing(it.CreatedAt).Format("2006-01-02 15:04"))
			if it.Body != "" {
				fmt.Fprintf(&b, "\n%s\n", it.Body)
			}
			return platform + " " + clipWorkspaceText(it.Title, 100), b.String() + "\n" + footer
		}
		fmt.Fprintf(&b, "You have %d new notifications:\n", len(items))
		for i, it := range items {
			fmt.Fprintf(&b, "\n%d. %s\nTime: %s\n", i+1, it.Title, inBeijing(it.CreatedAt).Format("2006-01-02 15:04"))
			if it.Body != "" {
				fmt.Fprintf(&b, "%s\n", it.Body)
			}
		}
		return fmt.Sprintf("%s You have %d new notifications", platform, len(items)), b.String() + "\n" + footer
	}
	footer := "没有实时通道送达以上内容，因此改用邮件发送。登录平台后可在「消息通知」中绑定通道、开启浏览器通知或关闭邮件兜底。\n\n" + platform + " 团队"
	var b strings.Builder
	fmt.Fprintf(&b, "你好 %s，\n\n", username)
	if len(items) == 1 {
		it := items[0]
		fmt.Fprintf(&b, "%s\n时间：%s\n", it.Title, inBeijing(it.CreatedAt).Format("2006-01-02 15:04"))
		if it.Body != "" {
			fmt.Fprintf(&b, "\n%s\n", it.Body)
		}
		return platform + " " + clipWorkspaceText(it.Title, 100), b.String() + "\n" + footer
	}
	fmt.Fprintf(&b, "你有 %d 条新消息：\n", len(items))
	for i, it := range items {
		fmt.Fprintf(&b, "\n%d. %s\n时间：%s\n", i+1, it.Title, inBeijing(it.CreatedAt).Format("2006-01-02 15:04"))
		if it.Body != "" {
			fmt.Fprintf(&b, "%s\n", it.Body)
		}
	}
	return fmt.Sprintf("%s 你有 %d 条新消息", platform, len(items)), b.String() + "\n" + footer
}

// ---------- 已有专门邮件的事件 ----------

// pointsBalanceEmailQueuedRecently 判断 pointsBalanceEmailOverlap 内是否已为该用户排过积分余额预警邮件。
// 用 created_at 与数据库时间比较：triggered_at 是调用方传入的时间，不带时区。
func pointsBalanceEmailQueuedRecently(ctx context.Context, q notificationQueryer, username string) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1 FROM points_balance_email_alerts
  WHERE username = $1 AND created_at >= NOW() - $2 * INTERVAL '1 second' AND status <> 'skipped'
)`, username, pointsBalanceEmailOverlap.Seconds()).Scan(&ok)
	return ok, err
}

// nodeAccountMailSent 判断管理员是否已给用户发过该节点的开通邮件（7 天内）。开户时会单独发信，
// 之后把申请标记为已处理产生的审批结果通知不必再发一封。
func (s *Store) nodeAccountMailSent(ctx context.Context, username string, nodeID string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1 FROM account_provision_logs
  WHERE billing_username = $1 AND node_id = $2 AND mail_sent = TRUE AND created_at >= NOW() - INTERVAL '7 days'
)`, strings.TrimSpace(username), strings.TrimSpace(nodeID)).Scan(&ok)
	return ok, err
}
