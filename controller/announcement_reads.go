package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type AnnouncementReadStatus struct {
	LatestAnnouncementID   int        `json:"latest_announcement_id"`
	LatestCreatedAt        *time.Time `json:"latest_created_at,omitempty"`
	LastSeenAnnouncementID int        `json:"last_seen_announcement_id"`
	HasUnread              bool       `json:"has_unread"`
	UnreadCount            int        `json:"unread_count"`
}

func normalizeAnnouncementAccountRole(role string) string {
	switch strings.TrimSpace(strings.ToLower(role)) {
	case "admin":
		return "admin"
	case "power_user":
		return "power_user"
	case "user":
		return "user"
	default:
		return ""
	}
}

func (s *Store) GetAnnouncementReadStatus(ctx context.Context, role string, username string) (AnnouncementReadStatus, error) {
	var out AnnouncementReadStatus
	role = normalizeAnnouncementAccountRole(role)
	username = strings.TrimSpace(username)
	if role == "" || username == "" {
		return out, errors.New("账号信息无效")
	}

	var latestID int
	var latestCreatedAt sql.NullTime
	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(MAX(announcement_id), 0), MAX(created_at)
FROM announcements`).Scan(&latestID, &latestCreatedAt); err != nil {
		return out, err
	}
	out.LatestAnnouncementID = latestID
	if latestCreatedAt.Valid {
		t := latestCreatedAt.Time
		out.LatestCreatedAt = &t
	}

	var seenID int
	err := s.db.QueryRowContext(ctx, `
SELECT last_seen_announcement_id
FROM account_announcement_reads
WHERE role = $1 AND username = $2`, role, username).Scan(&seenID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if seenID < 0 {
		seenID = 0
	}
	out.LastSeenAnnouncementID = seenID
	out.HasUnread = latestID > 0 && latestID > seenID
	if out.HasUnread {
		if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM announcements WHERE announcement_id > $1`, seenID).Scan(&out.UnreadCount); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Store) MarkAnnouncementRead(ctx context.Context, role string, username string, announcementID int) (int, error) {
	role = normalizeAnnouncementAccountRole(role)
	username = strings.TrimSpace(username)
	if role == "" || username == "" {
		return 0, errors.New("账号信息无效")
	}

	var latestID int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(announcement_id), 0) FROM announcements`).Scan(&latestID); err != nil {
		return 0, err
	}
	targetID := announcementID
	if targetID <= 0 || targetID > latestID {
		targetID = latestID
	}
	if targetID <= 0 {
		return 0, nil
	}

	var storedID int
	err := s.db.QueryRowContext(ctx, `
INSERT INTO account_announcement_reads(role, username, last_seen_announcement_id, updated_at)
VALUES ($1, $2, $3, NOW())
ON CONFLICT (role, username) DO UPDATE
SET last_seen_announcement_id = GREATEST(account_announcement_reads.last_seen_announcement_id, EXCLUDED.last_seen_announcement_id),
    updated_at = NOW()
RETURNING last_seen_announcement_id`, role, username, targetID).Scan(&storedID)
	if err != nil {
		return 0, err
	}
	return storedID, nil
}

func (s *Server) handleAnnouncementStatusGet(c *gin.Context) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	status, err := s.store.GetAnnouncementReadStatus(c.Request.Context(), role, username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, status)
}

func (s *Server) handleAnnouncementMarkSeen(c *gin.Context) {
	role := strings.TrimSpace(c.GetString("auth_role"))
	username := strings.TrimSpace(c.GetString("auth_user"))
	var req struct {
		AnnouncementID int `json:"announcement_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	seenID, err := s.store.MarkAnnouncementRead(c.Request.Context(), role, username, req.AnnouncementID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":                        true,
		"last_seen_announcement_id": seenID,
	})
}
