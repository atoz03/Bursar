package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lib/pq"
)

func TestTruncateUTF8KeepsWholeCharacters(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "short ascii", in: "python train.py", max: 256, want: "python train.py"},
		{name: "ascii cut", in: "abcdef", max: 4, want: "abcd"},
		{name: "cjk boundary", in: "ab中文", max: 5, want: "ab中"},
		{name: "cjk cut after one byte", in: "ab中文", max: 6, want: "ab中"},
		{name: "cjk cut after two bytes", in: "ab中文", max: 7, want: "ab中"},
		{name: "cjk exact", in: "ab中文", max: 8, want: "ab中文"},
		{name: "four byte rune", in: "x😀y", max: 3, want: "x"},
		{name: "four byte rune whole", in: "x😀y", max: 5, want: "x😀"},
		{name: "zero", in: "abc", max: 0, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateUTF8(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("truncateUTF8(%q, %d)=%q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncateUTF8(%q, %d)=%q is not valid UTF-8", tc.in, tc.max, got)
			}
		})
	}
}

// 复现 /api/metrics 的 500：agent 按字节截断 256 时切开中文，JSON 编码把残缺字节换成 U+FFFD
// （每个 3 字节），长度超过 256；控制器再按字节截断时切开 U+FFFD，PostgreSQL 拒绝写入（SQLSTATE 22021）。
func TestSanitizeProcessCommandFixesAgentTruncationRoundTrip(t *testing.T) {
	for prefix := 250; prefix <= 256; prefix++ {
		t.Run(fmt.Sprintf("prefix_%d", prefix), func(t *testing.T) {
			full := strings.Repeat("a", prefix) + strings.Repeat("中", 10)
			agentCut := full[:256] // 旧版 agent 的截断方式
			body, err := json.Marshal(UserProcess{Username: "u", PID: 1, Command: agentCut})
			if err != nil {
				t.Fatal(err)
			}
			var decoded UserProcess
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatal(err)
			}
			got := sanitizeProcessCommand(decoded.Command)
			if !utf8.ValidString(got) {
				t.Fatalf("sanitized command is not valid UTF-8: %q", got)
			}
			if len(got) > maxStoredProcessCommandBytes {
				t.Fatalf("sanitized command has %d bytes, want <= %d", len(got), maxStoredProcessCommandBytes)
			}
			if !strings.HasPrefix(got, strings.Repeat("a", prefix)) {
				t.Fatalf("sanitized command lost its ASCII prefix: %q", got)
			}
		})
	}
}

// 确认上面的用例确实覆盖了故障形态：旧的控制器截断方式在部分对齐下产生非法 UTF-8。
func TestOldByteTruncationProducedInvalidUTF8(t *testing.T) {
	invalid := 0
	for prefix := 250; prefix <= 256; prefix++ {
		agentCut := (strings.Repeat("a", prefix) + strings.Repeat("中", 10))[:256]
		body, _ := json.Marshal(UserProcess{Command: agentCut})
		var decoded UserProcess
		_ = json.Unmarshal(body, &decoded)
		old := strings.TrimSpace(decoded.Command)
		if len(old) > 256 {
			old = old[:256]
		}
		if !utf8.ValidString(old) {
			invalid++
		}
	}
	if invalid == 0 {
		t.Fatal("expected the old byte truncation to produce invalid UTF-8 for some alignments")
	}
}

func TestSanitizeProcessCommandStripsNULAndInvalidBytes(t *testing.T) {
	got := sanitizeProcessCommand("  python\x00train.py \xff\xfe  ")
	if strings.ContainsRune(got, 0) {
		t.Fatalf("NUL byte kept: %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 kept: %q", got)
	}
	if !strings.HasPrefix(got, "python train.py") {
		t.Fatalf("unexpected sanitized command %q", got)
	}
}

func TestMetricsProcessingErrorStatus(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{name: "invalid utf8", err: &pq.Error{Code: "22021"}, want: http.StatusUnprocessableEntity},
		{name: "string too long", err: &pq.Error{Code: "22001"}, want: http.StatusUnprocessableEntity},
		{name: "wrapped data exception", err: fmt.Errorf("insert: %w", &pq.Error{Code: "22003"}), want: http.StatusUnprocessableEntity},
		{name: "unique violation", err: &pq.Error{Code: "23505"}, want: http.StatusInternalServerError},
		{name: "serialization failure", err: &pq.Error{Code: "40001"}, want: http.StatusInternalServerError},
		{name: "plain error", err: errors.New("connection refused"), want: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := metricsProcessingErrorStatus(tc.err); got != tc.want {
			t.Fatalf("%s: status=%d, want %d", tc.name, got, tc.want)
		}
	}
}
