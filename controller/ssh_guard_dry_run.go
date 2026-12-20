package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// SSH 拦截灰度预览（只读）：GET /api/admin/ssh-guard/dry-run?days=30（超级管理员）。
// 按“拦截已生效”推演每个节点，规则与节点端 PAM 检查和它拉取的名单一致：
//   1. 豁免名单 → 放行；2. 黑名单 → 拒绝（in_denylist）；3. 允许名单（users.txt）→ 放行；4. 其余拒绝。
// 允许名单按拦截开启时节点会拉到的内容计算：
//   - 独占拦截（ssh_exclusive 开启且拦截其他 SSH）：独享用户 + 白名单 + 临时用户 + 未过期的绑定临时放行，
//     其他人拒绝（exclusive_other）；
//   - 其他节点：已绑定账号 + 白名单 + 临时用户 + 未过期的绑定临时放行，其他人拒绝（not_in_allowlist）；
//   - 白名单中的 "*" 账号放行该节点上报的全部本地账号。
// 候选账号：节点最近一次上报的 SSH 会话与进程（上报新鲜时视为“当前在线”），以及最近 N 天登录过或有用量的账号。
// 数据在一个只读事务里读取，接口不修改任何状态，也不向节点下发任何动作。

const (
	sshGuardReasonNotInAllowlist = "not_in_allowlist"
	sshGuardReasonInDenylist     = "in_denylist"
	sshGuardReasonExclusiveOther = "exclusive_other"

	defaultSSHGuardDryRunDays = 30
	maxSSHGuardDryRunDays     = 90
	sshGuardAuthFailureWindow = time.Hour
	sshGuardFetchTrackerMax   = 4096
)

// ---------- 节点拉取策略的时间（内存） ----------

// guardStateFetchTracker 记录每个节点最近一次成功拉取 guard-state 的时间；只在内存中，控制器重启后清空。
type guardStateFetchTracker struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (t *guardStateFetchTracker) note(nodeID string, at time.Time) {
	nodeID = strings.TrimSpace(nodeID)
	if t == nil || nodeID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last == nil {
		t.last = make(map[string]time.Time)
	}
	if _, exists := t.last[nodeID]; !exists && len(t.last) >= sshGuardFetchTrackerMax {
		return
	}
	t.last[nodeID] = at
}

func (t *guardStateFetchTracker) snapshot() map[string]time.Time {
	out := map[string]time.Time{}
	if t == nil {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.last {
		out[k] = v
	}
	return out
}

// ---------- 数据 ----------

type sshGuardNodeRow struct {
	NodeID              string
	GuardEnabled        bool
	ExclusiveEnabled    bool
	ExclusiveBlockOther bool
	LastSeenAt          time.Time
	LastReportAt        time.Time
	IntervalSeconds     int
	SSHUsers            []string // 最近一次上报里的 SSH 会话账号
}

type sshGuardListRow struct {
	NodeID        string
	LocalUsername string
}

type sshGuardMappedRow struct {
	NodeID          string
	LocalUsername   string
	BillingUsername string
}

type sshGuardLocalUserRow struct {
	NodeID        string
	LocalUsername string
	LastLoginAt   *time.Time
}

// sshGuardUsageRow 来自 usage_daily_summaries：Username 是计费账号（未绑定的本地账号就是它自己）。
type sshGuardUsageRow struct {
	NodeID      string
	Username    string
	LastUsageAt time.Time
}

// sshGuardLiveProcRow 是节点最近一次上报里某个本地账号的进程数（只含计入用量的进程）。
type sshGuardLiveProcRow struct {
	NodeID        string
	LocalUsername string
	GPUProcesses  int
	Processes     int
}

type sshGuardDryRunData struct {
	Nodes       []sshGuardNodeRow
	Exemptions  []sshGuardListRow
	Blacklist   []sshGuardListRow
	Whitelist   []sshGuardListRow
	Temporary   []sshGuardListRow
	Exclusive   []sshGuardListRow
	TempBind    []sshGuardListRow
	Mapped      []sshGuardMappedRow
	LocalUsers  []sshGuardLocalUserRow
	RecentUsage []sshGuardUsageRow
	LiveProcs   []sshGuardLiveProcRow
}

type sshGuardDryRunBackend interface {
	LoadSSHGuardDryRunData(ctx context.Context, since time.Time) (sshGuardDryRunData, error)
}

func (s *Server) sshGuardBackend() sshGuardDryRunBackend {
	if s.sshGuardDryRunStore != nil {
		return s.sshGuardDryRunStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

func (s *Server) sshGuardNow() time.Time {
	if s.sshGuardDryRunClock != nil {
		return s.sshGuardDryRunClock()
	}
	return time.Now()
}

// ---------- 推演 ----------

type sshGuardNodePolicy struct {
	exempt            map[string]bool
	deny              map[string]bool
	whitelist         map[string]bool
	temporary         map[string]bool
	exclusive         map[string]bool
	tempBind          map[string]bool
	mapped            map[string]bool
	localUsers        map[string]bool
	whitelistAll      bool
	exclusiveBlocking bool
}

// evaluate 返回账号在“拦截已生效”时能否登录；不能登录时给出原因代码。
func (p sshGuardNodePolicy) evaluate(user string) (bool, string) {
	if p.exempt[user] {
		return true, ""
	}
	if p.deny[user] {
		return false, sshGuardReasonInDenylist
	}
	if p.whitelist[user] || p.temporary[user] || p.tempBind[user] || (p.whitelistAll && p.localUsers[user]) {
		return true, ""
	}
	if p.exclusiveBlocking {
		if p.exclusive[user] {
			return true, ""
		}
		return false, sshGuardReasonExclusiveOther
	}
	if p.mapped[user] {
		return true, ""
	}
	return false, sshGuardReasonNotInAllowlist
}

// allowlist 返回拦截开启时节点 users.txt 里的账号（不含豁免账号，豁免由 exempt.txt 单独下发）。
func (p sshGuardNodePolicy) allowlist() map[string]bool {
	out := map[string]bool{}
	add := func(m map[string]bool) {
		for u := range m {
			if u != "" && u != "*" {
				out[u] = true
			}
		}
	}
	if p.exclusiveBlocking {
		add(p.exclusive)
	} else {
		add(p.mapped)
	}
	add(p.whitelist)
	add(p.temporary)
	add(p.tempBind)
	if p.whitelistAll {
		add(p.localUsers)
	}
	return out
}

// sshGuardListIndex 把 (node_id, local_username) 名单按节点索引；node_id 为 "*" 的条目适用于所有节点。
type sshGuardListIndex struct {
	byNode map[string]map[string]bool
	global map[string]bool
}

func indexSSHGuardList(rows []sshGuardListRow) sshGuardListIndex {
	idx := sshGuardListIndex{byNode: map[string]map[string]bool{}, global: map[string]bool{}}
	for _, r := range rows {
		node := strings.TrimSpace(r.NodeID)
		user := strings.TrimSpace(r.LocalUsername)
		if node == "" || user == "" {
			continue
		}
		if node == "*" {
			idx.global[user] = true
			continue
		}
		if idx.byNode[node] == nil {
			idx.byNode[node] = map[string]bool{}
		}
		idx.byNode[node][user] = true
	}
	return idx
}

func (idx sshGuardListIndex) forNode(nodeID string) map[string]bool {
	out := make(map[string]bool, len(idx.global)+len(idx.byNode[nodeID]))
	for u := range idx.global {
		out[u] = true
	}
	for u := range idx.byNode[nodeID] {
		out[u] = true
	}
	return out
}

// sshGuardReportTimeout 与前端在线判断一致：最近上报距今不超过 max(5 分钟, 3 个上报周期)。
func sshGuardReportTimeout(intervalSeconds int) time.Duration {
	timeout := time.Duration(intervalSeconds) * 3 * time.Second
	if timeout < 5*time.Minute {
		timeout = 5 * time.Minute
	}
	return timeout
}

type SSHGuardDryRunNode struct {
	NodeID               string     `json:"node_id"`
	Online               bool       `json:"online"`
	LastReportAt         *time.Time `json:"last_report_at"`
	SSHGuardEnabled      bool       `json:"ssh_guard_enabled"`
	ExclusiveEnabled     bool       `json:"exclusive_enabled"`
	AllowlistCount       int        `json:"allowlist_count"`
	AllowAllLocalUsers   bool       `json:"allow_all_local_users"`
	DenylistCount        int        `json:"denylist_count"`
	ExemptCount          int        `json:"exempt_count"`
	RecentAuthFailures   int64      `json:"recent_auth_failures"`
	LastAuthFailureAt    *time.Time `json:"last_auth_failure_at"`
	GuardStateFetchedAt  *time.Time `json:"guard_state_fetched_at"`
	ActiveUsers          int        `json:"active_users"`
	RecentUsers          int        `json:"recent_users"`
	WouldImpactNow       int        `json:"would_impact_now"`
	WouldRefuseNextLogin int        `json:"would_refuse_next_login"`
}

type SSHGuardDryRunUser struct {
	NodeID           string     `json:"node_id"`
	Username         string     `json:"username"`
	PlatformUsername string     `json:"platform_username"`
	ActiveNow        bool       `json:"active_now"`
	SSHSessionNow    bool       `json:"ssh_session_now"`
	GPUProcessesNow  int        `json:"gpu_processes_now"`
	ProcessesNow     int        `json:"processes_now"`
	LastSeenAt       *time.Time `json:"last_seen_at"`
	LastLoginAt      *time.Time `json:"last_login_at"`
	Reason           string     `json:"reason"`
}

type sshGuardDryRunResult struct {
	GeneratedAt              string               `json:"generated_at"`
	Days                     int                  `json:"days"`
	Since                    string               `json:"since"`
	AuthFailureWindowMinutes int                  `json:"auth_failure_window_minutes"`
	Nodes                    []SSHGuardDryRunNode `json:"nodes"`
	WouldImpactNow           []SSHGuardDryRunUser `json:"would_impact_now"`
	WouldRefuseNextLogin     []SSHGuardDryRunUser `json:"would_refuse_next_login"`
}

type sshGuardCandidate struct {
	sshNow    bool
	gpuProcs  int
	procs     int
	lastSeen  time.Time
	lastLogin *time.Time
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func timePtrOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t
	return &v
}

// buildSSHGuardDryRun 是灰度预览的纯计算部分：输入数据库快照、当前时间与内存里的鉴权统计，输出逐节点事实。
func buildSSHGuardDryRun(data sshGuardDryRunData, now time.Time, days int, auth map[string]agentAuthNodeSummary, fetched map[string]time.Time) sshGuardDryRunResult {
	since := now.AddDate(0, 0, -days)
	exempt := indexSSHGuardList(data.Exemptions)
	deny := indexSSHGuardList(data.Blacklist)
	whitelist := indexSSHGuardList(data.Whitelist)
	temporary := indexSSHGuardList(data.Temporary)
	exclusive := indexSSHGuardList(data.Exclusive)
	tempBind := indexSSHGuardList(data.TempBind)

	mappedByNode := map[string]map[string]string{}      // node -> local -> billing
	localsByBilling := map[string]map[string][]string{} // node -> billing -> locals
	for _, m := range data.Mapped {
		node, local, billing := strings.TrimSpace(m.NodeID), strings.TrimSpace(m.LocalUsername), strings.TrimSpace(m.BillingUsername)
		if node == "" || local == "" {
			continue
		}
		if mappedByNode[node] == nil {
			mappedByNode[node] = map[string]string{}
			localsByBilling[node] = map[string][]string{}
		}
		mappedByNode[node][local] = billing
		if billing != "" {
			localsByBilling[node][billing] = append(localsByBilling[node][billing], local)
		}
	}
	localUsers := map[string]map[string]*time.Time{}
	for _, u := range data.LocalUsers {
		node, local := strings.TrimSpace(u.NodeID), strings.TrimSpace(u.LocalUsername)
		if node == "" || local == "" {
			continue
		}
		if localUsers[node] == nil {
			localUsers[node] = map[string]*time.Time{}
		}
		localUsers[node][local] = u.LastLoginAt
	}
	usageByNode := map[string][]sshGuardUsageRow{}
	for _, u := range data.RecentUsage {
		usageByNode[strings.TrimSpace(u.NodeID)] = append(usageByNode[strings.TrimSpace(u.NodeID)], u)
	}
	procsByNode := map[string][]sshGuardLiveProcRow{}
	for _, p := range data.LiveProcs {
		procsByNode[strings.TrimSpace(p.NodeID)] = append(procsByNode[strings.TrimSpace(p.NodeID)], p)
	}

	out := sshGuardDryRunResult{
		GeneratedAt:              formatRFC3339InBeijing(now),
		Days:                     days,
		Since:                    formatRFC3339InBeijing(since),
		AuthFailureWindowMinutes: int(sshGuardAuthFailureWindow / time.Minute),
		Nodes:                    make([]SSHGuardDryRunNode, 0, len(data.Nodes)),
		WouldImpactNow:           []SSHGuardDryRunUser{},
		WouldRefuseNextLogin:     []SSHGuardDryRunUser{},
	}
	for _, n := range data.Nodes {
		nodeID := strings.TrimSpace(n.NodeID)
		if nodeID == "" {
			continue
		}
		mapped := map[string]bool{}
		for local := range mappedByNode[nodeID] {
			mapped[local] = true
		}
		locals := map[string]bool{}
		for local := range localUsers[nodeID] {
			locals[local] = true
		}
		wl := whitelist.forNode(nodeID)
		policy := sshGuardNodePolicy{
			exempt:            exempt.forNode(nodeID),
			deny:              deny.forNode(nodeID),
			whitelist:         wl,
			temporary:         temporary.forNode(nodeID),
			exclusive:         exclusive.forNode(nodeID),
			tempBind:          tempBind.forNode(nodeID),
			mapped:            mapped,
			localUsers:        locals,
			whitelistAll:      wl["*"],
			exclusiveBlocking: n.ExclusiveEnabled && n.ExclusiveBlockOther,
		}

		reportAt := n.LastReportAt
		if reportAt.IsZero() {
			reportAt = n.LastSeenAt
		}
		timeout := sshGuardReportTimeout(n.IntervalSeconds)
		fresh := !reportAt.IsZero() && now.Sub(reportAt) <= timeout
		// 与 normalizeNodeHeartbeatTimes 一致：在线以心跳与上报时间中较新的为准。
		seenAt := maxNonZeroTime(n.LastSeenAt, reportAt)
		online := !seenAt.IsZero() && now.Sub(seenAt) <= timeout

		cands := map[string]*sshGuardCandidate{}
		cand := func(user string) *sshGuardCandidate {
			c := cands[user]
			if c == nil {
				c = &sshGuardCandidate{}
				cands[user] = c
			}
			return c
		}
		valid := func(user string) bool {
			return user != "" && user != "*" && !isSystemAccountName(user)
		}
		if fresh {
			for _, u := range n.SSHUsers {
				u = strings.TrimSpace(u)
				if !valid(u) {
					continue
				}
				c := cand(u)
				c.sshNow = true
				c.lastSeen = laterTime(c.lastSeen, reportAt)
			}
			for _, p := range procsByNode[nodeID] {
				u := strings.TrimSpace(p.LocalUsername)
				if !valid(u) {
					continue
				}
				c := cand(u)
				c.gpuProcs += max(p.GPUProcesses, 0)
				c.procs += max(p.Processes, 0)
				c.lastSeen = laterTime(c.lastSeen, reportAt)
			}
		}
		for local, lastLogin := range localUsers[nodeID] {
			if !valid(local) || lastLogin == nil || lastLogin.Before(since) {
				continue
			}
			c := cand(local)
			c.lastSeen = laterTime(c.lastSeen, *lastLogin)
		}
		for _, u := range usageByNode[nodeID] {
			billing := strings.TrimSpace(u.Username)
			if billing == "" || u.LastUsageAt.Before(since) {
				continue
			}
			targets := localsByBilling[nodeID][billing]
			if len(targets) == 0 {
				targets = []string{billing}
			}
			for _, local := range targets {
				if !valid(local) {
					continue
				}
				c := cand(local)
				c.lastSeen = laterTime(c.lastSeen, u.LastUsageAt)
			}
		}
		for local, c := range cands {
			if lastLogin := localUsers[nodeID][local]; lastLogin != nil {
				v := *lastLogin
				c.lastLogin = &v
			}
		}

		row := SSHGuardDryRunNode{
			NodeID:              nodeID,
			Online:              online,
			LastReportAt:        timePtrOrNil(reportAt),
			SSHGuardEnabled:     n.GuardEnabled,
			ExclusiveEnabled:    policy.exclusiveBlocking,
			AllowlistCount:      len(policy.allowlist()),
			AllowAllLocalUsers:  policy.whitelistAll,
			DenylistCount:       len(policy.deny),
			ExemptCount:         len(policy.exempt),
			RecentUsers:         len(cands),
			GuardStateFetchedAt: timePtrOrNil(fetched[nodeID]),
		}
		if a, ok := auth[nodeID]; ok {
			row.RecentAuthFailures = a.Count
			row.LastAuthFailureAt = timePtrOrNil(a.LastAt)
		}
		users := make([]string, 0, len(cands))
		for u := range cands {
			users = append(users, u)
		}
		sort.Strings(users)
		for _, u := range users {
			c := cands[u]
			active := c.sshNow || c.procs > 0 || c.gpuProcs > 0
			if active {
				row.ActiveUsers++
			}
			allowed, reason := policy.evaluate(u)
			if allowed {
				continue
			}
			item := SSHGuardDryRunUser{
				NodeID:           nodeID,
				Username:         u,
				PlatformUsername: mappedByNode[nodeID][u],
				ActiveNow:        active,
				SSHSessionNow:    c.sshNow,
				GPUProcessesNow:  c.gpuProcs,
				ProcessesNow:     c.procs,
				LastSeenAt:       timePtrOrNil(c.lastSeen),
				LastLoginAt:      c.lastLogin,
				Reason:           reason,
			}
			row.WouldRefuseNextLogin++
			out.WouldRefuseNextLogin = append(out.WouldRefuseNextLogin, item)
			if active {
				row.WouldImpactNow++
				out.WouldImpactNow = append(out.WouldImpactNow, item)
			}
		}
		out.Nodes = append(out.Nodes, row)
	}
	sort.SliceStable(out.Nodes, func(i, j int) bool { return naturalLess(out.Nodes[i].NodeID, out.Nodes[j].NodeID) })
	sortUsers := func(rows []SSHGuardDryRunUser) {
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.ActiveNow != b.ActiveNow {
				return a.ActiveNow
			}
			if a.NodeID != b.NodeID {
				return naturalLess(a.NodeID, b.NodeID)
			}
			return a.Username < b.Username
		})
	}
	sortUsers(out.WouldImpactNow)
	sortUsers(out.WouldRefuseNextLogin)
	return out
}

// ---------- 存储（只读事务） ----------

func scanSSHGuardListRows(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]sshGuardListRow, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]sshGuardListRow, 0)
	for rows.Next() {
		var r sshGuardListRow
		if err := rows.Scan(&r.NodeID, &r.LocalUsername); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LoadSSHGuardDryRunData 在一个只读事务里读取灰度预览需要的全部数据；since 之前的登录与用量不计入。
func (s *Store) LoadSSHGuardDryRunData(ctx context.Context, since time.Time) (sshGuardDryRunData, error) {
	var out sshGuardDryRunData
	if s == nil || s.db == nil {
		return out, errors.New("database unavailable")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
SELECT n.node_id,
       COALESCE(np.ssh_guard_enabled, FALSE),
       COALESCE(np.ssh_exclusive_enabled, FALSE),
       COALESCE(np.ssh_exclusive_block_others, TRUE),
       n.last_seen_at,
       n.last_report_ts,
       n.interval_seconds,
       COALESCE(r.ssh_users_json::text, '[]')
FROM nodes n
LEFT JOIN node_policies np ON np.node_id = n.node_id
LEFT JOIN node_runtime_snapshots r ON r.report_id = n.last_report_id
ORDER BY n.node_id
LIMIT 5000`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var n sshGuardNodeRow
		var lastSeen, lastReport sql.NullTime
		var sshUsersRaw string
		if err := rows.Scan(&n.NodeID, &n.GuardEnabled, &n.ExclusiveEnabled, &n.ExclusiveBlockOther, &lastSeen, &lastReport, &n.IntervalSeconds, &sshUsersRaw); err != nil {
			rows.Close()
			return out, err
		}
		if lastSeen.Valid {
			n.LastSeenAt = asBeijingWallTime(lastSeen.Time)
		}
		if lastReport.Valid {
			n.LastReportAt = asBeijingWallTime(lastReport.Time)
		}
		if strings.TrimSpace(sshUsersRaw) != "" {
			_ = json.Unmarshal([]byte(sshUsersRaw), &n.SSHUsers)
		}
		out.Nodes = append(out.Nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	lists := []struct {
		dst   *[]sshGuardListRow
		query string
	}{
		{&out.Exemptions, `SELECT node_id, local_username FROM ssh_exemptions`},
		{&out.Blacklist, `SELECT node_id, local_username FROM ssh_blacklist`},
		{&out.Whitelist, `SELECT node_id, local_username FROM ssh_whitelist`},
		{&out.Temporary, `SELECT node_id, local_username FROM ssh_temporary_users`},
		{&out.Exclusive, `SELECT node_id, local_username FROM node_exclusive_users`},
		{&out.TempBind, `SELECT node_id, local_username FROM user_node_bind_temp_access WHERE expires_at > NOW()`},
	}
	for _, l := range lists {
		got, err := scanSSHGuardListRows(ctx, tx, l.query)
		if err != nil {
			return out, err
		}
		*l.dst = got
	}

	rows, err = tx.QueryContext(ctx, `SELECT node_id, local_username, billing_username FROM user_node_accounts`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var m sshGuardMappedRow
		if err := rows.Scan(&m.NodeID, &m.LocalUsername, &m.BillingUsername); err != nil {
			rows.Close()
			return out, err
		}
		out.Mapped = append(out.Mapped, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	rows, err = tx.QueryContext(ctx, `SELECT node_id, local_username, last_login_at FROM node_local_users`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var u sshGuardLocalUserRow
		var lastLogin sql.NullTime
		if err := rows.Scan(&u.NodeID, &u.LocalUsername, &lastLogin); err != nil {
			rows.Close()
			return out, err
		}
		if lastLogin.Valid {
			t := asBeijingWallTime(lastLogin.Time)
			u.LastLoginAt = &t
		}
		out.LocalUsers = append(out.LocalUsers, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	sinceDay := inBeijing(since).Format("2006-01-02")
	rows, err = tx.QueryContext(ctx, `
SELECT node_id, username, MAX(last_usage_at)
FROM usage_daily_summaries
WHERE usage_date >= $1::date
GROUP BY node_id, username`, sinceDay)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var u sshGuardUsageRow
		if err := rows.Scan(&u.NodeID, &u.Username, &u.LastUsageAt); err != nil {
			rows.Close()
			return out, err
		}
		u.LastUsageAt = asBeijingWallTime(u.LastUsageAt)
		out.RecentUsage = append(out.RecentUsage, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// 每个节点最近一次上报（nodes.last_report_ts）里各本地账号的进程；按时间戳等值连接，走 usage_records 的时间索引。
	rows, err = tx.QueryContext(ctx, `
SELECT u.node_id, u.local_username,
       COUNT(*) FILTER (WHERE u.gpu_count > 0),
       COUNT(*)
FROM nodes n
JOIN usage_records u ON u.timestamp = n.last_report_ts AND u.node_id = n.node_id
WHERE n.last_report_ts IS NOT NULL
GROUP BY u.node_id, u.local_username`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var p sshGuardLiveProcRow
		if err := rows.Scan(&p.NodeID, &p.LocalUsername, &p.GPUProcesses, &p.Processes); err != nil {
			rows.Close()
			return out, err
		}
		out.LiveProcs = append(out.LiveProcs, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	return out, nil
}

// ---------- 接口 ----------

func parseSSHGuardDryRunDays(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultSSHGuardDryRunDays, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxSSHGuardDryRunDays {
		return 0, errors.New("days 必须是 1 到 90 之间的整数")
	}
	return n, nil
}

// handleAdminSSHGuardDryRun：GET /api/admin/ssh-guard/dry-run（超级管理员，只读）。
func (s *Server) handleAdminSSHGuardDryRun(c *gin.Context) {
	backend := s.sshGuardBackend()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}
	days, err := parseSSHGuardDryRunDays(c.Query("days"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now := inBeijing(s.sshGuardNow())
	data, err := backend.LoadSSHGuardDryRunData(c.Request.Context(), now.AddDate(0, 0, -days))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var auth map[string]agentAuthNodeSummary
	if s.agentAuthLog != nil {
		auth = s.agentAuthLog.recentByNode(now, sshGuardAuthFailureWindow)
	}
	c.JSON(http.StatusOK, buildSSHGuardDryRun(data, now, days, auth, s.guardStateFetches.snapshot()))
}

func (s *Server) registerSSHGuardDryRunRoutes(admin *gin.RouterGroup) {
	admin.GET("/ssh-guard/dry-run", s.requireSuperAdmin(), s.handleAdminSSHGuardDryRun)
}
