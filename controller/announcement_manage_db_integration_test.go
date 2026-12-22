package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// announcementFixture 只看本用例发布的公告：测试库由全部用例共用，其他公告不计入。
type announcementFixture struct {
	*notifyIntegration
	admin  wsAuth
	prefix string
	audits *auditRecorder
}

func newAnnouncementFixture(t *testing.T) *announcementFixture {
	t.Helper()
	n := newNotifyIntegration(t)
	f := &announcementFixture{notifyIntegration: n, prefix: "it-" + n.suffix + "-", audits: &auditRecorder{}}
	n.srv.auditSink = f.audits.record
	admin := "itanz" + n.suffix
	n.exec(`INSERT INTO admin_accounts(username, password_hash) VALUES ($1, 'x')`, admin)
	t.Cleanup(func() {
		n.exec(`DELETE FROM announcements WHERE title LIKE $1`, f.prefix+"%")
		n.exec(`DELETE FROM admin_accounts WHERE username=$1`, admin)
	})
	f.admin = n.sessionFor(admin, "admin")
	return f
}

func (f *announcementFixture) publish(name string, pinned bool) int {
	f.t.Helper()
	f.mustCall(http.MethodPost, "/api/admin/announcements", f.admin, map[string]any{"title": f.prefix + name, "content": "正文 " + name, "pinned": pinned}, http.StatusOK, "", nil)
	return f.count(`SELECT announcement_id FROM announcements WHERE title=$1`, f.prefix+name)
}

func (f *announcementFixture) list() []Announcement {
	f.t.Helper()
	var resp struct {
		Announcements []Announcement `json:"announcements"`
	}
	f.mustCall(http.MethodGet, "/api/announcements?limit=1000", wsAuth{}, nil, http.StatusOK, "", &resp)
	return slices.DeleteFunc(resp.Announcements, func(a Announcement) bool { return !strings.HasPrefix(a.Title, f.prefix) })
}

func (f *announcementFixture) find(id int) Announcement {
	f.t.Helper()
	for _, a := range f.list() {
		if a.AnnouncementID == id {
			return a
		}
	}
	f.t.Fatalf("列表中没有公告 %d", id)
	return Announcement{}
}

func (f *announcementFixture) expectOrder(when string, want ...string) {
	f.t.Helper()
	got := make([]string, 0)
	for _, a := range f.list() {
		got = append(got, strings.TrimPrefix(a.Title, f.prefix))
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("%s：顺序 %v，期望 %v", when, got, want)
	}
}

func (f *announcementFixture) patch(id int, body map[string]any) Announcement {
	f.t.Helper()
	var resp struct {
		Announcement Announcement `json:"announcement"`
	}
	f.mustCall(http.MethodPatch, fmt.Sprintf("/api/admin/announcements/%d", id), f.admin, body, http.StatusOK, "", &resp)
	return resp.Announcement
}

func (f *announcementFixture) reorder(ids ...int) []int {
	f.t.Helper()
	var resp struct {
		AnnouncementIDs []int `json:"announcement_ids"`
	}
	f.mustCall(http.MethodPost, "/api/admin/announcements/reorder", f.admin, map[string]any{"announcement_ids": ids}, http.StatusOK, "", &resp)
	return resp.AnnouncementIDs
}

// 从没有 sort_order 的旧表升级：已有公告得到 0，仍按发布时间排列；重复执行不报错。全程在事务里，结束后回滚。
func TestIntegrationMigration0103UpgradesAndIsIdempotent(t *testing.T) {
	store := openIntegrationStore(t)
	dir, err := resolveMigrationDir("")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "0103_announcement_sort_order.sql"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`ALTER TABLE announcements DROP COLUMN sort_order`, // 含有该列的索引一并删除
		`DELETE FROM announcements`,
		`INSERT INTO announcements(title, content, pinned, created_at) VALUES
		   ('旧', 'x', FALSE, '2026-01-01'), ('新', 'x', FALSE, '2026-03-01'), ('旧置顶', 'x', TRUE, '2025-01-01')`,
		string(raw),
		string(raw),
	} {
		if _, err := tx.Exec(q); err != nil {
			t.Fatalf("%.60s：%v", q, err)
		}
	}
	var order, columnType, nullable, indexDef string
	if err := tx.QueryRow(`
SELECT
  (SELECT string_agg(title || '=' || sort_order, ' ' ORDER BY `+announcementDisplayOrder+`) FROM announcements),
  (SELECT data_type FROM information_schema.columns WHERE table_name='announcements' AND column_name='sort_order'),
  (SELECT is_nullable FROM information_schema.columns WHERE table_name='announcements' AND column_name='sort_order'),
  (SELECT indexdef FROM pg_indexes WHERE indexname='idx_announcements_display_order')`).Scan(&order, &columnType, &nullable, &indexDef); err != nil {
		t.Fatal(err)
	}
	if order != "旧置顶=0 新=0 旧=0" || columnType != "integer" || nullable != "NO" {
		t.Fatalf("升级后：%q，%s，nullable=%s", order, columnType, nullable)
	}
	if !strings.Contains(indexDef, "(pinned DESC, sort_order DESC, created_at DESC, announcement_id DESC)") {
		t.Fatalf("索引：%s", indexDef)
	}
}

func TestIntegrationAnnouncementPinAndEdit(t *testing.T) {
	f := newAnnouncementFixture(t)
	a, b, c := f.publish("a", false), f.publish("b", false), f.publish("c", false)
	f.expectOrder("新发布的在前", "c", "b", "a")

	// 置顶与取消置顶；取消后回到原来的位置。
	if got := f.patch(a, map[string]any{"pinned": true}); !got.Pinned || got.AnnouncementID != a || got.Title != f.prefix+"a" || got.Content != "正文 a" {
		t.Fatalf("置顶返回值：%+v", got)
	}
	f.expectOrder("置顶 a", "a", "c", "b")
	f.patch(b, map[string]any{"pinned": true})
	f.expectOrder("再置顶 b", "b", "a", "c")
	f.patch(a, map[string]any{"pinned": false})
	f.patch(b, map[string]any{"pinned": false})
	f.expectOrder("全部取消置顶", "c", "b", "a")

	// 编辑只改给出的字段，更新 updated_at；发布时间、发布人与附件不变。
	f.exec(`UPDATE announcements SET created_at = NOW() - INTERVAL '2 days', updated_at = NOW() - INTERVAL '2 days',
	  attachment_filename='plan.pdf', attachment_content_type='application/pdf', attachment_size_bytes=3, attachment_sha256='abc', attachment_data='\x010203'
	  WHERE announcement_id=$1`, b)
	before := f.find(b)
	got := f.patch(b, map[string]any{"title": "  " + f.prefix + "b2 ", "content": "\n**新正文**\n"})
	if got.Title != f.prefix+"b2" || got.Content != "**新正文**" || got.Pinned || got.SortOrder != before.SortOrder {
		t.Fatalf("编辑返回值：%+v", got)
	}
	if !got.CreatedAt.Equal(before.CreatedAt) || got.CreatedBy != before.CreatedBy || got.AttachmentFilename != "plan.pdf" || got.AttachmentSizeBytes != 3 || got.AttachmentSHA256 != "abc" {
		t.Fatalf("编辑不应改动其他字段：%+v → %+v", before, got)
	}
	if time.Since(before.UpdatedAt) < 47*time.Hour || time.Since(got.UpdatedAt).Abs() > time.Minute {
		t.Fatalf("updated_at：%v → %v", before.UpdatedAt, got.UpdatedAt)
	}
	if stored := f.find(b); stored != got {
		t.Fatalf("返回值与列表不一致：%+v / %+v", got, stored)
	}
	if code, raw := f.call(http.MethodGet, fmt.Sprintf("/api/announcements/%d/attachment", b), wsAuth{}, nil); code != http.StatusOK || string(raw) != "\x01\x02\x03" {
		t.Fatalf("附件：%d %q", code, raw)
	}

	// 直接设置 sort_order，0 与负数都是有效值。
	f.exec(`UPDATE announcements SET created_at = NOW() WHERE announcement_id=$1`, b)
	f.expectOrder("b 的发布时间改回最新", "b2", "c", "a")
	f.patch(a, map[string]any{"sort_order": 5})
	f.expectOrder("a 的 sort_order 更大", "a", "b2", "c")
	f.patch(a, map[string]any{"sort_order": 0})
	f.patch(b, map[string]any{"sort_order": -1})
	f.expectOrder("b 的 sort_order 更小", "c", "a", "b2")

	// 不合法的请求不产生改动。
	stable := f.list()
	path := fmt.Sprintf("/api/admin/announcements/%d", c)
	for _, body := range []map[string]any{
		{}, {"title": " "}, {"content": ""}, {"title": strings.Repeat("长", 201)}, {"sort_order": 1_000_001}, {"pinned": "yes"}, {"pinned": true, "content": " "},
	} {
		f.mustCall(http.MethodPatch, path, f.admin, body, http.StatusBadRequest, "", nil)
	}
	f.mustCall(http.MethodPatch, "/api/admin/announcements/2147483647", f.admin, map[string]any{"pinned": true}, http.StatusNotFound, "", nil)
	if !slices.Equal(f.list(), stable) {
		t.Fatalf("不合法的请求改动了公告：%+v → %+v", stable, f.list())
	}
}

func TestIntegrationAnnouncementReorder(t *testing.T) {
	f := newAnnouncementFixture(t)
	p1, p2, p3 := f.publish("p1", true), f.publish("p2", true), f.publish("p3", true)
	u1, u2, u3 := f.publish("u1", false), f.publish("u2", false), f.publish("u3", false)
	f.expectOrder("初始", "p3", "p2", "p1", "u3", "u2", "u1")
	f.exec(`UPDATE announcements SET updated_at = NOW() - INTERVAL '2 days' WHERE title LIKE $1`, f.prefix+"%")

	f.reorder(u2, u3)
	f.expectOrder("u2 上移", "p3", "p2", "p1", "u2", "u3", "u1")
	f.reorder(p1, p3, p2)
	f.expectOrder("重排置顶组", "p1", "p3", "p2", "u2", "u3", "u1")
	f.reorder(u1, p2, u2, p1, u3, p3)
	f.expectOrder("完整列表，未置顶写在前面", "p2", "p1", "p3", "u1", "u2", "u3")

	// 每条公告的 sort_order 各不相同，并与展示顺序一致；排序不算编辑。
	last := 1 << 30
	for _, a := range f.list() {
		if a.SortOrder >= last || a.SortOrder < 1 {
			t.Fatalf("sort_order 应严格递减：%s=%d，上一条 %d", a.Title, a.SortOrder, last)
		}
		last = a.SortOrder
		if time.Since(a.UpdatedAt) < 47*time.Hour {
			t.Fatalf("排序不应更新 updated_at：%s %v", a.Title, a.UpdatedAt)
		}
	}

	// 排过序之后，取消置顶落在未置顶组最前，新发布的仍排在本组最前。
	f.patch(p3, map[string]any{"pinned": false})
	f.expectOrder("取消置顶 p3", "p2", "p1", "p3", "u1", "u2", "u3")
	f.publish("u4", false)
	f.publish("p4", true)
	f.expectOrder("新发布的在本组最前", "p4", "p2", "p1", "u4", "p3", "u1", "u2", "u3")

	// 不合法的请求不改动任何一条。
	f.mustCall(http.MethodDelete, fmt.Sprintf("/api/admin/announcements/%d", u3), f.admin, nil, http.StatusOK, "", nil)
	stable := f.list()
	for _, tc := range []struct {
		body map[string]any
		code int
	}{
		{map[string]any{}, http.StatusBadRequest},
		{map[string]any{"announcement_ids": []int{}}, http.StatusBadRequest},
		{map[string]any{"announcement_ids": []int{u1, u2, u1}}, http.StatusBadRequest},
		{map[string]any{"announcement_ids": []int{u1, -2}}, http.StatusBadRequest},
		{map[string]any{"announcement_ids": "1,2"}, http.StatusBadRequest},
		{map[string]any{"announcement_ids": []int{u2, u1, u3}}, http.StatusNotFound}, // u3 已删除
	} {
		f.mustCall(http.MethodPost, "/api/admin/announcements/reorder", f.admin, tc.body, tc.code, "", nil)
	}
	if !slices.Equal(f.list(), stable) {
		t.Fatalf("失败的排序改动了公告：%+v → %+v", stable, f.list())
	}
}

func TestIntegrationAnnouncementManageAudit(t *testing.T) {
	f := newAnnouncementFixture(t)
	a, b := f.publish("a", false), f.publish("b", false)
	take := func() AdminAuditEntry {
		t.Helper()
		e := f.audits.only(t)
		f.audits.entries = nil
		return e
	}
	f.audits.entries = nil

	f.patch(a, map[string]any{"pinned": true, "content": "不进入审计的正文"})
	e := take()
	if e.Action != "announcement.update" || e.TargetID != fmt.Sprint(a) || e.Status != auditStatusOK || e.Actor != "itanz"+f.suffix ||
		e.Summary != "title="+f.prefix+"a pinned=true sort_order=0 content_changed=true" {
		t.Fatalf("编辑审计：%+v", e)
	}
	if before := auditJSONMap(t, e.Before); before["pinned"] != false || before["title"] != f.prefix+"a" {
		t.Fatalf("编辑前：%v", before)
	}
	if after := fmt.Sprintf("%s", e.After); !strings.Contains(after, `"pinned":true`) || strings.Contains(after, "不进入审计的正文") {
		t.Fatalf("编辑后：%s", after)
	}
	f.patch(a, map[string]any{"pinned": false})
	if e := take(); !strings.HasSuffix(e.Summary, "pinned=false sort_order=0 content_changed=false") {
		t.Fatalf("取消置顶审计：%+v", e)
	}

	order := f.reorder(a, b)
	e = take()
	if e.Action != "announcement.reorder" || e.Status != auditStatusOK || e.Summary != fmt.Sprintf("announcement_ids=%d,%d", a, b) {
		t.Fatalf("排序审计：%+v", e)
	}
	before, after := auditJSONMap(t, e.Before)["order"].([]any), auditJSONMap(t, e.After)["order"].([]any)
	if len(before) != len(order) || len(after) != len(order) || fmt.Sprint(before) == fmt.Sprint(after) {
		t.Fatalf("排序前后：%v → %v，返回 %v", before, after, order)
	}
}

func TestIntegrationAnnouncementManageAccess(t *testing.T) {
	f := newAnnouncementFixture(t)
	a, b := f.publish("a", false), f.publish("b", false)
	_, userAuth := f.platformUser("itanu", "")
	_, powerAuth := f.powerUser("itanp", true, true)
	stable := f.list()
	for name, tc := range map[string]struct {
		auth wsAuth
		code int
	}{
		"未登录":     {wsAuth{}, http.StatusUnauthorized},
		"普通用户":    {userAuth, http.StatusUnauthorized},
		"高级用户":    {powerAuth, http.StatusForbidden},
		"缺少 CSRF": {wsAuth{cookie: f.admin.cookie}, http.StatusForbidden},
	} {
		for path, body := range map[string]map[string]any{
			fmt.Sprintf("PATCH /api/admin/announcements/%d", a): {"pinned": true},
			"POST /api/admin/announcements/reorder":             {"announcement_ids": []int{a, b}},
		} {
			method, target, _ := strings.Cut(path, " ")
			if code, raw := f.call(method, target, tc.auth, body); code != tc.code {
				t.Fatalf("%s %s：%d %s，期望 %d", name, path, code, raw, tc.code)
			}
		}
	}
	if !slices.Equal(f.list(), stable) {
		t.Fatal("无权限的请求改动了公告")
	}
}

// 只有发布会推送，编辑、置顶与排序都不会再次通知订阅者。
func TestIntegrationAnnouncementEditsDoNotNotify(t *testing.T) {
	f := newAnnouncementFixture(t)
	alice, _ := f.platformUser("itann", "")
	ch := f.addChannel(alice, true, NotifyEventUserAnnouncementPublished)
	f.setResponse(func(*http.Request) (int, string) { return http.StatusOK, `{"ok":true}` })
	queued := func() int {
		return f.count(`SELECT COUNT(*) FROM admin_notification_deliveries WHERE channel_id=$1`, ch.ChannelID)
	}

	a := f.publish("a", false)
	waitFor(t, "发布后的通知", func() bool { return queued() == 1 })
	f.patch(a, map[string]any{"title": f.prefix + "a2", "content": "新正文"})
	f.patch(a, map[string]any{"pinned": true})
	f.patch(a, map[string]any{"sort_order": 9})
	f.reorder(a)
	b := f.publish("b", false) // 之后再发布一条：它的通知到了，前面若有多余的也已入队
	waitFor(t, "第二条公告的通知", func() bool { return queued() >= 2 })
	f.reorder(a, b)
	time.Sleep(50 * time.Millisecond)
	if got := queued(); got != 2 {
		t.Fatalf("应只有两次发布产生通知，得到 %d 条", got)
	}
}

// 并发的发布、编辑与排序都应成功，不互相死锁；表锁与行锁的取得顺序见 UpdateAnnouncement。
func TestIntegrationAnnouncementConcurrentWrites(t *testing.T) {
	f := newAnnouncementFixture(t)
	ids := make([]int, 0, 6)
	for i := range 6 {
		ids = append(ids, f.publish(fmt.Sprintf("n%d", i), i%2 == 0))
	}
	var wg sync.WaitGroup
	errs := make(chan string, 1000)
	run := func(times int, request func(i int) (method, path string, body map[string]any)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range times {
				method, path, body := request(i)
				if code, raw := f.call(method, path, f.admin, body); code != http.StatusOK {
					errs <- fmt.Sprintf("%s %s：%d %s", method, path, code, raw)
				}
			}
		}()
	}
	for worker := range 3 {
		run(40, func(i int) (string, string, map[string]any) {
			shifted := append(slices.Clone(ids[(i+worker)%6:]), ids[:(i+worker)%6]...)
			return http.MethodPost, "/api/admin/announcements/reorder", map[string]any{"announcement_ids": shifted}
		})
		run(40, func(i int) (string, string, map[string]any) {
			return http.MethodPatch, fmt.Sprintf("/api/admin/announcements/%d", ids[(i+worker)%6]), map[string]any{"pinned": i%2 == 0, "content": url.PathEscape(fmt.Sprint(worker, i))}
		})
	}
	run(15, func(i int) (string, string, map[string]any) {
		return http.MethodPost, "/api/admin/announcements", map[string]any{"title": fmt.Sprintf("%snew%d", f.prefix, i), "content": "x"}
	})
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	f.reorder(ids...)
	if n := f.count(`SELECT COUNT(*) - COUNT(DISTINCT sort_order) FROM announcements`); n != 0 {
		t.Fatalf("排序后有 %d 条公告的 sort_order 重复", n)
	}
	if got := len(f.list()); got != 21 {
		t.Fatalf("应有 21 条公告，得到 %d", got)
	}
}
