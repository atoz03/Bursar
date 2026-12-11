package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newAgentAuthTestServer(enforce bool) *Server {
	return NewServer(Config{
		AgentToken:            "global-token",
		AgentLegacyTokens:     []string{"legacy-token"},
		AgentNodeTokens:       map[string]string{"60001": "node-60001-token", "60002": "node-60002-token"},
		AgentNodeTokenEnforce: enforce,
	}, nil)
}

func TestClassifyAgentAuthFailure(t *testing.T) {
	s := newAgentAuthTestServer(true)
	cases := []struct {
		name   string
		tok    string
		nodeID string
		want   string
	}{
		{name: "missing", tok: "", nodeID: "60001", want: agentAuthMissingToken},
		{name: "missing blank", tok: "   ", nodeID: "", want: agentAuthMissingToken},
		{name: "unknown", tok: "nope", nodeID: "60001", want: agentAuthInvalidToken},
		{name: "unknown without node", tok: "nope", nodeID: "", want: agentAuthInvalidToken},
		{name: "other node token", tok: "node-60002-token", nodeID: "60001", want: agentAuthNodeNotAuthorized},
		{name: "global token with enforce", tok: "global-token", nodeID: "60001", want: agentAuthNodeNotAuthorized},
		{name: "own node token", tok: "node-60001-token", nodeID: "60001", want: ""},
		{name: "global token on node without own token", tok: "global-token", nodeID: "60099", want: ""},
		{name: "known token without node", tok: "node-60002-token", nodeID: "", want: ""},
	}
	for _, tc := range cases {
		if got := s.classifyAgentAuthFailure(tc.tok, tc.nodeID); got != tc.want {
			t.Fatalf("%s: reason=%q, want %q", tc.name, got, tc.want)
		}
	}

	relaxed := newAgentAuthTestServer(false)
	if got := relaxed.classifyAgentAuthFailure("legacy-token", "60001"); got != "" {
		t.Fatalf("legacy token without enforce: reason=%q, want allowed", got)
	}
}

func TestAgentTokenOwnerNeverEchoesToken(t *testing.T) {
	s := newAgentAuthTestServer(true)
	if got := s.agentTokenOwner("node-60002-token"); got != "node:60002" {
		t.Fatalf("owner=%q, want node:60002", got)
	}
	if got := s.agentTokenOwner("legacy-token"); got != "global" {
		t.Fatalf("owner=%q, want global", got)
	}
	if got := s.agentTokenOwner("nope"); got != "" {
		t.Fatalf("owner=%q, want empty", got)
	}
	fp := agentTokenFingerprint("node-60002-token")
	if len(fp) != 8 || strings.Contains("node-60002-token", fp) {
		t.Fatalf("unexpected fingerprint %q", fp)
	}
}

func TestAgentAuthFailureLoggerRateLimitsPerSource(t *testing.T) {
	var lines []string
	l := newAgentAuthFailureLogger(10 * time.Minute)
	l.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	t0 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)

	if !l.note(t0, agentAuthNodeNotAuthorized, "192.0.2.9", "node-02", "/api/registry/nodes/:node_id/users.txt", "token_owner=global") {
		t.Fatal("first failure should be logged")
	}
	for i := 1; i <= 65; i++ {
		if l.note(t0.Add(time.Duration(i)*time.Second), agentAuthNodeNotAuthorized, "192.0.2.9", "node-02", "/api/registry/nodes/:node_id/users.txt", "") {
			t.Fatalf("repeat %d inside the window should be suppressed", i)
		}
	}
	// 不同来源各记一行。
	if !l.note(t0.Add(time.Minute), agentAuthMissingToken, "192.0.2.9", "node-02", "/api/registry/nodes/:node_id/users.txt", "") {
		t.Fatal("a different reason should be logged")
	}
	if !l.note(t0.Add(11*time.Minute), agentAuthNodeNotAuthorized, "192.0.2.9", "node-02", "/api/registry/nodes/:node_id/users.txt", "") {
		t.Fatal("first failure after the window should be logged")
	}
	if len(lines) != 3 {
		t.Fatalf("got %d log lines, want 3: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "reason=node_not_authorized") || !strings.Contains(lines[0], "node=node-02") || !strings.Contains(lines[0], "ip=192.0.2.9") {
		t.Fatalf("first line lacks diagnostics: %q", lines[0])
	}
	if !strings.Contains(lines[2], "另有 65 次") {
		t.Fatalf("window summary should carry the suppressed count: %q", lines[2])
	}
}

func TestNodeAgentAuthKeeps401ContractAndCountsReasons(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := newAgentAuthTestServer(true)
	var lines []string
	s.agentAuthLog.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	r := gin.New()
	g := r.Group("/api")
	g.Use(s.authNodeAgent())
	g.GET("/registry/nodes/:node_id/users.txt", func(c *gin.Context) {
		if !s.authorizeAgentNode(c, c.Param("node_id")) {
			return
		}
		c.String(http.StatusOK, "ok\n")
	})

	do := func(tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/registry/nodes/60001/users.txt", nil)
		if tok != "" {
			req.Header.Set("X-Agent-Token", tok)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	for _, tok := range []string{"", "nope", "node-60002-token"} {
		w := do(tok)
		if w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != `{"error":"unauthorized"}` {
			t.Fatalf("token %q: got %d %q, want 401 {\"error\":\"unauthorized\"}", tok, w.Code, w.Body.String())
		}
	}
	if w := do("node-60001-token"); w.Code != http.StatusOK {
		t.Fatalf("own node token: got %d", w.Code)
	}
	if got := s.metr.agentAuthMissingTokenTotal.Load(); got != 1 {
		t.Fatalf("missing_token count=%d, want 1", got)
	}
	if got := s.metr.agentAuthInvalidTokenTotal.Load(); got != 1 {
		t.Fatalf("invalid_token count=%d, want 1", got)
	}
	if got := s.metr.agentAuthNodeNotAuthorizedTotal.Load(); got != 1 {
		t.Fatalf("node_not_authorized count=%d, want 1", got)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"reason=missing_token", "reason=invalid_token", "token_sha8=", "reason=node_not_authorized", "token_owner=node:60002"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("logs lack %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "node-60002-token") || strings.Contains(joined, "nope") {
		t.Fatalf("logs must not contain token values:\n%s", joined)
	}
	if !strings.Contains(s.metr.render(), "gpuops_controller_agent_auth_node_not_authorized_total 1") {
		t.Fatal("metrics endpoint lacks the auth failure counters")
	}
}
