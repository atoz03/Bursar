package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestSplitPointsDeductionOrder(t *testing.T) {
	cases := []struct {
		name      string
		amount    float64
		exclusive float64
		user      User
		want      pointsDeduction
	}{
		{
			name:   "专属积分优先",
			amount: 3, exclusive: 5,
			user: User{Balance: 100, CarryoverBalance: 50, TopupBalance: 20},
			want: pointsDeduction{Exclusive: 3},
		},
		{
			name:   "专属 → 结转 → 月度额度",
			amount: 10, exclusive: 2,
			user: User{Balance: 100, CarryoverBalance: 5, TopupBalance: 20},
			want: pointsDeduction{Exclusive: 2, Carryover: 5, General: 3},
		},
		{
			name:   "月度额度用完再用充值",
			amount: 10,
			user:   User{Balance: 4, CarryoverBalance: 0, TopupBalance: 20},
			want:   pointsDeduction{General: 4, Topup: 6},
		},
		{
			name:   "全部用完后记为欠费",
			amount: 10,
			user:   User{Balance: 1, CarryoverBalance: 2, TopupBalance: 3},
			want:   pointsDeduction{Carryover: 2, General: 1 + 4, Topup: 3},
		},
		{
			name:   "已欠费时充值仍先于继续欠费",
			amount: 10,
			user:   User{Balance: -5, TopupBalance: 4},
			want:   pointsDeduction{Topup: 4, General: 6},
		},
		{
			name:   "4 位小数精度",
			amount: 0.005,
			user:   User{Balance: 100},
			want:   pointsDeduction{General: 0.005},
		},
	}
	for _, tc := range cases {
		got := splitPointsDeduction(tc.amount, tc.exclusive, tc.user)
		if got != tc.want {
			t.Errorf("%s：got %+v，期望 %+v", tc.name, got, tc.want)
		}
		if sum := round4(got.Exclusive + got.Carryover + got.General + got.Topup); sum != round4(tc.amount) {
			t.Errorf("%s：拆分合计 %.4f != 扣费 %.4f", tc.name, sum, tc.amount)
		}
	}
}

func TestMonthlyCarryoverExcludesTopupAndCaps(t *testing.T) {
	cases := []struct {
		user  User
		limit float64
		want  float64
	}{
		{User{Balance: 300, CarryoverBalance: 100, TopupBalance: 5000}, 500, 400},
		{User{Balance: 900, CarryoverBalance: 100}, 500, 500},
		{User{Balance: -50, CarryoverBalance: 0, TopupBalance: 100}, 500, 0},
		{User{Balance: 0.12345, CarryoverBalance: 0}, 500, 0.1235},
	}
	for _, tc := range cases {
		if got := monthlyCarryover(tc.user, tc.limit); got != tc.want {
			t.Errorf("monthlyCarryover(%+v, %.0f)=%.4f，期望 %.4f", tc.user, tc.limit, got, tc.want)
		}
	}
}

func TestDefaultMonthlyPointsConfig(t *testing.T) {
	cfg := defaultMonthlyPointsConfig()
	if cfg.DoctorPoints != 200 || cfg.MasterPoints != 100 || cfg.OtherPoints != 50 || cfg.CarryoverLimit != 500 || cfg.MaxOverdraftLimit != 500 {
		t.Fatalf("默认月度发放标准不对：%+v", cfg)
	}
}

func TestNormalizePointsAdjustScopeAcceptsTopup(t *testing.T) {
	for _, scope := range []string{"general", "carryover", "topup", "node_exclusive", ""} {
		if _, err := normalizePointsAdjustScope(scope); err != nil {
			t.Errorf("scope %q 应合法：%v", scope, err)
		}
	}
	if _, err := normalizePointsAdjustScope("bonus"); err == nil {
		t.Error("scope bonus 应被拒绝")
	}
}

// ledgerFixture 在测试库里建一个带三个积分池的账号。
func ledgerFixture(t *testing.T, e *integrationEnv, username string, general, carryover, topup float64) {
	t.Helper()
	if _, err := e.store.db.Exec(`
INSERT INTO users(username, balance, carryover_balance, topup_balance, status)
VALUES($1,$2,$3,$4,'normal')`, username, general, carryover, topup); err != nil {
		t.Fatalf("创建账号失败：%v", err)
	}
}

func ledgerRow(t *testing.T, e *integrationEnv, username string) User {
	t.Helper()
	u, err := e.store.GetUser(context.Background(), username)
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", username, err)
	}
	return u
}

func withLedgerTx(t *testing.T, e *integrationEnv, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := e.store.WithTx(context.Background(), fn); err != nil {
		t.Fatalf("事务失败：%v", err)
	}
}

func TestIntegrationPointsLedgerSpendOrderAndPrecision(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	user := "itl" + e.suffix
	nodeID := "it-ledger-" + e.suffix
	ledgerFixture(t, e, user, 10, 3, 50)
	if _, err := e.store.db.Exec(`
INSERT INTO user_node_exclusive_points(username, node_id, balance, updated_by) VALUES($1,$2,2,'test')`, user, nodeID); err != nil {
		t.Fatalf("写入专属积分失败：%v", err)
	}

	// 0.005 的扣费必须原样落库（numeric(10,2) 会把它四舍五入掉）。
	var res BalanceUpdateResult
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		var err error
		res, err = e.store.DeductBalanceOnNodeTx(ctx, tx, user, "", 0.005, time.Now(), e.server.cfg)
		return err
	})
	if got := ledgerRow(t, e, user); got.CarryoverBalance != 2.995 || got.Balance != 10 || got.TopupBalance != 50 {
		t.Fatalf("0.005 扣费后余额不对：%+v", got)
	}
	if res.EffectiveBalance != 62.995 || res.PrevEffectiveBalance != 63 {
		t.Fatalf("通用可用积分应含充值：prev=%.4f now=%.4f", res.PrevEffectiveBalance, res.EffectiveBalance)
	}

	// 本节点扣 20：专属 2 → 结转 2.995 → 月度 10 → 充值 5.005。
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		var err error
		res, err = e.store.DeductBalanceOnNodeTx(ctx, tx, user, nodeID, 20, time.Now(), e.server.cfg)
		return err
	})
	got := ledgerRow(t, e, user)
	if got.Balance != 0 || got.CarryoverBalance != 0 || got.TopupBalance != 44.995 {
		t.Fatalf("扣费顺序不对：%+v", got)
	}
	if res.PrevNodeEffectiveBalance != 64.995 || res.NodeEffectiveBalance != 44.995 {
		t.Fatalf("本节点可用积分应含专属积分：prev=%.4f now=%.4f", res.PrevNodeEffectiveBalance, res.NodeEffectiveBalance)
	}
	var exclusive float64
	if err := e.store.db.QueryRow(`SELECT balance FROM user_node_exclusive_points WHERE username=$1 AND node_id=$2`, user, nodeID).Scan(&exclusive); err != nil || exclusive != 0 {
		t.Fatalf("专属积分应先扣完：balance=%.4f err=%v", exclusive, err)
	}

	// 充值用完后才欠费；状态按含充值的可用积分计算。
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		var err error
		res, err = e.store.DeductBalanceOnNodeTx(ctx, tx, user, "", 50, time.Now(), e.server.cfg)
		return err
	})
	got = ledgerRow(t, e, user)
	if got.TopupBalance != 0 || got.Balance != -5.005 || got.Status != "blocked" {
		t.Fatalf("充值用完后应记为欠费：%+v", got)
	}
}

func TestIntegrationTopupCreditRepaysDebtAndSurvivesMonthlyReset(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	user := "itt" + e.suffix
	ledgerFixture(t, e, user, -30, 0, 0)

	withLedgerTx(t, e, func(tx *sql.Tx) error {
		_, err := e.store.AdjustUserPointsScopeTx(withRechargeReason(ctx, "测试充值"), tx, user, "topup", 100, "points_adjust_topup_plus", time.Now(), e.server.cfg)
		return err
	})
	got := ledgerRow(t, e, user)
	if got.Balance != 0 || got.TopupBalance != 70 || got.Status != "normal" {
		t.Fatalf("充值应先抵扣欠费：%+v", got)
	}
	if n := e.count(`SELECT COUNT(*) FROM recharge_records WHERE username=$1 AND method=$2 AND points_scope='general' AND amount=30`, user, topupDebtRepayMethod); n != 1 {
		t.Fatalf("抵扣欠费记录数=%d，期望 1", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM recharge_records WHERE username=$1 AND points_scope='topup' AND amount=70 AND reason='测试充值'`, user); n != 1 {
		t.Fatalf("充值记录数=%d，期望 1", n)
	}

	// 充值池不能扣成负数。
	if err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := e.store.AdjustTopupBalanceTx(ctx, tx, user, -71, "points_adjust_topup_minus", time.Now(), e.server.cfg)
		return err
	}); err == nil {
		t.Fatal("充值积分不足时扣减应失败")
	}

	// 月初重置：月度额度设为当月额度，结转封顶 500，充值不动。
	if _, err := e.store.db.Exec(`UPDATE users SET balance=1000, carryover_balance=300 WHERE username=$1`, user); err != nil {
		t.Fatal(err)
	}
	var generalDelta, carryDelta float64
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		var err error
		_, generalDelta, carryDelta, err = e.store.ResetMonthlyGrantTx(ctx, tx, user, 200, 500, "monthly_reset", "monthly_carryover_reset", time.Now(), e.server.cfg)
		return err
	})
	got = ledgerRow(t, e, user)
	if got.Balance != 200 || got.CarryoverBalance != 500 || got.TopupBalance != 70 {
		t.Fatalf("月初重置后余额不对：%+v", got)
	}
	if generalDelta != -800 || carryDelta != 200 {
		t.Fatalf("月初重置变化量不对：general=%.4f carryover=%.4f", generalDelta, carryDelta)
	}

	// 欠费账号月初重置：欠费不结转，充值保留。
	if _, err := e.store.db.Exec(`UPDATE users SET balance=-80, carryover_balance=0 WHERE username=$1`, user); err != nil {
		t.Fatal(err)
	}
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		_, _, _, err := e.store.ResetMonthlyGrantTx(ctx, tx, user, 100, 500, "monthly_reset", "monthly_carryover_reset", time.Now(), e.server.cfg)
		return err
	})
	got = ledgerRow(t, e, user)
	if got.Balance != 100 || got.CarryoverBalance != 0 || got.TopupBalance != 70 {
		t.Fatalf("欠费账号月初重置后余额不对：%+v", got)
	}
}

func TestIntegrationSetTopupScopeAndArchiveRestore(t *testing.T) {
	e := newIntegrationEnv(t)
	ctx := context.Background()
	user := "its" + e.suffix
	ledgerFixture(t, e, user, 5, 0, 0)
	var delta float64
	withLedgerTx(t, e, func(tx *sql.Tx) error {
		var err error
		_, delta, err = e.store.SetUserPointsScopeTx(ctx, tx, user, "topup", 123.4567, "points_batch_filtered_set_topup", time.Now(), e.server.cfg)
		return err
	})
	if got := ledgerRow(t, e, user); got.TopupBalance != 123.4567 || delta != 123.4567 {
		t.Fatalf("设定充值积分失败：%+v delta=%.4f", got, delta)
	}
	if err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := e.store.SetUserPointsScopeTx(ctx, tx, user, "topup", -1, "points_batch_filtered_set_topup", time.Now(), e.server.cfg)
		return err
	}); err == nil {
		t.Fatal("充值积分设为负数应失败")
	}
}

// 新版 agent 不再上报系统账号进程；旧版 agent 上报的 gdm 等进程也不能计费，更不能自动建 users 行。
func TestIntegrationMetricsDropsSystemAccountProcesses(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-sys-" + e.suffix
	user := "itu" + e.suffix
	daemon := "systemd-it" + e.suffix
	data := e.report(nodeID, "sys-"+e.suffix, "sess-sys", time.Now(),
		UserProcess{Username: "gdm", PID: 300, CPUPercent: 50, MemoryMB: 64, Command: "/usr/sbin/gdm3"},
		UserProcess{Username: daemon, PID: 301, CPUPercent: 50, MemoryMB: 64, Command: "/lib/systemd/systemd-it"},
		UserProcess{Username: user, PID: 302, CPUPercent: 100, MemoryMB: 64, Command: "python train.py"},
	)
	// agent 只上报普通账号（UID >= 1000），gdm 不在其中。
	data.LocalUsers = []NodeLocalUser{{LocalUsername: user}}
	before := e.server.metr.systemAccountProcessesDroppedTotal.Load()
	if code, body := e.post(data); code != http.StatusOK {
		t.Fatalf("POST /api/metrics = %d %s", code, body)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1 AND local_username IN ('gdm',$2)`, nodeID, daemon); n != 0 {
		t.Fatalf("系统账号进程不应产生用量记录：%d", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM users WHERE username=$1`, daemon); n != 0 {
		t.Fatalf("系统账号不应自动建 users 行")
	}
	if n := e.count(`SELECT COUNT(*) FROM usage_records WHERE node_id=$1 AND local_username=$2`, nodeID, user); n != 1 {
		t.Fatalf("普通账号用量记录数=%d，期望 1", n)
	}
	if got := e.server.metr.systemAccountProcessesDroppedTotal.Load() - before; got != 2 {
		t.Fatalf("system_account_processes_dropped_total 增加 %d，期望 2", got)
	}
}

// GPU 单价按分钟计：上报覆盖 2 分钟时 GPU 费用翻倍（以前只按 1 分钟收）。
func TestIntegrationGPUCostScalesWithReportInterval(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeID := "it-gpu-" + e.suffix
	user := "itg" + e.suffix
	proc := UserProcess{
		Username: user, PID: 400, CPUPercent: 0, MemoryMB: 64, Command: "python gpu.py",
		GPUUsage: []GPUUsage{{GPUID: 0, GPUModel: "IntegrationOnlyGPU-" + e.suffix, MemoryMB: 1024}},
	}
	data := e.report(nodeID, "gpu-"+e.suffix, "sess-gpu", time.Now(), proc)
	data.IntervalSeconds = 120
	if code, body := e.post(data); code != http.StatusOK {
		t.Fatalf("POST /api/metrics = %d %s", code, body)
	}
	var cost float64
	if err := e.store.db.QueryRow(`SELECT cost FROM usage_records WHERE node_id=$1`, nodeID).Scan(&cost); err != nil {
		t.Fatalf("读取用量记录失败：%v", err)
	}
	if cost != 0.2 {
		t.Fatalf("2 分钟 GPU 费用=%.4f，期望 0.2（默认单价 0.1/分钟）", cost)
	}
}

// 管理员扣分让可用积分越过欠费上限时，只在“本节点可用积分（含本节点专属积分）”同样越线、且积分拦截开启的节点
// 下发 kill_all_processes；扣减某节点的专属积分让该节点越线时，只中断该节点。
func TestIntegrationAdminOverdraftInterruptIsPerNode(t *testing.T) {
	e := newIntegrationEnv(t)
	nodeA := "it-oda-" + e.suffix // 有 2000 专属积分
	nodeB := "it-odb-" + e.suffix // 没有专属积分
	nodeC := "it-odc-" + e.suffix // 积分拦截关闭
	user := "iod" + e.suffix
	nodes := []string{nodeA, nodeB, nodeC}
	for i, node := range nodes {
		data := e.report(node, fmt.Sprintf("od-%d-%s", i, e.suffix), "sess-"+node, time.Now(),
			UserProcess{Username: user, PID: int32(700 + i), CPUPercent: 100, MemoryMB: 64, Command: "python train.py"})
		if code, body := e.post(data); code != http.StatusOK {
			t.Fatalf("POST /api/metrics %s = %d %s", node, code, body)
		}
		if _, err := e.store.db.Exec(`INSERT INTO user_node_accounts(node_id, local_username, billing_username) VALUES($1,$2,$2) ON CONFLICT DO NOTHING`, node, user); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.store.db.Exec(`INSERT INTO node_policies(node_id, points_intercept_enabled) VALUES($1, FALSE)
ON CONFLICT (node_id) DO UPDATE SET points_intercept_enabled=FALSE`, nodeC); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE users SET balance=0, carryover_balance=0, topup_balance=0 WHERE username=$1`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`INSERT INTO user_node_exclusive_points(username, node_id, balance) VALUES($1,$2,2000)
ON CONFLICT (username, node_id) DO UPDATE SET balance=2000`, user, nodeA); err != nil {
		t.Fatal(err)
	}
	limit, err := e.server.getMonthlyMaxOverdraftLimit(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.POST("/adjust", e.server.handleAdminPointsAdjust)
	adjust := func(body map[string]any) {
		t.Helper()
		e.server.nodeActionsMu.Lock()
		for _, node := range nodes {
			delete(e.server.nodeActions, node)
		}
		e.server.nodeActionsMu.Unlock()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/adjust", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("adjust %v = %d %s", body, w.Code, w.Body.String())
		}
	}
	kills := func(node string) int {
		e.server.nodeActionsMu.Lock()
		defer e.server.nodeActionsMu.Unlock()
		n := 0
		for _, a := range e.server.nodeActions[node] {
			if a.Type == "kill_all_processes" {
				n++
			}
		}
		return n
	}

	// 通用积分扣到上限以下 100：A 上还有 2000 专属积分，不中断；B 越线，中断；C 不计费，不中断。
	adjust(map[string]any{"username": user, "delta": -(limit + 100), "reason": "overdraft", "scope": "general"})
	if got := []int{kills(nodeA), kills(nodeB), kills(nodeC)}; got[0] != 0 || got[1] != 1 || got[2] != 0 {
		t.Fatalf("general deduction kills A/B/C = %v, want [0 1 0]", got)
	}

	// 再扣光 A 的专属积分：A 上的可用积分随之越线，只中断 A；B 已经在线下，不重复中断。
	adjust(map[string]any{"username": user, "delta": -2000, "reason": "exclusive", "scope": "node_exclusive", "node_id": nodeA})
	if got := []int{kills(nodeA), kills(nodeB), kills(nodeC)}; got[0] != 1 || got[1] != 0 || got[2] != 0 {
		t.Fatalf("exclusive deduction kills A/B/C = %v, want [1 0 0]", got)
	}
}
