package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

// countingLoader 记录加载次数，每次返回递增的值。
func countingLoader(calls *atomic.Int64) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) { return calls.Add(1), nil }
}

func TestReadCacheServesWithinTTLAndReloadsAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		var calls atomic.Int64
		get := func(key string) int64 {
			v, err := readThrough(t.Context(), &c, key, 3*time.Second, countingLoader(&calls))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		if a, b := get("k"), get("k"); a != 1 || b != 1 {
			t.Fatalf("有效期内应命中缓存：%d %d", a, b)
		}
		time.Sleep(3*time.Second - time.Millisecond)
		if got := get("k"); got != 1 {
			t.Fatalf("未到期就重新加载：%d", got)
		}
		time.Sleep(time.Millisecond)
		if got := get("k"); got != 2 {
			t.Fatalf("到期后应重新加载：%d", got)
		}
		if got := get("other"); got != 3 {
			t.Fatalf("不同 key 不应共用：%d", got)
		}
	})
}

// 有效期从开始加载时算起：慢查询返回的是开始那一刻的数据，不能再多留一个完整的 TTL。
func TestReadCacheTTLStartsWhenLoadStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		var calls atomic.Int64
		slow := func(context.Context) (int64, error) {
			n := calls.Add(1)
			time.Sleep(2 * time.Second)
			return n, nil
		}
		_, _ = readThrough(t.Context(), &c, "k", 3*time.Second, slow)
		time.Sleep(1500 * time.Millisecond) // 距开始加载 3.5 秒，距加载完成 1.5 秒
		if got, _ := readThrough(t.Context(), &c, "k", 3*time.Second, slow); got != 2 {
			t.Fatalf("got %d want 2", got)
		}
	})
}

func TestReadCacheSingleflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		var calls atomic.Int64
		release := make(chan struct{})
		var wg sync.WaitGroup
		var failed atomic.Int64
		for range 50 {
			wg.Go(func() {
				v, err := readThrough(t.Context(), &c, "k", time.Second, func(context.Context) (int64, error) {
					n := calls.Add(1)
					<-release
					return n, nil
				})
				if err != nil || v != 1 {
					failed.Add(1)
				}
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		if calls.Load() != 1 || failed.Load() != 0 {
			t.Fatalf("并发请求应只加载一次：calls=%d failed=%d", calls.Load(), failed.Load())
		}
	})
}

// 发起加载的请求断开后，加载继续进行，其他等待者照常拿到结果；断开的请求立即返回。
func TestReadCacheSurvivesLeaderDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		release := make(chan struct{})
		load := func(ctx context.Context) (string, error) {
			select {
			case <-release:
				return "data", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		leaderCtx, disconnect := context.WithCancel(t.Context())
		leaderErr := make(chan error, 1)
		go func() {
			_, err := readThrough(leaderCtx, &c, "k", time.Second, load)
			leaderErr <- err
		}()
		synctest.Wait()
		type result struct {
			v   string
			err error
		}
		follower := make(chan result, 1)
		go func() {
			v, err := readThrough(t.Context(), &c, "k", time.Second, load)
			follower <- result{v, err}
		}()
		synctest.Wait()
		disconnect()
		if err := <-leaderErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("断开的请求应立即返回：%v", err)
		}
		close(release)
		if r := <-follower; r.err != nil || r.v != "data" {
			t.Fatalf("其他等待者不应受影响：%+v", r)
		}
	})
}

func TestReadCacheLoadTimeoutErrorsAndPanicsAreNotCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		// 加载卡死时由自身时限结束，不会永远占住这个 key。
		start := time.Now()
		_, err := readThrough(t.Context(), &c, "k", time.Second, func(ctx context.Context) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != readCacheLoadTimeout {
			t.Fatalf("err=%v elapsed=%s", err, time.Since(start))
		}
		if _, err := readThrough(t.Context(), &c, "k", time.Second, func(context.Context) (int, error) { return 0, errors.New("db down") }); err == nil || err.Error() != "db down" {
			t.Fatalf("err=%v", err)
		}
		if _, err := readThrough(t.Context(), &c, "k", time.Second, func(context.Context) (int, error) { panic("bad row") }); err == nil || !strings.Contains(err.Error(), "bad row") {
			t.Fatalf("panic 应转成错误：%v", err)
		}
		if v, err := readThrough(t.Context(), &c, "k", time.Second, func(context.Context) (int, error) { return 7, nil }); err != nil || v != 7 {
			t.Fatalf("错误之后应能重新加载：v=%d err=%v", v, err)
		}
	})
}

// 修改期间正在进行的加载可能读到修改前的数据：只交给已在等待的请求，之后的请求必须重新加载。
func TestReadCacheInvalidateDiscardsInFlightLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c readCache
		var state atomic.Int64
		state.Store(1)
		release := make(chan struct{})
		slowRead := func(context.Context) (int64, error) {
			v := state.Load()
			<-release
			return v, nil
		}
		read := func(context.Context) (int64, error) { return state.Load(), nil }

		before := make(chan int64, 1)
		go func() {
			v, _ := readThrough(t.Context(), &c, "k", time.Minute, slowRead)
			before <- v
		}()
		synctest.Wait()
		state.Store(2)
		c.invalidate()
		if v, _ := readThrough(t.Context(), &c, "k", time.Minute, read); v != 2 {
			t.Fatalf("失效后的请求读到旧值 %d", v)
		}
		close(release)
		if v := <-before; v != 1 {
			t.Fatalf("修改前发起的请求应得到当时的值，got %d", v)
		}
		synctest.Wait()
		if v, _ := readThrough(t.Context(), &c, "k", time.Minute, read); v != 2 {
			t.Fatalf("过时的加载结果覆盖了缓存：%d", v)
		}
	})
}

func TestReadCacheIsBounded(t *testing.T) {
	var c readCache
	for i := 0; i < readCacheMaxEntries*3; i++ {
		_, _ = readThrough(t.Context(), &c, "k"+strconv.Itoa(i), time.Duration(i+1)*time.Second, func(context.Context) (int, error) { return i, nil })
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) != readCacheMaxEntries || len(c.calls) != 0 {
		t.Fatalf("entries=%d calls=%d", len(c.entries), len(c.calls))
	}
	if _, ok := c.entries["k"+strconv.Itoa(readCacheMaxEntries*3-1)]; !ok {
		t.Fatal("最新的条目被淘汰")
	}
	if _, ok := c.entries["k0"]; ok {
		t.Fatal("最早到期的条目应先被淘汰")
	}
}

// ---------- 接口行为 ----------

// slowGovernanceBackend 统计每种查询的次数，并让查询持续一段时间以便制造并发。
type slowGovernanceBackend struct {
	*fakeGovernanceBackend
	nodesCalls, healthCalls, usageCalls, resolveCalls atomic.Int64
	delay                                             time.Duration
}

func (b *slowGovernanceBackend) ListNodes(ctx context.Context, limit int) ([]NodeStatus, error) {
	b.nodesCalls.Add(1)
	time.Sleep(b.delay)
	return b.fakeGovernanceBackend.ListNodes(ctx, limit)
}

func (b *slowGovernanceBackend) ListNodeHealthSnapshots(ctx context.Context) ([]NodeHealthSnapshot, error) {
	b.healthCalls.Add(1)
	return b.fakeGovernanceBackend.ListNodeHealthSnapshots(ctx)
}

func (b *slowGovernanceBackend) ListStorageUserUsage(ctx context.Context) ([]StorageHomeUsage, []StorageQuotaUsage, error) {
	b.usageCalls.Add(1)
	return b.fakeGovernanceBackend.ListStorageUserUsage(ctx)
}

func (b *slowGovernanceBackend) ResolveBillingUsernames(ctx context.Context, keys []nodeLocalKey) (map[nodeLocalKey]string, error) {
	b.resolveCalls.Add(1)
	return b.fakeGovernanceBackend.ResolveBillingUsernames(ctx, keys)
}

func newCachedGovernanceServer(t *testing.T) (*Server, *slowGovernanceBackend) {
	t.Helper()
	nodes, snapshots := governanceDoctorFixture()
	backend := &slowGovernanceBackend{
		fakeGovernanceBackend: &fakeGovernanceBackend{
			nodes: nodes, snapshots: snapshots, resetResult: map[string]int{"60006": 3},
			homes:   []StorageHomeUsage{{NodeID: "60006", LocalUsername: "alice", PlatformUsername: "alice2024", HomeUsedGB: 12}},
			billing: map[nodeLocalKey]string{{NodeID: "60006", LocalUsername: "alice"}: "alice2024"},
		},
		delay: 20 * time.Millisecond,
	}
	s, _ := newGovernanceTestServer(t, Config{}, nil)
	s.governanceStore = backend
	cfg := s.cfg.gpuIdleSettings()
	idleRun(&s.gpuIdle, "60006", []gpuIdleObservation{{GPUIndex: 0, GPUName: "A800", PID: 100, Username: "alice", MemoryMB: 4096, Command: "python a.py"}}, governanceTestNow.Add(-10*time.Minute), 10, cfg)
	return s, backend
}

// 多个浏览器同时打开巡检与存储页：节点列表、巡检快照各只查一次，两个页面共用。
func TestGovernanceEndpointsShareOneSnapshot(t *testing.T) {
	s, backend := newCachedGovernanceServer(t)
	router := s.RouterWeb()
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		path := []string{"/api/admin/cluster/doctor", "/api/admin/storage/overview", "/api/admin/gpu/idle-processes"}[i%3]
		wg.Go(func() {
			if w := doGovernanceRequest(t, router, http.MethodGet, path, "Bearer admin-token"); w.Code != http.StatusOK {
				t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
			}
		})
	}
	wg.Wait()
	if n, h, u, r := backend.nodesCalls.Load(), backend.healthCalls.Load(), backend.usageCalls.Load(), backend.resolveCalls.Load(); n != 1 || h != 1 || u != 1 || r != 1 {
		t.Fatalf("30 个并发请求的查询次数：nodes=%d health=%d usage=%d idle=%d，都应为 1", n, h, u, r)
	}
}

// 管理端任何写操作之后缓存都被清空，随后的查询读到新数据；失败的写操作也清空（可能已部分生效）。
func TestAdminWritesInvalidateReadCache(t *testing.T) {
	s, backend := newCachedGovernanceServer(t)
	router := s.RouterWeb()
	const auth = "Bearer admin-token"
	doctor := func() string {
		w := doGovernanceRequest(t, router, http.MethodGet, "/api/admin/cluster/doctor", auth)
		if w.Code != http.StatusOK {
			t.Fatalf("doctor: %d", w.Code)
		}
		return w.Body.String()
	}
	doctor()
	doctor()
	if got := backend.nodesCalls.Load(); got != 1 {
		t.Fatalf("有效期内应命中缓存：%d", got)
	}
	// GPU 基线重置后，巡检页立即看到新的应有卡数，而不是缓存里的旧值。
	for i := range backend.snapshots {
		if backend.snapshots[i].NodeID == "60006" {
			updated := append([]NodeHealthSnapshot(nil), backend.snapshots...)
			updated[i].GPUExpectedCount = 41
			backend.snapshots = updated
			break
		}
	}
	if strings.Contains(doctor(), `"gpu_expected":41`) {
		t.Fatal("写操作之前应仍返回缓存")
	}
	if w := doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", auth); w.Code != http.StatusOK {
		t.Fatalf("baseline: %d", w.Code)
	}
	if body := doctor(); !strings.Contains(body, `"gpu_expected":41`) {
		t.Fatalf("重置基线后仍返回旧数据：%s", body)
	}
	calls := backend.nodesCalls.Load()
	if w := doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/99999/gpu-baseline", auth); w.Code != http.StatusNotFound {
		t.Fatalf("unknown node: %d", w.Code)
	}
	doctor()
	if got := backend.nodesCalls.Load(); got != calls+1 {
		t.Fatalf("失败的写操作也应清空缓存：%d → %d", calls, got)
	}
	// 未通过鉴权的写请求到不了缓存层，不能被用来反复击穿缓存。
	if w := doGovernanceRequest(t, router, http.MethodPost, "/api/admin/cluster/doctor/60006/gpu-baseline", "Bearer wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized: %d", w.Code)
	}
	doctor()
	if got := backend.nodesCalls.Load(); got != calls+1 {
		t.Fatalf("未授权请求清空了缓存：%d", got)
	}
}

// Setup 的保存接口最先注册：gin 中间件只对之后注册的路由生效，次序写反时它会漏掉缓存失效。
func TestSetupSaveInvalidatesReadCache(t *testing.T) {
	s, backend := newCachedGovernanceServer(t)
	router := s.RouterWeb()
	const auth = "Bearer admin-token"
	doctor := func() {
		t.Helper()
		if w := doGovernanceRequest(t, router, http.MethodGet, "/api/admin/cluster/doctor", auth); w.Code != http.StatusOK {
			t.Fatalf("doctor: %d", w.Code)
		}
	}
	doctor()
	doctor()
	if got := backend.nodesCalls.Load(); got != 1 {
		t.Fatalf("有效期内应命中缓存：%d", got)
	}
	// 没有请求体，在写入任何设置之前就返回 400；缓存仍应清空。
	if w := doGovernanceRequest(t, router, http.MethodPost, "/api/admin/setup", auth); w.Code != http.StatusBadRequest {
		t.Fatalf("setup: %d %s", w.Code, w.Body.String())
	}
	doctor()
	if got := backend.nodesCalls.Load(); got != 2 {
		t.Fatalf("保存设置后应重新加载：%d", got)
	}
}

// 缓存填充后，权限不足的角色仍被路由守卫挡在外面，拿不到缓存内容。
func TestCachedGovernanceDataStaysBehindRoleGuards(t *testing.T) {
	s, _ := newCachedGovernanceServer(t)
	router := governanceRoleRouter(s)
	request := func(role string, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Test-Role", role)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/api/admin/cluster/doctor", "/api/admin/storage/overview", "/api/admin/gpu/idle-processes"} {
		if w := request("admin", path); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "60006") {
			t.Fatalf("admin %s: %d", path, w.Code)
		}
		for _, role := range []string{"power_user", "user"} {
			if w := request(role, path); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "60006") {
				t.Errorf("%s 读到缓存内容 %s: %d %s", role, path, w.Code, w.Body.String())
			}
		}
	}
}

// 过滤与截断都不能改动共享的列表：否则一个高级用户的请求会让其他人看到被删减的数据。
func TestFilterVisibleNodesDoesNotTouchSharedSlice(t *testing.T) {
	shared := make([]NodeStatus, 0, 8)
	for i := 1; i <= 5; i++ {
		shared = append(shared, NodeStatus{NodeID: fmt.Sprintf("6000%d", i)})
	}
	got := filterVisibleNodes(shared, []string{"60004", " 60002 ", "unknown"})
	if len(got) != 2 || got[0].NodeID != "60002" || got[1].NodeID != "60004" {
		t.Fatalf("filtered=%+v", got)
	}
	got = append(got, NodeStatus{NodeID: "intruder"})
	got[0].NodeID = "changed"
	for i := range shared {
		if want := fmt.Sprintf("6000%d", i+1); shared[i].NodeID != want {
			t.Fatalf("共享列表被改动：%+v", shared)
		}
	}
	if empty := filterVisibleNodes(shared, nil); empty == nil || len(empty) != 0 {
		t.Fatalf("没有可见节点时应为空列表而不是全部：%+v", empty)
	}
}

func TestParseNodeListLimit(t *testing.T) {
	for raw, want := range map[string]int{"": 200, "abc": 200, "0": 200, "-3": 200, "2001": 200, "1": 1, " 50 ": 50, "2000": 2000} {
		if got := parseNodeListLimit(raw); got != want {
			t.Errorf("parseNodeListLimit(%q)=%d want %d", raw, got, want)
		}
	}
}

func TestInvalidateReadCacheOnWriteMethods(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{}, nil)
	var calls atomic.Int64
	r := gin.New()
	r.Use(s.invalidateReadCacheOnWrite())
	r.Any("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	load := func() int64 {
		v, _ := readThrough(t.Context(), &s.readCache, "k", time.Hour, countingLoader(&calls))
		return v
	}
	want := load()
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/x", nil))
		if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
			want++
		}
		if got := load(); got != want {
			t.Errorf("%s: 加载次数 %d want %d", method, got, want)
		}
	}
}
