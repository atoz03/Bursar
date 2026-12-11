package main

import (
	"strings"
	"unicode/utf8"
)

// maxReportedCommandBytes 为上报的进程命令行最大字节数（与控制器 usage_records.command 的保存上限一致）。
const maxReportedCommandBytes = 256

// truncateUTF8 把 s 截到不超过 maxBytes 字节，且不会切断多字节 UTF-8 字符。
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && cut > maxBytes-utf8.UTFMax && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// sanitizeReportedCommand 整理 /proc 里读到的命令行：去掉 NUL 与首尾空白，非法 UTF-8 换成 U+FFFD，
// 再按字符边界截断到 maxReportedCommandBytes。
//
// 旧版直接按字节截断（cmdline[:256]）会切开中文；JSON 编码把残缺字节换成 3 字节的 U+FFFD，
// 控制器再次截断时留下非法 UTF-8，PostgreSQL 拒绝写入，整条上报一直 500 并在 pending 队列里反复重放。
func sanitizeReportedCommand(raw string) string {
	cmd := strings.TrimSpace(raw)
	if strings.IndexByte(cmd, 0) >= 0 {
		cmd = strings.ReplaceAll(cmd, "\x00", " ")
	}
	if !utf8.ValidString(cmd) {
		cmd = strings.ToValidUTF8(cmd, "�")
	}
	return strings.TrimSpace(truncateUTF8(cmd, maxReportedCommandBytes))
}
