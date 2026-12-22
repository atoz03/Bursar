package main

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAnnouncementPatchNormalize(t *testing.T) {
	str := func(v string) *string { return &v }
	num := func(v int) *int { return &v }
	off := false

	for _, tc := range []struct {
		name    string
		patch   AnnouncementPatch
		wantErr string
	}{
		{"空请求", AnnouncementPatch{}, "没有要修改的内容"},
		{"标题全为空白", AnnouncementPatch{Title: str(" \n ")}, "标题不能为空"},
		{"正文全为空白", AnnouncementPatch{Title: str("标题"), Content: str("\t")}, "正文不能为空"},
		{"标题过长", AnnouncementPatch{Title: str(strings.Repeat("公", 201))}, "标题不能超过 200 个字符"},
		{"标题按字符计数", AnnouncementPatch{Title: str(strings.Repeat("公", 200))}, ""},
		{"sort_order 过大", AnnouncementPatch{SortOrder: num(maxAnnouncementSortOrder + 1)}, "sort_order 须在 -1000000 到 1000000 之间"},
		{"sort_order 过小", AnnouncementPatch{SortOrder: num(-maxAnnouncementSortOrder - 1)}, "sort_order 须在 -1000000 到 1000000 之间"},
		{"只改 sort_order，0 也是有效值", AnnouncementPatch{SortOrder: num(0)}, ""},
		{"只取消置顶", AnnouncementPatch{Pinned: &off}, ""},
	} {
		err := tc.patch.normalize()
		if got := errText(err); got != tc.wantErr {
			t.Errorf("%s：错误 %q，期望 %q", tc.name, got, tc.wantErr)
		}
	}

	patch := AnnouncementPatch{Title: str("  停机通知 "), Content: str("\n# 正文\n")}
	if err := patch.normalize(); err != nil {
		t.Fatal(err)
	}
	if *patch.Title != "停机通知" || *patch.Content != "# 正文" || patch.Pinned != nil || patch.SortOrder != nil {
		t.Fatalf("应去掉首尾空白，并保留未给出的字段为 nil：%+v", patch)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestRearrangeAnnouncements(t *testing.T) {
	// 当前展示顺序：置顶 1 2 3，未置顶 11 12 13 14。
	current := []announcementPosition{{1, true}, {2, true}, {3, true}, {11, false}, {12, false}, {13, false}, {14, false}}
	for _, tc := range []struct {
		name string
		ids  []int
		want []int
		err  error
	}{
		{"上移一条：列出整组", []int{11, 13, 12, 14}, []int{1, 2, 3, 11, 13, 12, 14}, nil},
		{"只列相邻两条", []int{13, 12}, []int{1, 2, 3, 11, 13, 12, 14}, nil},
		{"不相邻的两条互换，中间的不动", []int{14, 11}, []int{1, 2, 3, 14, 12, 13, 11}, nil},
		{"只排置顶组", []int{3, 1, 2}, []int{3, 1, 2, 11, 12, 13, 14}, nil},
		{"完整列表", []int{2, 3, 1, 14, 13, 12, 11}, []int{2, 3, 1, 14, 13, 12, 11}, nil},
		{"未置顶写在前面也不会越过置顶", []int{14, 3, 11, 1}, []int{3, 2, 1, 14, 12, 13, 11}, nil},
		{"单独一条不改变顺序", []int{12}, []int{1, 2, 3, 11, 12, 13, 14}, nil},
		{"空列表", nil, nil, errAnnouncementOrderInvalid},
		{"重复 ID", []int{12, 11, 12}, nil, errAnnouncementOrderInvalid},
		{"非正数 ID", []int{12, 0}, nil, errAnnouncementOrderInvalid},
		{"不存在的 ID", []int{12, 99}, nil, sql.ErrNoRows},
	} {
		got, err := rearrangeAnnouncements(current, tc.ids)
		if !errors.Is(err, tc.err) || !slices.Equal(got, tc.want) {
			t.Errorf("%s：得到 %v（err=%v），期望 %v（err=%v）", tc.name, got, err, tc.want, tc.err)
		}
	}
}

// 校验失败与无权限的请求都不访问数据库，但要留下审计；正文不进入审计。
func TestAnnouncementManageRejectsAndAudits(t *testing.T) {
	s, rec := newAuditTestServer(t)
	router := auditRoleRouter(s, func(admin *gin.RouterGroup) {
		admin.PATCH("/announcements/:id", s.requireSuperAdmin(), s.handleAnnouncementUpdate)
		admin.POST("/announcements/reorder", s.requireSuperAdmin(), s.handleAnnouncementsReorder)
	})
	for _, tc := range []struct {
		name, role, method, path, body string
		wantCode                       int
		wantError                      string
		wantAction, wantTarget         string
		wantStatus, wantSummary        string
	}{
		{"高级用户不能编辑", "power_user", http.MethodPatch, "/api/admin/announcements/7", `{"pinned":true}`, http.StatusForbidden, "forbidden", "announcement.update", "7", auditStatusDenied, "pinned=true"},
		{"高级用户不能排序", "power_user", http.MethodPost, "/api/admin/announcements/reorder", `{"announcement_ids":[2,1]}`, http.StatusForbidden, "forbidden", "announcement.reorder", "", auditStatusDenied, "announcement_ids=2,1"},
		{"id 不合法", "admin", http.MethodPatch, "/api/admin/announcements/abc", `{"pinned":true}`, http.StatusBadRequest, "id 不合法", "announcement.update", "abc", auditStatusError, "pinned=true"},
		{"正文为空", "admin", http.MethodPatch, "/api/admin/announcements/7", `{"title":"新标题","content":"  "}`, http.StatusBadRequest, "正文不能为空", "announcement.update", "7", auditStatusError, "title=新标题"},
		{"没有字段", "admin", http.MethodPatch, "/api/admin/announcements/7", `{}`, http.StatusBadRequest, "没有要修改的内容", "announcement.update", "7", auditStatusError, ""},
	} {
		rec.entries = nil
		w := doAuditRequest(t, router, tc.method, tc.path, tc.body, map[string]string{"X-Test-Role": tc.role, "X-Test-User": "op"})
		if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantError) {
			t.Fatalf("%s：%d %s", tc.name, w.Code, w.Body.String())
		}
		e := rec.only(t)
		if e.Action != tc.wantAction || e.TargetType != "announcement" || e.TargetID != tc.wantTarget || e.Status != tc.wantStatus || e.Summary != tc.wantSummary || e.ErrorMessage != tc.wantError {
			t.Fatalf("%s：审计 %+v", tc.name, e)
		}
		if _, has := auditJSONMap(t, e.After)["content"]; has {
			t.Fatalf("%s：审计不应包含正文：%v", tc.name, e.After)
		}
	}
}
