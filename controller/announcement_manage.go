package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 公告的编辑、置顶与排序；发布与删除在 api.go，已读状态在 announcement_reads.go。
// 只有发布会推送 user.announcement.published，这里的操作都不推送。

const (
	maxAnnouncementTitleRunes = 200 // announcements.title 是 VARCHAR(200)
	maxAnnouncementSortOrder  = 1_000_000

	// announcementColumns 与 scanAnnouncement 逐列对应；附件内容只在下载时读取。
	announcementColumns = `announcement_id, title, content, pinned, sort_order,
       attachment_filename, attachment_content_type, attachment_size_bytes, attachment_sha256,
       created_by, created_at, updated_at`

	// announcementDisplayOrder：置顶在前；同组内 sort_order 大的在前，相同时新发布的在前。
	announcementDisplayOrder = `pinned DESC, sort_order DESC, created_at DESC, announcement_id DESC`
)

func scanAnnouncement(row rowScanner, extra ...any) (Announcement, error) {
	var a Announcement
	dest := append([]any{
		&a.AnnouncementID, &a.Title, &a.Content, &a.Pinned, &a.SortOrder,
		&a.AttachmentFilename, &a.AttachmentContentType, &a.AttachmentSizeBytes, &a.AttachmentSHA256,
		&a.CreatedBy, &a.CreatedAt, &a.UpdatedAt,
	}, extra...)
	if err := row.Scan(dest...); err != nil {
		return Announcement{}, err
	}
	normalizeAnnouncementTimes(&a)
	return a, nil
}

// ---------- 编辑与置顶 ----------

// AnnouncementPatch 中为 nil 的字段保持原值。
type AnnouncementPatch struct {
	Title     *string `json:"title"`
	Content   *string `json:"content"`
	Pinned    *bool   `json:"pinned"`
	SortOrder *int    `json:"sort_order"`
}

// normalize 去掉标题与正文的首尾空白并校验；一个字段都没有时也返回错误。
func (p *AnnouncementPatch) normalize() error {
	if p.Title == nil && p.Content == nil && p.Pinned == nil && p.SortOrder == nil {
		return errors.New("没有要修改的内容")
	}
	if p.Title != nil {
		title := strings.TrimSpace(*p.Title)
		if title == "" {
			return errors.New("标题不能为空")
		}
		if utf8.RuneCountInString(title) > maxAnnouncementTitleRunes {
			return fmt.Errorf("标题不能超过 %d 个字符", maxAnnouncementTitleRunes)
		}
		p.Title = &title
	}
	if p.Content != nil {
		content := strings.TrimSpace(*p.Content)
		if content == "" {
			return errors.New("正文不能为空")
		}
		p.Content = &content
	}
	if p.SortOrder != nil && (*p.SortOrder < -maxAnnouncementSortOrder || *p.SortOrder > maxAnnouncementSortOrder) {
		return fmt.Errorf("sort_order 须在 -%d 到 %d 之间", maxAnnouncementSortOrder, maxAnnouncementSortOrder)
	}
	return nil
}

// UpdateAnnouncement 修改 patch 中给出的字段，返回修改前后的公告；公告不存在时返回 sql.ErrNoRows。
// 置顶与取消置顶不改 sort_order，因此置顶后再取消会回到原来的位置。
func (s *Store) UpdateAnnouncement(ctx context.Context, id int, patch AnnouncementPatch) (before, after Announcement, err error) {
	if id <= 0 {
		return before, after, errors.New("id 不合法")
	}
	if err := patch.normalize(); err != nil {
		return before, after, err
	}
	// 读旧值与更新放在一条语句里：表锁先于行锁取得，不会与 ReorderAnnouncements 的 LOCK TABLE 互相等待。
	var oldTitle, oldContent string
	var oldPinned bool
	var oldSortOrder int
	after, err = scanAnnouncement(s.db.QueryRowContext(ctx, `
WITH previous AS (
  SELECT announcement_id AS id, title AS old_title, content AS old_content, pinned AS old_pinned, sort_order AS old_sort_order
  FROM announcements
  WHERE announcement_id = $1
  FOR UPDATE
)
UPDATE announcements
SET title = COALESCE($2, title),
    content = COALESCE($3, content),
    pinned = COALESCE($4, pinned),
    sort_order = COALESCE($5, sort_order),
    updated_at = NOW()
FROM previous
WHERE announcement_id = previous.id
RETURNING `+announcementColumns+`, old_title, old_content, old_pinned, old_sort_order`,
		id, patch.Title, patch.Content, patch.Pinned, patch.SortOrder), &oldTitle, &oldContent, &oldPinned, &oldSortOrder)
	if err != nil {
		return before, after, err
	}
	before = after
	before.Title, before.Content, before.Pinned, before.SortOrder = oldTitle, oldContent, oldPinned, oldSortOrder
	return before, after, nil
}

func (s *Server) handleAnnouncementUpdate(c *gin.Context) {
	id, err := strconv.Atoi(strings.TrimSpace(c.Param("id")))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id 不合法"})
		return
	}
	var patch AnnouncementPatch
	if err := c.ShouldBindJSON(&patch); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := patch.normalize(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	before, after, err := s.store.UpdateAnnouncement(c.Request.Context(), id, patch)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		contentChanged := before.Content != after.Content
		e.Before = gin.H{"title": before.Title, "pinned": before.Pinned, "sort_order": before.SortOrder}
		e.After = gin.H{"title": after.Title, "pinned": after.Pinned, "sort_order": after.SortOrder, "content_changed": contentChanged}
		e.Summary = fmt.Sprintf("title=%s pinned=%t sort_order=%d content_changed=%t", after.Title, after.Pinned, after.SortOrder, contentChanged)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "announcement": after})
}

// ---------- 排序 ----------

var errAnnouncementOrderInvalid = errors.New("announcement_ids 须为不重复的公告 ID")

type announcementPosition struct {
	id     int
	pinned bool
}

// rearrangeAnnouncements 返回重排后的全部公告 ID，current 为当前展示顺序。
// 置顶与未置顶各自成组，ids 中的公告只在本组内换位：它们占用的仍是原来那几个位置，未列出的公告不动。
// 因此 ids 可以是一组、几条，也可以是完整列表。
func rearrangeAnnouncements(current []announcementPosition, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, errAnnouncementOrderInvalid
	}
	pinnedByID := make(map[int]bool, len(current))
	for _, a := range current {
		pinnedByID[a.id] = a.pinned
	}
	listed := make(map[int]bool, len(ids))
	queue := map[bool][]int{}
	for _, id := range ids {
		if id <= 0 || listed[id] {
			return nil, errAnnouncementOrderInvalid
		}
		listed[id] = true
		pinned, ok := pinnedByID[id]
		if !ok {
			return nil, sql.ErrNoRows
		}
		queue[pinned] = append(queue[pinned], id)
	}
	out := make([]int, 0, len(current))
	for _, a := range current {
		id := a.id
		if listed[id] {
			id = queue[a.pinned][0]
			queue[a.pinned] = queue[a.pinned][1:]
		}
		out = append(out, id)
	}
	return out, nil
}

// ReorderAnnouncements 按 rearrangeAnnouncements 的规则重排，再把全部公告从上到下改写为 N…1，
// 之后的顺序只由 sort_order 决定。返回重排前后的完整顺序；任一 ID 不存在时返回 sql.ErrNoRows，不做改动。
func (s *Store) ReorderAnnouncements(ctx context.Context, ids []int) (before, after []int, err error) {
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		// 挡住同时进行的发布、编辑与排序；读取不受影响。
		if _, err := tx.ExecContext(ctx, `LOCK TABLE announcements IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		current, err := listAnnouncementPositionsTx(ctx, tx)
		if err != nil {
			return err
		}
		if after, err = rearrangeAnnouncements(current, ids); err != nil {
			return err
		}
		before = make([]int, 0, len(current))
		for _, a := range current {
			before = append(before, a.id)
		}
		_, err = tx.ExecContext(ctx, `
UPDATE announcements a
SET sort_order = cardinality($1::int[]) + 1 - o.position
FROM unnest($1::int[]) WITH ORDINALITY AS o(announcement_id, position)
WHERE a.announcement_id = o.announcement_id
  AND a.sort_order <> cardinality($1::int[]) + 1 - o.position`, pq.Array(after))
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

func listAnnouncementPositionsTx(ctx context.Context, tx *sql.Tx) ([]announcementPosition, error) {
	rows, err := tx.QueryContext(ctx, `SELECT announcement_id, pinned FROM announcements ORDER BY `+announcementDisplayOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]announcementPosition, 0)
	for rows.Next() {
		var a announcementPosition
		if err := rows.Scan(&a.id, &a.pinned); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Server) handleAnnouncementsReorder(c *gin.Context) {
	var req struct {
		AnnouncementIDs []int `json:"announcement_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	before, after, err := s.store.ReorderAnnouncements(c.Request.Context(), req.AnnouncementIDs)
	switch {
	case errors.Is(err, errAnnouncementOrderInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	case errors.Is(err, sql.ErrNoRows):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before = gin.H{"order": before}
		e.After = gin.H{"order": after}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "announcement_ids": after})
}
