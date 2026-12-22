-- 0103_announcement_sort_order.sql：公告自定义排序（可重复执行）。

-- 公告依次按 pinned、sort_order、created_at、announcement_id 降序展示：置顶在前，同组内 sort_order 大的在前；
-- 默认都是 0，此时仍按发布时间排列。updated_at 从 0011 建表起就有，编辑时更新，这里不再添加。
ALTER TABLE announcements
    ADD COLUMN IF NOT EXISTS sort_order INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_announcements_display_order
    ON announcements(pinned DESC, sort_order DESC, created_at DESC, announcement_id DESC);
