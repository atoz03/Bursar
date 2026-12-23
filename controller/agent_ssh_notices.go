package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// SSH 登录提醒：节点 Agent 定期取回本节点已绑定账号的未读个人消息，渲染成横幅，用户登录节点时显示
// （node-agent/ssh_notices.go）。
//   - GET /api/agent/ssh-notices?node_id=60001（X-Agent-Token）
//
// 接口只读：不写库，不改变消息的已读状态，HA 备机上行为相同。带 ETag，内容不变时返回 304。

const (
	agentSSHNoticeMaxItems     = 5   // 每个账号最多返回的消息条数，其余只计入 unread_count
	agentSSHNoticeBodyMaxRunes = 300 // 横幅里正文只显示约两行，不必传全文
)

// AgentSSHNotice 是横幅里的一条未读消息。
type AgentSSHNotice struct {
	ID        int64     `json:"id"`
	Priority  string    `json:"priority"`
	EventType string    `json:"event_type"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	LinkPath  string    `json:"link_path"`
	CreatedAt time.Time `json:"created_at"`
}

// AgentSSHNoticeUser 是节点上一个本地账号的未读消息，紧急的在前，同级按时间倒序。
type AgentSSHNoticeUser struct {
	LocalUsername      string `json:"local_username"`
	Lang               string `json:"lang,omitempty"`
	UnreadCount        int    `json:"unread_count"`
	HasRealtimeChannel bool   `json:"has_realtime_channel"`
	// 绑定了常用通知邮箱；与 HasRealtimeChannel 都为 false 时，横幅提示去绑定。
	HasNotificationEmail bool             `json:"has_notification_email"`
	Notices              []AgentSSHNotice `json:"notices"`
}

type AgentSSHNoticesResponse struct {
	NodeID        string               `json:"node_id"`
	PublicBaseURL string               `json:"public_base_url"`
	GeneratedAt   time.Time            `json:"generated_at"`
	Users         []AgentSSHNoticeUser `json:"users"`
	// Banner 是集群级动态 SSH 登录横幅（ssh_banner.go）；旧版控制器不返回该字段。
	Banner *AgentSSHBanner `json:"banner,omitempty"`
}

type sshNoticeBackend interface {
	// ListNodeSSHNotices 返回节点上有未读个人消息的已绑定账号，按本地用户名排序。
	ListNodeSSHNotices(ctx context.Context, nodeID string) ([]AgentSSHNoticeUser, error)
}

func (s *Server) sshNoticeStorage() sshNoticeBackend {
	if s.sshNoticeStore != nil {
		return s.sshNoticeStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

// ListNodeSSHNotices 只包含能在网页上读到个人消息的角色。超级管理员没有个人消息页，没有平台账号的用户名无法登录，
// 两者的未读记录都没有途径标为已读，横幅会一直留在节点上。
func (s *Store) ListNodeSSHNotices(ctx context.Context, nodeID string) ([]AgentSSHNoticeUser, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
WITH bound AS (
  SELECT a.local_username, a.billing_username AS username,
         `+notificationRoleSQL("a.billing_username")+` AS role,
         COALESCE(ua.real_name, '') AS real_name
  FROM user_node_accounts a
  LEFT JOIN user_accounts ua ON ua.username = a.billing_username
  WHERE a.node_id = $1
), unread AS (
  SELECT n.id, n.username, n.priority, n.event_type, n.title, LEFT(n.body, $3) AS body, n.link_path, n.data_json, n.created_at,
         COUNT(*) OVER (PARTITION BY n.username) AS unread_count,
         ROW_NUMBER() OVER (
           PARTITION BY n.username
           ORDER BY CASE n.priority WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END,
                    n.created_at DESC, n.id DESC
         ) AS position
  FROM user_notifications n
  WHERE n.read_at IS NULL AND n.username IN (SELECT username FROM bound)
)
SELECT b.local_username, b.real_name, u.unread_count, `+realtimeChannelSQL("b.username", "b.role")+`, `+notificationEmailBoundSQL("b.username")+`,
       u.id, u.priority, u.event_type, u.title, u.body, u.link_path, u.data_json, u.created_at
FROM bound b
JOIN unread u ON u.username = b.username AND u.position <= $2
WHERE b.role IN ('user', 'power_user')
ORDER BY b.local_username, u.position`, nodeID, agentSSHNoticeMaxItems, agentSSHNoticeBodyMaxRunes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AgentSSHNoticeUser, 0)
	for rows.Next() {
		var u AgentSSHNoticeUser
		var n AgentSSHNotice
		var realName string
		var dataRaw []byte
		if err := rows.Scan(&u.LocalUsername, &realName, &u.UnreadCount, &u.HasRealtimeChannel, &u.HasNotificationEmail,
			&n.ID, &n.Priority, &n.EventType, &n.Title, &n.Body, &n.LinkPath, &dataRaw, &n.CreatedAt); err != nil {
			return nil, err
		}
		if prefersEnglishNotice(realName) {
			u.Lang = "en"
			if containsHan(n.Title) || containsHan(n.Body) {
				var data map[string]any
				if len(dataRaw) > 0 {
					_ = json.Unmarshal(dataRaw, &data)
				}
				n.Title, n.Body = localizeNotificationToEnglish(n.EventType, n.Title, n.Body, data)
			}
		}
		n.CreatedAt = inBeijing(n.CreatedAt)
		if len(out) == 0 || out[len(out)-1].LocalUsername != u.LocalUsername {
			out = append(out, u)
		}
		last := &out[len(out)-1]
		last.Notices = append(last.Notices, n)
	}
	return out, rows.Err()
}

// handleAgentSSHNotices：GET /api/agent/ssh-notices?node_id=60001
func (s *Server) handleAgentSSHNotices(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Query("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id 不能为空"})
		return
	}
	if !s.authorizeAgentNode(c, nodeID) {
		return
	}
	backend := s.sshNoticeStorage()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	now := time.Now
	if s.sshNoticeClock != nil {
		now = s.sshNoticeClock
	} else if s.holidayClock != nil {
		now = s.holidayClock
	}
	current := now()

	users, err := backend.ListNodeSSHNotices(c.Request.Context(), nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取 SSH 登录提醒失败: " + err.Error()})
		return
	}
	banner, err := s.sshBannerForAgent(c.Request.Context(), current)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取 SSH 登录横幅失败: " + err.Error()})
		return
	}
	resp := AgentSSHNoticesResponse{NodeID: nodeID, PublicBaseURL: s.cfg.PublicBaseURL, Users: users, Banner: banner}
	if resp.Users == nil {
		resp.Users = []AgentSSHNoticeUser{}
	}
	// ETag 不计 generated_at，否则每次请求都算有变化，永远得不到 304。
	// 横幅设置与当前生效的节假日活动都在 resp 里，变化时 ETag 随之改变。
	content, err := json.Marshal(resp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	sum := sha256.Sum256(content)
	resp.GeneratedAt = inBeijing(current)
	body, err := json.Marshal(resp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Cache-Control", "private, no-cache")
	c.Header("ETag", `W/"`+hex.EncodeToString(sum[:16])+`"`)
	http.ServeContent(c.Writer, c.Request, "", time.Time{}, bytes.NewReader(body))
}
