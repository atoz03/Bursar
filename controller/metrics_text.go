package main

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/lib/pq"
)

// maxStoredProcessCommandBytes 为 usage_records.command 保存的命令行最大字节数。
const maxStoredProcessCommandBytes = 256

// truncateUTF8 把 s 截到不超过 maxBytes 字节，且不会切断多字节 UTF-8 字符。
//
// 直接按字节切片（s[:256]）会在中文等多字节字符中间截断，留下非法 UTF-8；
// PostgreSQL 拒绝写入这样的文本（SQLSTATE 22021），整条上报随之失败。
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	// 回退到字符起始字节；最多回退 utf8.UTFMax-1 个续字节。
	for cut > 0 && cut > maxBytes-utf8.UTFMax && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// sanitizeProcessCommand 把节点上报的进程命令行整理成可以安全写库的文本：
// 去掉首尾空白与 NUL 字节，把非法 UTF-8 替换为 U+FFFD，再按字符边界截断。
func sanitizeProcessCommand(raw string) string {
	cmd := strings.TrimSpace(raw)
	if strings.IndexByte(cmd, 0) >= 0 {
		cmd = strings.ReplaceAll(cmd, "\x00", " ")
	}
	if !utf8.ValidString(cmd) {
		cmd = strings.ToValidUTF8(cmd, "�")
	}
	return strings.TrimSpace(truncateUTF8(cmd, maxStoredProcessCommandBytes))
}

// metricsProcessingErrorStatus 把上报处理错误映射为 HTTP 状态码：
// PostgreSQL 数据异常（SQLSTATE 22 类，例如非法 UTF-8、超长文本、数值越界）由上报内容决定，
// 原样重试必然再次失败，返回 422 让节点把该条移入死信；其余错误仍返回 500，节点按退避重试。
func metricsProcessingErrorStatus(err error) int {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code.Class() == "22" {
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

func shortAgentSessionID(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if len(sessionID) > 8 {
		return sessionID[:8]
	}
	if sessionID == "" {
		return "-"
	}
	return sessionID
}
