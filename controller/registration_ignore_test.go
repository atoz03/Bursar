package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRouterWebRegistersRegistrationIgnoreRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewServer(Config{AdminToken: "admin-token"}, nil).RouterWeb()
	registered := false
	for _, route := range r.Routes() {
		if route.Method == http.MethodPost && route.Path == "/api/admin/registration-requests/:id/ignore" {
			registered = true
		}
	}
	if !registered {
		t.Fatal("POST /api/admin/registration-requests/:id/ignore is not registered")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/registration-requests/1/ignore", strings.NewReader("{}")))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("ignore without credentials: status %d, want 401 (%s)", w.Code, w.Body.String())
	}
}

const (
	registrationReviewAdminToken = "integration-admin-token"
	registrationReviewAuthSecret = "integration-auth-secret"
)

type registrationReviewEnv struct {
	t        *testing.T
	store    *Store
	server   *Server
	router   *gin.Engine
	suffix   string
	seq      int
	smtpHits *atomic.Int64
}

// newRegistrationReviewEnv 用真实路由（authAdmin + requireReviewPermission）和一个只计数连接的
// 假 SMTP 服务。退回会连它，忽略不应连它。
func newRegistrationReviewEnv(t *testing.T) *registrationReviewEnv {
	t.Helper()
	store := openIntegrationStore(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	hits := &atomic.Int64{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			_ = conn.Close()
		}
	}()
	gin.SetMode(gin.TestMode)
	s := NewServer(Config{
		DatabaseDSN:    "integration",
		AdminToken:     registrationReviewAdminToken,
		AuthSecret:     registrationReviewAuthSecret,
		SessionHours:   1,
		DefaultBalance: 100,
		SMTPHost:       "127.0.0.1",
		SMTPPort:       ln.Addr().(*net.TCPAddr).Port,
		FromEmail:      "noreply@example.com",
	}, store)
	return &registrationReviewEnv{
		t:        t,
		store:    store,
		server:   s,
		router:   s.RouterWeb(),
		suffix:   fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffffff),
		smtpHits: hits,
	}
}

func (e *registrationReviewEnv) createPending() RegistrationRequest {
	e.t.Helper()
	e.seq++
	tag := fmt.Sprintf("ri%d%s", e.seq, e.suffix)
	return e.createPendingAs(tag, tag+"@example.com", "SID"+tag)
}

func (e *registrationReviewEnv) createPendingAs(username, email, studentID string) RegistrationRequest {
	e.t.Helper()
	ctx := context.Background()
	var out RegistrationRequest
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = e.store.CreateRegistrationRequestTx(ctx, tx, UserAccount{
			Username:                username,
			Email:                   email,
			RealName:                "测试用户",
			StudentID:               studentID,
			Advisor:                 "测试导师",
			Phone:                   "13800000000",
			ExpectedGraduationYear:  2030,
			ExpectedGraduationMonth: 6,
		}, "Integ-Pass-1x")
		return err
	})
	if err != nil {
		e.t.Fatalf("create registration request %s: %v", username, err)
	}
	return out
}

type registrationReviewAuth struct {
	bearer  string
	session string
	csrf    string
}

func (e *registrationReviewEnv) adminAuth() registrationReviewAuth {
	return registrationReviewAuth{bearer: registrationReviewAdminToken}
}

// powerUserAuth 建一个高级用户并签发会话；csrf 为空时请求不带 X-CSRF-Token。
func (e *registrationReviewEnv) powerUserAuth(canReview bool, withCSRF bool) (string, registrationReviewAuth) {
	e.t.Helper()
	e.seq++
	username := fmt.Sprintf("rp%d%s", e.seq, e.suffix)
	if _, err := e.store.db.Exec(`INSERT INTO power_users(username, password_hash, can_review_requests) VALUES ($1, 'x', $2)`, username, canReview); err != nil {
		e.t.Fatalf("insert power user: %v", err)
	}
	nonce := "nonce-" + username
	token, err := signSession(registrationReviewAuthSecret, sessionPayload{
		Username: username,
		Role:     "power_user",
		ExpUnix:  time.Now().Add(time.Hour).Unix(),
		Nonce:    nonce,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	auth := registrationReviewAuth{session: token}
	if withCSRF {
		auth.csrf = nonce
	}
	return username, auth
}

func (e *registrationReviewEnv) do(method, path string, auth registrationReviewAuth, body string) (int, map[string]any) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+auth.bearer)
	}
	if auth.session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: auth.session})
	}
	if auth.csrf != "" {
		req.Header.Set("X-CSRF-Token", auth.csrf)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	out := map[string]any{}
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			e.t.Fatalf("%s %s: response is not JSON: %s", method, path, w.Body.String())
		}
	}
	return w.Code, out
}

func (e *registrationReviewEnv) ignore(id int, auth registrationReviewAuth, reason string) (int, map[string]any) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"reason": reason})
	return e.do(http.MethodPost, fmt.Sprintf("/api/admin/registration-requests/%d/ignore", id), auth, string(body))
}

type registrationRow struct {
	status      string
	reviewedBy  sql.NullString
	reviewedAt  sql.NullTime
	reason      string
	mailChecked bool
	mailSent    bool
	mailError   string
}

func (e *registrationReviewEnv) row(id int) registrationRow {
	e.t.Helper()
	var r registrationRow
	err := e.store.db.QueryRow(`
SELECT status, reviewed_by, reviewed_at, reject_reason,
       reject_notify_mail_checked, reject_notify_mail_sent, reject_notify_mail_error
FROM registration_requests WHERE request_id=$1`, id).Scan(
		&r.status, &r.reviewedBy, &r.reviewedAt, &r.reason, &r.mailChecked, &r.mailSent, &r.mailError)
	if err != nil {
		e.t.Fatalf("read registration request %d: %v", id, err)
	}
	return r
}

func (e *registrationReviewEnv) pendingCount() int {
	e.t.Helper()
	code, out := e.do(http.MethodGet, "/api/admin/navigation-summary", e.adminAuth(), "")
	if code != http.StatusOK {
		e.t.Fatalf("navigation-summary: status %d %v", code, out)
	}
	return int(out["registration_pending"].(float64))
}

// overviewStatus 返回申请在审核总览里所在的列表（pending/conflicts/rejected）和该行的 status。
func (e *registrationReviewEnv) overviewStatus(id int) (list string, status string) {
	e.t.Helper()
	code, out := e.do(http.MethodGet, "/api/admin/registration-requests/overview?limit=5000", e.adminAuth(), "")
	if code != http.StatusOK {
		e.t.Fatalf("overview: status %d %v", code, out)
	}
	for _, key := range []string{"pending", "conflicts", "rejected"} {
		rows, _ := out[key].([]any)
		for _, raw := range rows {
			row := raw.(map[string]any)
			if int(row["request_id"].(float64)) == id {
				if list != "" {
					e.t.Fatalf("request %d is listed in both %s and %s", id, list, key)
				}
				list, status = key, row["status"].(string)
			}
		}
	}
	return list, status
}

func TestRegistrationIgnoreIntegrationIgnoresPendingWithoutMail(t *testing.T) {
	e := newRegistrationReviewEnv(t)
	ctx := context.Background()
	spam := e.createPending()
	if list, _ := e.overviewStatus(spam.RequestID); list != "pending" {
		t.Fatalf("new request is in %q, want pending", list)
	}
	before := e.pendingCount()

	hits := e.smtpHits.Load()
	code, out := e.ignore(spam.RequestID, e.adminAuth(), "  垃圾注册  ")
	if code != http.StatusOK {
		t.Fatalf("ignore: status %d %v", code, out)
	}
	if got := e.smtpHits.Load() - hits; got != 0 {
		t.Fatalf("ignore opened %d SMTP connections, want 0", got)
	}
	if out["mail_sent"] != false {
		t.Fatalf("ignore response mail_sent = %v, want false", out["mail_sent"])
	}
	if req, _ := out["request"].(map[string]any); req["status"] != "ignored" || req["reviewed_by"] != "admin" {
		t.Fatalf("ignore response request = %v", req)
	}
	r := e.row(spam.RequestID)
	if r.status != "ignored" || r.reviewedBy.String != "admin" || !r.reviewedAt.Valid || r.reason != "垃圾注册" {
		t.Fatalf("row after ignore = %+v", r)
	}
	if r.mailChecked || r.mailSent || r.mailError != "" {
		t.Fatalf("ignored row has mail state %+v, want unchecked/unsent/empty", r)
	}
	var accounts int
	if err := e.store.db.QueryRow(`SELECT COUNT(1) FROM user_accounts WHERE username=$1`, spam.Username).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 0 {
		t.Fatalf("ignore created %d user accounts", accounts)
	}

	// 移出待审核队列和导航待办数，进入“已作废申请”并带 status。
	if got := e.pendingCount(); got != before-1 {
		t.Fatalf("registration_pending = %d after ignore, want %d", got, before-1)
	}
	if list, status := e.overviewStatus(spam.RequestID); list != "rejected" || status != "ignored" {
		t.Fatalf("ignored request is in %q with status %q, want rejected/ignored", list, status)
	}

	// 不再占用用户名、邮箱和学号：同样的信息可以重新提交。
	busy, err := e.store.RegistrationAvailability(ctx, spam.Username, spam.Email, spam.StudentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 0 {
		t.Fatalf("ignored request still blocks %v", busy)
	}
	again := e.createPendingAs(spam.Username, spam.Email, spam.StudentID)
	if list, _ := e.overviewStatus(again.RequestID); list != "pending" {
		t.Fatalf("resubmitted request is in %q, want pending", list)
	}

	// 对照：退回会连 SMTP，说明上面的 0 次不是因为假服务没生效。
	rejected := e.createPending()
	hits = e.smtpHits.Load()
	code, out = e.do(http.MethodPost, fmt.Sprintf("/api/admin/registration-requests/%d/reject", rejected.RequestID), e.adminAuth(), `{"reason":"资料不全"}`)
	if code != http.StatusOK {
		t.Fatalf("reject: status %d %v", code, out)
	}
	if e.smtpHits.Load() == hits {
		t.Fatal("reject opened no SMTP connection; the fake SMTP server is not in use")
	}
	if list, status := e.overviewStatus(rejected.RequestID); list != "rejected" || status != "rejected" {
		t.Fatalf("rejected request is in %q with status %q, want rejected/rejected", list, status)
	}
}

func TestRegistrationIgnoreIntegrationIsIdempotentAndKeepsReviewedRequests(t *testing.T) {
	e := newRegistrationReviewEnv(t)

	first := e.createPending()
	if code, out := e.ignore(first.RequestID, e.adminAuth(), "第一次"); code != http.StatusOK {
		t.Fatalf("first ignore: status %d %v", code, out)
	}
	was := e.row(first.RequestID)
	reviewer, reviewerAuth := e.powerUserAuth(true, true)
	code, out := e.ignore(first.RequestID, reviewerAuth, "第二次")
	if code != http.StatusOK {
		t.Fatalf("repeated ignore: status %d %v", code, out)
	}
	if req, _ := out["request"].(map[string]any); req["status"] != "ignored" || req["reviewed_by"] != "admin" {
		t.Fatalf("repeated ignore response request = %v", req)
	}
	if now := e.row(first.RequestID); now.reason != "第一次" || now.reviewedBy.String != "admin" || !now.reviewedAt.Time.Equal(was.reviewedAt.Time) {
		t.Fatalf("repeated ignore by %s changed the row: was %+v, now %+v", reviewer, was, now)
	}

	approved := e.createPending()
	if code, out := e.do(http.MethodPost, fmt.Sprintf("/api/admin/registration-requests/%d/approve", approved.RequestID), e.adminAuth(), "{}"); code != http.StatusOK {
		t.Fatalf("approve: status %d %v", code, out)
	}
	hits := e.smtpHits.Load()
	if code, out := e.ignore(approved.RequestID, e.adminAuth(), ""); code != http.StatusConflict {
		t.Fatalf("ignore approved request: status %d %v, want 409", code, out)
	}
	if r := e.row(approved.RequestID); r.status != "approved" {
		t.Fatalf("approved request became %q", r.status)
	}
	if got := e.smtpHits.Load() - hits; got != 0 {
		t.Fatalf("refused ignore of an approved request opened %d SMTP connections", got)
	}

	rejected := e.createPending()
	if code, out := e.do(http.MethodPost, fmt.Sprintf("/api/admin/registration-requests/%d/reject", rejected.RequestID), e.adminAuth(), `{"reason":"资料不全"}`); code != http.StatusOK {
		t.Fatalf("reject: status %d %v", code, out)
	}
	hits = e.smtpHits.Load()
	if code, out := e.ignore(rejected.RequestID, e.adminAuth(), ""); code != http.StatusConflict {
		t.Fatalf("ignore rejected request: status %d %v, want 409", code, out)
	}
	if r := e.row(rejected.RequestID); r.status != "rejected" || r.reason != "资料不全" || !r.mailChecked {
		t.Fatalf("rejected request changed: %+v", r)
	}
	if got := e.smtpHits.Load() - hits; got != 0 {
		t.Fatalf("refused ignore opened %d SMTP connections", got)
	}

	var maxID int
	if err := e.store.db.QueryRow(`SELECT COALESCE(MAX(request_id), 0) FROM registration_requests`).Scan(&maxID); err != nil {
		t.Fatal(err)
	}
	if code, out := e.ignore(maxID+1000000, e.adminAuth(), ""); code != http.StatusNotFound {
		t.Fatalf("ignore missing request: status %d %v, want 404", code, out)
	}
	if code, out := e.do(http.MethodPost, "/api/admin/registration-requests/abc/ignore", e.adminAuth(), "{}"); code != http.StatusBadRequest {
		t.Fatalf("ignore bad id: status %d %v, want 400", code, out)
	}
}

func TestRegistrationIgnoreIntegrationRequiresReviewPermission(t *testing.T) {
	e := newRegistrationReviewEnv(t)
	req := e.createPending()

	if code, out := e.ignore(req.RequestID, registrationReviewAuth{}, ""); code != http.StatusUnauthorized {
		t.Fatalf("no credentials: status %d %v, want 401", code, out)
	}
	_, noReview := e.powerUserAuth(false, true)
	if code, out := e.ignore(req.RequestID, noReview, ""); code != http.StatusForbidden || out["error"] != "forbidden" {
		t.Fatalf("power user without review permission: status %d %v, want 403 forbidden", code, out)
	}
	_, noCSRF := e.powerUserAuth(true, false)
	if code, out := e.ignore(req.RequestID, noCSRF, ""); code != http.StatusForbidden || out["error"] != "csrf_required" {
		t.Fatalf("session without CSRF header: status %d %v, want 403 csrf_required", code, out)
	}
	if r := e.row(req.RequestID); r.status != "pending" {
		t.Fatalf("refused requests changed status to %q", r.status)
	}

	reviewer, reviewerAuth := e.powerUserAuth(true, true)
	if code, out := e.ignore(req.RequestID, reviewerAuth, ""); code != http.StatusOK {
		t.Fatalf("power user with review permission: status %d %v", code, out)
	}
	if r := e.row(req.RequestID); r.status != "ignored" || r.reviewedBy.String != reviewer || r.reason != "" {
		t.Fatalf("row after power-user ignore = %+v, want ignored by %s", r, reviewer)
	}
}
