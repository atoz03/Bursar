package main

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGraduationDueUIDRecordsListsEveryNodeAccount(t *testing.T) {
	id := func(v int) *int { return &v }
	users := []GraduationReminderUser{
		{Username: "alice", RealName: "张三", StudentID: "S01", ExpectedGraduationYear: 2026, ExpectedGraduationMonth: 6, OverdueMonths: 5, PlatformUID: id(30001)},
		{Username: "bob", RealName: "李四", StudentID: "S02", ExpectedGraduationYear: 2025, ExpectedGraduationMonth: 12, OverdueMonths: 11},
	}
	accounts := map[string][]UserNodeAccount{
		"alice": {
			{NodeID: "node-01", LocalUsername: "alice", NodeUID: id(30001), NodePrimaryGID: id(30001)},
			{NodeID: "node-02", LocalUsername: "zs", NodeUID: id(1005), NodePrimaryGID: id(100)},
			{NodeID: "node-03", LocalUsername: "alice"}, // no node snapshot yet
		},
	}

	got := graduationDueUIDRecords(users, accounts, "/srv/gpu-ops/nodes", "/srv/gpu-ops/cluster/")

	want := [][]string{
		{"alice", "张三", "S01", "2026-06", "5", "30001", "node-01", "alice", "30001", "30001", "/srv/gpu-ops/nodes/node-01/alice", "/srv/gpu-ops/cluster/alice"},
		{"alice", "张三", "S01", "2026-06", "5", "30001", "node-02", "zs", "1005", "100", "/srv/gpu-ops/nodes/node-02/alice", "/srv/gpu-ops/cluster/alice"},
		{"alice", "张三", "S01", "2026-06", "5", "30001", "node-03", "alice", "", "", "/srv/gpu-ops/nodes/node-03/alice", "/srv/gpu-ops/cluster/alice"},
		{"bob", "李四", "S02", "2025-12", "11", "", "", "", "", "", "", "/srv/gpu-ops/cluster/bob"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records:\n%q\nwant:\n%q", got, want)
	}
	for i, record := range got {
		if len(record) != len(graduationDueUIDCSVHeaders()) {
			t.Fatalf("record %d has %d fields, header has %d", i, len(record), len(graduationDueUIDCSVHeaders()))
		}
	}
}

func TestRouterWebRegistersGraduationDueUIDExport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewServer(Config{}, nil).RouterWeb()
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/api/admin/users/graduation-due/export.csv" {
			return
		}
	}
	t.Fatal("GET /api/admin/users/graduation-due/export.csv is not registered")
}
