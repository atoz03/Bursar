package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type adminPointsAdjustReq struct {
	Username string  `json:"username"`
	Delta    float64 `json:"delta"`
	Reason   string  `json:"reason"`
	Scope    string  `json:"scope"`   // general | carryover | topup | node_exclusive
	NodeID   string  `json:"node_id"` // scope=node_exclusive 时必填
}

type adminPointsBatchGrantReq struct {
	Amount float64 `json:"amount"`
	Reason string  `json:"reason"`
	Scope  string  `json:"scope"`   // general | carryover | topup | node_exclusive
	NodeID string  `json:"node_id"` // scope=node_exclusive 时必填
}

type adminPointsBatchAdjustUsersReq struct {
	Amount    float64  `json:"amount"`
	Reason    string   `json:"reason"`
	Usernames []string `json:"usernames"`
	Scope     string   `json:"scope"`   // general | carryover | topup | node_exclusive
	NodeID    string   `json:"node_id"` // scope=node_exclusive 时必填
}

type adminPointsBatchSetUsersReq struct {
	Value     float64  `json:"value"`
	Reason    string   `json:"reason"`
	Usernames []string `json:"usernames"`
	Scope     string   `json:"scope"`   // general | carryover | topup | node_exclusive
	NodeID    string   `json:"node_id"` // scope=node_exclusive 时必填
}

type adminPointsSpecialRuleReq struct {
	Username      string  `json:"username"`
	MonthlyPoints float64 `json:"monthly_points"`
	Enabled       bool    `json:"enabled"`
	Note          string  `json:"note"`
}

type adminPointsMonthlyResetReq struct {
	Force bool `json:"force"`
}

type adminPointsMonthlyConfigReq struct {
	DoctorPoints      float64 `json:"doctor_points"`
	MasterPoints      float64 `json:"master_points"`
	OtherPoints       float64 `json:"other_points"`
	CarryoverLimit    float64 `json:"carryover_limit"`
	MaxOverdraftLimit float64 `json:"max_overdraft_limit"`
}

type pointsMonthlyResetSummary struct {
	MonthKey          string                 `json:"month_key"`
	AlreadyRun        bool                   `json:"already_run"`
	Run               *MonthlyPointsResetRun `json:"run,omitempty"`
	TotalUsers        int                    `json:"total_users"`
	ChangedUsers      int                    `json:"changed_users"`
	InterruptedUsers  int                    `json:"interrupted_users"`
	InterruptedTarget int                    `json:"interrupted_targets"`
	QuotaRefreshUsers int                    `json:"quota_refresh_users"`
	QuotaRefreshNodes int                    `json:"quota_refresh_nodes"`
	QuotaRefreshErrs  int                    `json:"quota_refresh_errors"`
}

type billingUserTarget struct {
	NodeID        string
	LocalUsername string
}

func monthlyBasePointsByStudentID(studentID string, cfg MonthlyPointsConfig) float64 {
	sid := strings.ToUpper(strings.TrimSpace(studentID))
	if strings.Contains(sid, "B") {
		return cfg.DoctorPoints
	}
	if strings.Contains(sid, "S") {
		return cfg.MasterPoints
	}
	return cfg.OtherPoints
}

func normalizePointsAdjustScope(scope string) (string, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "general"
	}
	if !isUserLedgerPointsScope(scope) && scope != "node_exclusive" {
		return "", errors.New("scope 仅支持 general、carryover、topup 或 node_exclusive")
	}
	return scope, nil
}

func killAllProcessBalanceThreshold(maxOverdraftLimit float64) float64 {
	limit := normalizeMonthlyMaxOverdraftLimit(maxOverdraftLimit)
	return -limit
}

func isOverdraftExceeded(balance float64, maxOverdraftLimit float64) bool {
	return balance < killAllProcessBalanceThreshold(maxOverdraftLimit)
}

func shouldTriggerOverdraftInterrupt(prevBalance float64, nextBalance float64, maxOverdraftLimit float64) bool {
	return !isOverdraftExceeded(prevBalance, maxOverdraftLimit) && isOverdraftExceeded(nextBalance, maxOverdraftLimit)
}

func (s *Server) getMonthlyMaxOverdraftLimit(ctx context.Context) (float64, error) {
	cfg, err := s.store.GetMonthlyPointsConfig(ctx)
	if err != nil {
		return 0, err
	}
	return normalizeMonthlyMaxOverdraftLimit(cfg.MaxOverdraftLimit), nil
}

func (s *Server) listBillingUserTargets(ctx context.Context, billingUsername string) ([]billingUserTarget, error) {
	billingUsername = strings.TrimSpace(billingUsername)
	if billingUsername == "" {
		return nil, errors.New("billing_username 不能为空")
	}
	targets := map[string]billingUserTarget{}
	add := func(nodeID string, localUsername string) {
		nodeID = strings.TrimSpace(nodeID)
		localUsername = strings.TrimSpace(localUsername)
		if nodeID == "" || localUsername == "" {
			return
		}
		targets[nodeID+"|"+localUsername] = billingUserTarget{
			NodeID:        nodeID,
			LocalUsername: localUsername,
		}
	}

	accounts, err := s.store.ListUserNodeAccountsByBilling(ctx, billingUsername, 5000)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for _, acc := range accounts {
		add(acc.NodeID, acc.LocalUsername)
	}

	// 没有映射时，按“平台用户名 == 节点本地用户名”兜底处理所有节点。
	if len(targets) == 0 {
		nodes, err := s.store.ListNodes(ctx, 5000)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			add(n.NodeID, billingUsername)
		}
	}

	if len(targets) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(targets))
	for k := range targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]billingUserTarget, 0, len(keys))
	for _, k := range keys {
		out = append(out, targets[k])
	}
	return out, nil
}

// overdraftChange 描述一次管理员积分变动：通用可用积分（月度 + 结转 + 充值）变动前后的值。
// 变动的是某个节点的专属积分时，ExclusiveNodeID/PrevExclusive 给出该节点变动前的专属积分。
type overdraftChange struct {
	PrevUsable      float64
	NextUsable      float64
	ExclusiveNodeID string
	PrevExclusive   float64
}

// mayCrossOverdraft：只有可用积分减少（或扣减了某节点的专属积分）才可能在某个节点上越过欠费上限。
func (c overdraftChange) mayCrossOverdraft() bool {
	return c.NextUsable < c.PrevUsable || strings.TrimSpace(c.ExclusiveNodeID) != ""
}

// enqueueHardInterruptForBillingUser 按节点判断：这次变动让该节点上的可用积分（通用可用积分 + 本节点专属积分）
// 首次越过欠费上限时，才在该节点下发 kill_all_processes，与每分钟计费和限速刷新的口径一致。
// 积分拦截关闭的节点不扣分、不限速，也不强制中断。返回下发中断的节点账号数。
func (s *Server) enqueueHardInterruptForBillingUser(ctx context.Context, billingUsername string, change overdraftChange, maxOverdraftLimit float64, reason string) (int, error) {
	billingUsername = strings.TrimSpace(billingUsername)
	if billingUsername == "" {
		return 0, errors.New("billing_username 不能为空")
	}
	if !change.mayCrossOverdraft() {
		return 0, nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = fmt.Sprintf("欠费超过 %.2f 积分上限，强制中断所有进程", normalizeMonthlyMaxOverdraftLimit(maxOverdraftLimit))
	}
	targets, err := s.listBillingUserTargets(ctx, billingUsername)
	if err != nil || len(targets) == 0 {
		return 0, err
	}
	nodes, err := s.store.ListNodes(ctx, 5000)
	if err != nil {
		return 0, err
	}
	interceptEnabled := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		interceptEnabled[n.NodeID] = n.PointsInterceptEnabled
	}
	exclusiveByNode, err := s.store.NodeExclusiveBalancesByNode(ctx, billingUsername)
	if err != nil {
		return 0, err
	}
	exclusiveNodeID := strings.TrimSpace(change.ExclusiveNodeID)
	queued := 0
	for _, t := range targets {
		if !interceptEnabled[t.NodeID] {
			continue
		}
		nextExclusive := exclusiveByNode[t.NodeID]
		prevExclusive := nextExclusive
		if exclusiveNodeID != "" && t.NodeID == exclusiveNodeID {
			prevExclusive = change.PrevExclusive
			if prevExclusive < 0 {
				prevExclusive = 0
			}
		}
		prev := round4(change.PrevUsable + prevExclusive)
		next := round4(change.NextUsable + nextExclusive)
		if !shouldTriggerOverdraftInterrupt(prev, next, maxOverdraftLimit) {
			continue
		}
		s.enqueueNodeAction(t.NodeID, Action{
			Type:     "kill_all_processes",
			Username: t.LocalUsername,
			Reason:   reason,
		})
		queued++
	}
	return queued, nil
}

func (s *Server) applyMonthlyPointsReset(ctx context.Context, runBy string, force bool) (pointsMonthlyResetSummary, error) {
	s.pointsResetMu.Lock()
	defer s.pointsResetMu.Unlock()

	now := time.Now()
	monthKey := now.In(time.Local).Format("2006-01")
	out := pointsMonthlyResetSummary{MonthKey: monthKey}

	if !force {
		run, exists, err := s.store.GetMonthlyPointsResetRun(ctx, monthKey)
		if err != nil {
			return out, err
		}
		if exists {
			out.AlreadyRun = true
			out.Run = &run
			return out, nil
		}
	}

	users, err := s.store.ListRegularUserProfilesForPoints(ctx, 50000)
	if err != nil {
		return out, err
	}
	out.TotalUsers = len(users)

	interruptUsers := map[string]overdraftChange{}
	stateRecheckUsers := map[string]float64{}
	changedUsers := 0
	monthlyCfg := defaultMonthlyPointsConfig()
	method := "monthly_reset"
	carryMethod := "monthly_carryover_reset"
	if err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if !force {
			exists, err := s.store.IsMonthlyPointsResetRunExistsTx(ctx, tx, monthKey)
			if err != nil {
				return err
			}
			if exists {
				out.AlreadyRun = true
				return nil
			}
		}

		loadedCfg, err := s.store.LoadMonthlyPointsConfigTx(ctx, tx)
		if err != nil {
			return err
		}
		monthlyCfg = loadedCfg
		specialMap, err := s.store.LoadSpecialMonthlyPointsMapTx(ctx, tx)
		if err != nil {
			return err
		}

		for _, u := range users {
			target := monthlyBasePointsByStudentID(u.StudentID, monthlyCfg)
			if v, ok := specialMap[u.Username]; ok {
				target = v
			}
			// 结转按事务内锁定的最新余额计算；充值积分（topup）不参与重置。
			res, deltaGeneral, deltaCarryover, err := s.store.ResetMonthlyGrantTx(
				ctx,
				tx,
				u.Username,
				target,
				monthlyCfg.CarryoverLimit,
				method,
				carryMethod,
				now,
				s.cfg,
			)
			if err != nil {
				return err
			}
			if deltaGeneral != 0 || deltaCarryover != 0 {
				changedUsers++
				stateRecheckUsers[u.Username] = res.User.UsableBalance()
			}
			if change := (overdraftChange{PrevUsable: res.PrevEffectiveBalance, NextUsable: res.EffectiveBalance}); change.mayCrossOverdraft() {
				interruptUsers[u.Username] = change
			}
		}

		return s.store.UpsertMonthlyPointsResetRunTx(ctx, tx, monthKey, runBy, len(users), changedUsers, force)
	}); err != nil {
		return out, err
	}
	if out.AlreadyRun {
		run, exists, err := s.store.GetMonthlyPointsResetRun(ctx, monthKey)
		if err == nil && exists {
			out.Run = &run
		}
		return out, nil
	}

	out.ChangedUsers = changedUsers
	interruptedTargets := 0
	killThreshold := killAllProcessBalanceThreshold(monthlyCfg.MaxOverdraftLimit)
	for username, change := range interruptUsers {
		n, err := s.enqueueHardInterruptForBillingUser(
			ctx,
			username,
			change,
			monthlyCfg.MaxOverdraftLimit,
			fmt.Sprintf("月初重置后余额低于 %.2f 积分，已超过每月最大欠费上限，强制中断", killThreshold),
		)
		if err != nil {
			log.Printf("月初重置后强制中断失败 username=%s err=%v", username, err)
			continue
		}
		if n > 0 {
			out.InterruptedUsers++
			interruptedTargets += n
		}
	}
	out.InterruptedTarget = interruptedTargets
	if len(stateRecheckUsers) > 0 {
		usernames := make([]string, 0, len(stateRecheckUsers))
		for username := range stateRecheckUsers {
			usernames = append(usernames, username)
		}
		sort.Strings(usernames)
		for _, username := range usernames {
			n, err := s.refreshCPUQuotaForBillingUser(
				ctx,
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("月初重置后积分调整，重算限速（%s）", username),
			)
			if err != nil {
				out.QuotaRefreshErrs++
				log.Printf("月初重置后刷新 CPU 限速失败 username=%s err=%v", username, err)
			} else if n > 0 {
				out.QuotaRefreshUsers++
				out.QuotaRefreshNodes += n
			}
			if _, err := s.refreshGPUAccessForBillingUser(
				ctx,
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("月初重置后积分调整，同步 GPU 限制（%s）", username),
			); err != nil {
				log.Printf("月初重置后刷新 GPU 限制失败 username=%s err=%v", username, err)
			}
			if _, err := s.refreshMemoryLimitForBillingUser(
				ctx,
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("月初重置后积分调整，同步内存限额（%s）", username),
			); err != nil {
				log.Printf("月初重置后刷新内存限额失败 username=%s err=%v", username, err)
			}
		}
	}

	run, exists, err := s.store.GetMonthlyPointsResetRun(ctx, monthKey)
	if err == nil && exists {
		out.Run = &run
	}
	return out, nil
}

func (s *Server) StartPointsMonthlyResetScheduler(ctx context.Context) {
	tryAutoReset := func() {
		now := time.Now().In(time.Local)
		if now.Day() != 1 {
			return
		}
		if _, err := s.applyMonthlyPointsReset(context.Background(), "system", false); err != nil {
			log.Printf("月初积分重置自动任务异常：%v", err)
		}
	}
	go func() {
		// 启动后立即检查一次（仅在每月 1 号自动执行）。
		tryAutoReset()
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tryAutoReset()
			}
		}
	}()
}

func (s *Server) handleAdminPointsUsers(c *gin.Context) {
	keyword := strings.TrimSpace(c.Query("keyword"))
	keywordField := normalizePointsUsersKeywordField(c.Query("keyword_field"))
	limit := parseLimit(c.Query("limit"), 1000, 5000)
	rows, err := s.store.ListPointsUsers(c.Request.Context(), keyword, keywordField, limit)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"users": rows})
}

func normalizePointsUsersKeywordField(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "username", "student_id", "real_name", "advisor", "email", "phone":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "all"
	}
}

func (s *Server) handleAdminPointsRecords(c *gin.Context) {
	username := strings.TrimSpace(c.Query("username"))
	method := strings.TrimSpace(c.Query("method"))
	limit := parseLimit(c.Query("limit"), 500, 5000)
	rows, err := s.store.ListPointsOperationRecords(c.Request.Context(), username, method, limit)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"records": rows})
}

func (s *Server) handleAdminPointsAdjust(c *gin.Context) {
	var req adminPointsAdjustReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		c.JSON(400, gin.H{"error": "username 不能为空"})
		return
	}
	if req.Delta == 0 {
		c.JSON(400, gin.H{"error": "delta 不能为 0"})
		return
	}
	var scopeErr error
	req.Scope, scopeErr = normalizePointsAdjustScope(req.Scope)
	req.NodeID = strings.TrimSpace(req.NodeID)
	if scopeErr != nil {
		c.JSON(400, gin.H{"error": scopeErr.Error()})
		return
	}
	if req.Scope == "node_exclusive" && req.NodeID == "" {
		c.JSON(400, gin.H{"error": "node_exclusive 模式下 node_id 不能为空"})
		return
	}
	method := "points_adjust_plus"
	if req.Delta < 0 {
		method = "points_adjust_minus"
	}
	if req.Scope == "carryover" {
		if req.Delta < 0 {
			method = "points_adjust_carry_minus"
		} else {
			method = "points_adjust_carry_plus"
		}
	}
	if req.Scope == "node_exclusive" {
		if req.Delta < 0 {
			method = "points_adjust_node_minus"
		} else {
			method = "points_adjust_node_plus"
		}
	}
	if req.Scope == "topup" {
		if req.Delta < 0 {
			method = "points_adjust_topup_minus"
		} else {
			method = "points_adjust_topup_plus"
		}
	}
	now := time.Now()
	actionCtx := withRechargeReason(c.Request.Context(), req.Reason)
	var res BalanceUpdateResult
	carryoverBalance := 0.0
	exclusiveBalance := 0.0
	nodeExclusiveCurrent := 0.0
	if err := s.store.WithTx(actionCtx, func(tx *sql.Tx) error {
		var err error
		if req.Scope == "node_exclusive" {
			row, rowErr := s.store.AdjustNodeExclusiveBalanceTx(
				actionCtx,
				tx,
				req.Username,
				req.NodeID,
				req.Delta,
				method,
				s.currentOperator(c),
				s.cfg,
			)
			if rowErr != nil {
				return rowErr
			}
			nodeExclusiveCurrent = row.Balance
			u, getErr := s.store.EnsureUserTx(actionCtx, tx, req.Username, s.cfg.DefaultBalance)
			if getErr != nil {
				return getErr
			}
			exclusiveBalance, err = s.store.GetUserExclusiveBalanceTotalTx(actionCtx, tx, req.Username)
			if err != nil {
				return err
			}
			carryoverBalance = u.CarryoverBalance
			res = BalanceUpdateResult{
				PrevStatus: u.Status,
				User:       u,
			}
			return nil
		}
		res, err = s.store.AdjustUserPointsScopeTx(actionCtx, tx, req.Username, req.Scope, req.Delta, method, now, s.cfg)
		if err != nil {
			return err
		}
		carryoverBalance = res.User.CarryoverBalance
		exclusiveBalance, err = s.store.GetUserExclusiveBalanceTotalTx(actionCtx, tx, req.Username)
		return err
	}); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		if req.Scope == "node_exclusive" {
			e.Before = gin.H{"node_exclusive_balance": round4(nodeExclusiveCurrent - req.Delta)}
			e.After = gin.H{"node_exclusive_balance": nodeExclusiveCurrent, "exclusive_balance_total": exclusiveBalance}
		} else {
			e.Before = gin.H{"usable_balance": res.PrevEffectiveBalance}
			e.After = gin.H{
				"usable_balance":    res.EffectiveBalance,
				"general_balance":   res.User.Balance,
				"carryover_balance": carryoverBalance,
				"topup_balance":     res.User.TopupBalance,
				"exclusive_balance": exclusiveBalance,
				"status":            res.User.Status,
			}
		}
	}

	interruptTargets := 0
	var change overdraftChange
	if isUserLedgerPointsScope(req.Scope) {
		change = overdraftChange{PrevUsable: res.PrevEffectiveBalance, NextUsable: res.EffectiveBalance}
	} else if req.Delta < 0 {
		usable := res.User.UsableBalance()
		change = overdraftChange{PrevUsable: usable, NextUsable: usable, ExclusiveNodeID: req.NodeID, PrevExclusive: round4(nodeExclusiveCurrent - req.Delta)}
	}
	if change.mayCrossOverdraft() {
		maxOverdraftLimit, err := s.getMonthlyMaxOverdraftLimit(c.Request.Context())
		if err != nil {
			c.JSON(500, gin.H{"error": "积分已调整，但读取欠费上限失败: " + err.Error()})
			return
		}
		killThreshold := killAllProcessBalanceThreshold(maxOverdraftLimit)
		n, err := s.enqueueHardInterruptForBillingUser(
			c.Request.Context(),
			req.Username,
			change,
			maxOverdraftLimit,
			fmt.Sprintf("管理员调整后余额低于 %.2f 积分，已超过每月最大欠费上限，强制中断", killThreshold),
		)
		if err != nil {
			c.JSON(500, gin.H{"error": "积分已调整，但下发强制中断失败: " + err.Error()})
			return
		}
		interruptTargets = n
	}
	quotaRefreshTargets := 0
	quotaRefreshError := ""
	gpuRefreshTargets := 0
	gpuRefreshError := ""
	memoryRefreshTargets := 0
	memoryRefreshError := ""
	// 节点专属积分也计入该节点上的可用积分，调整任何积分池后都要重算限制。
	usableBalance := res.User.UsableBalance()
	{
		n, err := s.refreshCPUQuotaForBillingUser(
			c.Request.Context(),
			req.Username,
			usableBalance,
			fmt.Sprintf("管理员积分调整后重算限速（%s）", req.Username),
		)
		if err != nil {
			quotaRefreshError = err.Error()
			log.Printf("积分调整后刷新 CPU 限速失败 username=%s err=%v", req.Username, err)
		} else {
			quotaRefreshTargets = n
		}
		n, err = s.refreshGPUAccessForBillingUser(
			c.Request.Context(),
			req.Username,
			usableBalance,
			fmt.Sprintf("管理员积分调整后同步 GPU 限制（%s）", req.Username),
		)
		if err != nil {
			gpuRefreshError = err.Error()
			log.Printf("积分调整后刷新 GPU 限制失败 username=%s err=%v", req.Username, err)
		} else {
			gpuRefreshTargets = n
		}
		n, err = s.refreshMemoryLimitForBillingUser(
			c.Request.Context(),
			req.Username,
			usableBalance,
			fmt.Sprintf("管理员积分调整后同步内存限额（%s）", req.Username),
		)
		if err != nil {
			memoryRefreshError = err.Error()
			log.Printf("积分调整后刷新内存限额失败 username=%s err=%v", req.Username, err)
		} else {
			memoryRefreshTargets = n
		}
	}
	totalBalance := round4(usableBalance + exclusiveBalance)

	c.JSON(200, gin.H{
		"ok":                             true,
		"scope":                          req.Scope,
		"node_id":                        req.NodeID,
		"username":                       res.User.Username,
		"balance":                        res.User.Balance,
		"general_balance":                res.User.Balance,
		"carryover_balance":              carryoverBalance,
		"topup_balance":                  res.User.TopupBalance,
		"exclusive_balance":              exclusiveBalance,
		"total_balance":                  totalBalance,
		"node_exclusive_balance_current": nodeExclusiveCurrent,
		"status":                         res.User.Status,
		"interrupt_targets":              interruptTargets,
		"quota_refresh_targets":          quotaRefreshTargets,
		"quota_refresh_error":            quotaRefreshError,
		"gpu_refresh_targets":            gpuRefreshTargets,
		"gpu_refresh_error":              gpuRefreshError,
		"memory_refresh_targets":         memoryRefreshTargets,
		"memory_refresh_error":           memoryRefreshError,
	})
}

func (s *Server) handleAdminPointsBatchGrant(c *gin.Context) {
	var req adminPointsBatchGrantReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	if req.Amount == 0 {
		c.JSON(400, gin.H{"error": "amount 不能为 0"})
		return
	}
	var scopeErr error
	req.Scope, scopeErr = normalizePointsAdjustScope(req.Scope)
	req.NodeID = strings.TrimSpace(req.NodeID)
	if scopeErr != nil {
		c.JSON(400, gin.H{"error": scopeErr.Error()})
		return
	}
	if req.Scope == "node_exclusive" && req.NodeID == "" {
		c.JSON(400, gin.H{"error": "node_exclusive 模式下 node_id 不能为空"})
		return
	}
	users, err := s.store.ListRegularUserProfilesForPoints(c.Request.Context(), 50000)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// 扣减节点专属积分也可能让该节点上的可用积分越过欠费上限，因此所有积分类别都读取上限。
	maxOverdraftLimit, err := s.getMonthlyMaxOverdraftLimit(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	killThreshold := killAllProcessBalanceThreshold(maxOverdraftLimit)
	now := time.Now()
	changed := 0
	interruptUsers := map[string]overdraftChange{}
	stateRecheckUsers := map[string]float64{}
	method := "points_batch_plus"
	if req.Scope == "carryover" {
		method = "points_batch_carry_plus"
		if req.Amount < 0 {
			method = "points_batch_carry_minus"
		}
	} else if req.Scope == "topup" {
		method = "points_batch_topup_plus"
		if req.Amount < 0 {
			method = "points_batch_topup_minus"
		}
	} else if req.Scope == "node_exclusive" {
		method = "points_batch_node_plus"
		if req.Amount < 0 {
			method = "points_batch_node_minus"
		}
	} else if req.Amount < 0 {
		method = "points_batch_minus"
	}
	operator := s.currentOperator(c)
	actionCtx := withRechargeReason(c.Request.Context(), req.Reason)
	if err := s.store.WithTx(actionCtx, func(tx *sql.Tx) error {
		for _, u := range users {
			if req.Scope == "node_exclusive" {
				row, err := s.store.AdjustNodeExclusiveBalanceTx(
					actionCtx,
					tx,
					u.Username,
					req.NodeID,
					req.Amount,
					method,
					operator,
					s.cfg,
				)
				if err != nil {
					return err
				}
				changed++
				usable, err := s.usableBalanceTx(actionCtx, tx, u.Username)
				if err != nil {
					return err
				}
				stateRecheckUsers[u.Username] = usable
				if req.Amount < 0 {
					interruptUsers[u.Username] = overdraftChange{PrevUsable: usable, NextUsable: usable, ExclusiveNodeID: req.NodeID, PrevExclusive: round4(row.Balance - req.Amount)}
				}
				continue
			}
			res, err := s.store.AdjustUserPointsScopeTx(actionCtx, tx, u.Username, req.Scope, req.Amount, method, now, s.cfg)
			if err != nil {
				return err
			}
			changed++
			stateRecheckUsers[u.Username] = res.User.UsableBalance()
			if change := (overdraftChange{PrevUsable: res.PrevEffectiveBalance, NextUsable: res.EffectiveBalance}); change.mayCrossOverdraft() {
				interruptUsers[u.Username] = change
			}
		}
		return nil
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	interruptedUsers := 0
	interruptedNodes := 0
	if len(interruptUsers) > 0 {
		for username, change := range interruptUsers {
			n, err := s.enqueueHardInterruptForBillingUser(
				c.Request.Context(),
				username,
				change,
				maxOverdraftLimit,
				fmt.Sprintf("全体积分调整后余额低于 %.2f 积分，已超过每月最大欠费上限，强制中断", killThreshold),
			)
			if err != nil {
				log.Printf("全体积分调整后强制中断失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				interruptedUsers++
				interruptedNodes += n
			}
		}
	}
	quotaRefreshUsers := 0
	quotaRefreshNodes := 0
	quotaRefreshErrs := 0
	gpuRefreshUsers := 0
	gpuRefreshNodes := 0
	gpuRefreshErrs := 0
	memoryRefreshUsers := 0
	memoryRefreshNodes := 0
	memoryRefreshErrs := 0
	if len(stateRecheckUsers) > 0 {
		usernames := make([]string, 0, len(stateRecheckUsers))
		for username := range stateRecheckUsers {
			usernames = append(usernames, username)
		}
		sort.Strings(usernames)
		for _, username := range usernames {
			n, err := s.refreshCPUQuotaForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("全体积分调整后重算限速（%s）", username),
			)
			if err != nil {
				quotaRefreshErrs++
				log.Printf("全体积分调整后刷新 CPU 限速失败 username=%s err=%v", username, err)
			} else if n > 0 {
				quotaRefreshUsers++
				quotaRefreshNodes += n
			}
			n, err = s.refreshGPUAccessForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("全体积分调整后同步 GPU 限制（%s）", username),
			)
			if err != nil {
				gpuRefreshErrs++
				log.Printf("全体积分调整后刷新 GPU 限制失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				gpuRefreshUsers++
				gpuRefreshNodes += n
			}
			n, err = s.refreshMemoryLimitForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("全体积分调整后同步内存限额（%s）", username),
			)
			if err != nil {
				memoryRefreshErrs++
				log.Printf("全体积分调整后刷新内存限额失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				memoryRefreshUsers++
				memoryRefreshNodes += n
			}
		}
	}

	c.JSON(200, gin.H{
		"ok":                    true,
		"scope":                 req.Scope,
		"node_id":               req.NodeID,
		"amount":                req.Amount,
		"granted_users":         changed,
		"adjusted_users":        changed,
		"total_granted":         req.Amount * float64(changed),
		"total_adjusted":        req.Amount * float64(changed),
		"interrupted_users":     interruptedUsers,
		"interrupted_nodes":     interruptedNodes,
		"quota_refresh_users":   quotaRefreshUsers,
		"quota_refresh_nodes":   quotaRefreshNodes,
		"quota_refresh_errors":  quotaRefreshErrs,
		"gpu_refresh_users":     gpuRefreshUsers,
		"gpu_refresh_nodes":     gpuRefreshNodes,
		"gpu_refresh_errors":    gpuRefreshErrs,
		"memory_refresh_users":  memoryRefreshUsers,
		"memory_refresh_nodes":  memoryRefreshNodes,
		"memory_refresh_errors": memoryRefreshErrs,
	})
}

func (s *Server) handleAdminPointsBatchAdjustUsers(c *gin.Context) {
	var req adminPointsBatchAdjustUsersReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	if req.Amount == 0 {
		c.JSON(400, gin.H{"error": "amount 不能为 0"})
		return
	}
	var scopeErr error
	req.Scope, scopeErr = normalizePointsAdjustScope(req.Scope)
	req.NodeID = strings.TrimSpace(req.NodeID)
	if scopeErr != nil {
		c.JSON(400, gin.H{"error": scopeErr.Error()})
		return
	}
	if req.Scope == "node_exclusive" && req.NodeID == "" {
		c.JSON(400, gin.H{"error": "node_exclusive 模式下 node_id 不能为空"})
		return
	}
	targetUsernames := uniqTrim(req.Usernames)
	if len(targetUsernames) == 0 {
		c.JSON(400, gin.H{"error": "usernames 不能为空"})
		return
	}
	if len(targetUsernames) > 50000 {
		c.JSON(400, gin.H{"error": "批量用户数量过大（最大 50000）"})
		return
	}
	existingUsernames, err := s.store.FilterExistingPointsUsernames(c.Request.Context(), targetUsernames)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if len(existingUsernames) == 0 {
		c.JSON(400, gin.H{"error": "筛选结果为空或用户不存在"})
		return
	}
	// 扣减节点专属积分也可能让该节点上的可用积分越过欠费上限，因此所有积分类别都读取上限。
	maxOverdraftLimit, err := s.getMonthlyMaxOverdraftLimit(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	killThreshold := killAllProcessBalanceThreshold(maxOverdraftLimit)

	now := time.Now()
	changed := 0
	interruptUsers := map[string]overdraftChange{}
	stateRecheckUsers := map[string]float64{}
	method := "points_batch_filtered_plus"
	if req.Scope == "carryover" {
		method = "points_batch_filtered_carry_plus"
		if req.Amount < 0 {
			method = "points_batch_filtered_carry_minus"
		}
	} else if req.Scope == "topup" {
		method = "points_batch_filtered_topup_plus"
		if req.Amount < 0 {
			method = "points_batch_filtered_topup_minus"
		}
	} else if req.Scope == "node_exclusive" {
		method = "points_batch_filtered_node_plus"
		if req.Amount < 0 {
			method = "points_batch_filtered_node_minus"
		}
	} else if req.Amount < 0 {
		method = "points_batch_filtered_minus"
	}
	operator := s.currentOperator(c)
	actionCtx := withRechargeReason(c.Request.Context(), req.Reason)
	if err := s.store.WithTx(actionCtx, func(tx *sql.Tx) error {
		for _, username := range existingUsernames {
			if req.Scope == "node_exclusive" {
				row, err := s.store.AdjustNodeExclusiveBalanceTx(
					actionCtx,
					tx,
					username,
					req.NodeID,
					req.Amount,
					method,
					operator,
					s.cfg,
				)
				if err != nil {
					return err
				}
				changed++
				usable, err := s.usableBalanceTx(actionCtx, tx, username)
				if err != nil {
					return err
				}
				stateRecheckUsers[username] = usable
				if req.Amount < 0 {
					interruptUsers[username] = overdraftChange{PrevUsable: usable, NextUsable: usable, ExclusiveNodeID: req.NodeID, PrevExclusive: round4(row.Balance - req.Amount)}
				}
				continue
			}
			res, err := s.store.AdjustUserPointsScopeTx(actionCtx, tx, username, req.Scope, req.Amount, method, now, s.cfg)
			if err != nil {
				return err
			}
			changed++
			stateRecheckUsers[username] = res.User.UsableBalance()
			if change := (overdraftChange{PrevUsable: res.PrevEffectiveBalance, NextUsable: res.EffectiveBalance}); change.mayCrossOverdraft() {
				interruptUsers[username] = change
			}
		}
		return nil
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	interruptedUsers := 0
	interruptedNodes := 0
	if len(interruptUsers) > 0 {
		for username, change := range interruptUsers {
			n, err := s.enqueueHardInterruptForBillingUser(
				c.Request.Context(),
				username,
				change,
				maxOverdraftLimit,
				fmt.Sprintf("批量积分调整后余额低于 %.2f 积分，已超过每月最大欠费上限，强制中断", killThreshold),
			)
			if err != nil {
				log.Printf("筛选批量积分调整后强制中断失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				interruptedUsers++
				interruptedNodes += n
			}
		}
	}
	quotaRefreshUsers := 0
	quotaRefreshNodes := 0
	quotaRefreshErrs := 0
	gpuRefreshUsers := 0
	gpuRefreshNodes := 0
	gpuRefreshErrs := 0
	memoryRefreshUsers := 0
	memoryRefreshNodes := 0
	memoryRefreshErrs := 0
	if len(stateRecheckUsers) > 0 {
		usernames := make([]string, 0, len(stateRecheckUsers))
		for username := range stateRecheckUsers {
			usernames = append(usernames, username)
		}
		sort.Strings(usernames)
		for _, username := range usernames {
			n, err := s.refreshCPUQuotaForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分调整后重算限速（%s）", username),
			)
			if err != nil {
				quotaRefreshErrs++
				log.Printf("筛选批量积分调整后刷新 CPU 限速失败 username=%s err=%v", username, err)
			} else if n > 0 {
				quotaRefreshUsers++
				quotaRefreshNodes += n
			}
			n, err = s.refreshGPUAccessForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分调整后同步 GPU 限制（%s）", username),
			)
			if err != nil {
				gpuRefreshErrs++
				log.Printf("筛选批量积分调整后刷新 GPU 限制失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				gpuRefreshUsers++
				gpuRefreshNodes += n
			}
			n, err = s.refreshMemoryLimitForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分调整后同步内存限额（%s）", username),
			)
			if err != nil {
				memoryRefreshErrs++
				log.Printf("筛选批量积分调整后刷新内存限额失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				memoryRefreshUsers++
				memoryRefreshNodes += n
			}
		}
	}

	c.JSON(200, gin.H{
		"ok":                    true,
		"scope":                 req.Scope,
		"node_id":               req.NodeID,
		"amount":                req.Amount,
		"requested_users":       len(targetUsernames),
		"matched_users":         len(existingUsernames),
		"adjusted_users":        changed,
		"skipped_users":         len(targetUsernames) - len(existingUsernames),
		"total_adjusted":        req.Amount * float64(changed),
		"interrupted_users":     interruptedUsers,
		"interrupted_nodes":     interruptedNodes,
		"quota_refresh_users":   quotaRefreshUsers,
		"quota_refresh_nodes":   quotaRefreshNodes,
		"quota_refresh_errors":  quotaRefreshErrs,
		"gpu_refresh_users":     gpuRefreshUsers,
		"gpu_refresh_nodes":     gpuRefreshNodes,
		"gpu_refresh_errors":    gpuRefreshErrs,
		"memory_refresh_users":  memoryRefreshUsers,
		"memory_refresh_nodes":  memoryRefreshNodes,
		"memory_refresh_errors": memoryRefreshErrs,
	})
}

func (s *Server) handleAdminPointsBatchSetUsers(c *gin.Context) {
	var req adminPointsBatchSetUsersReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	var scopeErr error
	req.Scope, scopeErr = normalizePointsAdjustScope(req.Scope)
	req.NodeID = strings.TrimSpace(req.NodeID)
	if scopeErr != nil {
		c.JSON(400, gin.H{"error": scopeErr.Error()})
		return
	}
	if req.Scope == "node_exclusive" && req.NodeID == "" {
		c.JSON(400, gin.H{"error": "node_exclusive 模式下 node_id 不能为空"})
		return
	}
	if (req.Scope == "carryover" || req.Scope == "topup" || req.Scope == "node_exclusive") && req.Value < 0 {
		c.JSON(400, gin.H{"error": "结转积分、充值积分和节点专属积分不能设为负数"})
		return
	}

	targetUsernames := uniqTrim(req.Usernames)
	if len(targetUsernames) == 0 {
		c.JSON(400, gin.H{"error": "usernames 不能为空"})
		return
	}
	if len(targetUsernames) > 50000 {
		c.JSON(400, gin.H{"error": "批量用户数量过大（最大 50000）"})
		return
	}
	existingUsernames, err := s.store.FilterExistingPointsUsernames(c.Request.Context(), targetUsernames)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if len(existingUsernames) == 0 {
		c.JSON(400, gin.H{"error": "筛选结果为空或用户不存在"})
		return
	}

	// 扣减节点专属积分也可能让该节点上的可用积分越过欠费上限，因此所有积分类别都读取上限。
	maxOverdraftLimit, err := s.getMonthlyMaxOverdraftLimit(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	killThreshold := killAllProcessBalanceThreshold(maxOverdraftLimit)

	now := time.Now()
	changed := 0
	totalDelta := 0.0
	interruptUsers := map[string]overdraftChange{}
	stateRecheckUsers := map[string]float64{}
	method := "points_batch_filtered_set"
	if req.Scope == "carryover" {
		method = "points_batch_filtered_set_carry"
	} else if req.Scope == "topup" {
		method = "points_batch_filtered_set_topup"
	} else if req.Scope == "node_exclusive" {
		method = "points_batch_filtered_set_node"
	}
	operator := s.currentOperator(c)
	actionCtx := withRechargeReason(c.Request.Context(), req.Reason)
	if err := s.store.WithTx(actionCtx, func(tx *sql.Tx) error {
		for _, username := range existingUsernames {
			if req.Scope == "node_exclusive" {
				row, delta, err := s.store.SetNodeExclusiveBalanceTx(
					actionCtx,
					tx,
					username,
					req.NodeID,
					req.Value,
					method,
					operator,
					s.cfg,
				)
				if err != nil {
					return err
				}
				totalDelta += delta
				if delta != 0 {
					changed++
					usable, err := s.usableBalanceTx(actionCtx, tx, username)
					if err != nil {
						return err
					}
					stateRecheckUsers[username] = usable
					if delta < 0 {
						interruptUsers[username] = overdraftChange{PrevUsable: usable, NextUsable: usable, ExclusiveNodeID: req.NodeID, PrevExclusive: round4(row.Balance - delta)}
					}
				}
				continue
			}

			res, delta, err := s.store.SetUserPointsScopeTx(actionCtx, tx, username, req.Scope, req.Value, method, now, s.cfg)
			if err != nil {
				return err
			}
			totalDelta += delta
			if delta == 0 {
				continue
			}
			changed++
			stateRecheckUsers[username] = res.User.UsableBalance()
			if change := (overdraftChange{PrevUsable: res.PrevEffectiveBalance, NextUsable: res.EffectiveBalance}); change.mayCrossOverdraft() {
				interruptUsers[username] = change
			}
		}
		return nil
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	interruptedUsers := 0
	interruptedNodes := 0
	if len(interruptUsers) > 0 {
		for username, change := range interruptUsers {
			n, err := s.enqueueHardInterruptForBillingUser(
				c.Request.Context(),
				username,
				change,
				maxOverdraftLimit,
				fmt.Sprintf("批量积分设定后余额低于 %.2f 积分，已超过每月最大欠费上限，强制中断", killThreshold),
			)
			if err != nil {
				log.Printf("筛选批量积分设定后强制中断失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				interruptedUsers++
				interruptedNodes += n
			}
		}
	}

	quotaRefreshUsers := 0
	quotaRefreshNodes := 0
	quotaRefreshErrs := 0
	gpuRefreshUsers := 0
	gpuRefreshNodes := 0
	gpuRefreshErrs := 0
	memoryRefreshUsers := 0
	memoryRefreshNodes := 0
	memoryRefreshErrs := 0
	if len(stateRecheckUsers) > 0 {
		usernames := make([]string, 0, len(stateRecheckUsers))
		for username := range stateRecheckUsers {
			usernames = append(usernames, username)
		}
		sort.Strings(usernames)
		for _, username := range usernames {
			n, err := s.refreshCPUQuotaForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分设定后重算限速（%s）", username),
			)
			if err != nil {
				quotaRefreshErrs++
				log.Printf("筛选批量积分设定后刷新 CPU 限速失败 username=%s err=%v", username, err)
			} else if n > 0 {
				quotaRefreshUsers++
				quotaRefreshNodes += n
			}
			n, err = s.refreshGPUAccessForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分设定后同步 GPU 限制（%s）", username),
			)
			if err != nil {
				gpuRefreshErrs++
				log.Printf("筛选批量积分设定后刷新 GPU 限制失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				gpuRefreshUsers++
				gpuRefreshNodes += n
			}
			n, err = s.refreshMemoryLimitForBillingUser(
				c.Request.Context(),
				username,
				stateRecheckUsers[username],
				fmt.Sprintf("筛选批量积分设定后同步内存限额（%s）", username),
			)
			if err != nil {
				memoryRefreshErrs++
				log.Printf("筛选批量积分设定后刷新内存限额失败 username=%s err=%v", username, err)
				continue
			}
			if n > 0 {
				memoryRefreshUsers++
				memoryRefreshNodes += n
			}
		}
	}

	c.JSON(200, gin.H{
		"ok":                    true,
		"scope":                 req.Scope,
		"node_id":               req.NodeID,
		"value":                 req.Value,
		"requested_users":       len(targetUsernames),
		"matched_users":         len(existingUsernames),
		"changed_users":         changed,
		"unchanged_users":       len(existingUsernames) - changed,
		"skipped_users":         len(targetUsernames) - len(existingUsernames),
		"total_delta":           totalDelta,
		"interrupted_users":     interruptedUsers,
		"interrupted_nodes":     interruptedNodes,
		"quota_refresh_users":   quotaRefreshUsers,
		"quota_refresh_nodes":   quotaRefreshNodes,
		"quota_refresh_errors":  quotaRefreshErrs,
		"gpu_refresh_users":     gpuRefreshUsers,
		"gpu_refresh_nodes":     gpuRefreshNodes,
		"gpu_refresh_errors":    gpuRefreshErrs,
		"memory_refresh_users":  memoryRefreshUsers,
		"memory_refresh_nodes":  memoryRefreshNodes,
		"memory_refresh_errors": memoryRefreshErrs,
	})
}

func (s *Server) handleAdminPointsSpecialRulesList(c *gin.Context) {
	rows, err := s.store.ListSpecialMonthlyPointsRules(c.Request.Context(), 5000)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"rules": rows})
}

func (s *Server) handleAdminPointsSpecialRulesUpsert(c *gin.Context) {
	var req adminPointsSpecialRuleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Note = strings.TrimSpace(req.Note)
	if req.Username == "" {
		c.JSON(400, gin.H{"error": "username 不能为空"})
		return
	}
	if req.MonthlyPoints < 0 {
		c.JSON(400, gin.H{"error": "monthly_points 不能为负数"})
		return
	}
	if err := s.store.UpsertSpecialMonthlyPointsRule(c.Request.Context(), req.Username, req.MonthlyPoints, req.Enabled, req.Note, s.currentOperator(c)); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (s *Server) handleAdminPointsSpecialRulesDelete(c *gin.Context) {
	username := strings.TrimSpace(c.Param("username"))
	if username == "" {
		c.JSON(400, gin.H{"error": "username 不能为空"})
		return
	}
	if err := s.store.DeleteSpecialMonthlyPointsRule(c.Request.Context(), username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(404, gin.H{"error": "规则不存在"})
			return
		}
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (s *Server) handleAdminPointsMonthlyConfigGet(c *gin.Context) {
	cfg, err := s.store.GetMonthlyPointsConfig(c.Request.Context())
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"config": cfg})
}

func (s *Server) handleAdminPointsMonthlyConfigSet(c *gin.Context) {
	var req adminPointsMonthlyConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求参数不合法"})
		return
	}
	if req.DoctorPoints < 0 || req.MasterPoints < 0 || req.OtherPoints < 0 || req.CarryoverLimit < 0 || req.MaxOverdraftLimit < 0 {
		c.JSON(400, gin.H{"error": "博士/硕士/其他积分、结转上限、每月最大欠费上限不能为负数"})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		if prev, err := s.store.GetMonthlyPointsConfig(c.Request.Context()); err == nil {
			e.Before = prev
		}
	}
	if err := s.store.UpsertMonthlyPointsConfig(c.Request.Context(), MonthlyPointsConfig{
		DoctorPoints:      req.DoctorPoints,
		MasterPoints:      req.MasterPoints,
		OtherPoints:       req.OtherPoints,
		CarryoverLimit:    req.CarryoverLimit,
		MaxOverdraftLimit: req.MaxOverdraftLimit,
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (s *Server) handleAdminPointsMonthlyResetStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")

	monthKey := strings.TrimSpace(c.Query("month"))
	if monthKey == "" {
		monthKey = time.Now().In(time.Local).Format("2006-01")
	}
	run, exists, err := s.store.GetMonthlyPointsResetRun(c.Request.Context(), monthKey)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	var runOut any = nil
	if exists {
		runOut = run
	}
	var latestOut any = nil
	if latest, ok, err := s.store.GetLatestMonthlyPointsResetRun(c.Request.Context()); err == nil && ok {
		latestOut = latest
	}
	c.JSON(200, gin.H{"month_key": monthKey, "has_run": exists, "run": runOut, "last_run": latestOut})
}

func (s *Server) handleAdminPointsMonthlyReset(c *gin.Context) {
	var req adminPointsMonthlyResetReq
	_ = c.ShouldBindJSON(&req)
	res, err := s.applyMonthlyPointsReset(c.Request.Context(), s.currentOperator(c), req.Force)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	msg := "月初积分重置已执行"
	if res.AlreadyRun {
		msg = "本月已执行过月初重置（如需重跑请勾选强制重置）"
	}
	c.JSON(200, gin.H{
		"ok":                   true,
		"message":              msg,
		"month_key":            res.MonthKey,
		"already_run":          res.AlreadyRun,
		"total_users":          res.TotalUsers,
		"changed_users":        res.ChangedUsers,
		"interrupted_users":    res.InterruptedUsers,
		"interrupted_nodes":    res.InterruptedTarget,
		"quota_refresh_users":  res.QuotaRefreshUsers,
		"quota_refresh_nodes":  res.QuotaRefreshNodes,
		"quota_refresh_errors": res.QuotaRefreshErrs,
		"run":                  res.Run,
	})
}

// usableBalanceTx 读取账号当前的通用可用积分（月度额度 + 结转 + 充值），账号不存在时按默认余额。
func (s *Server) usableBalanceTx(ctx context.Context, tx *sql.Tx, username string) (float64, error) {
	u, err := s.store.GetUserTx(ctx, tx, username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.cfg.DefaultBalance, nil
		}
		return 0, err
	}
	return u.UsableBalance(), nil
}
