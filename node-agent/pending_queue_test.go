package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// fakeController 记录收到的上报，并按 report_id 决定返回的状态码。
type fakeController struct {
	mu       sync.Mutex
	received []MetricsData
	status   func(m MetricsData) int
}

func newFakeController(t *testing.T, status func(m MetricsData) int) (*fakeController, *httptest.Server) {
	t.Helper()
	fc := &fakeController{status: status}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m MetricsData
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fc.mu.Lock()
		fc.received = append(fc.received, m)
		fc.mu.Unlock()
		code := fc.status(m)
		if code != http.StatusOK {
			http.Error(w, fmt.Sprintf(`{"error":"status %d"}`, code), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"actions":[]}`))
	}))
	t.Cleanup(srv.Close)
	return fc, srv
}

func (fc *fakeController) requests() []MetricsData {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]MetricsData(nil), fc.received...)
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newQueueTestAgent(t *testing.T, srv *httptest.Server) (*NodeAgent, *logBuffer) {
	t.Helper()
	agent := newReportTestAgent(t, srv.URL, srv.Client())
	agent.nodeID = "node-01"
	logs := &logBuffer{}
	agent.logger = log.New(logs, "", 0)
	return agent, logs
}

func queueReport(id string) *MetricsData {
	return &MetricsData{
		NodeID:    "node-01",
		ReportID:  id,
		Timestamp: "2026-11-30T03:00:00Z",
		Users:     []UserProcess{{Username: "alice", PID: 1001, CPUPercent: 120, Command: "python train.py"}},
	}
}

func readDeadLettersForTest(t *testing.T, agent *NodeAgent) []deadLetterEntry {
	t.Helper()
	path := agent.deadLetterPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	var out []deadLetterEntry
	for _, line := range readPendingLinesForTest(t, path) {
		var e deadLetterEntry
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatalf("decode dead letter: %v", err)
		}
		out = append(out, e)
	}
	return out
}

func pendingForTest(t *testing.T, agent *NodeAgent) []MetricsData {
	t.Helper()
	if _, err := os.Stat(agent.pendingPath()); os.IsNotExist(err) {
		return nil
	}
	var out []MetricsData
	for _, line := range readPendingLinesForTest(t, agent.pendingPath()) {
		out = append(out, decodeMetricsForTest(t, line))
	}
	return out
}

func TestSanitizeReportedCommandSurvivesJSONRoundTrip(t *testing.T) {
	t.Parallel()
	for prefix := 250; prefix <= 258; prefix++ {
		raw := strings.Repeat("a", prefix) + strings.Repeat("中", 10)
		got := sanitizeReportedCommand(raw)
		if !utf8.ValidString(got) || len(got) > maxReportedCommandBytes {
			t.Fatalf("prefix %d: %d bytes, valid=%v", prefix, len(got), utf8.ValidString(got))
		}
		body, _ := json.Marshal(UserProcess{Command: got})
		var decoded UserProcess
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Command != got {
			t.Fatalf("prefix %d: JSON round trip changed the command (%d -> %d bytes)", prefix, len(got), len(decoded.Command))
		}
	}
	if got := sanitizeReportedCommand(" python\x00a.py \xff "); got != "python a.py �" {
		t.Fatalf("unexpected sanitized command %q", got)
	}
}

func TestReportToControllerQueuesTransientFailureWithoutReplaying(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusServiceUnavailable })
	agent, _ := newQueueTestAgent(t, srv)
	if err := agent.appendPending(queueReport("old-1")); err != nil {
		t.Fatal(err)
	}

	if _, err := agent.ReportToController(context.Background(), queueReport("live-1")); err == nil {
		t.Fatal("expected the live report to fail")
	}
	reqs := fc.requests()
	if len(reqs) != 1 || reqs[0].ReportID != "live-1" || reqs[0].Replay {
		t.Fatalf("ReportToController must only send the live report, got %+v", reqs)
	}
	pending := pendingForTest(t, agent)
	if len(pending) != 2 || pending[1].ReportID != "live-1" {
		t.Fatalf("pending = %+v, want old-1 and live-1", pending)
	}
	if dl := readDeadLettersForTest(t, agent); len(dl) != 0 {
		t.Fatalf("transient failures must not dead-letter: %+v", dl)
	}
}

func TestReportToControllerDeadLettersRejectedLiveReport(t *testing.T) {
	t.Parallel()
	_, srv := newFakeController(t, func(MetricsData) int { return http.StatusUnprocessableEntity })
	agent, logs := newQueueTestAgent(t, srv)

	if _, err := agent.ReportToController(context.Background(), queueReport("live-bad")); err == nil {
		t.Fatal("expected the live report to fail")
	}
	if pending := pendingForTest(t, agent); len(pending) != 0 {
		t.Fatalf("a rejected report must not be queued for replay: %+v", pending)
	}
	dl := readDeadLettersForTest(t, agent)
	if len(dl) != 1 || dl[0].ReportID != "live-bad" || dl[0].Reason != "http_422" || dl[0].Attempts != 1 {
		t.Fatalf("dead letters = %+v", dl)
	}
	if n := strings.Count(logs.String(), "移入死信"); n != 1 {
		t.Fatalf("want exactly one dead-letter log line, got %d:\n%s", n, logs.String())
	}
}

func TestFlushPendingReplaysWithFlagAndDropsDelivered(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusOK })
	agent, _ := newQueueTestAgent(t, srv)
	// 旧版 agent 写的行没有 replay 字段，必须照常补报。
	legacy := `{"node_id":"node-01","timestamp":"2026-11-29T06:46:00Z","report_id":"legacy-1","users":[{"username":"alice","pid":7,"cpu_percent":150,"memory_mb":1,"gpu_usage":null}]}`
	if err := os.WriteFile(agent.pendingPath(), []byte(legacy+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := agent.appendPending(queueReport("new-1")); err != nil {
		t.Fatal(err)
	}

	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fc.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	for _, r := range reqs {
		if !r.Replay || r.ReplayAttempts != 1 {
			t.Fatalf("replay flags missing: %+v", r)
		}
	}
	if _, err := os.Stat(agent.pendingPath()); !os.IsNotExist(err) {
		t.Fatalf("pending.jsonl should be removed once drained (err=%v)", err)
	}
}

func TestFlushPendingDeadLettersRejectedRecordImmediately(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(m MetricsData) int {
		if m.ReportID == "poison" {
			return http.StatusUnprocessableEntity
		}
		return http.StatusOK
	})
	agent, logs := newQueueTestAgent(t, srv)
	for _, id := range []string{"ok-1", "poison", "ok-2"} {
		if err := agent.appendPending(queueReport(id)); err != nil {
			t.Fatal(err)
		}
	}

	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != 3 {
		t.Fatalf("requests = %d, want 3", n)
	}
	if pending := pendingForTest(t, agent); len(pending) != 0 {
		t.Fatalf("pending = %+v, want empty", pending)
	}
	dl := readDeadLettersForTest(t, agent)
	if len(dl) != 1 || dl[0].ReportID != "poison" || dl[0].Reason != "http_422" || dl[0].Attempts != 1 {
		t.Fatalf("dead letters = %+v", dl)
	}
	var report MetricsData
	if err := json.Unmarshal(dl[0].Report, &report); err != nil || report.ReportID != "poison" {
		t.Fatalf("dead letter must keep the full report: %v %+v", err, report)
	}
	if n := strings.Count(logs.String(), "移入死信"); n != 1 {
		t.Fatalf("want one dead-letter log line, got %d", n)
	}

	// 死信不会再被补报。
	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != 3 {
		t.Fatalf("dead-lettered record was replayed again: requests = %d", n)
	}
}

// 旧版本里一条坏记录每分钟重放一次、永不停止；现在它最多发送 maxReplayAttempts 次。
func TestFlushPendingBoundsRetriesOfPersistentServerError(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusInternalServerError })
	agent, logs := newQueueTestAgent(t, srv)
	if err := agent.appendPending(queueReport("stuck")); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= maxReplayAttempts+5; i++ {
		if err := agent.flushPending(context.Background()); err != nil {
			t.Fatal(err)
		}
		pending := pendingForTest(t, agent)
		if i < maxReplayAttempts {
			if len(pending) != 1 || pending[0].ReplayAttempts != i {
				t.Fatalf("after flush %d: pending = %+v", i, pending)
			}
		} else if len(pending) != 0 {
			t.Fatalf("after flush %d: record should be dead-lettered, pending = %+v", i, pending)
		}
	}
	if n := len(fc.requests()); n != maxReplayAttempts {
		t.Fatalf("requests = %d, want exactly %d", n, maxReplayAttempts)
	}
	dl := readDeadLettersForTest(t, agent)
	if len(dl) != 1 || dl[0].Reason != "max_attempts_http_500" || dl[0].Attempts != maxReplayAttempts {
		t.Fatalf("dead letters = %+v", dl)
	}
	if !strings.Contains(dl[0].Error, "code=500") {
		t.Fatalf("dead letter should keep the controller response: %q", dl[0].Error)
	}
	if n := strings.Count(logs.String(), "移入死信"); n != 1 {
		t.Fatalf("want one dead-letter log line, got %d", n)
	}
}

func TestFlushPendingDefersAuthFailureWithoutCountingAttempts(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusUnauthorized })
	agent, _ := newQueueTestAgent(t, srv)
	for _, id := range []string{"a", "b", "c"} {
		if err := agent.appendPending(queueReport(id)); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(agent.pendingPath())

	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != 1 {
		t.Fatalf("a 401 should stop this flush: requests = %d", n)
	}
	after, _ := os.ReadFile(agent.pendingPath())
	if !bytes.Equal(before, after) {
		t.Fatalf("a 401 must leave the queue untouched:\nbefore=%s\nafter=%s", before, after)
	}
	if dl := readDeadLettersForTest(t, agent); len(dl) != 0 {
		t.Fatalf("auth failures must not dead-letter: %+v", dl)
	}
}

func TestFlushPendingStopsAfterConsecutiveRetryableFailures(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusBadGateway })
	agent, _ := newQueueTestAgent(t, srv)
	for i := 0; i < 10; i++ {
		if err := agent.appendPending(queueReport(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != maxConsecutiveReplayFailures {
		t.Fatalf("requests = %d, want %d", n, maxConsecutiveReplayFailures)
	}
	pending := pendingForTest(t, agent)
	if len(pending) != 10 {
		t.Fatalf("pending = %d, want 10", len(pending))
	}
	for i, m := range pending {
		want := 0
		if i < maxConsecutiveReplayFailures {
			want = 1
		}
		if m.ReportID != fmt.Sprintf("r-%d", i) || m.ReplayAttempts != want {
			t.Fatalf("pending[%d] = %s attempts=%d, want r-%d attempts=%d", i, m.ReportID, m.ReplayAttempts, i, want)
		}
	}
}

func TestFlushPendingCapsReplaysPerFlush(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusOK })
	agent, _ := newQueueTestAgent(t, srv)
	total := maxReplaysPerFlush + 15
	for i := 0; i < total; i++ {
		if err := agent.appendPending(queueReport(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != maxReplaysPerFlush {
		t.Fatalf("requests = %d, want %d", n, maxReplaysPerFlush)
	}
	pending := pendingForTest(t, agent)
	if len(pending) != 15 || pending[0].ReportID != fmt.Sprintf("r-%d", maxReplaysPerFlush) {
		t.Fatalf("pending = %d records starting at %q", len(pending), pending[0].ReportID)
	}
}

func TestAppendPendingOverflowMovesOldestToDeadLetter(t *testing.T) {
	t.Parallel()
	_, srv := newFakeController(t, func(MetricsData) int { return http.StatusOK })
	agent, logs := newQueueTestAgent(t, srv)
	for i := 0; i < maxPendingMetricsRetained+3; i++ {
		if err := agent.appendPending(queueReport(fmt.Sprintf("r-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	pending := pendingForTest(t, agent)
	if len(pending) != maxPendingMetricsRetained || pending[0].ReportID != "r-3" {
		t.Fatalf("pending = %d records starting at %q", len(pending), pending[0].ReportID)
	}
	dl := readDeadLettersForTest(t, agent)
	if len(dl) != 3 {
		t.Fatalf("dead letters = %d, want 3", len(dl))
	}
	for i, e := range dl {
		if e.Reason != "queue_overflow" || e.ReportID != fmt.Sprintf("r-%d", i) {
			t.Fatalf("dead letter %d = %+v", i, e)
		}
	}
	if n := strings.Count(logs.String(), "移入死信"); n != 3 {
		t.Fatalf("want one log line per overflowed record, got %d", n)
	}
}

func TestFlushPendingDeadLettersUndecodableLine(t *testing.T) {
	t.Parallel()
	fc, srv := newFakeController(t, func(MetricsData) int { return http.StatusOK })
	agent, _ := newQueueTestAgent(t, srv)
	good, _ := json.Marshal(queueReport("good"))
	content := "{not json\n" + string(good) + "\n"
	if err := os.WriteFile(agent.pendingPath(), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if err := agent.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(fc.requests()); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
	dl := readDeadLettersForTest(t, agent)
	if len(dl) != 1 || dl[0].Reason != "decode_error" || dl[0].RawLine != "{not json" {
		t.Fatalf("dead letters = %+v", dl)
	}
}

func TestDeadLetterFileRotates(t *testing.T) {
	t.Parallel()
	_, srv := newFakeController(t, func(MetricsData) int { return http.StatusUnprocessableEntity })
	agent, _ := newQueueTestAgent(t, srv)
	agent.deadLetterMaxBytes = 2048
	for i := 0; i < 12; i++ {
		_, _ = agent.ReportToController(context.Background(), queueReport(fmt.Sprintf("bad-%02d", i)))
	}
	cur, err := os.Stat(agent.deadLetterPath())
	if err != nil {
		t.Fatal(err)
	}
	if cur.Size() > agent.deadLetterMaxBytes {
		t.Fatalf("dead-letter file has %d bytes, cap %d", cur.Size(), agent.deadLetterMaxBytes)
	}
	if _, err := os.Stat(agent.deadLetterPath() + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
	if fi, err := os.Stat(agent.deadLetterPath()); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("dead-letter file mode = %v (err=%v), want 0600", fi.Mode().Perm(), err)
	}
	if got := filepath.Base(agent.deadLetterPath()); got != "pending.dead.jsonl" {
		t.Fatalf("dead-letter file name = %q", got)
	}
}
