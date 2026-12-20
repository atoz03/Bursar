package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 只读快照的短时缓存（TTL + singleflight）。多个浏览器同时轮询同一份全集群数据时只查一次数据库。
//
// 权限边界：缓存里只放与请求者无关的全集群数据，由 Server 上的 shared* 方法统一读取（GPU 空转列表例外：
// 缓存整个响应，但它只对超级管理员开放，且对所有人相同）。高级用户的节点可见性、普通用户的节点绑定、GPU 可见性、
// 占卡声明与同节点互见关系一律不缓存：每次请求都重新读取，在取出缓存之后过滤，因此收回权限立即生效。
//
// 取出的值由并发请求共享，只能读取，不能修改（过滤时写入新的切片）。
//
// 新鲜度：管理端任何写操作完成后清空缓存（invalidateReadCacheOnWrite），管理员总能看到自己的修改；
// 其余变化（Agent 每 60 秒一次的上报）最多延迟一个 TTL。
const (
	clusterSnapshotTTL = 3 * time.Second
	storageUsageTTL    = 5 * time.Second

	readCacheMaxEntries  = 256
	readCacheLoadTimeout = 20 * time.Second

	// clusterSnapshotMaxNodes 与 ListNodes / ListNodeMonitorStatuses 的上限一致。
	clusterSnapshotMaxNodes = 2000
)

type readCacheEntry struct {
	value     any
	expiresAt time.Time
}

type readCacheCall struct {
	done  chan struct{}
	value any
	err   error
}

// readCache 的零值可直接使用。
type readCache struct {
	mu      sync.Mutex
	now     func() time.Time // 为空时使用 time.Now；单元测试注入固定时钟
	entries map[string]readCacheEntry
	calls   map[string]*readCacheCall
}

func (c *readCache) clockLocked() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// readThrough 返回 key 的缓存值；没有或已过期时调用 load，同一 key 的并发调用只加载一次。
// 加载使用与请求解绑的 context：发起加载的浏览器断开不会让其他等待者一起失败。错误不缓存。
func readThrough[T any](ctx context.Context, c *readCache, key string, ttl time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	c.mu.Lock()
	start := c.clockLocked()
	if e, ok := c.entries[key]; ok && start.Before(e.expiresAt) {
		c.mu.Unlock()
		return e.value.(T), nil
	}
	call, inFlight := c.calls[key]
	if !inFlight {
		call = &readCacheCall{done: make(chan struct{})}
		if c.calls == nil {
			c.calls = make(map[string]*readCacheCall)
		}
		c.calls[key] = call
		go func() {
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readCacheLoadTimeout)
			defer cancel()
			value, err := loadRecovered(loadCtx, load)
			// 有效期从开始加载时算起：数据反映的是那一刻的状态。
			c.finish(key, call, value, err, start.Add(ttl))
		}()
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		if call.err != nil {
			return zero, call.err
		}
		return call.value.(T), nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// loadRecovered 把 panic 转成错误：加载在独立 goroutine 里，gin.Recovery 接不住。
func loadRecovered[T any](ctx context.Context, load func(context.Context) (T, error)) (value T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("读取缓存数据时 panic：%v", r)
		}
	}()
	return load(ctx)
}

func (c *readCache) finish(key string, call *readCacheCall, value any, err error, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call.value, call.err = value, err
	close(call.done)
	// 加载期间缓存被清空过：结果可能早于那次修改，只交给已在等待的请求，不写入缓存。
	if c.calls[key] != call {
		return
	}
	delete(c.calls, key)
	if err != nil {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]readCacheEntry)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= readCacheMaxEntries {
		c.evictOldestLocked()
	}
	c.entries[key] = readCacheEntry{value: value, expiresAt: expiresAt}
}

func (c *readCache) evictOldestLocked() {
	oldest := ""
	var oldestAt time.Time
	for key, e := range c.entries {
		if oldest == "" || e.expiresAt.Before(oldestAt) {
			oldest, oldestAt = key, e.expiresAt
		}
	}
	delete(c.entries, oldest)
}

// invalidate 清空全部缓存；进行中的加载不再写入缓存，之后的请求会重新加载。
func (c *readCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	clear(c.calls)
}

// invalidateReadCacheOnWrite 挂在管理端路由组上：写请求处理完、响应结束之前清空缓存。
// 不区分具体接口，新增的写接口不需要记得自己失效缓存。
func (s *Server) invalidateReadCacheOnWrite() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		defer s.readCache.invalidate()
		c.Next()
	}
}

// ---------- 全集群共享快照 ----------

var errSharedSnapshotUnavailable = errors.New("database unavailable")

// sharedNodes 返回全部节点（按最近心跳倒序）。
func (s *Server) sharedNodes(ctx context.Context) ([]NodeStatus, error) {
	backend := s.governanceBackend()
	if backend == nil {
		return nil, errSharedSnapshotUnavailable
	}
	return readThrough(ctx, &s.readCache, "nodes", clusterSnapshotTTL, func(ctx context.Context) ([]NodeStatus, error) {
		return backend.ListNodes(ctx, clusterSnapshotMaxNodes)
	})
}

// sharedNodeHealth 返回全部节点的巡检快照。
func (s *Server) sharedNodeHealth(ctx context.Context) ([]NodeHealthSnapshot, error) {
	backend := s.governanceBackend()
	if backend == nil {
		return nil, errSharedSnapshotUnavailable
	}
	return readThrough(ctx, &s.readCache, "node-health", clusterSnapshotTTL, backend.ListNodeHealthSnapshots)
}

// sharedNodeMonitors 返回全部节点的整机 / 逐卡指标（按上报时间倒序）。
func (s *Server) sharedNodeMonitors(ctx context.Context) ([]NodeMonitorStatus, error) {
	return readThrough(ctx, &s.readCache, "node-monitors", clusterSnapshotTTL, func(ctx context.Context) ([]NodeMonitorStatus, error) {
		return s.store.ListNodeMonitorStatuses(ctx, clusterSnapshotMaxNodes)
	})
}

type storageUserUsage struct {
	Homes  []StorageHomeUsage
	Quotas []StorageQuotaUsage
}

// sharedStorageUserUsage 返回全部节点的家目录与配额用量。
func (s *Server) sharedStorageUserUsage(ctx context.Context) (storageUserUsage, error) {
	backend := s.governanceBackend()
	if backend == nil {
		return storageUserUsage{}, errSharedSnapshotUnavailable
	}
	return readThrough(ctx, &s.readCache, "storage-user-usage", storageUsageTTL, func(ctx context.Context) (storageUserUsage, error) {
		homes, quotas, err := backend.ListStorageUserUsage(ctx)
		return storageUserUsage{Homes: homes, Quotas: quotas}, err
	})
}

// sharedNodeStatus 从共享的节点列表里取一个节点；列表里没有时（例如刚接入的节点）直接查询。
// 节点不存在时返回 sql.ErrNoRows，与 GetNodeStatus 一致。
func (s *Server) sharedNodeStatus(ctx context.Context, nodeID string) (NodeStatus, error) {
	nodeID = strings.TrimSpace(nodeID)
	nodes, err := s.sharedNodes(ctx)
	if err != nil {
		return NodeStatus{}, err
	}
	for i := range nodes {
		if strings.TrimSpace(nodes[i].NodeID) == nodeID {
			return nodes[i], nil
		}
	}
	return s.store.GetNodeStatus(ctx, nodeID)
}

// parseNodeListLimit 与 ListNodes 对 limit 的处理一致：缺省或超出范围时取 200。
func parseNodeListLimit(raw string) int {
	limit, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || limit <= 0 || limit > clusterSnapshotMaxNodes {
		return 200
	}
	return limit
}

// filterVisibleNodes 返回 visible 中列出的节点，写入新切片，不改动共享的输入。
func filterVisibleNodes(nodes []NodeStatus, visible []string) []NodeStatus {
	allowed := make(map[string]struct{}, len(visible))
	for _, id := range visible {
		allowed[strings.TrimSpace(id)] = struct{}{}
	}
	out := make([]NodeStatus, 0, len(visible))
	for _, n := range nodes {
		if _, ok := allowed[strings.TrimSpace(n.NodeID)]; ok {
			out = append(out, n)
		}
	}
	return out
}

// nodesVisibleToRequest 读取共享的节点列表并按当前请求者的权限过滤：管理员看到全部，高级用户只看到
// 被授权的节点。可见性每次都从数据库读取，不进入缓存。
func (s *Server) nodesVisibleToRequest(c *gin.Context, limit int) ([]NodeStatus, error) {
	nodes, err := s.sharedNodes(c.Request.Context())
	if err != nil {
		return nil, err
	}
	nodes = nodes[:min(len(nodes), limit)]
	if getAuthRole(c) != "power_user" {
		return nodes, nil
	}
	visible, err := s.store.ListVisibleNodeIDsForPowerUser(c.Request.Context(), strings.TrimSpace(c.GetString("auth_user")))
	if err != nil {
		return nil, err
	}
	return filterVisibleNodes(nodes, visible), nil
}

// liveWorkspaceBackend 供“我的节点”看板轮询使用：节点状态、整机指标与最近一次运行时快照取自共享快照，
// 同一节点的多个用户只查一次。绑定关系、GPU 可见性、占卡声明与互见关系仍走内嵌的实时查询，
// 隐私过滤由 buildUserLiveNode 按请求者逐次完成。写操作的校验不使用这个实现。
type liveWorkspaceBackend struct {
	storeUserWorkspaceBackend
}

func (b liveWorkspaceBackend) LookupNodeStatus(ctx context.Context, nodeID string) (NodeStatus, bool, error) {
	st, err := b.srv.sharedNodeStatus(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeStatus{}, false, nil
	}
	return st, err == nil, err
}

func (b liveWorkspaceBackend) GetNodeMonitorStatus(ctx context.Context, nodeID string) (NodeMonitorStatus, bool, error) {
	monitors, err := b.srv.sharedNodeMonitors(ctx)
	if err != nil {
		return NodeMonitorStatus{}, false, err
	}
	for i := range monitors {
		if strings.TrimSpace(monitors[i].NodeID) == strings.TrimSpace(nodeID) {
			return monitors[i], true, nil
		}
	}
	return b.Store.GetNodeMonitorStatus(ctx, nodeID)
}

func (b liveWorkspaceBackend) GetLatestNodeRuntimeSnapshot(ctx context.Context, nodeID string) (NodeRuntimeSnapshot, bool, error) {
	type result struct {
		snapshot NodeRuntimeSnapshot
		found    bool
	}
	r, err := readThrough(ctx, &b.srv.readCache, "runtime-snapshot:"+strings.TrimSpace(nodeID), clusterSnapshotTTL, func(ctx context.Context) (result, error) {
		snapshot, found, err := b.Store.GetLatestNodeRuntimeSnapshot(ctx, nodeID)
		return result{snapshot, found}, err
	})
	return r.snapshot, r.found, err
}

// liveWorkspaceReads 把生产存储换成共享快照版本；单元测试注入的内存实现原样返回。
func (s *Server) liveWorkspaceReads(b userWorkspaceBackend) userWorkspaceBackend {
	if store, ok := b.(storeUserWorkspaceBackend); ok {
		return liveWorkspaceBackend{store}
	}
	return b
}
