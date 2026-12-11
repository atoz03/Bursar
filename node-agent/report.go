package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 待补报队列与死信。
//
// 每轮先发送实时上报；失败时写入 pending.jsonl。实时上报成功（控制器可用）后，再按上限补报积压记录，
// 并带上 replay=true，控制器据此只入账。控制器明确拒收的记录（400/413/415/422）、
// 重试 maxReplayAttempts 次仍失败的记录、以及队列溢出时最旧的记录移入 pending.dead.jsonl，
// 每条只记一行日志，坏记录不会无限重放。
const (
	maxPendingMetricsRetained = 500
	// 每轮最多补报的条数。
	maxReplaysPerFlush = 30
	// 单条补报最多发送次数（只在实时上报成功的轮次里计数）。
	maxReplayAttempts = 10
	// 本轮补报连续遇到这么多次可重试失败就停下，剩余记录留到下一轮。
	maxConsecutiveReplayFailures = 2
	// 每轮补报的总时长上限。
	pendingFlushTimeout = 15 * time.Second

	pendingFileName    = "pending.jsonl"
	deadLetterFileName = "pending.dead.jsonl"
	// 死信文件超过该大小时轮转为 pending.dead.jsonl.1（只保留一份旧文件）。
	maxDeadLetterBytes = 16 << 20
)

// controllerStatusError 表示控制器返回了非 2xx。
type controllerStatusError struct {
	StatusCode int
	Body       string
}

func (e *controllerStatusError) Error() string {
	return fmt.Sprintf("控制器返回非 2xx：code=%d body=%s", e.StatusCode, e.Body)
}

type reportOutcome int

const (
	reportDelivered reportOutcome = iota
	// 控制器认定记录本身有问题，原样重发必然再次失败：移入死信。
	reportRejected
	// 5xx 或网络错误：计入重试次数，留在队列。
	reportRetryable
	// 鉴权/限流/超出本轮时长等与记录无关的失败：不计次数，留在队列，本轮停止补报。
	reportDeferred
)

func classifyReportError(ctx context.Context, err error) (reportOutcome, string) {
	if err == nil {
		return reportDelivered, ""
	}
	var se *controllerStatusError
	if errors.As(err, &se) {
		reason := fmt.Sprintf("http_%d", se.StatusCode)
		switch {
		case se.StatusCode == http.StatusBadRequest,
			se.StatusCode == http.StatusRequestEntityTooLarge,
			se.StatusCode == http.StatusUnsupportedMediaType,
			se.StatusCode == http.StatusUnprocessableEntity:
			return reportRejected, reason
		case se.StatusCode >= 500:
			return reportRetryable, reason
		default:
			return reportDeferred, reason
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return reportDeferred, "flush_budget"
	}
	return reportRetryable, "network"
}

// ReportToController 发送本轮实时上报。失败时把本轮写入待补报队列；控制器明确拒收的直接移入死信。
// 积压记录的补报见 flushPending，由 tick 在实时上报成功、动作执行完之后调用。
func (a *NodeAgent) ReportToController(ctx context.Context, metrics *MetricsData) (*ControllerResponse, error) {
	resp, err := a.postMetrics(ctx, metrics)
	if err == nil {
		return resp, nil
	}
	if outcome, reason := classifyReportError(ctx, err); outcome == reportRejected {
		a.pendingMu.Lock()
		line, merr := json.Marshal(metrics)
		if merr == nil {
			merr = a.moveToDeadLetter(line, metrics, reason, 1, err)
		}
		a.pendingMu.Unlock()
		if merr == nil {
			return nil, err
		}
		a.logger.Printf("写入死信失败，改为写入待补报队列：report_id=%s err=%v", metrics.ReportID, merr)
	}
	if perr := a.appendPending(metrics); perr != nil {
		a.logger.Printf("写入待补报队列失败：report_id=%s err=%v", metrics.ReportID, perr)
	}
	return nil, err
}

func (a *NodeAgent) postMetrics(ctx context.Context, metrics *MetricsData) (*ControllerResponse, error) {
	res, err := a.sendMetrics(ctx, metrics)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	var cr ControllerResponse
	if err := json.NewDecoder(res.Body).Decode(&cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

// postReplay 发送一条补报；补报的响应不含需要执行的动作，2xx 即视为送达。
func (a *NodeAgent) postReplay(ctx context.Context, metrics *MetricsData) error {
	res, err := a.sendMetrics(ctx, metrics)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64*1024))
	return res.Body.Close()
}

// sendMetrics 发送上报；返回的响应一定是 2xx，调用方负责关闭 Body。
func (a *NodeAgent) sendMetrics(ctx context.Context, metrics *MetricsData) (*http.Response, error) {
	body, err := json.Marshal(metrics)
	if err != nil {
		return nil, err
	}

	url := strings.TrimRight(a.controllerURL, "/") + "/api/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Token", a.agentToken)

	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 16*1024))
		_ = res.Body.Close()
		return nil, &controllerStatusError{StatusCode: res.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return res, nil
}

func (a *NodeAgent) FetchActions(ctx context.Context) (*ControllerResponse, error) {
	q := url.Values{}
	q.Set("node_id", a.nodeID)
	u := strings.TrimRight(a.controllerURL, "/") + "/api/node/actions?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Agent-Token", a.agentToken)

	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 16*1024))
		return nil, fmt.Errorf("动作轮询返回非 2xx：code=%d body=%s", res.StatusCode, strings.TrimSpace(string(b)))
	}

	var cr ControllerResponse
	if err := json.NewDecoder(res.Body).Decode(&cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

func (a *NodeAgent) ReportActionResult(ctx context.Context, action Action, actionErr error) error {
	if action.ActionID <= 0 {
		return nil
	}
	payload := struct {
		NodeID      string `json:"node_id"`
		ActionToken string `json:"action_token"`
		Success     bool   `json:"success"`
		Error       string `json:"error,omitempty"`
	}{
		NodeID:      a.nodeID,
		ActionToken: strings.TrimSpace(action.ActionToken),
		Success:     actionErr == nil,
	}
	if actionErr != nil {
		payload.Error = actionErr.Error()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	u := fmt.Sprintf(
		"%s/api/node/actions/%d/result",
		strings.TrimRight(a.controllerURL, "/"),
		action.ActionID,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Token", a.agentToken)
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 16*1024))
		return fmt.Errorf("动作回执返回非 2xx：code=%d body=%s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (a *NodeAgent) pendingPath() string {
	return filepath.Join(a.stateDir, pendingFileName)
}

func (a *NodeAgent) deadLetterPath() string {
	return filepath.Join(a.stateDir, deadLetterFileName)
}

// appendPending 把一次失败的实时上报追加到待补报队列；队列超过 maxPendingMetricsRetained 条时，
// 最旧的记录移入死信（而不是悄悄丢弃）。
func (a *NodeAgent) appendPending(metrics *MetricsData) error {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()

	if err := os.MkdirAll(a.stateDir, 0755); err != nil {
		return err
	}
	b, err := json.Marshal(metrics)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(a.pendingPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return a.trimPendingLocked()
}

func (a *NodeAgent) trimPendingLocked() error {
	path := a.pendingPath()
	lines, err := readPendingLines(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(lines) <= maxPendingMetricsRetained {
		return nil
	}
	drop := len(lines) - maxPendingMetricsRetained
	for _, line := range lines[:drop] {
		var m MetricsData
		_ = json.Unmarshal(line, &m)
		if err := a.moveToDeadLetter(line, &m, "queue_overflow", m.ReplayAttempts, nil); err != nil {
			a.logger.Printf("待补报队列已满，最旧的记录无法写入死信，已丢弃：report_id=%s err=%v", m.ReportID, err)
		}
	}
	return writePendingLines(path, lines[drop:])
}

// flushPending 补报积压的上报。调用方应确认控制器可用（本轮实时上报已成功）；
// 每轮最多发送 maxReplaysPerFlush 条，连续 maxConsecutiveReplayFailures 次可重试失败、
// 遇到与记录无关的失败（如 401/429）或 ctx 到期时提前停止，剩余记录原样保留。
func (a *NodeAgent) flushPending(ctx context.Context) error {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()

	path := a.pendingPath()
	lines, err := readPendingLines(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	kept := make([][]byte, 0, len(lines))
	sent, delivered, deadLettered, retryLater := 0, 0, 0, 0
	consecutiveFailures := 0
	stopped := false
	for _, line := range lines {
		if stopped || sent >= maxReplaysPerFlush || ctx.Err() != nil {
			kept = append(kept, line)
			continue
		}
		var m MetricsData
		if err := json.Unmarshal(line, &m); err != nil {
			if dlErr := a.moveToDeadLetter(line, nil, "decode_error", 0, err); dlErr != nil {
				kept = append(kept, line)
			} else {
				deadLettered++
			}
			continue
		}
		m.Replay = true
		m.ReplayAttempts++
		sent++
		postErr := a.postReplay(ctx, &m)
		outcome, reason := classifyReportError(ctx, postErr)
		switch outcome {
		case reportDelivered:
			delivered++
			consecutiveFailures = 0
			continue
		case reportDeferred:
			// 与记录无关：不计次数，原样保留，本轮不再补报。
			kept = append(kept, line)
			stopped = true
			continue
		}
		updated, merr := json.Marshal(&m)
		if merr != nil {
			updated = line
		}
		if outcome == reportRejected || m.ReplayAttempts >= maxReplayAttempts {
			if outcome == reportRetryable {
				reason = "max_attempts_" + reason
			}
			if dlErr := a.moveToDeadLetter(updated, &m, reason, m.ReplayAttempts, postErr); dlErr != nil {
				kept = append(kept, updated)
			} else {
				deadLettered++
			}
		} else {
			kept = append(kept, updated)
			retryLater++
		}
		if outcome == reportRetryable {
			consecutiveFailures++
			if consecutiveFailures >= maxConsecutiveReplayFailures {
				stopped = true
			}
		} else {
			consecutiveFailures = 0
		}
	}

	if sent > 0 || deadLettered > 0 {
		a.logger.Printf(
			"补报积压上报：sent=%d delivered=%d dead_lettered=%d retry_later=%d remaining=%d",
			sent, delivered, deadLettered, retryLater, len(kept),
		)
	}
	return writePendingLines(path, kept)
}

type deadLetterEntry struct {
	DeadLetteredAt string          `json:"dead_lettered_at"`
	Reason         string          `json:"reason"`
	Attempts       int             `json:"attempts"`
	Error          string          `json:"error,omitempty"`
	ReportID       string          `json:"report_id,omitempty"`
	ReportTS       string          `json:"report_ts,omitempty"`
	Report         json.RawMessage `json:"report,omitempty"`
	RawLine        string          `json:"raw_line,omitempty"`
}

// moveToDeadLetter 把一条记录写入死信文件，并记一行日志；调用方持有 pendingMu。
// 恢复方法：jq -c .report pending.dead.jsonl >> pending.jsonl（控制器按 report_id 去重，不会重复入账）。
func (a *NodeAgent) moveToDeadLetter(line []byte, m *MetricsData, reason string, attempts int, cause error) error {
	entry := deadLetterEntry{
		DeadLetteredAt: time.Now().Format(time.RFC3339),
		Reason:         reason,
		Attempts:       attempts,
	}
	if cause != nil {
		entry.Error = truncateUTF8(cause.Error(), 1024)
	}
	if m != nil {
		entry.ReportID = m.ReportID
		entry.ReportTS = m.Timestamp
	}
	if json.Valid(line) {
		entry.Report = json.RawMessage(line)
	} else {
		entry.RawLine = strings.ToValidUTF8(string(line), "\uFFFD")
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := a.appendDeadLetter(b); err != nil {
		return err
	}
	a.logger.Printf(
		"上报记录已移入死信，不再自动重试：report_id=%s report_ts=%s attempts=%d reason=%s file=%s err=%s",
		valueOrDash(entry.ReportID), valueOrDash(entry.ReportTS), attempts, reason, a.deadLetterPath(), valueOrDash(entry.Error),
	)
	return nil
}

func (a *NodeAgent) appendDeadLetter(entry []byte) error {
	if err := os.MkdirAll(a.stateDir, 0755); err != nil {
		return err
	}
	path := a.deadLetterPath()
	limit := a.deadLetterMaxBytes
	if limit <= 0 {
		limit = maxDeadLetterBytes
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 && fi.Size()+int64(len(entry))+1 > limit {
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(entry, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func valueOrDash(v string) string {
	if strings.TrimSpace(v) == "" {
		return "-"
	}
	return v
}

// readPendingLines 读取 pending.jsonl 的非空行（单行不限长度）。
func readPendingLines(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	lines := make([][]byte, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, readErr
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			lines = append(lines, line)
		}
		if readErr == io.EOF {
			break
		}
	}
	return lines, nil
}

// writePendingLines 用 tmp+rename 原子地重写待补报队列；没有剩余记录时删除文件。
func writePendingLines(path string, lines [][]byte) error {
	if len(lines) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var buf bytes.Buffer
	for _, line := range lines {
		buf.Write(line)
		buf.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *NodeAgent) defaultClient() *http.Client {
	return &http.Client{Timeout: 8 * time.Second}
}
