package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

var sshGuardTestNow = time.Date(2026, 12, 19, 10, 0, 0, 0, beijingLocation)

type fakeSSHGuardBackend struct {
	data   sshGuardDryRunData
	err    error
	sinces []time.Time
}

func (f *fakeSSHGuardBackend) LoadSSHGuardDryRunData(_ context.Context, since time.Time) (sshGuardDryRunData, error) {
	f.sinces = append(f.sinces, since)
	return f.data, f.err
}

func listRows(pairs ...string) []sshGuardListRow {
	out := make([]sshGuardListRow, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, sshGuardListRow{NodeID: pairs[i], LocalUsername: pairs[i+1]})
	}
	return out
}

func userSet(users ...string) map[string]bool {
	out := map[string]bool{}
	for _, u := range users {
		out[u] = true
	}
	return out
}

func TestSSHGuardPolicyEvaluateFollowsNodeOrder(t *testing.T) {
	p := sshGuardNodePolicy{
		exempt:     userSet("oscar", "eve"),
		deny:       userSet("eve", "mallory"),
		whitelist:  userSet("mallory", "wl"),
		temporary:  userSet("tmp"),
		tempBind:   userSet("binding"),
		exclusive:  userSet("owner"),
		mapped:     userSet("alice"),
		localUsers: userSet("alice", "bob", "carol"),
	}
	cases := []struct {
		user    string
		allowed bool
		reason  string
	}{
		{"oscar", true, ""},
		{"eve", true, ""}, // 豁免优先于黑名单
		{"mallory", false, sshGuardReasonInDenylist},
		{"wl", true, ""},
		{"tmp", true, ""},
		{"binding", true, ""},
		{"alice", true, ""},
		{"bob", false, sshGuardReasonNotInAllowlist},
		{"owner", false, sshGuardReasonNotInAllowlist},
	}
	for _, tc := range cases {
		if allowed, reason := p.evaluate(tc.user); allowed != tc.allowed || reason != tc.reason {
			t.Errorf("%s: got (%v,%q), want (%v,%q)", tc.user, allowed, reason, tc.allowed, tc.reason)
		}
	}
	if got := p.allowlist(); len(got) != 5 || !got["alice"] || got["owner"] || got["oscar"] {
		t.Fatalf("non-exclusive allowlist: %v", got)
	}

	p.exclusiveBlocking = true
	for user, want := range map[string]string{"alice": sshGuardReasonExclusiveOther, "bob": sshGuardReasonExclusiveOther, "mallory": sshGuardReasonInDenylist} {
		if allowed, reason := p.evaluate(user); allowed || reason != want {
			t.Errorf("exclusive %s: got (%v,%q), want %q", user, allowed, reason, want)
		}
	}
	for _, user := range []string{"owner", "wl", "tmp", "binding", "oscar"} {
		if allowed, _ := p.evaluate(user); !allowed {
			t.Errorf("exclusive %s must be allowed", user)
		}
	}
	if got := p.allowlist(); !got["owner"] || got["alice"] {
		t.Fatalf("exclusive allowlist must use exclusive users, not mappings: %v", got)
	}

	p.exclusiveBlocking = false
	p.whitelistAll = true
	if allowed, _ := p.evaluate("bob"); !allowed {
		t.Fatal("wildcard whitelist must allow reported local users")
	}
	if allowed, reason := p.evaluate("ghost"); allowed || reason != sshGuardReasonNotInAllowlist {
		t.Fatal("wildcard whitelist only covers accounts the node reported")
	}
	if got := p.allowlist(); !got["carol"] || got["*"] {
		t.Fatalf("wildcard allowlist: %v", got)
	}
}

func sshGuardFixture() sshGuardDryRunData {
	ts := func(d time.Duration) time.Time { return sshGuardTestNow.Add(d) }
	tp := func(d time.Duration) *time.Time { v := sshGuardTestNow.Add(d); return &v }
	return sshGuardDryRunData{
		Nodes: []sshGuardNodeRow{
			// 拦截已开启、上报新鲜：mike 未绑定但在线跑 GPU；alice 已绑定；root 是系统账号。
			{NodeID: "60009", GuardEnabled: true, LastSeenAt: ts(-30 * time.Second), LastReportAt: ts(-40 * time.Second), IntervalSeconds: 60, SSHUsers: []string{"mike", "alice", "root"}},
			// 独占配置开启但不拦截其他 SSH：按普通拦截推演。
			{NodeID: "60003", ExclusiveEnabled: true, ExclusiveBlockOther: false, LastSeenAt: ts(-time.Minute), LastReportAt: ts(-time.Minute), IntervalSeconds: 60},
			// 独占拦截：dave 已绑定但不是独享用户。
			{NodeID: "60001", GuardEnabled: true, ExclusiveEnabled: true, ExclusiveBlockOther: true, LastSeenAt: ts(-time.Minute), LastReportAt: ts(-time.Minute), IntervalSeconds: 60, SSHUsers: []string{"dave", "lucy"}},
			// 上报已过期：SSH 会话不算当前在线，但最近登录过的人仍会在下次登录被拒。
			{NodeID: "60006", LastSeenAt: ts(-2 * time.Hour), LastReportAt: ts(-2 * time.Hour), IntervalSeconds: 60, SSHUsers: []string{"frank"}},
			// 白名单 "*"：节点上报的本地账号全部放行。
			{NodeID: "60005", GuardEnabled: true, LastSeenAt: ts(-time.Minute), LastReportAt: ts(-time.Minute), IntervalSeconds: 60, SSHUsers: []string{"gina"}},
		},
		Exemptions: listRows("*", "oscar"),
		Blacklist:  listRows("*", "eve"),
		Whitelist:  listRows("60005", "*", "60009", "wl_user"),
		Temporary:  listRows("60001", "lucy"),
		Exclusive:  listRows("60001", "oscar"),
		TempBind:   listRows("60009", "newbie"),
		Mapped: []sshGuardMappedRow{
			{NodeID: "60009", LocalUsername: "alice", BillingUsername: "alice2024"},
			{NodeID: "60001", LocalUsername: "dave", BillingUsername: "dave2024"},
			{NodeID: "60001", LocalUsername: "dave_b", BillingUsername: "dave2024"},
			{NodeID: "60003", LocalUsername: "henry", BillingUsername: "henry2024"},
		},
		LocalUsers: []sshGuardLocalUserRow{
			{NodeID: "60009", LocalUsername: "bob", LastLoginAt: tp(-72 * time.Hour)},
			{NodeID: "60009", LocalUsername: "carol", LastLoginAt: tp(-40 * 24 * time.Hour)},
			{NodeID: "60009", LocalUsername: "mike", LastLoginAt: tp(-time.Hour)},
			{NodeID: "60009", LocalUsername: "eve", LastLoginAt: tp(-2 * time.Hour)},
			{NodeID: "60006", LocalUsername: "frank", LastLoginAt: tp(-5 * time.Hour)},
			{NodeID: "60005", LocalUsername: "gina", LastLoginAt: tp(-time.Hour)},
			{NodeID: "60003", LocalUsername: "ivan", LastLoginAt: tp(-24 * time.Hour)},
		},
		RecentUsage: []sshGuardUsageRow{
			{NodeID: "60009", Username: "mike", LastUsageAt: ts(-time.Minute)},
			{NodeID: "60009", Username: "olduser", LastUsageAt: ts(-45 * 24 * time.Hour)},
			{NodeID: "60001", Username: "dave2024", LastUsageAt: ts(-6 * time.Hour)},
			{NodeID: "60003", Username: "henry2024", LastUsageAt: ts(-time.Hour)},
		},
		LiveProcs: []sshGuardLiveProcRow{
			{NodeID: "60009", LocalUsername: "mike", GPUProcesses: 2, Processes: 3},
			{NodeID: "60006", LocalUsername: "frank", GPUProcesses: 1, Processes: 1},
		},
	}
}

func findDryRunNode(t *testing.T, res sshGuardDryRunResult, nodeID string) SSHGuardDryRunNode {
	t.Helper()
	for _, n := range res.Nodes {
		if n.NodeID == nodeID {
			return n
		}
	}
	t.Fatalf("node %s missing from %+v", nodeID, res.Nodes)
	return SSHGuardDryRunNode{}
}

func findDryRunUser(rows []SSHGuardDryRunUser, nodeID, user string) (SSHGuardDryRunUser, bool) {
	for _, r := range rows {
		if r.NodeID == nodeID && r.Username == user {
			return r, true
		}
	}
	return SSHGuardDryRunUser{}, false
}

func TestBuildSSHGuardDryRun(t *testing.T) {
	auth := map[string]agentAuthNodeSummary{"60006": {Count: 120, LastAt: sshGuardTestNow.Add(-time.Minute), LastReason: agentAuthInvalidToken}}
	fetched := map[string]time.Time{"60009": sshGuardTestNow.Add(-10 * time.Second)}
	res := buildSSHGuardDryRun(sshGuardFixture(), sshGuardTestNow, 30, auth, fetched)

	if res.Days != 30 || res.Since != "2026-11-19T10:00:00+08:00" || res.AuthFailureWindowMinutes != 60 {
		t.Fatalf("header: %+v", res)
	}
	order := make([]string, 0, len(res.Nodes))
	for _, n := range res.Nodes {
		order = append(order, n.NodeID)
	}
	if strings.Join(order, ",") != "60001,60003,60005,60006,60009" {
		t.Fatalf("nodes must be in natural order: %v", order)
	}

	n09 := findDryRunNode(t, res, "60009")
	// 允许名单：alice（绑定）+ wl_user（白名单）+ newbie（绑定临时放行）。
	if !n09.Online || !n09.SSHGuardEnabled || n09.ExclusiveEnabled || n09.AllowlistCount != 3 || n09.DenylistCount != 1 || n09.ExemptCount != 1 {
		t.Fatalf("60009 policy: %+v", n09)
	}
	if n09.GuardStateFetchedAt == nil || n09.RecentAuthFailures != 0 || n09.ActiveUsers != 2 || n09.WouldImpactNow != 1 || n09.WouldRefuseNextLogin != 3 {
		t.Fatalf("60009 counts: %+v", n09)
	}
	mike, ok := findDryRunUser(res.WouldImpactNow, "60009", "mike")
	if !ok || !mike.ActiveNow || !mike.SSHSessionNow || mike.GPUProcessesNow != 2 || mike.ProcessesNow != 3 || mike.Reason != sshGuardReasonNotInAllowlist {
		t.Fatalf("mike on 60009: %+v", mike)
	}
	if mike.LastSeenAt == nil || !mike.LastSeenAt.Equal(sshGuardTestNow.Add(-40*time.Second)) || mike.LastLoginAt == nil || mike.PlatformUsername != "" {
		t.Fatalf("mike facts: %+v", mike)
	}
	bob, ok := findDryRunUser(res.WouldRefuseNextLogin, "60009", "bob")
	if !ok || bob.ActiveNow || bob.Reason != sshGuardReasonNotInAllowlist || !bob.LastSeenAt.Equal(sshGuardTestNow.Add(-72*time.Hour)) {
		t.Fatalf("bob: %+v", bob)
	}
	if eve, ok := findDryRunUser(res.WouldRefuseNextLogin, "60009", "eve"); !ok || eve.Reason != sshGuardReasonInDenylist {
		t.Fatalf("eve must be refused by the global denylist: %+v", eve)
	}
	for _, absent := range []string{"alice", "root", "carol", "olduser", "newbie"} {
		if _, ok := findDryRunUser(res.WouldRefuseNextLogin, "60009", absent); ok {
			t.Errorf("%s must not be listed on 60009", absent)
		}
	}

	n01 := findDryRunNode(t, res, "60001")
	if !n01.ExclusiveEnabled || n01.AllowlistCount != 2 || n01.WouldImpactNow != 1 {
		t.Fatalf("60001: %+v", n01)
	}
	dave, ok := findDryRunUser(res.WouldImpactNow, "60001", "dave")
	if !ok || dave.Reason != sshGuardReasonExclusiveOther || dave.PlatformUsername != "dave2024" {
		t.Fatalf("dave on exclusive node: %+v", dave)
	}
	// dave2024 的用量映射到他在该节点的两个本地账号；dave_b 不在线，只会在下次登录被拒。
	if daveB, ok := findDryRunUser(res.WouldRefuseNextLogin, "60001", "dave_b"); !ok || daveB.ActiveNow || daveB.Reason != sshGuardReasonExclusiveOther {
		t.Fatalf("dave_b: %+v", daveB)
	}
	if _, ok := findDryRunUser(res.WouldRefuseNextLogin, "60001", "lucy"); ok {
		t.Fatal("temporary users stay allowed on exclusive nodes")
	}

	n03 := findDryRunNode(t, res, "60003")
	if n03.ExclusiveEnabled || n03.SSHGuardEnabled || n03.WouldRefuseNextLogin != 1 {
		t.Fatalf("60003 (exclusive without blocking is not served): %+v", n03)
	}
	if ivan, ok := findDryRunUser(res.WouldRefuseNextLogin, "60003", "ivan"); !ok || ivan.Reason != sshGuardReasonNotInAllowlist {
		t.Fatalf("ivan: %+v", ivan)
	}

	n06 := findDryRunNode(t, res, "60006")
	if n06.Online || n06.ActiveUsers != 0 || n06.WouldImpactNow != 0 || n06.WouldRefuseNextLogin != 1 || n06.RecentAuthFailures != 120 || n06.LastAuthFailureAt == nil {
		t.Fatalf("stale 60006: %+v", n06)
	}
	if frank, ok := findDryRunUser(res.WouldRefuseNextLogin, "60006", "frank"); !ok || frank.ActiveNow || frank.GPUProcessesNow != 0 {
		t.Fatalf("frank on stale node must not count as active: %+v", frank)
	}

	n05 := findDryRunNode(t, res, "60005")
	if !n05.AllowAllLocalUsers || n05.WouldRefuseNextLogin != 0 || n05.AllowlistCount != 1 {
		t.Fatalf("wildcard 60005: %+v", n05)
	}

	if len(res.WouldImpactNow) != 2 || len(res.WouldRefuseNextLogin) != 7 {
		t.Fatalf("totals: impact=%d refuse=%d %+v", len(res.WouldImpactNow), len(res.WouldRefuseNextLogin), res.WouldRefuseNextLogin)
	}
	if !res.WouldRefuseNextLogin[0].ActiveNow || res.WouldRefuseNextLogin[0].NodeID != "60001" || res.WouldRefuseNextLogin[1].Username != "mike" {
		t.Fatalf("active users must sort first: %+v", res.WouldRefuseNextLogin[:2])
	}
}

func TestBuildSSHGuardDryRunShortWindowDropsOldActivity(t *testing.T) {
	res := buildSSHGuardDryRun(sshGuardFixture(), sshGuardTestNow, 1, nil, nil)
	if _, ok := findDryRunUser(res.WouldRefuseNextLogin, "60009", "bob"); ok {
		t.Fatal("a 3-day-old login is outside a 1-day window")
	}
	if _, ok := findDryRunUser(res.WouldRefuseNextLogin, "60009", "mike"); !ok {
		t.Fatal("current activity is always included")
	}
	empty := buildSSHGuardDryRun(sshGuardDryRunData{}, sshGuardTestNow, 30, nil, nil)
	if empty.Nodes == nil || empty.WouldImpactNow == nil || empty.WouldRefuseNextLogin == nil {
		t.Fatal("empty result must encode as [] not null")
	}
}

func TestGuardStateFetchTracker(t *testing.T) {
	var tr guardStateFetchTracker
	tr.note(" 60009 ", sshGuardTestNow)
	tr.note("", sshGuardTestNow)
	snap := tr.snapshot()
	if len(snap) != 1 || !snap["60009"].Equal(sshGuardTestNow) {
		t.Fatalf("snapshot: %v", snap)
	}
	snap["60009"] = time.Time{}
	if tr.snapshot()["60009"].IsZero() {
		t.Fatal("snapshot must be a copy")
	}
	for i := range sshGuardFetchTrackerMax + 5 {
		tr.note("n"+time.Duration(i).String(), sshGuardTestNow)
	}
	if len(tr.snapshot()) > sshGuardFetchTrackerMax {
		t.Fatal("tracker must be capped")
	}
	tr.note("60009", sshGuardTestNow.Add(time.Minute))
	if !tr.snapshot()["60009"].Equal(sshGuardTestNow.Add(time.Minute)) {
		t.Fatal("existing nodes keep updating after the cap")
	}
}

func TestParseSSHGuardDryRunDays(t *testing.T) {
	if d, err := parseSSHGuardDryRunDays(""); err != nil || d != defaultSSHGuardDryRunDays {
		t.Fatalf("default: %d %v", d, err)
	}
	if d, err := parseSSHGuardDryRunDays("90"); err != nil || d != 90 {
		t.Fatalf("max: %d %v", d, err)
	}
	for _, bad := range []string{"0", "91", "-3", "abc", "7.5"} {
		if _, err := parseSSHGuardDryRunDays(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestHandleAdminSSHGuardDryRun(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{AdminToken: "admin-token"}, nil)
	backend := &fakeSSHGuardBackend{data: sshGuardFixture()}
	s.sshGuardDryRunStore = backend
	s.sshGuardDryRunClock = func() time.Time { return sshGuardTestNow }
	s.agentAuthLog.logf = func(string, ...any) {}
	s.agentAuthLog.note(sshGuardTestNow.Add(-time.Minute), agentAuthInvalidToken, "192.0.2.1", "60006", "/api/registry/nodes/:node_id/guard-state", "")
	s.guardStateFetches.note("60009", sshGuardTestNow.Add(-5*time.Second))
	rec := &auditRecorder{}
	s.auditSink = rec.record
	router := s.RouterWeb()
	auth := map[string]string{"Authorization": "Bearer admin-token"}

	w := doAuditRequest(t, router, http.MethodGet, "/api/admin/ssh-guard/dry-run?days=7", "", auth)
	if w.Code != http.StatusOK {
		t.Fatalf("dry-run: %d %s", w.Code, w.Body.String())
	}
	var res sshGuardDryRunResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Days != 7 || len(backend.sinces) != 1 || !backend.sinces[0].Equal(sshGuardTestNow.AddDate(0, 0, -7)) {
		t.Fatalf("days/since: %d %v", res.Days, backend.sinces)
	}
	n06 := findDryRunNode(t, res, "60006")
	n09 := findDryRunNode(t, res, "60009")
	if n06.RecentAuthFailures != 1 || n09.GuardStateFetchedAt == nil {
		t.Fatalf("in-memory facts: 60006=%+v 60009=%+v", n06, n09)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("the read-only preview must not be audited: %+v", rec.all())
	}

	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/ssh-guard/dry-run?days=0", "", auth); w.Code != http.StatusBadRequest {
		t.Fatalf("days=0: %d", w.Code)
	}
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/ssh-guard/dry-run", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if w := doAuditRequest(t, router, http.MethodPost, "/api/admin/ssh-guard/dry-run", "{}", auth); w.Code == http.StatusOK {
		t.Fatal("the preview is GET only")
	}
	backend.err = errors.New("db down")
	if w := doAuditRequest(t, router, http.MethodGet, "/api/admin/ssh-guard/dry-run", "", auth); w.Code != http.StatusInternalServerError {
		t.Fatalf("backend error: %d", w.Code)
	}

	roleRouter := auditRoleRouter(s, s.registerSSHGuardDryRunRoutes)
	for _, role := range []string{"power_user", "user"} {
		req := httptest.NewRequest(http.MethodGet, "/api/admin/ssh-guard/dry-run", nil)
		req.Header.Set("X-Test-Role", role)
		rw := httptest.NewRecorder()
		roleRouter.ServeHTTP(rw, req)
		if rw.Code != http.StatusForbidden {
			t.Fatalf("%s: want 403, got %d", role, rw.Code)
		}
	}
	noStore := NewServer(Config{AdminToken: "admin-token"}, nil)
	if w := doAuditRequest(t, noStore.RouterWeb(), http.MethodGet, "/api/admin/ssh-guard/dry-run", "", auth); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no database: %d", w.Code)
	}
}
