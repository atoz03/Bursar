package main

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 节点接口 401 的三种原因。HTTP 响应不变（401 {"error":"unauthorized"}），只用于日志与指标。
const (
	agentAuthMissingToken      = "missing_token"       // 请求未带 X-Agent-Token
	agentAuthInvalidToken      = "invalid_token"       // token 不是任何已知的全局/历史/节点 token
	agentAuthNodeNotAuthorized = "node_not_authorized" // token 有效，但不允许访问该 node_id
)

// agentAuthFailureLogWindow 内同一来源（原因 + IP + 节点 + 接口）只打印一行，其余计数，窗口过后连同次数一起打印。
const agentAuthFailureLogWindow = 10 * time.Minute

const agentAuthFailureLogMaxKeys = 2048

type agentAuthFailureLogState struct {
	lastLogged time.Time
	suppressed int64
}

type agentAuthFailureLogger struct {
	mu     sync.Mutex
	window time.Duration
	seen   map[string]*agentAuthFailureLogState
	logf   func(format string, args ...any)
	// nodes 按节点、按分钟累计最近一小时的 401 次数（只在内存中，重启清零），供 SSH 拦截灰度预览展示。
	nodes map[string]*agentAuthNodeCounter
}

// agentAuthNodeStatMinutes：按分钟分桶保留的时长；agentAuthNodeStatMaxNodes：最多跟踪的节点数（node_id 来自请求路径）。
const (
	agentAuthNodeStatMinutes  = 60
	agentAuthNodeStatMaxNodes = 512
)

type agentAuthNodeCounter struct {
	counts     [agentAuthNodeStatMinutes]int64
	minutes    [agentAuthNodeStatMinutes]int64 // 每个桶对应的 Unix 分钟
	last       time.Time
	lastReason string
}

// agentAuthNodeSummary 是某节点在统计窗口内的 401 汇总。
type agentAuthNodeSummary struct {
	Count      int64
	LastAt     time.Time
	LastReason string
}

func newAgentAuthFailureLogger(window time.Duration) *agentAuthFailureLogger {
	return &agentAuthFailureLogger{
		window: window,
		seen:   make(map[string]*agentAuthFailureLogState),
		logf:   log.Printf,
		nodes:  make(map[string]*agentAuthNodeCounter),
	}
}

// countNode 记一次某节点的 401；调用方需持有 l.mu。
func (l *agentAuthFailureLogger) countNode(now time.Time, nodeID string, reason string) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return
	}
	if l.nodes == nil {
		l.nodes = make(map[string]*agentAuthNodeCounter)
	}
	ctr := l.nodes[nodeID]
	if ctr == nil {
		if len(l.nodes) >= agentAuthNodeStatMaxNodes {
			return
		}
		ctr = &agentAuthNodeCounter{}
		l.nodes[nodeID] = ctr
	}
	minute := now.Unix() / 60
	idx := int(minute % agentAuthNodeStatMinutes)
	if idx < 0 {
		idx += agentAuthNodeStatMinutes
	}
	if ctr.minutes[idx] != minute {
		ctr.minutes[idx] = minute
		ctr.counts[idx] = 0
	}
	ctr.counts[idx]++
	if now.After(ctr.last) {
		ctr.last = now
		ctr.lastReason = reason
	}
}

// recentByNode 返回 window（最长一小时）内有 401 的节点及次数；只读，不修改计数。
func (l *agentAuthFailureLogger) recentByNode(now time.Time, window time.Duration) map[string]agentAuthNodeSummary {
	out := map[string]agentAuthNodeSummary{}
	if l == nil {
		return out
	}
	if window <= 0 || window > agentAuthNodeStatMinutes*time.Minute {
		window = agentAuthNodeStatMinutes * time.Minute
	}
	nowMinute := now.Unix() / 60
	oldest := nowMinute - int64(window/time.Minute) + 1
	l.mu.Lock()
	defer l.mu.Unlock()
	for nodeID, ctr := range l.nodes {
		var total int64
		for i := range ctr.counts {
			if m := ctr.minutes[i]; m >= oldest && m <= nowMinute {
				total += ctr.counts[i]
			}
		}
		if total == 0 {
			continue
		}
		out[nodeID] = agentAuthNodeSummary{Count: total, LastAt: ctr.last, LastReason: ctr.lastReason}
	}
	return out
}

// note 记录一次 401；返回 true 表示本次打印了日志。
func (l *agentAuthFailureLogger) note(now time.Time, reason, clientIP, nodeID, route, detail string) bool {
	if l == nil {
		return false
	}
	key := reason + "|" + clientIP + "|" + nodeID + "|" + route
	l.mu.Lock()
	l.countNode(now, nodeID, reason)
	st := l.seen[key]
	if st != nil && now.Sub(st.lastLogged) < l.window {
		st.suppressed++
		l.mu.Unlock()
		return false
	}
	var suppressed int64
	if st == nil {
		if len(l.seen) >= agentAuthFailureLogMaxKeys {
			l.seen = make(map[string]*agentAuthFailureLogState)
		}
		st = &agentAuthFailureLogState{}
		l.seen[key] = st
	} else {
		suppressed = st.suppressed
	}
	st.lastLogged = now
	st.suppressed = 0
	l.mu.Unlock()

	msg := "[auth] 节点接口 401：reason=%s node=%s ip=%s route=%s"
	args := []any{reason, valueOrDash(nodeID), valueOrDash(clientIP), valueOrDash(route)}
	if detail != "" {
		msg += " " + detail
	}
	if suppressed > 0 {
		msg += " 上一窗口内另有 %d 次同类 401"
		args = append(args, suppressed)
	}
	msg += "（%s 内同类只记一行）"
	args = append(args, l.window)
	l.logf(msg, args...)
	return true
}

func valueOrDash(v string) string {
	if strings.TrimSpace(v) == "" {
		return "-"
	}
	return v
}

// agentTokenFingerprint 返回 token 的 sha256 前 8 位，便于对照配置排查；不输出 token 本身。
func agentTokenFingerprint(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:4])
}

// agentTokenOwner 描述一个有效 token 的归属：节点专属 token 返回 "node:<id>"，全局/历史 token 返回 "global"。
func (s *Server) agentTokenOwner(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	for nodeID, nodeTok := range s.cfg.AgentNodeTokens {
		if constantTimeTokenEqual(tok, nodeTok) {
			return "node:" + strings.TrimSpace(nodeID)
		}
	}
	if s.validAgentToken(tok) {
		return "global"
	}
	return ""
}

// classifyAgentAuthFailure 判断节点接口的 token 为什么被拒；nodeID 为空时只区分缺失与无效。
func (s *Server) classifyAgentAuthFailure(tok string, nodeID string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return agentAuthMissingToken
	}
	if !s.validKnownAgentToken(tok) {
		return agentAuthInvalidToken
	}
	if strings.TrimSpace(nodeID) != "" && !s.validAgentTokenForNode(tok, nodeID) {
		return agentAuthNodeNotAuthorized
	}
	return ""
}

// recordAgentAuthFailure 计数并按窗口限流打印一次 401 的原因。
func (s *Server) recordAgentAuthFailure(c *gin.Context, reason string, nodeID string) {
	if s == nil || reason == "" {
		return
	}
	if s.metr != nil {
		s.metr.observeAgentAuthFailure(reason)
	}
	tok := ""
	clientIP := ""
	route := ""
	if c != nil {
		tok = c.GetHeader("X-Agent-Token")
		clientIP = c.ClientIP()
		route = c.FullPath()
		if route == "" && c.Request != nil && c.Request.URL != nil {
			route = c.Request.URL.Path
		}
	}
	detail := ""
	switch reason {
	case agentAuthInvalidToken:
		detail = "token_sha8=" + agentTokenFingerprint(tok)
	case agentAuthNodeNotAuthorized:
		detail = "token_owner=" + valueOrDash(s.agentTokenOwner(tok))
		if s.cfg.AgentNodeTokenEnforce {
			detail += " enforce_node_token=true"
		}
	}
	if s.agentAuthLog == nil {
		return
	}
	s.agentAuthLog.note(time.Now(), reason, clientIP, strings.TrimSpace(nodeID), route, detail)
}
