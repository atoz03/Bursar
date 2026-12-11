package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// 这些用例需要真实的 PostgreSQL，只在设置了 GPUOPS_TEST_DATABASE_URL 时运行，例如：
//
//	GPUOPS_TEST_DATABASE_URL='postgres://gpuops@127.0.0.1:55432/gpuops_test?sslmode=disable' go test ./controller -run Integration
//
// 为防误连生产库，数据库名必须以 _test 结尾。用例只追加带随机后缀的节点、用户和上报，不清空任何表。

const integrationAgentToken = "integration-agent-token"

var (
	integrationMigrationsOnce sync.Once
	integrationMigrationsErr  error
)

func openIntegrationStore(t *testing.T) *Store {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("GPUOPS_TEST_DATABASE_URL"))
	if raw == "" {
		t.Skip("未设置 GPUOPS_TEST_DATABASE_URL，跳过数据库集成测试")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("GPUOPS_TEST_DATABASE_URL 不是合法 URL：%v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("拒绝在数据库 %q 上运行集成测试：库名必须以 _test 结尾", dbName)
	}
	store, err := NewStore(Config{DatabaseDSN: raw})
	if err != nil {
		t.Fatalf("连接测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.db.Close() })
	integrationMigrationsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		integrationMigrationsErr = store.ApplyMigrations(ctx, "")
	})
	if integrationMigrationsErr != nil {
		t.Fatalf("执行迁移失败：%v", integrationMigrationsErr)
	}
	return store
}

type integrationEnv struct {
	t      *testing.T
	store  *Store
	server *Server
	router *gin.Engine
	suffix string
}

func newIntegrationEnv(t *testing.T) *integrationEnv {
	t.Helper()
	store := openIntegrationStore(t)
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{
		DatabaseDSN:            "integration",
		AgentToken:             integrationAgentToken,
		SampleIntervalSeconds:  60,
		CPUPricePerCoreMinute:  0.01,
		DefaultPricePerMinute:  0.1,
		WarningThreshold:       10,
		LimitedThreshold:       0,
		DefaultBalance:         100,
		CPULimitPercentLimited: 50,
		CPULimitPercentBlocked: 10,
	}, store)
	r := gin.New()
	g := r.Group("/api")
	g.Use(s.authNodeAgent())
	g.POST("/metrics", s.handleMetrics)
	return &integrationEnv{
		t:      t,
		store:  store,
		server: s,
		router: r,
		suffix: fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff),
	}
}

func (e *integrationEnv) post(data MetricsData) (int, string) {
	e.t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		e.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/metrics", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Token", integrationAgentToken)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (e *integrationEnv) report(nodeID, reportID, sessionID string, ts time.Time, procs ...UserProcess) MetricsData {
	locals := make([]NodeLocalUser, 0, len(procs))
	seen := map[string]bool{}
	for _, p := range procs {
		if !seen[p.Username] {
			seen[p.Username] = true
			locals = append(locals, NodeLocalUser{LocalUsername: p.Username})
		}
	}
	return MetricsData{
		NodeID:          nodeID,
		Timestamp:       ts.UTC().Format(time.RFC3339),
		ReportID:        reportID,
		IntervalSeconds: 60,
		AgentVersion:    "integration-test",
		AgentSessionID:  sessionID,
		LocalUsers:      locals,
		Users:           procs,
	}
}

func (e *integrationEnv) balance(username string) float64 {
	e.t.Helper()
	var balance float64
	if err := e.store.db.QueryRow(`SELECT balance FROM users WHERE username=$1`, username).Scan(&balance); err != nil {
		e.t.Fatalf("读取 %s 余额失败：%v", username, err)
	}
	return balance
}

func (e *integrationEnv) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(query, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s：%v", query, err)
	}
	return n
}

// /api/metrics 的 500：旧 agent 在第 256 字节切开中文，JSON 编码把残缺字节换成 U+FFFD，
// 旧控制器再次按字节截断后写入非法 UTF-8，PostgreSQL 返回 22021，同一条记录在 pending 队列里每分钟重放。
func TestIntegrationMetricsAcceptsCommandCutInsideMultibyteCharacter(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-utf8-" + e.suffix
	user := "itu" + e.suffix
	// 254 个 ASCII 之后的中文在第 256 字节处被切开，正是生产上导致 500 的对齐方式。
	oldAgentCommand := (strings.Repeat("a", 254) + strings.Repeat("中", 10))[:256]

	code, body := e.post(e.report(nodeID, "r1-"+e.suffix, "sess-utf8", time.Now(), UserProcess{
		Username:   user,
		PID:        4242,
		CPUPercent: 150,
		MemoryMB:   128,
		Command:    oldAgentCommand,
	}))
	if code != http.StatusOK {
		t.Fatalf("POST /api/metrics = %d %s，期望 200", code, body)
	}
	var stored string
	if err := e.store.db.QueryRow(`SELECT command FROM usage_records WHERE node_id=$1`, nodeID).Scan(&stored); err != nil {
		t.Fatalf("读取用量记录失败：%v", err)
	}
	if !utf8.ValidString(stored) || len(stored) > maxStoredProcessCommandBytes || !strings.HasPrefix(stored, strings.Repeat("a", 254)) {
		t.Fatalf("保存的命令行不符合预期（%d 字节）：%q", len(stored), stored)
	}

	// 对照：旧控制器的写法（JSON 往返后再按字节截断）确实会被 PostgreSQL 以 22021 拒绝，并映射为 422。
	encoded, _ := json.Marshal(oldAgentCommand)
	var decoded string
	_ = json.Unmarshal(encoded, &decoded)
	oldStored := decoded[:256]
	if utf8.ValidString(oldStored) {
		t.Fatal("对照用例失效：旧的截断方式没有产生非法 UTF-8")
	}
	_, err := e.store.db.Exec(`SELECT $1::text`, oldStored)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "22021" {
		t.Fatalf("期望 PostgreSQL 以 22021 拒绝非法 UTF-8，实际 err=%v", err)
	}
	if got := metricsProcessingErrorStatus(err); got != http.StatusUnprocessableEntity {
		t.Fatalf("非法 UTF-8 应映射为 422，实际 %d", got)
	}
}

// 实时上报处理失败时不能记录新的 agent 会话；否则下一次成功上报看不到会话变化，跳过整节点策略重下发。
func TestIntegrationFailedLiveReportKeepsPreviousAgentSession(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-sess-" + e.suffix
	user := "its" + e.suffix
	proc := UserProcess{Username: user, PID: 100, CPUPercent: 120, MemoryMB: 64, Command: "python train.py"}

	if code, body := e.post(e.report(nodeID, "s1-"+e.suffix, "session-one", time.Now(), proc)); code != http.StatusOK {
		t.Fatalf("首个上报 = %d %s", code, body)
	}

	// local_username 超过 VARCHAR(50)：写 usage_records 时报 22001，整个事务回滚。
	tooLong := UserProcess{Username: strings.Repeat("x", 60), PID: 101, CPUPercent: 120, MemoryMB: 64, Command: "python bad.py"}
	code, body := e.post(e.report(nodeID, "s2-"+e.suffix, "session-two", time.Now(), proc, tooLong))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("数据异常的上报 = %d %s，期望 422", code, body)
	}
	if got := e.server.metr.reportsRejected4xxTotal.Load(); got != 1 {
		t.Fatalf("reports_rejected_4xx_total=%d，期望 1", got)
	}
	previous, changed, first := e.server.peekAgentSession(nodeID, "session-two")
	if first || !changed || previous != "session-one" {
		t.Fatalf("失败的上报改写了会话：previous=%q changed=%v first=%v", previous, changed, first)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1`, nodeID); n != 1 {
		t.Fatalf("失败的上报留下了用量记录：count=%d，期望 1", n)
	}

	if code, body := e.post(e.report(nodeID, "s3-"+e.suffix, "session-two", time.Now(), proc)); code != http.StatusOK {
		t.Fatalf("恢复后的上报 = %d %s", code, body)
	}
	if _, changed, first := e.server.peekAgentSession(nodeID, "session-two"); changed || first {
		t.Fatalf("成功的上报应记录会话：changed=%v first=%v", changed, first)
	}
}

// 补报只入账：写用量、扣积分、按 report_id 幂等；不改节点状态、本地账号与 agent 会话，也不返回动作。
func TestIntegrationReplayOnlyBills(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-replay-" + e.suffix
	user := "itr" + e.suffix
	live := e.report(nodeID, "live-"+e.suffix, "session-live", time.Now(), UserProcess{
		Username: user, PID: 200, CPUPercent: 100, MemoryMB: 64, Command: "python live.py",
	})
	if code, body := e.post(live); code != http.StatusOK {
		t.Fatalf("实时上报 = %d %s", code, body)
	}
	before := e.balance(user)

	replayTS := time.Now().Add(-30 * time.Minute)
	replay := e.report(nodeID, "old-"+e.suffix, "session-old", replayTS, UserProcess{
		Username: user, PID: 199, CPUPercent: 200, MemoryMB: 64, Command: "python old.py",
	})
	replay.LocalUsers = nil // 旧快照：若按实时上报处理，会清空该节点的本地账号
	replay.Replay = true
	replay.ReplayAttempts = 3
	code, body := e.post(replay)
	if code != http.StatusOK {
		t.Fatalf("补报 = %d %s", code, body)
	}
	var resp ControllerResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil || len(resp.Actions) != 0 {
		t.Fatalf("补报不应返回动作：%s (err=%v)", body, err)
	}
	after := e.balance(user)
	if after >= before {
		t.Fatalf("补报没有扣积分：before=%.4f after=%.4f", before, after)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1 AND command='python old.py'`, nodeID); n != 1 {
		t.Fatalf("补报的用量记录数=%d，期望 1", n)
	}
	var lastReportID string
	if err := e.store.db.QueryRow(`SELECT last_report_id FROM nodes WHERE node_id=$1`, nodeID).Scan(&lastReportID); err != nil {
		t.Fatalf("读取节点状态失败：%v", err)
	}
	if lastReportID != live.ReportID {
		t.Fatalf("补报改写了节点状态：last_report_id=%q，期望 %q", lastReportID, live.ReportID)
	}
	if n := e.count(`SELECT COUNT(*) FROM node_local_users WHERE node_id=$1 AND local_username=$2`, nodeID, user); n != 1 {
		t.Fatalf("补报改写了节点本地账号：count=%d，期望 1", n)
	}
	if _, changed, first := e.server.peekAgentSession(nodeID, "session-live"); changed || first {
		t.Fatalf("补报改写了 agent 会话：changed=%v first=%v", changed, first)
	}

	// 同一条补报再次送达：按 report_id 去重，不重复扣积分。
	if code, body := e.post(replay); code != http.StatusOK {
		t.Fatalf("重复补报 = %d %s", code, body)
	}
	if again := e.balance(user); again != after {
		t.Fatalf("重复补报再次扣积分：%.4f -> %.4f", after, again)
	}
	// 与 reports_total / reports_duplicate_total 口径一致：首次入账与重复送达分开计数。
	if got := e.server.metr.reportsReplayTotal.Load(); got != 1 {
		t.Fatalf("reports_replay_total=%d，期望 1", got)
	}
	if got := e.server.metr.reportsReplayDuplicateTotal.Load(); got != 1 {
		t.Fatalf("reports_replay_duplicate_total=%d，期望 1", got)
	}
}

// 迁移 0087 之后，预警可以进入终态 skipped，不再被领取重试。
func TestIntegrationBalanceEmailAlertCanBeSkipped(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	user := "ita" + e.suffix
	var alertID int64
	if err := e.store.db.QueryRow(`
INSERT INTO points_balance_email_alerts(username, threshold, balance, triggered_at, next_attempt_at)
VALUES($1, 10, 5, NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day')
RETURNING alert_id`, user).Scan(&alertID); err != nil {
		t.Fatalf("插入预警失败：%v", err)
	}
	// 领取最早的待发预警；测试库里可能还有别的用例留下的预警，逐条领取直到拿到这一条。
	for i := 0; ; i++ {
		alert, ok, err := e.store.claimNextPointsBalanceEmailAlert(ctx, time.Now())
		if err != nil || !ok {
			t.Fatalf("领取预警失败：ok=%v err=%v", ok, err)
		}
		if alert.AlertID == alertID {
			break
		}
		if err := e.store.markPointsBalanceEmailAlertSkipped(ctx, alert.AlertID, "integration cleanup"); err != nil {
			t.Fatal(err)
		}
		if i > 1000 {
			t.Fatal("测试库里待发预警过多")
		}
	}
	if err := e.store.markPointsBalanceEmailAlertSkipped(ctx, alertID, pointsBalanceEmailAlertSkipNoEmail); err != nil {
		t.Fatalf("标记 skipped 失败（迁移 0087 未生效？）：%v", err)
	}
	var status, lastError string
	if err := e.store.db.QueryRow(`SELECT status, last_error FROM points_balance_email_alerts WHERE alert_id=$1`, alertID).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "skipped" || lastError != pointsBalanceEmailAlertSkipNoEmail {
		t.Fatalf("status=%q last_error=%q", status, lastError)
	}
	alert, ok, err := e.store.claimNextPointsBalanceEmailAlert(ctx, time.Now())
	if err != nil || (ok && alert.AlertID == alertID) {
		t.Fatalf("skipped 的预警不应再被领取：ok=%v id=%d err=%v", ok, alert.AlertID, err)
	}
	if ok {
		_ = e.store.markPointsBalanceEmailAlertSkipped(ctx, alert.AlertID, "integration cleanup")
	}
}
