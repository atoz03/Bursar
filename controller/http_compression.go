package main

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// HTTP 响应 gzip 压缩（只用标准库）：
//   - 客户端接受 gzip、内容类型可压缩、正文不少于 gzipMinBytes 时压缩；正文先缓存到阈值再决定，
//     因此小响应原样发出，不承担压缩开销。
//   - HEAD、1xx / 204 / 304、206（Range）、已带 Content-Encoding 的响应与 text/event-stream 不压缩。
//   - 可压缩类型一律带 Vary: Accept-Encoding，避免中间缓存把压缩结果发给不支持的客户端。
//   - 必须挂在最外层（仅次于 Logger / Recovery）：审计等内层中间件看到的仍是压缩前的正文与状态码。

const (
	gzipMinBytes = 1024
	// 用默认级别而不是 BestSpeed：结果再小一成以上，多用的 CPU 时间在轮询频率下可以忽略
	// （见 TestHTTPCompressionSizes 与 BenchmarkGzipLevels）。
	gzipLevel = gzip.DefaultCompression
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, err := gzip.NewWriterLevel(io.Discard, gzipLevel)
		if err != nil {
			// 只有级别非法才会出错，gzipLevel 是常量。
			panic(err)
		}
		return w
	},
}

var errGzipHijackAfterWrite = errors.New("response body already written")

type gzipMode int

const (
	gzipUndecided gzipMode = iota // 正文还在缓存，未决定是否压缩
	gzipPlain                     // 原样写出
	gzipActive                    // 正在压缩
	gzipHijacked                  // 连接已被处理器接管
)

type gzipResponseWriter struct {
	gin.ResponseWriter
	accepts bool // 客户端接受 gzip

	mode    gzipMode
	checked bool // 已按首次写入时的响应头判断过能否压缩
	wrote   bool // 处理器已写过正文：与 gin 一致，此后不再允许改状态码
	size    int  // 处理器写入的字节数（压缩前）
	buf     []byte
	gz      *gzip.Writer
}

// Unwrap 供 http.ResponseController 使用。
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) Written() bool { return w.wrote || w.ResponseWriter.Written() }

func (w *gzipResponseWriter) Size() int {
	if w.wrote {
		return w.size
	}
	return w.ResponseWriter.Size()
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

// WriteHeaderNow 要求立即发出响应头：此时还没有正文，无法判断大小，按不压缩处理。
func (w *gzipResponseWriter) WriteHeaderNow() {
	if w.mode == gzipUndecided && !w.wrote {
		w.startPlain()
	}
	if w.mode != gzipUndecided {
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if w.mode == gzipUndecided {
		w.prepare(len(b))
	}
	switch w.mode {
	case gzipUndecided:
		w.buf = append(w.buf, b...)
	case gzipActive:
		if n, err := w.gz.Write(b); err != nil {
			w.size += n
			return n, err
		}
	default:
		n, err := w.ResponseWriter.Write(b)
		w.size += n
		return n, err
	}
	w.size += len(b)
	return len(b), nil
}

func (w *gzipResponseWriter) WriteString(s string) (int, error) {
	if w.mode == gzipUndecided {
		w.prepare(len(s))
	}
	if w.mode == gzipPlain {
		n, err := w.ResponseWriter.WriteString(s)
		w.size += n
		return n, err
	}
	return w.Write([]byte(s))
}

// prepare 在写入 n 字节正文之前决定发送方式；仍不足以决定时保持 gzipUndecided（由调用方写入缓存）。
func (w *gzipResponseWriter) prepare(n int) {
	w.wrote = true
	if !w.checked {
		w.checked = true
		if !w.eligible() {
			w.startPlain()
			return
		}
	}
	if len(w.buf)+n >= gzipMinBytes {
		w.startGzip()
	}
}

// eligible 只看响应头与状态码，正文大小由 prepare 判断。没有声明 Content-Type 的响应由 net/http 嗅探类型，不压缩。
func (w *gzipResponseWriter) eligible() bool {
	h := w.Header()
	if !bodyCompressibleStatus(w.Status()) || h.Get("Content-Encoding") != "" {
		return false
	}
	if !isCompressibleContentType(h.Get("Content-Type")) {
		return false
	}
	addVaryAcceptEncoding(h)
	if !w.accepts {
		return false
	}
	if declared := h.Get("Content-Length"); declared != "" {
		if total, err := strconv.ParseInt(declared, 10, 64); err == nil && total < gzipMinBytes {
			return false
		}
	}
	return true
}

func (w *gzipResponseWriter) startPlain() {
	w.mode = gzipPlain
	if len(w.buf) > 0 {
		buf := w.buf
		w.buf = nil
		_, _ = w.ResponseWriter.Write(buf)
	}
}

func (w *gzipResponseWriter) startGzip() {
	w.mode = gzipActive
	h := w.Header()
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length")
	// 压缩后的字节范围与原文件不对应。
	h.Del("Accept-Ranges")
	if etag := h.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
		h.Set("ETag", "W/"+etag)
	}
	w.gz = gzipWriterPool.Get().(*gzip.Writer)
	w.gz.Reset(w.ResponseWriter)
	if len(w.buf) > 0 {
		buf := w.buf
		w.buf = nil
		_, _ = w.gz.Write(buf)
	}
}

// Flush 立即送出已有数据。还没决定是否压缩时按原样发送：处理器主动刷新说明它在流式输出，不应再等待凑够阈值。
func (w *gzipResponseWriter) Flush() {
	switch w.mode {
	case gzipUndecided:
		w.startPlain()
	case gzipActive:
		_ = w.gz.Flush()
	case gzipHijacked:
		return
	}
	w.ResponseWriter.Flush()
}

func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.wrote && w.mode == gzipUndecided {
		return nil, nil, errGzipHijackAfterWrite
	}
	conn, rw, err := w.ResponseWriter.Hijack()
	if err == nil {
		w.mode = gzipHijacked
	}
	return conn, rw, err
}

// finish 在处理器返回（或 panic）后调用：发出不足阈值的缓存，或写完 gzip 尾部并归还压缩器。
func (w *gzipResponseWriter) finish() {
	switch w.mode {
	case gzipUndecided:
		if w.wrote {
			w.startPlain()
			w.ResponseWriter.WriteHeaderNow()
		} else if w.Status() == http.StatusNotModified {
			// 304 应带上对应 200 响应的 Vary；此时 Content-Type 已被去掉，无法再区分类型。
			addVaryAcceptEncoding(w.Header())
		}
	case gzipActive:
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
		w.mode = gzipPlain
	}
}

// httpCompression 返回 gzip 压缩中间件。
func httpCompression() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodHead {
			c.Next()
			return
		}
		w := &gzipResponseWriter{
			ResponseWriter: c.Writer,
			accepts:        acceptsGzip(c.Request.Header.Values("Accept-Encoding")),
		}
		c.Writer = w
		defer func() {
			w.finish()
			c.Writer = w.ResponseWriter
		}()
		c.Next()
	}
}

func bodyCompressibleStatus(code int) bool {
	switch {
	case code < 200, code == http.StatusNoContent, code == http.StatusNotModified, code == http.StatusPartialContent:
		return false
	}
	return true
}

func isCompressibleContentType(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch mediaType {
	case "application/json", "application/javascript", "image/svg+xml":
		return true
	case "text/event-stream":
		return false
	}
	return strings.HasPrefix(mediaType, "text/")
}

func addVaryAcceptEncoding(h http.Header) {
	for _, line := range h.Values("Vary") {
		for _, field := range strings.Split(line, ",") {
			if field = strings.TrimSpace(field); field == "*" || strings.EqualFold(field, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

// acceptsGzip 解析 Accept-Encoding（含 q 值）：显式列出 gzip 时以它的 q 值为准，否则看 *；q=0 表示拒绝。
func acceptsGzip(headers []string) bool {
	wildcard := false
	for _, header := range headers {
		for _, item := range strings.Split(header, ",") {
			name, params, _ := strings.Cut(item, ";")
			name = strings.TrimSpace(name)
			switch {
			case strings.EqualFold(name, "gzip"):
				return encodingQuality(params) > 0
			case name == "*":
				wildcard = encodingQuality(params) > 0
			}
		}
	}
	return wildcard
}

func encodingQuality(params string) float64 {
	for _, param := range strings.Split(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return 0
		}
		return q
	}
	return 1
}
