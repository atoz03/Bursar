package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 个人消息收件箱（user_notifications）：发给某个账号的通知都写一行，不论账号有没有绑定通道。
// 写收件箱与排队投递在同一事务里完成：外部通道进 admin_notification_deliveries，浏览器推送与邮件兜底进
// user_notification_deliveries。实际发送由后台任务执行（admin_notifications.go、web_push.go、
// notification_email_fallback.go），请求处理不等待任何外部服务。

const (
	notificationTitleMaxRunes  = 240
	notificationDedupeMaxRunes = 160
	notificationLinkMaxRunes   = 300

	userInboxDefaultLimit  = 20
	userInboxMaxLimit      = 100
	userInboxCriticalLimit = 5 // 页面顶部横幅一次最多取回的未读紧急消息
	userInboxMarkMaxIDs    = 200

	userInboxKeepPerUser        = 500
	userInboxReadRetentionDays  = 90
	deadWebPushRetentionDays    = 90
	userNotificationPruneHour   = 4
	userNotificationPruneMinute = 40

	userDeliveryKindEmail   = "email"
	userDeliveryKindWebPush = "web_push"

	// userDeliveryLockExpiry 后仍停在 sending 的投递视为进程中断，重新取出。
	userDeliveryLockExpiry = 10 * time.Minute
)

type notificationExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type notificationQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// UserNotification 是收件箱里的一条个人消息。
type UserNotification struct {
	ID          int64           `json:"id"`
	EventType   string          `json:"event_type"`
	EventLabel  string          `json:"event_label"`
	Priority    string          `json:"priority"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	LinkPath    string          `json:"link_path"`
	Data        json.RawMessage `json:"data"`
	ReadAt      *time.Time      `json:"read_at"`
	DismissedAt *time.Time      `json:"dismissed_at"`
	CreatedAt   time.Time       `json:"created_at"`
}

// isInternalLinkPath 判断是否为站内路径。收件箱、横幅与浏览器推送都会直接跳转，不接受外部地址。
func isInternalLinkPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && !strings.ContainsAny(path, "\\\r\n")
}

// normalizeNotificationText 清理标题与正文：标题并成一行并截断到列宽，正文保留换行。
func normalizeNotificationText(title string, body string) (string, string) {
	title = clipWorkspaceText(strings.Join(strings.Fields(strings.ToValidUTF8(title, "")), " "), notificationTitleMaxRunes)
	if title == "" {
		title = "Bursar 平台通知"
	}
	return title, clipWorkspaceText(strings.ToValidUTF8(body, ""), 0)
}

// normalizeNotificationEvent 清理事件文本并截断到列宽。列宽按字符计：按字节截断会切断汉字，写库时报编码错误。
func normalizeNotificationEvent(ev AdminNotificationEvent) AdminNotificationEvent {
	clean := func(raw string, maxRunes int) string {
		return clipWorkspaceText(strings.ToValidUTF8(raw, ""), maxRunes)
	}
	ev.EventType = strings.TrimSpace(ev.EventType)
	ev.TargetUsername = strings.TrimSpace(ev.TargetUsername)
	ev.DedupeKey = clean(ev.DedupeKey, notificationDedupeMaxRunes)
	ev.CoalesceKey = clean(ev.CoalesceKey, notificationDedupeMaxRunes)
	ev.Title, ev.Body = normalizeNotificationText(ev.Title, ev.Body)
	ev.LinkPath = clean(ev.LinkPath, notificationLinkMaxRunes)
	if !isInternalLinkPath(ev.LinkPath) {
		ev.LinkPath = ""
	}
	// JSONB 不接受 \u0000；附加数据只供程序读取，丢弃它好过整条通知写入失败。
	if raw, err := json.Marshal(ev.Data); err != nil || bytes.Contains(raw, []byte(`\u0000`)) {
		ev.Data = nil
	}
	return ev
}

// notificationRoleSQL 返回求账号当前角色的 SQL 表达式，判定顺序与 ResolveSessionRolePerms 一致；没有平台账号时为空串。
// username 是占位符或带表名的列。
func notificationRoleSQL(username string) string {
	return `CASE
  WHEN EXISTS(SELECT 1 FROM admin_accounts WHERE username = ` + username + `) THEN 'admin'
  WHEN EXISTS(SELECT 1 FROM power_users WHERE username = ` + username + `) THEN 'power_user'
  WHEN EXISTS(SELECT 1 FROM user_accounts WHERE username = ` + username + `) THEN 'user'
  ELSE ''
END`
}

// realtimeChannelSQL 返回判断账号有没有实时通道的 SQL 表达式：有启用的个人通道或浏览器推送订阅。
func realtimeChannelSQL(username string, role string) string {
	return `(EXISTS(
    SELECT 1 FROM admin_notification_channels
    WHERE enabled = TRUE AND scope = 'personal' AND owner_role = ` + role + ` AND owner_username = ` + username + `
  ) OR EXISTS(
    SELECT 1 FROM user_web_push_subscriptions WHERE username = ` + username + ` AND enabled = TRUE
  ))`
}

// notificationRole 返回账号当前的角色，见 notificationRoleSQL。
func notificationRole(ctx context.Context, q notificationQueryer, username string) (string, error) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT `+notificationRoleSQL("$1"), username).Scan(&role)
	return role, err
}

// personalNotificationResult 是一条个人通知入队的结果。
type personalNotificationResult struct {
	ID       int64
	Created  bool // 新写入收件箱；false 表示去重键已存在
	Channels int  // 新排队的外部通道投递数
	Builtin  int  // 新排队的浏览器推送与邮件数
}

// queuePersonalNotificationTx 把一条个人通知写进收件箱，并按账号当前的通道、浏览器推送订阅与邮件兜底设置排队投递。
// ev 须已经过 normalizeNotificationEvent。合并键或去重键已存在时不再写收件箱、推送和邮件；
// 外部通道仍按各自的去重键判断。
func (s *Store) queuePersonalNotificationTx(ctx context.Context, tx *sql.Tx, ev AdminNotificationEvent, now time.Time) (personalNotificationResult, error) {
	var out personalNotificationResult
	def, ok := findNotificationEventDef(ev.EventType)
	if !ok || def.Category != "user" || ev.TargetUsername == "" {
		return out, nil
	}
	priority := normalizeNotificationPriority(ev.Priority, def.DefaultPriority)
	if userPrefersEnglish(ctx, tx, ev.TargetUsername) {
		// 英文标题与正文由 ev.Data 拼成，里面的内容没有清理过，长度也可能超出列宽。
		ev.Title, ev.Body = normalizeNotificationText(localizeNotificationToEnglish(ev.EventType, ev.Title, ev.Body, ev.Data))
	}
	data := []byte("{}")
	if len(ev.Data) > 0 {
		raw, err := json.Marshal(ev.Data)
		if err != nil {
			return out, err
		}
		data = raw
	}
	inboxKey := ev.CoalesceKey
	if inboxKey == "" {
		inboxKey = ev.DedupeKey
	}
	err := tx.QueryRowContext(ctx, `
INSERT INTO user_notifications(username, event_type, dedupe_key, priority, title, body, link_path, data_json, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)
ON CONFLICT (username, dedupe_key) WHERE dedupe_key <> '' DO NOTHING
RETURNING id`,
		ev.TargetUsername, ev.EventType, inboxKey, priority, ev.Title, ev.Body, ev.LinkPath, string(data), now).Scan(&out.ID)
	switch {
	case err == nil:
		out.Created = true
	case errors.Is(err, sql.ErrNoRows):
		if err := tx.QueryRowContext(ctx, `
SELECT id FROM user_notifications WHERE username = $1 AND dedupe_key = $2`,
			ev.TargetUsername, inboxKey).Scan(&out.ID); err != nil {
			return out, err
		}
	default:
		return out, err
	}

	role, err := notificationRole(ctx, tx, ev.TargetUsername)
	if err != nil {
		return out, err
	}
	// 超级管理员不接收个人中心事件；没有平台账号的用户名没有通道，也没有邮箱。两者都只留收件箱记录。
	if !canReceiveNotificationEvent(role, 0, ev.EventType) {
		return out, nil
	}
	// 锁住通道行，避免通道在写投递之前被删掉，外键报错连带回滚收件箱。
	channels, err := queryNotificationChannels(ctx, tx, `
WHERE enabled = TRUE
  AND scope = 'personal'
  AND owner_role = $1
  AND owner_username = $2
  AND $3 = ANY(subscribed_events)
ORDER BY channel_id
FOR KEY SHARE`, role, ev.TargetUsername, ev.EventType)
	if err != nil {
		return out, err
	}
	for _, ch := range channels {
		queued, err := insertChannelDelivery(ctx, tx, ch, ev, out.ID, now)
		if err != nil {
			return out, err
		}
		if queued {
			out.Channels++
		}
	}
	if !out.Created {
		return out, nil
	}

	pushes, err := queueWebPushDeliveriesTx(ctx, tx, out.ID, ev.TargetUsername, now)
	if err != nil {
		return out, err
	}
	out.Builtin += pushes
	if ev.EmailSent {
		// 留一行 skipped：之后实时通道全部失败时，唯一索引会挡住重复的邮件。
		_, err := insertEmailDeliveryTx(ctx, tx, out.ID, "skipped", "已由业务邮件通知", now)
		return out, err
	}
	pref, err := loadEmailFallbackPreference(ctx, tx, ev.TargetUsername)
	if err != nil {
		return out, err
	}
	if !shouldQueueEmailFallback(pref, priority, len(channels)+pushes) {
		return out, nil
	}
	queued, err := insertEmailDeliveryTx(ctx, tx, out.ID, "pending", "", now.Add(emailFallbackMergeDelay))
	if err != nil {
		return out, err
	}
	if queued {
		out.Builtin++
	}
	return out, nil
}

// enqueuePersonalNotification 在独立事务里写入一条个人通知，提交后唤醒投递。返回新排队的外部通道投递数。
func (s *Store) enqueuePersonalNotification(ctx context.Context, ev AdminNotificationEvent) (int, error) {
	var res personalNotificationResult
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = s.queuePersonalNotificationTx(ctx, tx, ev, time.Now())
		return err
	}); err != nil {
		return 0, err
	}
	if res.Channels+res.Builtin > 0 {
		s.signalNotificationQueued()
	}
	return res.Channels, nil
}

func (s *Store) signalNotificationQueued() {
	if s != nil && s.notificationQueued != nil {
		s.notificationQueued()
	}
}

// ---------- 实时投递的终态 ----------

type lockedUserNotification struct {
	ID       int64
	Username string
	Priority string
	Read     bool
}

// finishRealtimeDelivery 在一个事务里写入某次实时投递（外部通道或浏览器推送）的失败 / 跳过终态，
// 该消息已没有任何送达或待发的实时投递时补排一封邮件。
// 先锁住消息行：通道与推送由不同的后台任务处理，同时失败时只有串行检查才能看到对方的结果。
func (s *Store) finishRealtimeDelivery(ctx context.Context, notificationID int64, now time.Time, update func(tx *sql.Tx) error) error {
	queued := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		n := lockedUserNotification{ID: notificationID}
		err := tx.QueryRowContext(ctx, `
SELECT username, priority, read_at IS NOT NULL
FROM user_notifications
WHERE id = $1
FOR UPDATE`, notificationID).Scan(&n.Username, &n.Priority, &n.Read)
		found := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := update(tx); err != nil {
			return err
		}
		if !found || n.Read {
			return nil
		}
		queued, err = queueEmailFallbackAfterFailureTx(ctx, tx, n, now)
		return err
	})
	if err == nil && queued {
		s.signalNotificationQueued()
	}
	return err
}

// pendingUserDeliveryDueIn 返回某类内置投递中最早一条待发送的到期时间，含义与 pendingNotificationDueIn 相同。
func (s *Store) pendingUserDeliveryDueIn(ctx context.Context, kind string) time.Duration {
	var seconds sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, `
SELECT EXTRACT(EPOCH FROM MIN(next_attempt_at) - NOW())::double precision
FROM user_notification_deliveries
WHERE kind = $1 AND status = 'pending'`, kind).Scan(&seconds); err != nil || !seconds.Valid {
		return 0
	}
	if seconds.Float64 <= 0 {
		return time.Nanosecond
	}
	return time.Duration(seconds.Float64 * float64(time.Second))
}

// StartUserNotificationWorkers 启动浏览器推送与邮件兜底的投递循环。
// HA 备机的数据库是主控的完整副本，含尚未发送的投递；备机跳过，避免重复发送。
func (s *Server) StartUserNotificationWorkers(ctx context.Context) {
	if s == nil || s.store == nil || s.isHAStandbyController() {
		return
	}
	start := func(wake <-chan struct{}, kind string, process func(context.Context) int) {
		go runNotificationPollLoop(ctx, wake, func(ctx context.Context) (int, time.Duration) {
			if processed := process(ctx); processed > 0 {
				return processed, 0
			}
			return 0, s.store.pendingUserDeliveryDueIn(ctx, kind)
		})
	}
	start(s.webPushWakeCh, userDeliveryKindWebPush, s.processPendingWebPushes)
	start(s.emailFallbackWakeCh, userDeliveryKindEmail, s.processPendingEmailFallbacks)
}

// ---------- 读取与标记 ----------

const userNotificationSelectCols = `id, event_type, priority, title, body, link_path, data_json, read_at, dismissed_at, created_at`

func (s *Store) queryUserNotifications(ctx context.Context, tail string, args ...any) ([]UserNotification, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userNotificationSelectCols+` FROM user_notifications `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserNotification, 0)
	for rows.Next() {
		var n UserNotification
		var data []byte
		var readAt, dismissedAt sql.NullTime
		if err := rows.Scan(&n.ID, &n.EventType, &n.Priority, &n.Title, &n.Body, &n.LinkPath, &data, &readAt, &dismissedAt, &n.CreatedAt); err != nil {
			return nil, err
		}
		if def, ok := findNotificationEventDef(n.EventType); ok {
			n.EventLabel = def.Label
		}
		n.Data = json.RawMessage(data)
		n.ReadAt, n.DismissedAt = beijingTimePtr(readAt), beijingTimePtr(dismissedAt)
		n.CreatedAt = inBeijing(n.CreatedAt)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) ListUserNotifications(ctx context.Context, username string, limit int, offset int) ([]UserNotification, error) {
	return s.queryUserNotifications(ctx, `
WHERE username = $1
ORDER BY created_at DESC, id DESC
LIMIT $2 OFFSET $3`, username, limit, offset)
}

// ListUserBannerNotifications 返回未读、未关闭横幅的紧急消息，最新的在前。
func (s *Store) ListUserBannerNotifications(ctx context.Context, username string) ([]UserNotification, error) {
	return s.queryUserNotifications(ctx, `
WHERE username = $1 AND read_at IS NULL AND dismissed_at IS NULL AND priority = 'critical'
ORDER BY created_at DESC, id DESC
LIMIT $2`, username, userInboxCriticalLimit)
}

type userInboxCounts struct {
	Total    int
	Unread   int
	Realtime bool
}

func (s *Store) GetUserInboxCounts(ctx context.Context, role string, username string) (userInboxCounts, error) {
	var out userInboxCounts
	err := s.db.QueryRowContext(ctx, `
SELECT
  (SELECT COUNT(*) FROM user_notifications WHERE username = $1),
  (SELECT COUNT(*) FROM user_notifications WHERE username = $1 AND read_at IS NULL),
  `+realtimeChannelSQL("$1", "$2"), username, role).Scan(&out.Total, &out.Unread, &out.Realtime)
	return out, err
}

// userInboxSelection 指定要标记的消息：给出 IDs，或 All=true（可用 UpToID 限定到页面已取回的最新一条，
// 避免把用户还没看到的新消息一并标为已读）。
type userInboxSelection struct {
	IDs    []int64 `json:"ids"`
	All    bool    `json:"all"`
	UpToID int64   `json:"up_to_id"`
}

func (sel userInboxSelection) validate() error {
	if !sel.All && len(sel.IDs) == 0 {
		return errors.New("请指定 ids，或传 all=true")
	}
	if len(sel.IDs) > userInboxMarkMaxIDs {
		return fmt.Errorf("一次最多处理 %d 条消息", userInboxMarkMaxIDs)
	}
	return nil
}

// where 返回附加在 username = $1 之后的条件与参数；参数从 $3 开始（$2 是时间）。
func (sel userInboxSelection) where() (string, []any) {
	switch {
	case !sel.All:
		return " AND id = ANY($3)", []any{pq.Array(sel.IDs)}
	case sel.UpToID > 0:
		return " AND id <= $3", []any{sel.UpToID}
	default:
		return "", nil
	}
}

func (s *Store) MarkUserNotificationsRead(ctx context.Context, username string, sel userInboxSelection, now time.Time) (int64, error) {
	cond, args := sel.where()
	res, err := s.db.ExecContext(ctx, `
UPDATE user_notifications SET read_at = $2
WHERE username = $1 AND read_at IS NULL`+cond, append([]any{username, now}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DismissUserNotificationBanners 关闭紧急横幅，消息仍为未读。
func (s *Store) DismissUserNotificationBanners(ctx context.Context, username string, sel userInboxSelection, now time.Time) (int64, error) {
	cond, args := sel.where()
	res, err := s.db.ExecContext(ctx, `
UPDATE user_notifications SET dismissed_at = $2
WHERE username = $1 AND read_at IS NULL AND dismissed_at IS NULL AND priority = 'critical'`+cond, append([]any{username, now}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------- 接口 ----------

func (s *Server) registerUserInboxRoutes(user *gin.RouterGroup) {
	user.GET("/notifications/inbox", s.handleUserInboxList)
	user.POST("/notifications/inbox/read", s.handleUserInboxRead)
	user.POST("/notifications/inbox/dismiss-banner", s.handleUserInboxDismissBanner)
}

// handleUserInboxList：GET /api/user/notifications/inbox?limit=20&offset=0
func (s *Server) handleUserInboxList(c *gin.Context) {
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	limit := parseLimit(c.Query("limit"), userInboxDefaultLimit, userInboxMaxLimit)
	offset := parseOffset(c.Query("offset"), 0, userInboxKeepPerUser)
	fail := func(err error) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
	items, err := s.store.ListUserNotifications(ctx, username, limit, offset)
	if err != nil {
		fail(err)
		return
	}
	critical, err := s.store.ListUserBannerNotifications(ctx, username)
	if err != nil {
		fail(err)
		return
	}
	counts, err := s.store.GetUserInboxCounts(ctx, getAuthRole(c), username)
	if err != nil {
		fail(err)
		return
	}
	prefs, err := s.store.GetUserNotificationPreferences(ctx, username)
	if err != nil {
		fail(err)
		return
	}
	fallback, err := s.emailFallbackStatus(ctx, prefs)
	if err != nil {
		fail(err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"items":                items,
		"total":                counts.Total,
		"limit":                limit,
		"offset":               offset,
		"unread_count":         counts.Unread,
		"unread_critical":      critical,
		"has_realtime_channel": counts.Realtime,
		"email_fallback":       fallback.Effective,

		"has_notification_email":         prefs.verifiedNotificationEmail() != "",
		"notification_email":             prefs.NotificationEmail,
		"notification_email_verified_at": prefs.NotificationEmailVerifiedAt,
		"notification_sender_email":      fallback.SenderEmail,
	})
}

// handleUserInboxRead：POST /api/user/notifications/inbox/read
func (s *Server) handleUserInboxRead(c *gin.Context) {
	s.handleUserInboxMark(c, s.store.MarkUserNotificationsRead)
}

// handleUserInboxDismissBanner：POST /api/user/notifications/inbox/dismiss-banner
func (s *Server) handleUserInboxDismissBanner(c *gin.Context) {
	s.handleUserInboxMark(c, s.store.DismissUserNotificationBanners)
}

func (s *Server) handleUserInboxMark(c *gin.Context, mark func(context.Context, string, userInboxSelection, time.Time) (int64, error)) {
	var sel userInboxSelection
	if err := c.ShouldBindJSON(&sel); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	if err := sel.validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	updated, err := mark(ctx, username, sel, time.Now())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	counts, err := s.store.GetUserInboxCounts(ctx, getAuthRole(c), username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "updated": updated, "unread_count": counts.Unread})
}

// ---------- 清理 ----------

// PruneUserNotifications 删除 90 天前的已读消息、每人超出 500 条的最旧消息、失效超过 90 天的浏览器订阅，
// 以及一天前的通知邮箱验证码记录。对应的投递记录随外键一并删除。
func (s *Store) PruneUserNotifications(ctx context.Context, now time.Time) (messages int64, subscriptions int64, err error) {
	exec := func(query string, args ...any) (int64, error) {
		res, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if _, err := exec(`DELETE FROM user_notification_email_verifications WHERE created_at < $1`,
		now.Add(-notificationEmailCodeRetention)); err != nil {
		return 0, 0, err
	}
	expired, err := exec(`DELETE FROM user_notifications WHERE read_at IS NOT NULL AND created_at < $1`,
		now.AddDate(0, 0, -userInboxReadRetentionDays))
	if err != nil {
		return 0, 0, err
	}
	overflow, err := exec(`
DELETE FROM user_notifications
WHERE id IN (
  SELECT id FROM (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY username ORDER BY created_at DESC, id DESC) AS rank
    FROM user_notifications
  ) ranked
  WHERE rank > $1
)`, userInboxKeepPerUser)
	if err != nil {
		return expired, 0, err
	}
	subscriptions, err = exec(`DELETE FROM user_web_push_subscriptions WHERE enabled = FALSE AND updated_at < $1`,
		now.AddDate(0, 0, -deadWebPushRetentionDays))
	return expired + overflow, subscriptions, err
}

// StartUserNotificationPruneScheduler 每天北京时间 04:40 清理一次，排在遥测表清理（默认 04:30）之后。
func (s *Server) StartUserNotificationPruneScheduler(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	go func() {
		for {
			timer := time.NewTimer(time.Until(nextTelemetryPruneAt(nowInBeijing(), userNotificationPruneHour, userNotificationPruneMinute)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			messages, subscriptions, err := s.store.PruneUserNotifications(runCtx, time.Now())
			cancel()
			if err != nil {
				log.Printf("个人消息清理异常：%v", err)
			} else if messages+subscriptions > 0 {
				log.Printf("个人消息清理完成：消息 %d 条，失效浏览器订阅 %d 个", messages, subscriptions)
			}
		}
	}()
}
