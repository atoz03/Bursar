package main

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestIsInternalLinkPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/user/balance":             true,
		"/user/nodes?tab=requests":  true,
		"/":                         true,
		"":                          false,
		"user/balance":              false,
		"//evil.example/x":          false,
		"/\\evil.example":           false,
		"https://evil.example":      false,
		"javascript:alert(1)":       false,
		"/user\r\nLocation: http:x": false,
	} {
		if got := isInternalLinkPath(path); got != want {
			t.Fatalf("isInternalLinkPath(%q)=%v", path, got)
		}
	}
}

func TestNormalizeNotificationEvent(t *testing.T) {
	ev := normalizeNotificationEvent(AdminNotificationEvent{
		EventType:      " " + NotifyEventUserProcessKilled + " ",
		TargetUsername: " alice ",
		DedupeKey:      strings.Repeat("键", 200),
		CoalesceKey:    " coalesce ",
		Title:          " 第一行\r\nBcc: x@example.com\t第二段 ",
		Body:           " 正文\n第二行\xff ",
		LinkPath:       "https://evil.example/x",
		Data:           map[string]any{"node_id": "n1"},
	})
	if ev.EventType != NotifyEventUserProcessKilled || ev.TargetUsername != "alice" || ev.CoalesceKey != "coalesce" {
		t.Fatalf("应去掉首尾空白：%+v", ev)
	}
	if n := utf8.RuneCountInString(ev.DedupeKey); n != notificationDedupeMaxRunes {
		t.Fatalf("去重键截断到 %d 字", n)
	}
	// 标题会进入邮件头，不能带换行。
	if ev.Title != "第一行 Bcc: x@example.com 第二段" {
		t.Fatalf("标题 %q", ev.Title)
	}
	if ev.Body != "正文\n第二行" || ev.LinkPath != "" || ev.Data["node_id"] != "n1" {
		t.Fatalf("正文 %q 链接 %q 数据 %v", ev.Body, ev.LinkPath, ev.Data)
	}

	if got := normalizeNotificationEvent(AdminNotificationEvent{Title: " \n"}).Title; got != "Bursar 平台通知" {
		t.Fatalf("空标题应使用默认值，得到 %q", got)
	}
	long := normalizeNotificationEvent(AdminNotificationEvent{Title: strings.Repeat("长", 500)}).Title
	if !utf8.ValidString(long) || utf8.RuneCountInString(long) != notificationTitleMaxRunes {
		t.Fatalf("超长标题截断为 %d 字", utf8.RuneCountInString(long))
	}
	// 写不进 JSONB 的附加数据被丢弃，通知本身保留。
	for name, data := range map[string]map[string]any{"NUL": {"cmd": "a\x00b"}, "NaN": {"v": math.NaN()}} {
		if got := normalizeNotificationEvent(AdminNotificationEvent{Title: "t", Data: data}); got.Data != nil || got.Title != "t" {
			t.Fatalf("%s：%+v", name, got)
		}
	}
}

func TestUserInboxSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		sel   userInboxSelection
		valid bool
		where string
		args  int
	}{
		"空选择":         {userInboxSelection{}, false, "", 0},
		"只有 up_to_id": {userInboxSelection{UpToID: 5}, false, "", 0},
		"指定消息":        {userInboxSelection{IDs: []int64{1, 2}}, true, " AND id = ANY($3)", 1},
		"全部":          {userInboxSelection{All: true}, true, "", 0},
		"全部，到某条为止":    {userInboxSelection{All: true, UpToID: 9}, true, " AND id <= $3", 1},
		"一次过多":        {userInboxSelection{IDs: make([]int64, userInboxMarkMaxIDs+1)}, false, "", 0},
	} {
		if err := tc.sel.validate(); (err == nil) != tc.valid {
			t.Fatalf("%s：err=%v", name, err)
		}
		if !tc.valid {
			continue
		}
		if where, args := tc.sel.where(); where != tc.where || len(args) != tc.args {
			t.Fatalf("%s：where=%q args=%v", name, where, args)
		}
	}
}
