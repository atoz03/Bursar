package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"golang.org/x/crypto/hkdf"
)

// 浏览器推送（Web Push）：消息按 RFC 8291（aes128gcm）加密，请求按 RFC 8292（VAPID，ES256）签名后交给浏览器厂商的
// 推送服务。推送服务只看得到密文、收件浏览器与紧急程度。

const (
	appSettingWebPushPublicKey  = "web_push_vapid_public_key"
	appSettingWebPushPrivateKey = "web_push_vapid_private_key"
	appSettingWebPushSubject    = "web_push_vapid_subject"

	// defaultWebPushSubject 是 VAPID 的 sub：推送服务据此联系发送方，苹果等服务要求必须带。
	// 它会发给第三方，因此默认用占位地址，需要时在 app_settings 里改成真实的联系方式。
	defaultWebPushSubject = "mailto:admin@example.com"

	advisoryLockWebPushKeys          = 101001
	advisoryLockWebPushSubscriptions = 101002

	webPushRecordSize   = 4096
	webPushMaxPlaintext = 3993 // RFC 8291 第 4 节：4096 减去头部 86、填充 1 与认证标签 16
	webPushSaltSize     = 16
	webPushAuthSize     = 16

	webPushTTL            = 24 * time.Hour
	webPushTokenLifetime  = 12 * time.Hour // RFC 8292 要求不超过 24 小时
	webPushMaxAttempts    = 3
	webPushBatchSize      = 50
	webPushConcurrency    = 10
	webPushMaxPerUser     = 10
	webPushEndpointMaxLen = 2000
)

// ---------- VAPID 密钥 ----------

type webPushKeys struct {
	private *ecdsa.PrivateKey
	Public  string // base64url 编码的未压缩公钥
	Subject string
}

func newWebPushKeys(private *ecdsa.PrivateKey, subject string) (webPushKeys, error) {
	public, err := private.PublicKey.Bytes()
	if err != nil {
		return webPushKeys{}, err
	}
	if subject = strings.TrimSpace(subject); subject == "" {
		subject = defaultWebPushSubject
	}
	return webPushKeys{private: private, Public: base64.RawURLEncoding.EncodeToString(public), Subject: subject}, nil
}

func loadWebPushKeys(ctx context.Context, q notificationQueryer) (webPushKeys, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM app_settings WHERE key = ANY($1)`,
		pq.Array([]string{appSettingWebPushPrivateKey, appSettingWebPushSubject}))
	if err != nil {
		return webPushKeys{}, false, err
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return webPushKeys{}, false, err
		}
		values[key] = strings.TrimSpace(value)
	}
	if err := rows.Err(); err != nil {
		return webPushKeys{}, false, err
	}
	encoded := values[appSettingWebPushPrivateKey]
	if encoded == "" {
		return webPushKeys{}, false, nil
	}
	// 已保存的私钥读不出来时报错，不重新生成：换密钥会让全部已有订阅失效。
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return webPushKeys{}, false, fmt.Errorf("%s 不是有效的 base64url", appSettingWebPushPrivateKey)
	}
	private, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return webPushKeys{}, false, fmt.Errorf("%s 不是有效的 P-256 私钥", appSettingWebPushPrivateKey)
	}
	keys, err := newWebPushKeys(private, values[appSettingWebPushSubject])
	return keys, err == nil, err
}

// EnsureWebPushKeys 返回 VAPID 密钥，首次使用时生成并写入 app_settings。
// 加锁后重新读取，多个请求或多个控制器同时首次使用时只会生成一份；HA 备机随数据库副本得到同一份。
func (s *Store) EnsureWebPushKeys(ctx context.Context) (webPushKeys, error) {
	keys, ok, err := loadWebPushKeys(ctx, s.db)
	if err != nil || ok {
		return keys, err
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockWebPushKeys, ""); err != nil {
			return err
		}
		var err error
		if keys, ok, err = loadWebPushKeys(ctx, tx); err != nil || ok {
			return err
		}
		private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		raw, err := private.Bytes()
		if err != nil {
			return err
		}
		if keys, err = newWebPushKeys(private, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at)
VALUES ($1, $2, NOW()), ($3, $4, NOW())
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`,
			appSettingWebPushPrivateKey, base64.RawURLEncoding.EncodeToString(raw),
			appSettingWebPushPublicKey, keys.Public); err != nil {
			return err
		}
		// 联系地址可能已由管理员填写，保留原值。
		return tx.QueryRowContext(ctx, `
INSERT INTO app_settings(key, value, updated_at)
VALUES ($1, $2, NOW())
ON CONFLICT (key) DO UPDATE SET value = COALESCE(NULLIF(app_settings.value, ''), EXCLUDED.value)
RETURNING value`, appSettingWebPushSubject, keys.Subject).Scan(&keys.Subject)
	})
	return keys, err
}

// authorization 生成 VAPID 的 Authorization 头：ES256 JWT（aud 为推送服务的源）加公钥。
func (k webPushKeys) authorization(endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", errors.New("推送地址无效")
	}
	claims, err := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		"exp": now.Add(webPushTokenLifetime).Unix(),
		"sub": k.Subject,
	})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	signingInput := encode([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, k.private, digest[:])
	if err != nil {
		return "", err
	}
	// JWS 的 ES256 签名是 r、s 各 32 字节直接拼接，不是 ASN.1。
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return "vapid t=" + signingInput + "." + encode(signature) + ", k=" + k.Public, nil
}

// ---------- 消息加密（RFC 8291） ----------

func webPushHKDF(secret []byte, salt []byte, info string, size int) ([]byte, error) {
	out := make([]byte, size)
	_, err := io.ReadFull(hkdf.New(sha256.New, secret, salt, []byte(info)), out)
	return out, err
}

// encryptWebPushPayload 用新生成的临时密钥与随机盐加密一条消息。每条消息都必须重新生成，不能复用。
func encryptWebPushPayload(plaintext []byte, uaPublic []byte, authSecret []byte) ([]byte, error) {
	asPrivate, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, webPushSaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return sealWebPushPayload(plaintext, uaPublic, authSecret, asPrivate, salt)
}

// sealWebPushPayload 返回完整的请求体：RFC 8188 头部（盐、记录长度、发送方公钥）加唯一一条密文记录。
func sealWebPushPayload(plaintext []byte, uaPublic []byte, authSecret []byte, asPrivate *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > webPushMaxPlaintext {
		return nil, fmt.Errorf("推送内容过长：%d 字节，上限 %d", len(plaintext), webPushMaxPlaintext)
	}
	if len(authSecret) != webPushAuthSize || len(salt) != webPushSaltSize {
		return nil, errors.New("推送密钥长度不合法")
	}
	uaKey, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, errors.New("浏览器公钥不合法")
	}
	shared, err := asPrivate.ECDH(uaKey)
	if err != nil {
		return nil, err
	}
	asPublic := asPrivate.PublicKey().Bytes()
	ikm, err := webPushHKDF(shared, authSecret, "WebPush: info\x00"+string(uaPublic)+string(asPublic), 32)
	if err != nil {
		return nil, err
	}
	contentKey, err := webPushHKDF(ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := webPushHKDF(ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(contentKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, webPushRecordSize)
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, webPushRecordSize)
	out = append(out, byte(len(asPublic)))
	out = append(out, asPublic...)
	record := append(bytes.Clone(plaintext), 0x02) // 0x02 表示最后一条记录
	return gcm.Seal(out, nonce, record, nil), nil
}

// ---------- 订阅 ----------

// UserWebPushSubscription 是一个浏览器的推送订阅。推送地址与密钥相当于凭证，不返回给页面。
type UserWebPushSubscription struct {
	ID           int64  `json:"id"`
	Username     string `json:"-"`
	Endpoint     string `json:"-"`
	P256dh       string `json:"-"`
	Auth         string `json:"-"`
	EndpointHash string `json:"endpoint_hash"` // 推送地址的 SHA-256，页面据此认出当前浏览器
	Service      string `json:"service"`       // 推送服务的域名
	UserAgent    string `json:"user_agent"`
	// Enabled 为 false 表示推送服务已答复该订阅失效（404 / 410），需要在那个浏览器里重新开启。
	Enabled       bool       `json:"enabled"`
	LastError     string     `json:"last_error"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

const webPushSubscriptionCols = `id, username, endpoint, p256dh, auth, user_agent, enabled, last_error, last_success_at, created_at, updated_at`

func scanWebPushSubscription(scanner interface{ Scan(dest ...any) error }) (UserWebPushSubscription, error) {
	var sub UserWebPushSubscription
	var lastSuccess sql.NullTime
	if err := scanner.Scan(&sub.ID, &sub.Username, &sub.Endpoint, &sub.P256dh, &sub.Auth, &sub.UserAgent,
		&sub.Enabled, &sub.LastError, &lastSuccess, &sub.CreatedAt, &sub.UpdatedAt); err != nil {
		return sub, err
	}
	sum := sha256.Sum256([]byte(sub.Endpoint))
	sub.EndpointHash = hex.EncodeToString(sum[:])
	if u, err := url.Parse(sub.Endpoint); err == nil {
		sub.Service = u.Hostname()
	}
	sub.LastSuccessAt = beijingTimePtr(lastSuccess)
	sub.CreatedAt, sub.UpdatedAt = inBeijing(sub.CreatedAt), inBeijing(sub.UpdatedAt)
	return sub, nil
}

func (s *Store) ListUserWebPushSubscriptions(ctx context.Context, username string) ([]UserWebPushSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+webPushSubscriptionCols+`
FROM user_web_push_subscriptions
WHERE username = $1
ORDER BY created_at DESC, id DESC`, username)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserWebPushSubscription, 0)
	for rows.Next() {
		sub, err := scanWebPushSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

var errWebPushTooMany = fmt.Errorf("最多在 %d 个浏览器上开启通知，请先移除不用的浏览器", webPushMaxPerUser)

// UpsertUserWebPushSubscription 登记一个浏览器。同一浏览器换账号登录后重新开启时，订阅归新账号，
// 原账号的消息不再发到这台设备。
func (s *Store) UpsertUserWebPushSubscription(ctx context.Context, sub UserWebPushSubscription) (UserWebPushSubscription, error) {
	var out UserWebPushSubscription
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockWebPushSubscriptions, sub.Username); err != nil {
			return err
		}
		var others int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM user_web_push_subscriptions
WHERE username = $1 AND enabled = TRUE AND endpoint <> $2`, sub.Username, sub.Endpoint).Scan(&others); err != nil {
			return err
		}
		if others >= webPushMaxPerUser {
			return errWebPushTooMany
		}
		var err error
		out, err = scanWebPushSubscription(tx.QueryRowContext(ctx, `
INSERT INTO user_web_push_subscriptions(username, endpoint, p256dh, auth, user_agent)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (endpoint) DO UPDATE
SET username = EXCLUDED.username, p256dh = EXCLUDED.p256dh, auth = EXCLUDED.auth, user_agent = EXCLUDED.user_agent,
    enabled = TRUE, last_error = '', updated_at = NOW()
RETURNING `+webPushSubscriptionCols, sub.Username, sub.Endpoint, sub.P256dh, sub.Auth, sub.UserAgent))
		return err
	})
	return out, err
}

func (s *Store) DeleteUserWebPushSubscription(ctx context.Context, username string, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_web_push_subscriptions WHERE id = $1 AND username = $2`, id, username)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return sql.ErrNoRows
}

// recordWebPushResult 更新订阅的最近一次结果；gone 表示推送服务答复订阅已失效，停用该订阅。
func (s *Store) recordWebPushResult(ctx context.Context, id int64, failure string, gone bool, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_web_push_subscriptions
SET enabled = enabled AND NOT $2::boolean,
    last_error = $3,
    last_success_at = CASE WHEN $3 = '' THEN $4::timestamptz ELSE last_success_at END,
    updated_at = $4
WHERE id = $1`, id, gone, failure, now)
	return err
}

// queueWebPushDeliveriesTx 为一条个人消息向该用户所有启用的浏览器排队推送，返回条数。
func queueWebPushDeliveriesTx(ctx context.Context, tx *sql.Tx, notificationID int64, username string, now time.Time) (int, error) {
	res, err := tx.ExecContext(ctx, `
INSERT INTO user_notification_deliveries(notification_id, kind, subscription_id, next_attempt_at)
SELECT $1, 'web_push', id, $3
FROM user_web_push_subscriptions
WHERE username = $2 AND enabled = TRUE
ON CONFLICT (notification_id, kind, COALESCE(subscription_id, 0)) DO NOTHING`, notificationID, username, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ---------- 发送 ----------

// validateWebPushEndpoint 校验推送地址：由浏览器提交，按外部地址处理，须为 https 且不指向内网。
func validateWebPushEndpoint(endpoint string) error {
	if len(endpoint) > webPushEndpointMaxLen {
		return errors.New("推送地址过长")
	}
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" {
		return errors.New("推送地址须使用 https")
	}
	_, err := validateExternalEndpointURL(endpoint, "推送地址", true, false)
	return err
}

func decodeWebPushKey(raw string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(raw), "="))
}

type webPushMessage struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	URL       string `json:"url"`
	Tag       string `json:"tag"`
	Priority  string `json:"priority"`
	Silent    bool   `json:"silent"`
	Timestamp int64  `json:"timestamp"` // 毫秒
}

// webPushPayload 生成交给 sw.js 的内容。标题与正文截断到系统通知能显示的长度，也保证不超过单条推送的上限。
// 非紧急消息在 23:00~08:00 静默显示，不响铃。
func webPushPayload(id int64, priority, title, body, linkPath string, createdAt time.Time, now time.Time) ([]byte, error) {
	silent := priority == NotifyPriorityLow ||
		(priority != NotifyPriorityCritical && isWithinQuietHours(inBeijing(now).Hour(), defaultQuietStartHour, defaultQuietEndHour))
	return json.Marshal(webPushMessage{
		Title:     clipWorkspaceText(title, 120),
		Body:      clipWorkspaceText(body, 300),
		URL:       linkPath,
		Tag:       "gpuops-" + strconv.FormatInt(id, 10),
		Priority:  priority,
		Silent:    silent,
		Timestamp: createdAt.UnixMilli(),
	})
}

func webPushUrgency(priority string) string {
	switch priority {
	case NotifyPriorityCritical, NotifyPriorityHigh:
		return "high"
	case NotifyPriorityLow:
		return "low"
	default:
		return "normal"
	}
}

// webPushGone 表示订阅已被用户撤销或过期，不会再恢复。
func webPushGone(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone
}

func webPushRetryable(status int) bool {
	return status == 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func (s *Server) sendWebPush(ctx context.Context, keys webPushKeys, sub UserWebPushSubscription, payload []byte, priority string) (int, error) {
	if err := validateWebPushEndpoint(sub.Endpoint); err != nil {
		return 0, err
	}
	uaPublic, err := decodeWebPushKey(sub.P256dh)
	if err != nil {
		return 0, errors.New("浏览器公钥不合法")
	}
	authSecret, err := decodeWebPushKey(sub.Auth)
	if err != nil {
		return 0, errors.New("浏览器认证密钥不合法")
	}
	body, err := encryptWebPushPayload(payload, uaPublic, authSecret)
	if err != nil {
		return 0, err
	}
	authorization, err := keys.authorization(sub.Endpoint, time.Now())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(int(webPushTTL.Seconds())))
	req.Header.Set("Urgency", webPushUrgency(priority))
	resp, err := guardedNotificationClient(s.notifyHTTPClient, false).Do(req)
	if err != nil {
		return 0, redactNotificationSendError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if webPushGone(resp.StatusCode) {
		return resp.StatusCode, fmt.Errorf("推送服务返回 %d，该浏览器的订阅已失效", resp.StatusCode)
	}
	return resp.StatusCode, fmt.Errorf("推送服务返回 %d：%s", resp.StatusCode, clipUTF8Bytes(strings.TrimSpace(string(raw)), 200))
}

type webPushJob struct {
	DeliveryID     int64
	NotificationID int64
	Attempts       int
	Username       string
	Priority       string
	Title          string
	Body           string
	LinkPath       string
	CreatedAt      time.Time
	Read           bool
	Subscription   UserWebPushSubscription
}

func (s *Store) claimWebPushJobs(ctx context.Context, now time.Time, limit int) ([]webPushJob, error) {
	rows, err := s.db.QueryContext(ctx, `
WITH due AS MATERIALIZED (
  SELECT delivery_id
  FROM user_notification_deliveries
  WHERE kind = 'web_push' AND (
    (status = 'pending' AND next_attempt_at <= $1)
    OR (status = 'sending' AND locked_at <= $2)
  )
  ORDER BY next_attempt_at, delivery_id
  LIMIT $3
  FOR UPDATE SKIP LOCKED
), claimed AS (
  UPDATE user_notification_deliveries
  SET status = 'sending', attempts = attempts + 1, locked_at = $1, updated_at = $1
  WHERE delivery_id IN (SELECT delivery_id FROM due)
  RETURNING delivery_id, notification_id, subscription_id, attempts
)
SELECT c.delivery_id, c.attempts, n.id, n.username, n.priority, n.title, n.body, n.link_path, n.created_at, n.read_at IS NOT NULL,
       w.id, w.username, w.endpoint, w.p256dh, w.auth, w.enabled
FROM claimed c
JOIN user_notifications n ON n.id = c.notification_id
JOIN user_web_push_subscriptions w ON w.id = c.subscription_id`, now, now.Add(-userDeliveryLockExpiry), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]webPushJob, 0)
	for rows.Next() {
		var j webPushJob
		if err := rows.Scan(&j.DeliveryID, &j.Attempts, &j.NotificationID, &j.Username, &j.Priority, &j.Title, &j.Body, &j.LinkPath, &j.CreatedAt, &j.Read,
			&j.Subscription.ID, &j.Subscription.Username, &j.Subscription.Endpoint, &j.Subscription.P256dh, &j.Subscription.Auth, &j.Subscription.Enabled); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// updateWebPushDelivery 写入一次投递的结果；status='pending' 表示到 retryAt 再试。
func updateWebPushDelivery(ctx context.Context, q notificationExecer, id int64, status string, httpStatus int, reason string, retryAt time.Time, now time.Time) error {
	_, err := q.ExecContext(ctx, `
UPDATE user_notification_deliveries
SET status = $2::text, http_status = $3, last_error = $4, next_attempt_at = $5, locked_at = NULL, updated_at = $6,
    sent_at = CASE WHEN $2::text = 'sent' THEN $6::timestamptz END
WHERE delivery_id = $1 AND status = 'sending'`, id, status, httpStatus, reason, retryAt, now)
	return err
}

// processPendingWebPushes 并发发送一批到期的浏览器推送，返回取出的条数。
func (s *Server) processPendingWebPushes(ctx context.Context) int {
	jobs, err := s.store.claimWebPushJobs(ctx, time.Now(), webPushBatchSize)
	if err != nil {
		log.Printf("读取待发送的浏览器推送失败：%v", err)
		return 0
	}
	if len(jobs) == 0 {
		return 0
	}
	keys, err := s.store.EnsureWebPushKeys(ctx)
	if err != nil {
		log.Printf("读取浏览器推送密钥失败：%v", err)
		return 0
	}
	runWebPushConcurrently(jobs, func(j webPushJob) {
		if err := s.deliverWebPush(ctx, keys, j); err != nil {
			log.Printf("更新浏览器推送状态失败：delivery=%d err=%v", j.DeliveryID, err)
		}
	})
	return len(jobs)
}

// runWebPushConcurrently 限制并发：个别推送服务连接超时不应拖住其他浏览器。
func runWebPushConcurrently[T any](items []T, run func(T)) {
	slots := make(chan struct{}, webPushConcurrency)
	var wg sync.WaitGroup
	for _, item := range items {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			run(item)
		})
	}
	wg.Wait()
}

func (s *Server) deliverWebPush(ctx context.Context, keys webPushKeys, j webPushJob) error {
	now := time.Now()
	finish := func(status string, httpStatus int, reason string) error {
		return s.store.finishRealtimeDelivery(ctx, j.NotificationID, now, func(tx *sql.Tx) error {
			return updateWebPushDelivery(ctx, tx, j.DeliveryID, status, httpStatus, reason, now, now)
		})
	}
	switch {
	case j.Read:
		return finish("skipped", 0, "已在站内阅读")
	case !j.Subscription.Enabled || j.Subscription.Username != j.Username:
		return finish("skipped", 0, "浏览器订阅已失效或已归其他账号")
	case now.Sub(j.CreatedAt) > webPushTTL:
		return finish("skipped", 0, "超过 24 小时未能送达")
	}
	payload, err := webPushPayload(j.NotificationID, j.Priority, j.Title, j.Body, j.LinkPath, j.CreatedAt, now)
	if err != nil {
		return finish("failed", 0, clipDeliveryError(err))
	}
	sendCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	httpStatus, sendErr := s.sendWebPush(sendCtx, keys, j.Subscription, payload, j.Priority)
	cancel()
	now = time.Now()
	if sendErr == nil {
		return errors.Join(
			updateWebPushDelivery(ctx, s.store.db, j.DeliveryID, "sent", httpStatus, "", now, now),
			s.store.recordWebPushResult(ctx, j.Subscription.ID, "", false, now),
		)
	}
	reason := clipDeliveryError(sendErr)
	recordErr := s.store.recordWebPushResult(ctx, j.Subscription.ID, reason, webPushGone(httpStatus), now)
	if webPushRetryable(httpStatus) && j.Attempts < webPushMaxAttempts {
		return errors.Join(recordErr, updateWebPushDelivery(ctx, s.store.db, j.DeliveryID, "pending", httpStatus, reason, now.Add(notifyRetryDelay(j.Attempts)), now))
	}
	return errors.Join(recordErr, finish("failed", httpStatus, reason))
}

// ---------- 接口 ----------

func (s *Server) registerWebPushRoutes(user *gin.RouterGroup) {
	user.GET("/notifications/web-push/vapid-key", s.handleWebPushVAPIDKey)
	user.GET("/notifications/web-push/subscriptions", s.handleWebPushSubscriptionsList)
	user.POST("/notifications/web-push/subscriptions", s.handleWebPushSubscriptionCreate)
	user.DELETE("/notifications/web-push/subscriptions/:id", s.handleWebPushSubscriptionDelete)
	user.POST("/notifications/web-push/test", s.handleWebPushTest)
}

// handleWebPushVAPIDKey：GET /api/user/notifications/web-push/vapid-key
func (s *Server) handleWebPushVAPIDKey(c *gin.Context) {
	keys, err := s.store.EnsureWebPushKeys(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"public_key": keys.Public})
}

// handleWebPushSubscriptionsList：GET /api/user/notifications/web-push/subscriptions
func (s *Server) handleWebPushSubscriptionsList(c *gin.Context) {
	subs, err := s.store.ListUserWebPushSubscriptions(c.Request.Context(), strings.TrimSpace(c.GetString("auth_user")))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"subscriptions": subs, "max_subscriptions": webPushMaxPerUser})
}

// webPushSubscribeReq 与浏览器 PushSubscription.toJSON() 的结构相同。
type webPushSubscribeReq struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func parseWebPushSubscription(req webPushSubscribeReq) (UserWebPushSubscription, error) {
	sub := UserWebPushSubscription{Endpoint: strings.TrimSpace(req.Endpoint)}
	if err := validateWebPushEndpoint(sub.Endpoint); err != nil {
		return sub, err
	}
	public, err := decodeWebPushKey(req.Keys.P256dh)
	if err == nil {
		_, err = ecdh.P256().NewPublicKey(public)
	}
	if err != nil {
		return sub, errors.New("浏览器公钥 p256dh 不合法")
	}
	auth, err := decodeWebPushKey(req.Keys.Auth)
	if err != nil || len(auth) != webPushAuthSize {
		return sub, errors.New("浏览器认证密钥 auth 不合法")
	}
	sub.P256dh = base64.RawURLEncoding.EncodeToString(public)
	sub.Auth = base64.RawURLEncoding.EncodeToString(auth)
	return sub, nil
}

// handleWebPushSubscriptionCreate：POST /api/user/notifications/web-push/subscriptions
func (s *Server) handleWebPushSubscriptionCreate(c *gin.Context) {
	// 与外部通道一致：超级管理员不接收个人中心事件，订阅了也不会有推送。
	if role := getAuthRole(c); role != "user" && role != "power_user" {
		c.JSON(http.StatusForbidden, gin.H{"error": "超级管理员不接收个人消息，无需开启浏览器通知"})
		return
	}
	var req webPushSubscribeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	sub, err := parseWebPushSubscription(req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	sub.Username = strings.TrimSpace(c.GetString("auth_user"))
	sub.UserAgent = clipWorkspaceText(strings.ToValidUTF8(c.Request.UserAgent(), ""), 300)
	saved, err := s.store.UpsertUserWebPushSubscription(c.Request.Context(), sub)
	if errors.Is(err, errWebPushTooMany) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "subscription": saved})
}

// handleWebPushSubscriptionDelete：DELETE /api/user/notifications/web-push/subscriptions/:id
func (s *Server) handleWebPushSubscriptionDelete(c *gin.Context) {
	id, ok := parseWorkspaceID(c, "id")
	if !ok {
		return
	}
	err := s.store.DeleteUserWebPushSubscription(c.Request.Context(), strings.TrimSpace(c.GetString("auth_user")), id)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "浏览器订阅不存在"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type webPushTestResult struct {
	ID         int64  `json:"id"`
	OK         bool   `json:"ok"`
	HTTPStatus int    `json:"http_status"`
	Error      string `json:"error"`
}

// handleWebPushTest：POST /api/user/notifications/web-push/test
// 立即向指定的浏览器（id）或全部启用的浏览器发一条测试推送，逐个返回结果。
func (s *Server) handleWebPushTest(c *gin.Context) {
	ctx := c.Request.Context()
	username := strings.TrimSpace(c.GetString("auth_user"))
	var req struct {
		ID int64 `json:"id"`
	}
	if !bindOptionalWorkspaceJSON(c, &req) {
		return
	}
	all, err := s.store.ListUserWebPushSubscriptions(ctx, username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	targets := make([]UserWebPushSubscription, 0, len(all))
	for _, sub := range all {
		if sub.Enabled && (req.ID == 0 || req.ID == sub.ID) {
			targets = append(targets, sub)
		}
	}
	if len(targets) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "没有已开启通知的浏览器"})
		return
	}
	if err := checkUserTestCooldown(getAuthRole(c), username); err != nil {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": err.Error()})
		return
	}
	keys, err := s.store.EnsureWebPushKeys(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := time.Now()
	payload, err := json.Marshal(webPushMessage{
		Title:     "[" + s.platformName(ctx) + "] 浏览器通知测试",
		Body:      "发送时间：" + inBeijing(now).Format("2006-01-02 15:04:05"),
		URL:       "/user/notifications",
		Tag:       "gpuops-test",
		Priority:  NotifyPriorityNormal,
		Timestamp: now.UnixMilli(),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	results := make([]webPushTestResult, len(targets))
	indexes := make([]int, len(targets))
	for i := range targets {
		indexes[i] = i
	}
	runWebPushConcurrently(indexes, func(i int) {
		sub := targets[i]
		status, sendErr := s.sendWebPush(sendCtx, keys, sub, payload, NotifyPriorityNormal)
		results[i] = webPushTestResult{ID: sub.ID, OK: sendErr == nil, HTTPStatus: status}
		if sendErr != nil {
			results[i].Error = clipDeliveryError(sendErr)
		}
		if err := s.store.recordWebPushResult(ctx, sub.ID, results[i].Error, webPushGone(status), time.Now()); err != nil {
			log.Printf("更新浏览器订阅状态失败：id=%d err=%v", sub.ID, err)
		}
	})
	sent := 0
	firstError := ""
	for _, r := range results {
		if r.OK {
			sent++
		} else if firstError == "" {
			firstError = r.Error
		}
	}
	if sent == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "sent": 0, "results": results, "error": firstError})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "sent": sent, "results": results})
}
