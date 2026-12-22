package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 空卡提醒：用户订阅“某台节点 / 某个型号至少空出 N 张 GPU”，连续两次实时上报都满足时发送一次个人通知。
//   - GET    /api/user/gpu-watches      本人进行中的订阅，以及最近 7 天触发过的订阅
//   - POST   /api/user/gpu-watches      新建订阅：每人最多 5 条进行中，同一条件不能重复订阅
//   - DELETE /api/user/gpu-watches/:id  取消进行中的订阅，或移除已触发的记录
//
// 空闲口径与“我的节点”一致：没有计算进程、没有归属进程，且显存占用低于 5%；只统计对订阅人可见、
// 且没有独享分配给其他账号的卡。订阅只对本人已绑定的节点生效，按型号订阅也只在这些节点里匹配。
// 连续次数在内存里按（订阅, 节点）累计，控制器重启后重新计数。触发时先在数据库里把订阅改为 triggered
// （并发上报里只有一次能成功），再入队 user.gpu.available。HA 备机不评估：既不改订阅状态，也不发送。

const (
	gpuWatchTargetNode     = "node"
	gpuWatchTargetGPUModel = "gpu_model"

	gpuWatchStatusActive    = "active"
	gpuWatchStatusTriggered = "triggered"
	gpuWatchStatusCancelled = "cancelled"

	gpuWatchMaxActivePerUser = 5
	gpuWatchRequiredReports  = 2
	gpuWatchRecentWindow     = 7 * 24 * time.Hour
	gpuWatchKeepClosedFor    = 30 * 24 * time.Hour
	gpuWatchListLimit        = 50
	gpuWatchEvaluateTimeout  = 10 * time.Second

	advisoryLockGPUWatch = 98001
)

// UserGPUWatch 是一条空卡提醒订阅。triggered_* 在触发前为空。
type UserGPUWatch struct {
	ID                int64      `json:"id"`
	BillingUsername   string     `json:"-"`
	TargetType        string     `json:"target_type"`
	TargetValue       string     `json:"target_value"`
	MinFreeGPUs       int        `json:"min_free_gpus"`
	Status            string     `json:"status"`
	TriggeredNodeID   string     `json:"triggered_node_id"`
	TriggeredFreeGPUs int        `json:"triggered_free_gpus"`
	TriggeredAt       *time.Time `json:"triggered_at"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// gpuWatchCandidate 是某台节点上需要评估的一条订阅，带上订阅人在该节点的本地账号。
type gpuWatchCandidate struct {
	Watch          UserGPUWatch
	LocalUsernames []string
}

var (
	errGPUWatchLimitReached = newWorkspaceError(http.StatusConflict, "gpu_watch_limit_reached", fmt.Sprintf("最多同时保留 %d 条进行中的空卡提醒，请先取消不需要的提醒", gpuWatchMaxActivePerUser))
	errGPUWatchDuplicate    = newWorkspaceError(http.StatusConflict, "gpu_watch_duplicate", "相同条件的空卡提醒已在进行中")
	errGPUWatchRole         = newWorkspaceError(http.StatusForbidden, "gpu_watch_role_unsupported", "当前账号不能接收空卡提醒（仅普通用户与高级用户）")
)

// ---------- 纯函数：空闲卡与可用范围 ----------

// watchedGPU 是一张卡的序号与型号。
type watchedGPU struct {
	Index int
	Model string
}

func gpuModelKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// freeGPUsFromReport 返回一次上报里空闲的卡（按序号升序）；没有逐卡指标时返回空。
func freeGPUsFromReport(data MetricsData) []watchedGPU {
	if !data.MonitorMetricsAvailable {
		return nil
	}
	occupied := map[int32]bool{}
	for _, p := range data.Users {
		if strings.TrimSpace(p.Username) == "" {
			continue
		}
		for _, usage := range p.GPUUsage {
			if usage.GPUID >= 0 {
				occupied[usage.GPUID] = true
			}
		}
	}
	out := make([]watchedGPU, 0, len(data.GPUDevices))
	for _, d := range normalizeMonitorGPUDevices(data.GPUDevices) {
		// 显存先按“我的节点”的展示精度取整，两处判定不会因为舍入不同而不一致。
		if occupied[d.Index] || !gpuDeviceIdle(d.ComputeProcesses, roundWorkspace(d.MemoryUsedMB, 1), roundWorkspace(d.MemoryTotalMB, 1)) {
			continue
		}
		model := strings.TrimSpace(d.Name)
		if model == "" {
			model = strings.TrimSpace(data.GPUModel)
		}
		out = append(out, watchedGPU{Index: int(d.Index), Model: model})
	}
	return out
}

// usableBy 判断一张卡是否归订阅人使用：对他可见，且没有独享分配给其他账号。
func (sc nodeGPUScope) usableBy(idx int) bool {
	return sc.Visibility.allows(idx) && (!sc.ExclusiveOther[idx] || sc.ExclusiveMine[idx])
}

// matchWatchedGPUs 从空闲卡中挑出某条订阅关心的型号。
func matchWatchedGPUs(w UserGPUWatch, free []watchedGPU) []watchedGPU {
	if w.TargetType != gpuWatchTargetGPUModel {
		return free
	}
	want := gpuModelKey(w.TargetValue)
	out := make([]watchedGPU, 0, len(free))
	for _, g := range free {
		if gpuModelKey(g.Model) == want {
			out = append(out, g)
		}
	}
	return out
}

// nodeGPUInventory 返回订阅人在一台节点上可用的全部 GPU（不看是否空闲）；节点没有上报 GPU 时为空。
func nodeGPUInventory(rt userNodeRuntime, locals []string) []watchedGPU {
	scope := buildNodeGPUScope(rt, locals)
	out := []watchedGPU{}
	add := func(idx int, model string) {
		if !scope.usableBy(idx) {
			return
		}
		if model = strings.TrimSpace(model); model == "" && rt.StatusKnown {
			model = strings.TrimSpace(rt.Status.GPUModel)
		}
		out = append(out, watchedGPU{Index: idx, Model: model})
	}
	if rt.MonitorKnown && len(rt.Monitor.GPUDevices) > 0 {
		for _, d := range rt.Monitor.GPUDevices {
			add(int(d.Index), d.Name)
		}
		return out
	}
	if rt.StatusKnown {
		for idx := 0; idx < rt.Status.GPUCount; idx++ {
			add(idx, rt.Status.GPUModel)
		}
	}
	return out
}

// ---------- 纯函数：新建订阅 ----------

type userGPUWatchCreateReq struct {
	TargetType  string `json:"target_type"`
	TargetValue string `json:"target_value"`
	MinFreeGPUs int    `json:"min_free_gpus"`
}

// normalizeGPUWatchCreate 校验订阅条件。inventory 是订阅人各绑定节点上可用的 GPU：张数超过可用卡数的订阅永远不会触发，直接拒绝。
func normalizeGPUWatchCreate(req userGPUWatchCreateReq, me string, inventory map[string][]watchedGPU) (UserGPUWatch, error) {
	value := strings.TrimSpace(req.TargetValue)
	out := UserGPUWatch{BillingUsername: me, MinFreeGPUs: req.MinFreeGPUs, Status: gpuWatchStatusActive}
	if req.MinFreeGPUs < 1 {
		return out, workspaceBadRequest("invalid_min_free_gpus", "空闲 GPU 数至少为 1")
	}
	switch strings.TrimSpace(req.TargetType) {
	case gpuWatchTargetNode:
		gpus, bound := inventory[value]
		if !bound {
			return out, errUserNodeNotMapped
		}
		if len(gpus) == 0 {
			return out, workspaceBadRequest("node_gpu_unknown", "该节点没有你可用的 GPU，或还没有上报 GPU 信息")
		}
		if req.MinFreeGPUs > len(gpus) {
			return out, workspaceBadRequest("invalid_min_free_gpus", fmt.Sprintf("该节点上你可用的 GPU 共 %d 张", len(gpus)))
		}
		out.TargetType, out.TargetValue = gpuWatchTargetNode, value
		return out, nil
	case gpuWatchTargetGPUModel:
		want, display, most := gpuModelKey(value), "", 0
		for _, nodeID := range sortedKeys(inventory) {
			n := 0
			for _, g := range inventory[nodeID] {
				if want != "" && gpuModelKey(g.Model) == want {
					n++
					if display == "" {
						display = strings.TrimSpace(g.Model)
					}
				}
			}
			most = max(most, n)
		}
		if most == 0 {
			return out, workspaceBadRequest("gpu_model_not_found", "你绑定的节点中没有该型号的 GPU")
		}
		if req.MinFreeGPUs > most {
			return out, workspaceBadRequest("invalid_min_free_gpus", fmt.Sprintf("该型号单台节点上你可用的 GPU 最多 %d 张", most))
		}
		out.TargetType, out.TargetValue = gpuWatchTargetGPUModel, display
		return out, nil
	}
	return out, workspaceBadRequest("invalid_target_type", "target_type 仅支持 node 或 gpu_model")
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func checkGPUWatchQuota(activeCount int, duplicate bool) error {
	if duplicate {
		return errGPUWatchDuplicate
	}
	if activeCount >= gpuWatchMaxActivePerUser {
		return errGPUWatchLimitReached
	}
	return nil
}

// ---------- 连续次数 ----------

type gpuWatchKey struct {
	WatchID int64
	NodeID  string
}

type gpuWatchStreak struct {
	Count  int
	LastAt time.Time
}

// gpuWatchTracker 按（订阅, 节点）记录连续满足条件的上报次数。零值可直接使用。
type gpuWatchTracker struct {
	mu       sync.Mutex
	streaks  map[gpuWatchKey]gpuWatchStreak
	lastSeen map[string]time.Time
}

// observe 用节点一次上报中满足条件的订阅推进计数，返回连续次数已达到 required 的订阅。
// 该节点上不在 satisfied 里的订阅（条件不再满足、已取消、已解绑）清零；距上次命中超过 maxGap 时重新计数。
func (t *gpuWatchTracker) observe(nodeID string, satisfied []int64, at time.Time, maxGap time.Duration, required int) map[int64]bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.streaks == nil {
		t.streaks = make(map[gpuWatchKey]gpuWatchStreak)
		t.lastSeen = make(map[string]time.Time)
	}
	// 评估在后台进行，乱序到达的旧上报不能改写较新的结果。
	if last, ok := t.lastSeen[nodeID]; ok && at.Before(last) {
		return nil
	}
	t.lastSeen[nodeID] = at
	present := make(map[int64]bool, len(satisfied))
	ready := make(map[int64]bool)
	for _, id := range satisfied {
		if present[id] {
			continue
		}
		present[id] = true
		key := gpuWatchKey{WatchID: id, NodeID: nodeID}
		st := t.streaks[key]
		if st.Count > 0 && maxGap > 0 && at.Sub(st.LastAt) > maxGap {
			st.Count = 0
		}
		st.Count++
		st.LastAt = at
		t.streaks[key] = st
		if st.Count >= required {
			ready[id] = true
		}
	}
	for key := range t.streaks {
		if key.NodeID == nodeID && !present[key.WatchID] {
			delete(t.streaks, key)
		}
	}
	return ready
}

// ---------- 存储 ----------

type gpuWatchBackend interface {
	ListUserGPUWatches(ctx context.Context, username string, triggeredSince time.Time, limit int) ([]UserGPUWatch, error)
	// CreateUserGPUWatch 在用户级事务锁内调用 check（进行中的订阅数、是否已有相同条件），返回错误时不插入。
	CreateUserGPUWatch(ctx context.Context, in UserGPUWatch, now time.Time, check func(activeCount int, duplicate bool) error) (UserGPUWatch, error)
	RemoveUserGPUWatch(ctx context.Context, username string, id int64, now time.Time) (string, error)
	ListActiveGPUWatchesForNode(ctx context.Context, nodeID string, models []string) ([]gpuWatchCandidate, error)
	ClaimUserGPUWatch(ctx context.Context, id int64, nodeID string, freeGPUs int, now time.Time) (bool, error)
	ReleaseUserGPUWatch(ctx context.Context, id int64, claimedAt time.Time) error
	CountPersonalEventChannels(ctx context.Context, username string, eventType string) (int, error)
}

func (s *Server) gpuWatchStorage() gpuWatchBackend {
	if s.gpuWatchStore != nil {
		return s.gpuWatchStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

const userGPUWatchColumns = `w.id, w.billing_username, w.target_type, w.target_value, w.min_free_gpus, w.status,
       w.triggered_node_id, w.triggered_free_gpus, w.triggered_at, w.created_at, w.updated_at`

func scanUserGPUWatch(row interface{ Scan(dest ...any) error }, extra ...any) (UserGPUWatch, error) {
	var w UserGPUWatch
	var triggeredAt sql.NullTime
	dest := []any{
		&w.ID, &w.BillingUsername, &w.TargetType, &w.TargetValue, &w.MinFreeGPUs, &w.Status,
		&w.TriggeredNodeID, &w.TriggeredFreeGPUs, &triggeredAt, &w.CreatedAt, &w.UpdatedAt,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return UserGPUWatch{}, err
	}
	w.TriggeredAt = beijingTimePtr(triggeredAt)
	w.CreatedAt = inBeijing(w.CreatedAt)
	w.UpdatedAt = inBeijing(w.UpdatedAt)
	return w, nil
}

// ListUserGPUWatches 返回进行中的订阅（新建的在前），其后是 triggeredSince 之后触发的订阅。
func (s *Store) ListUserGPUWatches(ctx context.Context, username string, triggeredSince time.Time, limit int) ([]UserGPUWatch, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+userGPUWatchColumns+`
FROM user_gpu_watches w
WHERE w.billing_username = $1
  AND (w.status = 'active' OR (w.status = 'triggered' AND w.triggered_at >= $2))
ORDER BY (w.status = 'active') DESC, COALESCE(w.triggered_at, w.created_at) DESC, w.id DESC
LIMIT $3`, strings.TrimSpace(username), triggeredSince, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserGPUWatch, 0)
	for rows.Next() {
		w, err := scanUserGPUWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) CreateUserGPUWatch(ctx context.Context, in UserGPUWatch, now time.Time, check func(activeCount int, duplicate bool) error) (UserGPUWatch, error) {
	in.BillingUsername = strings.TrimSpace(in.BillingUsername)
	if in.BillingUsername == "" {
		return UserGPUWatch{}, errors.New("billing_username 不能为空")
	}
	var out UserGPUWatch
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockGPUWatch, in.BillingUsername); err != nil {
			return err
		}
		// 顺带清理该用户早已结束的订阅，表不会无限增长。
		if _, err := tx.ExecContext(ctx, `
DELETE FROM user_gpu_watches
WHERE billing_username = $1 AND status <> 'active' AND updated_at < $2`, in.BillingUsername, now.Add(-gpuWatchKeepClosedFor)); err != nil {
			return err
		}
		var active int
		var duplicate bool
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(BOOL_OR(target_type = $2 AND target_value = $3 AND min_free_gpus = $4), FALSE)
FROM user_gpu_watches
WHERE billing_username = $1 AND status = 'active'`,
			in.BillingUsername, in.TargetType, in.TargetValue, in.MinFreeGPUs).Scan(&active, &duplicate); err != nil {
			return err
		}
		if check != nil {
			if err := check(active, duplicate); err != nil {
				return err
			}
		}
		var err error
		out, err = scanUserGPUWatch(tx.QueryRowContext(ctx, `
INSERT INTO user_gpu_watches AS w(billing_username, target_type, target_value, min_free_gpus, status, created_at, updated_at)
VALUES($1, $2, $3, $4, 'active', $5, $5)
RETURNING `+userGPUWatchColumns, in.BillingUsername, in.TargetType, in.TargetValue, in.MinFreeGPUs, now))
		return err
	})
	if err != nil {
		return UserGPUWatch{}, err
	}
	return out, nil
}

// RemoveUserGPUWatch：进行中的订阅改为 cancelled；已触发的记录直接删除。不存在或不属于本人时返回 sql.ErrNoRows。
func (s *Store) RemoveUserGPUWatch(ctx context.Context, username string, id int64, now time.Time) (string, error) {
	username = strings.TrimSpace(username)
	res, err := s.db.ExecContext(ctx, `
UPDATE user_gpu_watches
SET status = 'cancelled', updated_at = $3
WHERE id = $1 AND billing_username = $2 AND status = 'active'`, id, username, now)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n > 0 {
		return gpuWatchStatusCancelled, nil
	}
	res, err = s.db.ExecContext(ctx, `DELETE FROM user_gpu_watches WHERE id = $1 AND billing_username = $2 AND status = 'triggered'`, id, username)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 {
		return "", sql.ErrNoRows
	}
	return "removed", nil
}

// ListActiveGPUWatchesForNode 返回一次上报需要评估的订阅：订阅人必须仍绑定该节点，
// 目标是该节点本身或节点上的某个型号（models 为小写型号名）。
func (s *Store) ListActiveGPUWatchesForNode(ctx context.Context, nodeID string, models []string) ([]gpuWatchCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+userGPUWatchColumns+`, ARRAY_AGG(una.local_username ORDER BY una.local_username)
FROM user_gpu_watches w
JOIN user_node_accounts una ON una.node_id = $1 AND una.billing_username = w.billing_username
WHERE w.status = 'active'
  AND ((w.target_type = 'node' AND w.target_value = $1)
    OR (w.target_type = 'gpu_model' AND LOWER(w.target_value) = ANY($2)))
GROUP BY w.id
ORDER BY w.id`, strings.TrimSpace(nodeID), pq.Array(models))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]gpuWatchCandidate, 0)
	for rows.Next() {
		var c gpuWatchCandidate
		if c.Watch, err = scanUserGPUWatch(rows, pq.Array(&c.LocalUsernames)); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClaimUserGPUWatch 把进行中的订阅改为 triggered；已触发或已取消时返回 false，因此每条订阅至多触发一次。
func (s *Store) ClaimUserGPUWatch(ctx context.Context, id int64, nodeID string, freeGPUs int, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE user_gpu_watches
SET status = 'triggered', triggered_node_id = $2, triggered_free_gpus = $3, triggered_at = $4, updated_at = $4
WHERE id = $1 AND status = 'active'`, id, strings.TrimSpace(nodeID), freeGPUs, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseUserGPUWatch 撤销一次刚完成的 ClaimUserGPUWatch（通知未能入队时使用），订阅恢复为进行中。
func (s *Store) ReleaseUserGPUWatch(ctx context.Context, id int64, claimedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE user_gpu_watches
SET status = 'active', triggered_node_id = '', triggered_free_gpus = 0, triggered_at = NULL, updated_at = NOW()
WHERE id = $1 AND status = 'triggered' AND triggered_at = $2`, id, claimedAt)
	return err
}

// CountPersonalEventChannels 返回会实时收到某个个人事件的通道数：启用且订阅了该事件的个人通道，加上启用的浏览器推送订阅。
func (s *Store) CountPersonalEventChannels(ctx context.Context, username string, eventType string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT (
  SELECT COUNT(*)
  FROM admin_notification_channels
  WHERE enabled = TRUE AND scope = 'personal' AND owner_username = $1 AND $2 = ANY(subscribed_events)
) + (
  SELECT COUNT(*) FROM user_web_push_subscriptions WHERE username = $1 AND enabled = TRUE
)`,
		strings.TrimSpace(username), eventType).Scan(&n)
	return n, err
}

// ---------- 评估 ----------

func gpuWatchTargetText(w UserGPUWatch) string {
	if w.TargetType == gpuWatchTargetGPUModel {
		return w.TargetValue
	}
	return "节点 " + w.TargetValue
}

func gpuWatchNotificationEvent(w UserGPUWatch, nodeID string, free []watchedGPU, now time.Time) AdminNotificationEvent {
	indices := make([]int, 0, len(free))
	labels := make([]string, 0, len(free))
	models := make([]string, 0, 1)
	seen := map[string]bool{}
	for _, g := range free {
		indices = append(indices, g.Index)
		labels = append(labels, strconv.Itoa(g.Index))
		if key := gpuModelKey(g.Model); key != "" && !seen[key] {
			seen[key] = true
			models = append(models, strings.TrimSpace(g.Model))
		}
	}
	model := strings.Join(models, " / ")
	if model == "" {
		model = "-"
	}
	at := formatRFC3339InBeijing(inBeijing(now))
	return AdminNotificationEvent{
		EventType:      NotifyEventUserGPUAvailable,
		TargetUsername: w.BillingUsername,
		DedupeKey:      fmt.Sprintf("user_gpu_watch:%d", w.ID),
		Title:          fmt.Sprintf("空卡提醒：%s 有 %d 张空闲 GPU", nodeID, len(free)),
		Body: fmt.Sprintf(
			"空闲卡 %s（%s），已满足「%s ≥ %d 张」，可立即上机。本提醒仅发一次，续订请到「我的节点」。",
			strings.Join(labels, ", "), model, gpuWatchTargetText(w), w.MinFreeGPUs,
		),
		LinkPath: "/user/nodes",
		Data: map[string]any{
			"watch_id":      w.ID,
			"node_id":       nodeID,
			"gpu_model":     model,
			"gpu_indices":   indices,
			"free_gpus":     len(free),
			"target_type":   w.TargetType,
			"target_value":  w.TargetValue,
			"min_free_gpus": w.MinFreeGPUs,
			"observed_at":   at,
		},
	}
}

func (s *Server) emitGPUWatchNotification(ctx context.Context, ev AdminNotificationEvent) error {
	if s.gpuWatchNotify != nil {
		return s.gpuWatchNotify(ev)
	}
	if s.store == nil || s.store.db == nil {
		return errors.New("database unavailable")
	}
	n, err := s.store.EnqueueAdminNotification(ctx, ev)
	if err == nil && n > 0 {
		s.wakeAdminNotificationWorker()
	}
	return err
}

// loadGPUWatchScope 读取订阅人在该节点上的 GPU 可见性与独享分配（与“我的节点”同一口径）。
func loadGPUWatchScope(ctx context.Context, b userWorkspaceBackend, nodeID string, locals []string) (nodeGPUScope, error) {
	var rt userNodeRuntime
	var err error
	if rt.Status, rt.StatusKnown, err = b.LookupNodeStatus(ctx, nodeID); err != nil {
		return nodeGPUScope{}, err
	}
	for _, local := range locals {
		policy, found, err := b.GetNodeUserGPUVisibility(ctx, nodeID, local)
		if err != nil {
			return nodeGPUScope{}, err
		}
		if !found {
			policy = nil
		}
		rt.Visibility = append(rt.Visibility, policy)
	}
	if rt.StatusKnown && rt.Status.SSHExclusiveEnabled {
		if rt.Exclusive, err = b.ListNodeExclusiveGPUAssignments(ctx, nodeID, 10000); err != nil {
			return nodeGPUScope{}, err
		}
	}
	return buildNodeGPUScope(rt, locals), nil
}

// evaluateGPUWatches 用一次实时上报评估该节点上的空卡提醒，返回本次触发的订阅数。
func (s *Server) evaluateGPUWatches(ctx context.Context, data MetricsData, now time.Time) (int, error) {
	nodeID := strings.TrimSpace(data.NodeID)
	watches, workspace := s.gpuWatchStorage(), s.userWorkspace()
	if nodeID == "" || watches == nil || workspace == nil {
		return 0, nil
	}
	models := make([]string, 0, 1)
	seen := map[string]bool{}
	for _, d := range data.GPUDevices {
		name := d.Name
		if strings.TrimSpace(name) == "" {
			name = data.GPUModel
		}
		if key := gpuModelKey(name); key != "" && !seen[key] {
			seen[key] = true
			models = append(models, key)
		}
	}
	candidates, err := watches.ListActiveGPUWatchesForNode(ctx, nodeID, models)
	if err != nil {
		return 0, err
	}
	free := freeGPUsFromReport(data)
	satisfied := make([]int64, 0, len(candidates))
	usable := make(map[int64][]watchedGPU, len(candidates))
	for _, c := range candidates {
		matched := matchWatchedGPUs(c.Watch, free)
		if len(matched) < c.Watch.MinFreeGPUs {
			continue
		}
		scope, err := loadGPUWatchScope(ctx, workspace, nodeID, c.LocalUsernames)
		if err != nil {
			return 0, err
		}
		mine := make([]watchedGPU, 0, len(matched))
		for _, g := range matched {
			if scope.usableBy(g.Index) {
				mine = append(mine, g)
			}
		}
		if len(mine) >= c.Watch.MinFreeGPUs {
			satisfied = append(satisfied, c.Watch.ID)
			usable[c.Watch.ID] = mine
		}
	}
	ready := s.gpuWatches.observe(nodeID, satisfied, now, s.cfg.gpuIdleSettings().MaxGap, gpuWatchRequiredReports)
	triggered := 0
	for _, c := range candidates {
		if !ready[c.Watch.ID] {
			continue
		}
		gpus := usable[c.Watch.ID]
		// 数据库只保留到微秒：先截断，ReleaseUserGPUWatch 才能按触发时间精确匹配。
		claimedAt := now.Truncate(time.Microsecond)
		claimed, err := watches.ClaimUserGPUWatch(ctx, c.Watch.ID, nodeID, len(gpus), claimedAt)
		if err != nil {
			return triggered, err
		}
		if !claimed {
			continue
		}
		if err := s.emitGPUWatchNotification(ctx, gpuWatchNotificationEvent(c.Watch, nodeID, gpus, now)); err != nil {
			// 没能入队：恢复为进行中，下一次上报重试；去重键保证已入队的通道不会收到第二条。
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			releaseErr := watches.ReleaseUserGPUWatch(releaseCtx, c.Watch.ID, claimedAt)
			cancel()
			return triggered, fmt.Errorf("空卡提醒 %d 入队失败: %w", c.Watch.ID, errors.Join(err, releaseErr))
		}
		triggered++
	}
	return triggered, nil
}

// observeGPUAvailability 在一次实时上报入库后于后台评估空卡提醒，不影响上报响应。
func (s *Server) observeGPUAvailability(data MetricsData, now time.Time) {
	if s.isHAStandbyController() || s.gpuWatchStorage() == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), gpuWatchEvaluateTimeout)
		defer cancel()
		if _, err := s.evaluateGPUWatches(ctx, data, now); err != nil {
			log.Printf("[warn] 空卡提醒评估失败：node=%s err=%v", strings.TrimSpace(data.NodeID), err)
		}
	}()
}

// ---------- 接口 ----------

func (s *Server) registerGPUWatchRoutes(user *gin.RouterGroup) {
	user.GET("/gpu-watches", s.handleUserGPUWatchesList)
	user.POST("/gpu-watches", s.handleUserGPUWatchCreate)
	user.DELETE("/gpu-watches/:id", s.handleUserGPUWatchDelete)
}

func (s *Server) gpuWatchSession(c *gin.Context) (gpuWatchBackend, userWorkspaceBackend, string, bool) {
	workspace, me, ok := s.workspaceSession(c)
	if !ok {
		return nil, nil, "", false
	}
	b := s.gpuWatchStorage()
	if b == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "存储未初始化"})
		return nil, nil, "", false
	}
	return b, workspace, me, true
}

// handleUserGPUWatchesList：GET /api/user/gpu-watches
func (s *Server) handleUserGPUWatchesList(c *gin.Context) {
	b, _, me, ok := s.gpuWatchSession(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	items, err := b.ListUserGPUWatches(ctx, me, s.userWorkspaceNow().Add(-gpuWatchRecentWindow), gpuWatchListLimit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	channels, err := b.CountPersonalEventChannels(ctx, me, NotifyEventUserGPUAvailable)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	active := 0
	for _, w := range items {
		if w.Status == gpuWatchStatusActive {
			active++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"watches":              items,
		"active_count":         active,
		"max_active":           gpuWatchMaxActivePerUser,
		"notify_channel_count": channels,
	})
}

// handleUserGPUWatchCreate：POST /api/user/gpu-watches
func (s *Server) handleUserGPUWatchCreate(c *gin.Context) {
	b, workspace, me, ok := s.gpuWatchSession(c)
	if !ok {
		return
	}
	// 超级管理员不接收个人中心事件，订阅了也不会有通知。
	if !canReceiveNotificationEvent(getAuthRole(c), getAuthPerms(c), NotifyEventUserGPUAvailable) {
		writeWorkspaceError(c, errGPUWatchRole, "")
		return
	}
	var req userGPUWatchCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	idx, ok := s.loadUserNodeMappingIndex(c, workspace, me)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	inventory := make(map[string][]watchedGPU, len(idx.Order))
	for _, nodeID := range idx.Order {
		if strings.TrimSpace(req.TargetType) == gpuWatchTargetNode && nodeID != strings.TrimSpace(req.TargetValue) {
			continue
		}
		rt, err := loadUserNodeRuntime(ctx, workspace, nodeID, idx.Locals[nodeID])
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		inventory[nodeID] = nodeGPUInventory(rt, idx.Locals[nodeID])
	}
	in, err := normalizeGPUWatchCreate(req, me, inventory)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	created, err := b.CreateUserGPUWatch(ctx, in, s.userWorkspaceNow(), checkGPUWatchQuota)
	if err != nil {
		writeWorkspaceError(c, err, "")
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "watch": created})
}

// handleUserGPUWatchDelete：DELETE /api/user/gpu-watches/:id
func (s *Server) handleUserGPUWatchDelete(c *gin.Context) {
	b, _, me, ok := s.gpuWatchSession(c)
	if !ok {
		return
	}
	id, ok := parseWorkspaceID(c, "id")
	if !ok {
		return
	}
	result, err := b.RemoveUserGPUWatch(c.Request.Context(), me, id, s.userWorkspaceNow())
	if err != nil {
		writeWorkspaceError(c, err, "空卡提醒不存在")
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "result": result})
}
