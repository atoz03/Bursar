package main

import (
	"context"
	"crypto/rsa"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"golang.org/x/crypto/ssh"
)

// SSH 公钥自助同步：用户在网页上维护自己的公钥，再同步到已绑定节点账号的 ~/.ssh/authorized_keys。
//   - GET    /api/user/ssh-keys       公钥列表，以及每个已绑定节点账号的同步状态
//   - POST   /api/user/ssh-keys       添加公钥（每人最多 10 把）；sync=true 时随即同步到全部已绑定账号
//   - DELETE /api/user/ssh-keys/:id   删除公钥；?sync=1 时随即同步
//   - POST   /api/user/ssh-keys/sync  同步到全部已绑定账号，或 node_ids 指定的节点
//
// 同步走持久化节点动作 sync_ssh_keys（node_action_jobs）：任务带上用户当前的全部公钥，节点只改写
// authorized_keys 里 BEGIN/END GPU-OPS MANAGED KEYS 之间的内容，其余行原样保留。任务只发给仍绑定在该用户名下的
// 账号；解绑、改绑与删除平台账号时未投递的任务会被取消，已写入节点的公钥不会自动移除。

const (
	sshKeyMaxPerUser    = 10
	sshKeyLabelMaxRunes = 64
	sshKeyMaxInputBytes = 8 << 10
	sshKeyMinRSABits    = 2048

	sshKeySyncNever    = "never"    // 从未同步成功，也没有进行中的任务
	sshKeySyncQueued   = "queued"   // 任务等待节点执行（离线节点上线后执行）
	sshKeySyncSynced   = "synced"   // 节点上的托管公钥与当前列表一致
	sshKeySyncOutdated = "outdated" // 同步之后公钥列表有变化，或该账号被重新开通过（authorized_keys 被重写）
	sshKeySyncFailed   = "failed"   // 最近一次同步失败

	advisoryLockSSHKeys = 98002
)

// sshKeyAllowedTypes 是允许登记的公钥类型；DSA、SSH 证书等一律拒绝。节点侧使用同一份列表。
var sshKeyAllowedTypes = map[string]bool{
	ssh.KeyAlgoED25519:    true,
	ssh.KeyAlgoECDSA256:   true,
	ssh.KeyAlgoECDSA384:   true,
	ssh.KeyAlgoECDSA521:   true,
	ssh.KeyAlgoSKED25519:  true,
	ssh.KeyAlgoSKECDSA256: true,
	ssh.KeyAlgoRSA:        true,
}

// UserSSHKey 是用户登记的一把公钥。public_key 为规范化后的“类型 base64”。
type UserSSHKey struct {
	ID              int64     `json:"id"`
	BillingUsername string    `json:"-"`
	Label           string    `json:"label"`
	KeyType         string    `json:"key_type"`
	PublicKey       string    `json:"public_key"`
	Fingerprint     string    `json:"fingerprint_sha256"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// UserSSHKeySyncTarget 是一个已绑定节点账号的同步状态。
type UserSSHKeySyncTarget struct {
	NodeID        string     `json:"node_id"`
	LocalUsername string     `json:"local_username"`
	NodeOnline    bool       `json:"node_online"`
	State         string     `json:"state"`
	KeyCount      int        `json:"key_count"` // 节点上现有的托管公钥数（按最近一次成功的同步）
	LastError     string     `json:"last_error"`
	RequestedAt   *time.Time `json:"requested_at"` // 最近一次同步任务的更新时间
	SyncedAt      *time.Time `json:"synced_at"`    // 最近一次同步成功的时间
}

var (
	errSSHKeyLimitReached = newWorkspaceError(http.StatusConflict, "ssh_key_limit_reached", fmt.Sprintf("最多保存 %d 把 SSH 公钥，请先删除不再使用的公钥", sshKeyMaxPerUser))
	errSSHKeyDuplicate    = newWorkspaceError(http.StatusConflict, "ssh_key_duplicate", "该公钥已添加")
	errSSHKeyNoTargets    = newWorkspaceError(http.StatusConflict, "ssh_key_no_targets", "没有可同步的已绑定节点账号")
)

// ---------- 纯函数：公钥校验 ----------

type parsedSSHKey struct {
	Type        string
	Canonical   string
	Fingerprint string
	Comment     string
}

func sshKeyError(msg string) error {
	return workspaceBadRequest("invalid_public_key", msg)
}

// parseUserSSHPublicKey 校验单行 OpenSSH 公钥并返回规范形式。私钥、多行内容、authorized_keys 选项（command= 等）、
// SSH 证书、弱类型与不足 2048 位的 RSA 都会被拒绝。
func parseUserSSHPublicKey(raw string) (parsedSSHKey, error) {
	if len(raw) > sshKeyMaxInputBytes {
		return parsedSSHKey{}, sshKeyError("公钥内容过长")
	}
	if strings.Contains(raw, "PRIVATE KEY") || strings.Contains(raw, "PuTTY-User-Key-File") {
		return parsedSSHKey{}, workspaceBadRequest("private_key_rejected", "这是私钥。请粘贴 .pub 文件中的公钥，私钥不要上传到任何地方")
	}
	line := strings.TrimSpace(raw)
	if line == "" {
		return parsedSSHKey{}, sshKeyError("公钥不能为空")
	}
	if strings.ContainsAny(line, "\r\n") {
		return parsedSSHKey{}, sshKeyError("一次只能添加一把公钥，且必须是单行 OpenSSH 格式")
	}
	if strings.ContainsFunc(line, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }) {
		return parsedSSHKey{}, sshKeyError("公钥包含控制字符")
	}
	keyType := strings.Fields(line)[0]
	if !sshKeyAllowedTypes[keyType] {
		switch {
		case strings.Contains(keyType, "-cert-v01@"):
			return parsedSSHKey{}, sshKeyError("不支持 SSH 证书，请粘贴普通公钥")
		case strings.HasPrefix(keyType, "ssh-") || strings.HasPrefix(keyType, "ecdsa-") || strings.HasPrefix(keyType, "sk-"):
			return parsedSSHKey{}, sshKeyError("不支持的公钥类型：" + clipWorkspaceText(keyType, 60))
		}
		return parsedSSHKey{}, sshKeyError("公钥必须以类型开头（例如 ssh-ed25519），不支持 command=、from= 等选项")
	}
	pub, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(options) > 0 || len(rest) > 0 || pub.Type() != keyType {
		return parsedSSHKey{}, sshKeyError("公钥格式不正确，请粘贴完整的一行 OpenSSH 公钥")
	}
	if keyType == ssh.KeyAlgoRSA {
		crypto, ok := pub.(ssh.CryptoPublicKey)
		if !ok {
			return parsedSSHKey{}, sshKeyError("公钥格式不正确，请粘贴完整的一行 OpenSSH 公钥")
		}
		rsaKey, ok := crypto.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || rsaKey.N.BitLen() < sshKeyMinRSABits {
			return parsedSSHKey{}, sshKeyError(fmt.Sprintf("RSA 公钥至少需要 %d 位", sshKeyMinRSABits))
		}
	}
	return parsedSSHKey{
		Type:        keyType,
		Canonical:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		Fingerprint: ssh.FingerprintSHA256(pub),
		Comment:     comment,
	}, nil
}

// sshKeyLabel 整理公钥名称：未填写时用公钥注释，再没有就用类型。只用于展示，不写入节点。
func sshKeyLabel(label string, parsed parsedSSHKey) string {
	clean := func(v string) string {
		v = strings.ToValidUTF8(v, "")
		v = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, v)
		return clipWorkspaceText(v, sshKeyLabelMaxRunes)
	}
	for _, candidate := range []string{label, parsed.Comment} {
		if v := clean(candidate); v != "" {
			return v
		}
	}
	return parsed.Type
}

func checkSSHKeyQuota(count int, duplicate bool) error {
	if duplicate {
		return errSSHKeyDuplicate
	}
	if count >= sshKeyMaxPerUser {
		return errSSHKeyLimitReached
	}
	return nil
}

// ---------- 纯函数：同步状态 ----------

// sshKeySyncRecord 是计算一个节点账号同步状态所需的数据库记录。
type sshKeySyncRecord struct {
	NodeID        string
	LocalUsername string
	Node          NodeStatus // 只含心跳时间与上报间隔，用于判断节点是否在线

	// 本人在该账号上的最近一个同步任务。
	JobStatus    string
	JobError     string
	JobUpdatedAt *time.Time

	// 该账号最近一次成功的同步（可能来自之前绑定它的其他用户）。
	SyncedByMe bool
	SyncedKeys []string
	SyncedAt   *time.Time

	// 最近一次带公钥的开通任务完成时间：它会整份重写 authorized_keys。
	RewrittenAt *time.Time
}

func sameStringSet(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if !set[v] {
			return false
		}
	}
	return true
}

// sshKeySyncErrorText 把节点返回的错误换成用户能看懂的说明。
func sshKeySyncErrorText(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "未知 action.type") {
		return "节点 Agent 版本过旧，尚不支持公钥同步"
	}
	return truncateWithEllipsis(raw, 300)
}

// buildSSHKeySyncTarget 由任务记录与用户当前的公钥推出同步状态。
func buildSSHKeySyncTarget(r sshKeySyncRecord, current []string, now time.Time) UserSSHKeySyncTarget {
	out := UserSSHKeySyncTarget{
		NodeID:        r.NodeID,
		LocalUsername: r.LocalUsername,
		NodeOnline:    powerRackNodeOnline(r.Node, now),
		RequestedAt:   r.JobUpdatedAt,
	}
	var onNode []string
	if r.SyncedAt != nil && r.SyncedByMe {
		out.SyncedAt = r.SyncedAt
		if r.RewrittenAt == nil || !r.RewrittenAt.After(*r.SyncedAt) {
			onNode = r.SyncedKeys
		}
	}
	out.KeyCount = len(onNode)
	switch r.JobStatus {
	case "pending", "leased":
		out.State = sshKeySyncQueued
		out.LastError = sshKeySyncErrorText(r.JobError)
	case "failed":
		out.State = sshKeySyncFailed
		out.LastError = sshKeySyncErrorText(r.JobError)
	default:
		switch {
		case out.SyncedAt == nil:
			out.State = sshKeySyncNever
		case sameStringSet(onNode, current):
			out.State = sshKeySyncSynced
		default:
			out.State = sshKeySyncOutdated
		}
	}
	return out
}

// ---------- 存储 ----------

type sshKeyBackend interface {
	ListUserSSHKeys(ctx context.Context, username string) ([]UserSSHKey, error)
	ListSSHKeySyncRecords(ctx context.Context, username string) ([]sshKeySyncRecord, error)
	// AddUserSSHKey 在用户级事务锁内调用 check（现有公钥数、是否重复）后写入；sync 为 true 时同一事务里
	// 给全部已绑定账号排入同步任务。返回新公钥与排入的任务数。
	AddUserSSHKey(ctx context.Context, in UserSSHKey, sync bool, now time.Time, check func(count int, duplicate bool) error) (UserSSHKey, int, error)
	DeleteUserSSHKey(ctx context.Context, username string, id int64, sync bool) (UserSSHKey, int, error)
	// QueueUserSSHKeySync 按用户当前的公钥给已绑定账号排入同步任务；nodeIDs 为空表示全部节点。
	QueueUserSSHKeySync(ctx context.Context, username string, nodeIDs []string) (int, error)
}

func (s *Server) sshKeyStorage() sshKeyBackend {
	if s.sshKeyStore != nil {
		return s.sshKeyStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

const userSSHKeyColumns = `id, billing_username, label, key_type, public_key, fingerprint_sha256, created_at, updated_at`

func scanUserSSHKey(row interface{ Scan(dest ...any) error }) (UserSSHKey, error) {
	var k UserSSHKey
	if err := row.Scan(&k.ID, &k.BillingUsername, &k.Label, &k.KeyType, &k.PublicKey, &k.Fingerprint, &k.CreatedAt, &k.UpdatedAt); err != nil {
		return UserSSHKey{}, err
	}
	k.CreatedAt = inBeijing(k.CreatedAt)
	k.UpdatedAt = inBeijing(k.UpdatedAt)
	return k, nil
}

func (s *Store) ListUserSSHKeys(ctx context.Context, username string) ([]UserSSHKey, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+userSSHKeyColumns+`
FROM user_ssh_public_keys
WHERE billing_username = $1
ORDER BY id`, strings.TrimSpace(username))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserSSHKey, 0)
	for rows.Next() {
		k, err := scanUserSSHKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) AddUserSSHKey(ctx context.Context, in UserSSHKey, sync bool, now time.Time, check func(count int, duplicate bool) error) (UserSSHKey, int, error) {
	in.BillingUsername = strings.TrimSpace(in.BillingUsername)
	if in.BillingUsername == "" {
		return UserSSHKey{}, 0, errors.New("billing_username 不能为空")
	}
	var out UserSSHKey
	queued := 0
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockSSHKeys, in.BillingUsername); err != nil {
			return err
		}
		var count int
		var duplicate bool
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(BOOL_OR(fingerprint_sha256 = $2), FALSE)
FROM user_ssh_public_keys
WHERE billing_username = $1`, in.BillingUsername, in.Fingerprint).Scan(&count, &duplicate); err != nil {
			return err
		}
		if check != nil {
			if err := check(count, duplicate); err != nil {
				return err
			}
		}
		var err error
		if out, err = scanUserSSHKey(tx.QueryRowContext(ctx, `
INSERT INTO user_ssh_public_keys(billing_username, label, key_type, public_key, fingerprint_sha256, created_at, updated_at)
VALUES($1, $2, $3, $4, $5, $6, $6)
RETURNING `+userSSHKeyColumns, in.BillingUsername, in.Label, in.KeyType, in.PublicKey, in.Fingerprint, now)); err != nil {
			return err
		}
		if sync {
			queued, err = queueUserSSHKeySyncTx(ctx, tx, in.BillingUsername, nil)
		}
		return err
	})
	if err != nil {
		return UserSSHKey{}, 0, err
	}
	return out, queued, nil
}

// DeleteUserSSHKey 删除本人的一把公钥；不存在时返回 sql.ErrNoRows。
func (s *Store) DeleteUserSSHKey(ctx context.Context, username string, id int64, sync bool) (UserSSHKey, int, error) {
	username = strings.TrimSpace(username)
	var out UserSSHKey
	queued := 0
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockSSHKeys, username); err != nil {
			return err
		}
		var err error
		if out, err = scanUserSSHKey(tx.QueryRowContext(ctx, `
DELETE FROM user_ssh_public_keys
WHERE id = $1 AND billing_username = $2
RETURNING `+userSSHKeyColumns, id, username)); err != nil {
			return err
		}
		if sync {
			queued, err = queueUserSSHKeySyncTx(ctx, tx, username, nil)
		}
		return err
	})
	if err != nil {
		return UserSSHKey{}, 0, err
	}
	return out, queued, nil
}

func (s *Store) QueueUserSSHKeySync(ctx context.Context, username string, nodeIDs []string) (int, error) {
	username = strings.TrimSpace(username)
	queued := 0
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockSSHKeys, username); err != nil {
			return err
		}
		var err error
		queued, err = queueUserSSHKeySyncTx(ctx, tx, username, nodeIDs)
		return err
	})
	return queued, err
}

func queueUserSSHKeySyncTx(ctx context.Context, tx *sql.Tx, username string, nodeIDs []string) (int, error) {
	keys := []string{} // 非 nil：没有公钥时也要下发空列表，让节点移除托管区块
	rows, err := tx.QueryContext(ctx, `SELECT public_key FROM user_ssh_public_keys WHERE billing_username = $1 ORDER BY id`, username)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			_ = rows.Close()
			return 0, err
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}

	ids := uniqTrim(nodeIDs)
	rows, err = tx.QueryContext(ctx, `
SELECT node_id, local_username
FROM user_node_accounts
WHERE billing_username = $1 AND (CARDINALITY($2::text[]) = 0 OR node_id = ANY($2::text[]))
ORDER BY node_id, local_username`, username, pq.Array(append([]string{}, ids...)))
	if err != nil {
		return 0, err
	}
	targets := make([]nodeLocalKey, 0)
	for rows.Next() {
		var t nodeLocalKey
		if err := rows.Scan(&t.NodeID, &t.LocalUsername); err != nil {
			_ = rows.Close()
			return 0, err
		}
		targets = append(targets, t)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, t := range targets {
		if _, err := queueNodeActionTx(ctx, tx, t.NodeID, t.LocalUsername, username, Action{
			Type:          sshKeySyncActionType,
			Username:      strings.TrimSpace(t.LocalUsername),
			SSHPublicKeys: keys,
			Reason:        "用户同步 SSH 公钥",
		}); err != nil {
			return 0, err
		}
	}
	return len(targets), nil
}

func sshKeysFromPayload(raw string) []string {
	var action Action
	if err := json.Unmarshal([]byte(raw), &action); err != nil {
		return nil
	}
	return action.SSHPublicKeys
}

// ListSSHKeySyncRecords 返回用户每个已绑定节点账号的同步任务情况，按节点、本地账号排序。
func (s *Store) ListSSHKeySyncRecords(ctx context.Context, username string) ([]sshKeySyncRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT una.node_id, una.local_username,
       n.last_seen_at, n.last_report_ts, n.updated_at, COALESCE(n.interval_seconds, 0),
       COALESCE(job.status, ''), COALESCE(job.last_error, ''), job.updated_at,
       COALESCE(done.billing_username = una.billing_username, FALSE), COALESCE(done.payload::text, ''), done.completed_at,
       rewritten.completed_at
FROM user_node_accounts una
LEFT JOIN nodes n ON n.node_id = una.node_id
LEFT JOIN LATERAL (
  SELECT status, last_error, updated_at
  FROM node_action_jobs
  WHERE node_id = una.node_id AND local_username = una.local_username
    AND billing_username = una.billing_username AND action_type = 'sync_ssh_keys'
  ORDER BY job_id DESC
  LIMIT 1
) job ON TRUE
LEFT JOIN LATERAL (
  SELECT billing_username, payload, completed_at
  FROM node_action_jobs
  WHERE node_id = una.node_id AND local_username = una.local_username
    AND action_type = 'sync_ssh_keys' AND status = 'succeeded'
  ORDER BY completed_at DESC, job_id DESC
  LIMIT 1
) done ON TRUE
LEFT JOIN LATERAL (
  SELECT completed_at
  FROM node_action_jobs
  WHERE node_id = una.node_id AND local_username = una.local_username
    AND action_type = 'create_local_account' AND status = 'succeeded'
    AND COALESCE(payload->>'public_key', '') <> ''
  ORDER BY completed_at DESC
  LIMIT 1
) rewritten ON TRUE
WHERE una.billing_username = $1
ORDER BY una.node_id, una.local_username
LIMIT 5000`, strings.TrimSpace(username))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	wallTime := func(v sql.NullTime) *time.Time {
		if !v.Valid {
			return nil
		}
		t := asBeijingWallTime(v.Time)
		return &t
	}
	out := make([]sshKeySyncRecord, 0)
	for rows.Next() {
		var r sshKeySyncRecord
		var lastSeen, lastReport, nodeUpdated, jobUpdated, syncedAt, rewrittenAt sql.NullTime
		var payload string
		if err := rows.Scan(
			&r.NodeID, &r.LocalUsername,
			&lastSeen, &lastReport, &nodeUpdated, &r.Node.IntervalSeconds,
			&r.JobStatus, &r.JobError, &jobUpdated,
			&r.SyncedByMe, &payload, &syncedAt, &rewrittenAt,
		); err != nil {
			return nil, err
		}
		r.Node.LastSeenAt, r.Node.LastReportTS, r.Node.UpdatedAt = lastSeen.Time, lastReport.Time, nodeUpdated.Time
		normalizeNodeHeartbeatTimes(&r.Node)
		r.JobUpdatedAt = wallTime(jobUpdated)
		r.SyncedKeys = sshKeysFromPayload(payload)
		r.SyncedAt = wallTime(syncedAt)
		r.RewrittenAt = wallTime(rewrittenAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- 接口 ----------

func (s *Server) registerUserSSHKeyRoutes(user *gin.RouterGroup) {
	user.GET("/ssh-keys", s.handleUserSSHKeysList)
	user.POST("/ssh-keys", s.handleUserSSHKeyCreate)
	user.POST("/ssh-keys/sync", s.handleUserSSHKeysSync)
	user.DELETE("/ssh-keys/:id", s.handleUserSSHKeyDelete)
}

func (s *Server) sshKeySession(c *gin.Context) (sshKeyBackend, string, bool) {
	b := s.sshKeyStorage()
	if b == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "存储未初始化"})
		return nil, "", false
	}
	me := strings.TrimSpace(c.GetString("auth_user"))
	if me == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return nil, "", false
	}
	return b, me, true
}

// handleUserSSHKeysList：GET /api/user/ssh-keys
func (s *Server) handleUserSSHKeysList(c *gin.Context) {
	b, me, ok := s.sshKeySession(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	keys, err := b.ListUserSSHKeys(ctx, me)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	records, err := b.ListSSHKeySyncRecords(ctx, me)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	current := make([]string, 0, len(keys))
	for _, k := range keys {
		current = append(current, k.PublicKey)
	}
	now := s.userWorkspaceNow()
	targets := make([]UserSSHKeySyncTarget, 0, len(records))
	for _, r := range records {
		targets = append(targets, buildSSHKeySyncTarget(r, current, now))
	}
	c.JSON(http.StatusOK, gin.H{"keys": keys, "max_keys": sshKeyMaxPerUser, "targets": targets})
}

type userSSHKeyCreateReq struct {
	Label     string `json:"label"`
	PublicKey string `json:"public_key"`
	Sync      bool   `json:"sync"`
}

// handleUserSSHKeyCreate：POST /api/user/ssh-keys
func (s *Server) handleUserSSHKeyCreate(c *gin.Context) {
	b, me, ok := s.sshKeySession(c)
	if !ok {
		return
	}
	var req userSSHKeyCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	parsed, err := parseUserSSHPublicKey(req.PublicKey)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	key, queued, err := b.AddUserSSHKey(c.Request.Context(), UserSSHKey{
		BillingUsername: me,
		Label:           sshKeyLabel(req.Label, parsed),
		KeyType:         parsed.Type,
		PublicKey:       parsed.Canonical,
		Fingerprint:     parsed.Fingerprint,
	}, req.Sync, s.userWorkspaceNow(), checkSSHKeyQuota)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	log.Printf("SSH 公钥已添加：user=%s id=%d type=%s fingerprint=%s sync_targets=%d ip=%s", me, key.ID, key.KeyType, key.Fingerprint, queued, c.ClientIP())
	c.JSON(http.StatusOK, gin.H{"ok": true, "key": key, "queued": queued})
}

// handleUserSSHKeyDelete：DELETE /api/user/ssh-keys/:id[?sync=1]
func (s *Server) handleUserSSHKeyDelete(c *gin.Context) {
	b, me, ok := s.sshKeySession(c)
	if !ok {
		return
	}
	id, ok := parseWorkspaceID(c, "id")
	if !ok {
		return
	}
	sync := parseSettingBool(c.Query("sync"), false)
	key, queued, err := b.DeleteUserSSHKey(c.Request.Context(), me, id, sync)
	if err != nil {
		writeWorkspaceError(c, err, "公钥不存在")
		return
	}
	log.Printf("SSH 公钥已删除：user=%s id=%d type=%s fingerprint=%s sync_targets=%d ip=%s", me, key.ID, key.KeyType, key.Fingerprint, queued, c.ClientIP())
	c.JSON(http.StatusOK, gin.H{"ok": true, "queued": queued})
}

type userSSHKeysSyncReq struct {
	NodeIDs []string `json:"node_ids"`
}

// handleUserSSHKeysSync：POST /api/user/ssh-keys/sync
func (s *Server) handleUserSSHKeysSync(c *gin.Context) {
	b, me, ok := s.sshKeySession(c)
	if !ok {
		return
	}
	var req userSSHKeysSyncReq
	if !bindOptionalWorkspaceJSON(c, &req) {
		return
	}
	ctx := c.Request.Context()
	records, err := b.ListSSHKeySyncRecords(ctx, me)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(records) == 0 {
		writeWorkspaceError(c, errSSHKeyNoTargets, "")
		return
	}
	bound := make(map[string]bool, len(records))
	for _, r := range records {
		bound[strings.TrimSpace(r.NodeID)] = true
	}
	nodeIDs := uniqTrim(req.NodeIDs)
	for _, id := range nodeIDs {
		if !bound[id] {
			writeWorkspaceError(c, errUserNodeNotMapped, "")
			return
		}
	}
	queued, err := b.QueueUserSSHKeySync(ctx, me, nodeIDs)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	if queued == 0 {
		writeWorkspaceError(c, errSSHKeyNoTargets, "")
		return
	}
	log.Printf("SSH 公钥同步已排入：user=%s targets=%d nodes=%s ip=%s", me, queued, strings.Join(nodeIDs, ","), c.ClientIP())
	c.JSON(http.StatusOK, gin.H{"ok": true, "queued": queued})
}
