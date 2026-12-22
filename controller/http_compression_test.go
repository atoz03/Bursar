package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func compressionRouter(register func(r *gin.Engine)) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery(), httpCompression())
	register(r)
	return r
}

func compressionRequest(h http.Handler, method string, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func gunzip(t testing.TB, raw []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("响应不是合法 gzip：%v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("解压失败：%v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("gzip 尾部校验失败：%v", err)
	}
	return out
}

var gzipAccept = map[string]string{"Accept-Encoding": "gzip, deflate, br"}

func TestHTTPCompressionDecision(t *testing.T) {
	large := strings.Repeat(`{"node_id":"60006","gpu":"RTX 3090"},`, 100)
	small := `{"ok":true}`
	respond := func(status int, contentType string, body string, extra ...string) gin.HandlerFunc {
		return func(c *gin.Context) {
			for i := 0; i+1 < len(extra); i += 2 {
				c.Header(extra[i], extra[i+1])
			}
			c.Data(status, contentType, []byte(body))
		}
	}
	cases := []struct {
		name     string
		accept   string
		handler  gin.HandlerFunc
		wantGzip bool
		wantVary bool
		wantBody string
	}{
		{"json", "gzip", respond(200, "application/json; charset=utf-8", large), true, true, large},
		{"javascript", "br;q=1.0, gzip;q=0.8", respond(200, "application/javascript", large), true, true, large},
		{"css", "*", respond(200, "text/css; charset=utf-8", large), true, true, large},
		{"svg", "GZIP", respond(200, "image/svg+xml", large), true, true, large},
		{"error status is compressed too", "gzip", respond(500, "application/json", large), true, true, large},
		{"below threshold", "gzip", respond(200, "application/json", strings.Repeat("a", gzipMinBytes-1)), false, true, strings.Repeat("a", gzipMinBytes-1)},
		{"at threshold", "gzip", respond(200, "application/json", strings.Repeat("a", gzipMinBytes)), true, true, strings.Repeat("a", gzipMinBytes)},
		{"tiny", "gzip", respond(200, "application/json", small), false, true, small},
		{"client without gzip", "br", respond(200, "application/json", large), false, true, large},
		{"no accept-encoding", "", respond(200, "application/json", large), false, true, large},
		{"gzip refused with q=0", "gzip;q=0, *", respond(200, "application/json", large), false, true, large},
		{"binary type", "gzip", respond(200, "image/png", large), false, false, large},
		{"event stream", "gzip", respond(200, "text/event-stream", large), false, false, large},
		{"already encoded", "gzip", respond(200, "application/json", large, "Content-Encoding", "br"), false, false, large},
		{"partial content", "gzip", respond(206, "text/plain", large, "Content-Range", "bytes 0-3699/9000"), false, false, large},
		{"declared small length", "gzip", respond(200, "text/plain", small, "Content-Length", strconv.Itoa(len(small))), false, true, small},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := compressionRouter(func(r *gin.Engine) { r.GET("/x", tc.handler) })
			headers := map[string]string{}
			if tc.accept != "" {
				headers["Accept-Encoding"] = tc.accept
			}
			w := compressionRequest(r, http.MethodGet, "/x", headers)
			gotGzip := w.Header().Get("Content-Encoding") == "gzip"
			if gotGzip != tc.wantGzip {
				t.Fatalf("gzip=%v want %v (headers %v)", gotGzip, tc.wantGzip, w.Header())
			}
			if got := w.Header().Get("Vary") == "Accept-Encoding"; got != tc.wantVary {
				t.Fatalf("vary=%q want present=%v", w.Header().Get("Vary"), tc.wantVary)
			}
			body := w.Body.Bytes()
			if gotGzip {
				if w.Header().Get("Content-Length") != "" {
					t.Fatalf("压缩后不能保留原始 Content-Length：%q", w.Header().Get("Content-Length"))
				}
				body = gunzip(t, body)
			}
			if string(body) != tc.wantBody {
				t.Fatalf("body mismatch: got %d bytes want %d", len(body), len(tc.wantBody))
			}
		})
	}
}

func TestHTTPCompressionBodylessAndHead(t *testing.T) {
	r := compressionRouter(func(r *gin.Engine) {
		r.GET("/204", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		r.GET("/304", func(c *gin.Context) { c.Status(http.StatusNotModified) })
		r.GET("/abort", func(c *gin.Context) { c.AbortWithStatus(http.StatusForbidden) })
		r.GET("/empty", func(c *gin.Context) { c.Status(http.StatusAccepted) })
		r.GET("/emptywrite", func(c *gin.Context) { c.Data(http.StatusOK, "application/json", nil) })
		r.HEAD("/head", func(c *gin.Context) {
			c.Header("Content-Length", "5000")
			c.Header("Content-Type", "application/json")
			c.Status(http.StatusOK)
		})
	})
	for path, want := range map[string]int{"/204": 204, "/304": 304, "/abort": 403, "/empty": 202, "/emptywrite": 200} {
		w := compressionRequest(r, http.MethodGet, path, gzipAccept)
		if w.Code != want || w.Body.Len() != 0 || w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: code=%d body=%d encoding=%q", path, w.Code, w.Body.Len(), w.Header().Get("Content-Encoding"))
		}
	}
	// 304 要带上对应 200 响应的 Vary（RFC 9110 15.4.5）。
	if got := compressionRequest(r, http.MethodGet, "/304", gzipAccept).Header().Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("304 vary=%q", got)
	}
	head := compressionRequest(r, http.MethodHead, "/head", gzipAccept)
	if head.Header().Get("Content-Encoding") != "" || head.Header().Get("Content-Length") != "5000" {
		t.Errorf("HEAD headers changed: %v", head.Header())
	}
}

// 分多次写入（CSV 导出即如此）：缓存满阈值后才开始压缩，内容与顺序不变，状态码在首次写入后不再改变。
func TestHTTPCompressionChunkedWritesAndWriterState(t *testing.T) {
	var want strings.Builder
	var sizes []int
	r := compressionRouter(func(r *gin.Engine) {
		r.GET("/csv", func(c *gin.Context) {
			c.Header("Content-Type", "text/csv; charset=utf-8")
			c.Header("Vary", "Origin")
			c.Header("ETag", `"abc"`)
			c.Status(http.StatusCreated)
			if c.Writer.Written() || c.Writer.Size() != -1 {
				t.Errorf("写入前 written=%v size=%d", c.Writer.Written(), c.Writer.Size())
			}
			for i := 0; i < 200; i++ {
				line := fmt.Sprintf("%d,用户%d,value\n", i, i)
				if i%2 == 0 {
					_, _ = c.Writer.WriteString(line)
				} else {
					_, _ = c.Writer.Write([]byte(line))
				}
				want.WriteString(line)
				sizes = append(sizes, c.Writer.Size())
				if !c.Writer.Written() {
					t.Error("写入后 Written 应为 true")
				}
			}
			c.Status(http.StatusInternalServerError)
			if c.Writer.Status() != http.StatusCreated {
				t.Errorf("正文写出后状态码被改为 %d", c.Writer.Status())
			}
		})
	})
	w := compressionRequest(r, http.MethodGet, "/csv", gzipAccept)
	if w.Code != http.StatusCreated || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("code=%d headers=%v", w.Code, w.Header())
	}
	if got := string(gunzip(t, w.Body.Bytes())); got != want.String() {
		t.Fatalf("内容不一致：%d / %d 字节", len(got), want.Len())
	}
	if sizes[len(sizes)-1] != want.Len() {
		t.Fatalf("Size 应为压缩前字节数：%d want %d", sizes[len(sizes)-1], want.Len())
	}
	if got := w.Header().Values("Vary"); len(got) != 2 || got[0] != "Origin" || got[1] != "Accept-Encoding" {
		t.Fatalf("vary=%v", got)
	}
	if got := w.Header().Get("ETag"); got != `W/"abc"` {
		t.Fatalf("压缩后 ETag 应为弱校验：%q", got)
	}
}

func TestHTTPCompressionFlush(t *testing.T) {
	step := make(chan struct{})
	big := strings.Repeat("data line\n", 400)
	srv := httptest.NewServer(compressionRouter(func(r *gin.Engine) {
		r.GET("/early", func(c *gin.Context) {
			c.Header("Content-Type", "text/plain")
			_, _ = c.Writer.WriteString("first")
			c.Writer.Flush()
			<-step
			_, _ = c.Writer.WriteString(big)
		})
		r.GET("/late", func(c *gin.Context) {
			c.Header("Content-Type", "text/plain")
			_, _ = c.Writer.WriteString(big)
			c.Writer.Flush()
			<-step
			_, _ = c.Writer.WriteString("tail")
		})
	}))
	defer srv.Close()
	get := func(path string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Accept-Encoding", "gzip") // 显式设置后 Transport 不再自动解压
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 阈值前刷新：首段立即原样送达，整个响应不压缩。
	res := get("/early")
	head := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, head); err != nil || string(head) != "first" {
		t.Fatalf("首段未及时送达：%q %v", head, err)
	}
	step <- struct{}{}
	rest, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.Header.Get("Content-Encoding") != "" || string(rest) != big {
		t.Fatalf("encoding=%q rest=%d", res.Header.Get("Content-Encoding"), len(rest))
	}

	// 已开始压缩后刷新：客户端能先解出已写部分，再收到尾部。
	res = get("/late")
	zr, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, len(big))
	if _, err := io.ReadFull(zr, first); err != nil || string(first) != big {
		t.Fatalf("刷新后的压缩数据未及时送达：%v", err)
	}
	step <- struct{}{}
	tail, err := io.ReadAll(zr)
	res.Body.Close()
	if err != nil || string(tail) != "tail" {
		t.Fatalf("tail=%q err=%v", tail, err)
	}
}

func TestHTTPCompressionHijack(t *testing.T) {
	srv := httptest.NewServer(compressionRouter(func(r *gin.Engine) {
		r.GET("/hijack", func(c *gin.Context) {
			conn, rw, err := c.Writer.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\nhello")
			_ = rw.Flush()
		})
		r.GET("/late", func(c *gin.Context) {
			c.Header("Content-Type", "application/json")
			_, _ = c.Writer.WriteString(`{"ok":true}`)
			if _, _, err := c.Writer.Hijack(); err == nil {
				t.Error("写过正文后不应允许 Hijack")
			}
		})
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET /hijack HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n")
	raw, _ := io.ReadAll(bufio.NewReader(conn))
	if !strings.HasPrefix(string(raw), "HTTP/1.1 101 ") || !strings.HasSuffix(string(raw), "\r\n\r\nhello") {
		t.Fatalf("接管后的连接被中间件写入：%q", raw)
	}
	res, err := http.Get(srv.URL + "/late")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != `{"ok":true}` {
		t.Fatalf("body=%q", body)
	}
}

// 处理器 panic 时与不压缩时一致：未写正文则返回 500；压缩器照常归还，后续请求不受影响。
func TestHTTPCompressionPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	big := strings.Repeat("x", 5000)
	r := gin.New()
	r.Use(gin.RecoveryWithWriter(io.Discard), httpCompression())
	r.GET("/before", func(c *gin.Context) { panic("boom") })
	r.GET("/after", func(c *gin.Context) {
		c.String(http.StatusOK, big)
		panic("boom")
	})
	if w := compressionRequest(r, http.MethodGet, "/before", gzipAccept); w.Code != http.StatusInternalServerError || w.Body.Len() != 0 {
		t.Fatalf("code=%d body=%q", w.Code, w.Body.String())
	}
	for i := 0; i < 3; i++ {
		w := compressionRequest(r, http.MethodGet, "/after", gzipAccept)
		if w.Code != http.StatusOK || string(gunzip(t, w.Body.Bytes())) != big {
			t.Fatalf("code=%d len=%d", w.Code, w.Body.Len())
		}
	}
}

func TestHTTPCompressionConcurrent(t *testing.T) {
	r := compressionRouter(func(r *gin.Engine) {
		r.GET("/:id", func(c *gin.Context) {
			c.String(http.StatusOK, strings.Repeat(c.Param("id")+",", 2000))
		})
	})
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Go(func() {
			id := strconv.Itoa(i)
			w := compressionRequest(r, http.MethodGet, "/"+id, gzipAccept)
			zr, err := gzip.NewReader(w.Body)
			if err != nil {
				t.Errorf("id=%s: %v", id, err)
				return
			}
			got, err := io.ReadAll(zr)
			if err != nil || string(got) != strings.Repeat(id+",", 2000) {
				t.Errorf("id=%s: 响应串流（%d 字节，err=%v）", id, len(got), err)
			}
		})
	}
	wg.Wait()
}

// 审计中间件在压缩之内：记录到的错误信息、响应目标 ID 来自压缩前的正文。
func TestHTTPCompressionKeepsAuditCapture(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s, recorder := newAuditTestServer(t)
	r := gin.New()
	r.Use(httpCompression())
	admin := r.Group("/api/admin")
	admin.Use(func(c *gin.Context) { c.Set("auth_user", "root1"); c.Set("auth_role", "admin") }, s.adminAuditMiddleware())
	admin.POST("/notifications/channels", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"channel": gin.H{"channel_id": 42, "note": strings.Repeat("长文本", 800)}})
	})
	admin.POST("/points/adjust", func(c *gin.Context) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "余额不足", "detail": strings.Repeat("d", 3000)})
	})
	w := compressionRequest(r, http.MethodPost, "/api/admin/notifications/channels", gzipAccept)
	if w.Header().Get("Content-Encoding") != "gzip" || !bytes.Contains(gunzip(t, w.Body.Bytes()), []byte("长文本")) {
		t.Fatalf("headers=%v", w.Header())
	}
	w = compressionRequest(r, http.MethodPost, "/api/admin/points/adjust", gzipAccept)
	if w.Code != http.StatusBadRequest || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("code=%d headers=%v", w.Code, w.Header())
	}
	got := recorder.all()
	if len(got) != 2 {
		t.Fatalf("audit entries=%d", len(got))
	}
	if got[0].TargetID != "42" || got[0].Status != auditStatusOK {
		t.Errorf("响应目标未从明文解析：%+v", got[0])
	}
	if got[1].Status != auditStatusError || got[1].ErrorMessage != "余额不足" {
		t.Errorf("错误信息未从明文解析：%+v", got[1])
	}
}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"": false, "gzip": true, "GZip": true, "deflate, gzip;q=1.0, *;q=0.5": true, "gzip;q=0": false, "gzip; q=0.000": false,
		"*": true, "*;q=0": false, "identity": false, "gzip;q=bad": false, "xgzip": false, "br, *;q=0.1": true, "*, gzip;q=0": false,
	} {
		if got := acceptsGzip([]string{header}); got != want {
			t.Errorf("acceptsGzip(%q)=%v want %v", header, got, want)
		}
	}
	if !acceptsGzip([]string{"br", "gzip"}) {
		t.Error("多个 Accept-Encoding 头应合并判断")
	}
}

// ---------- 前端静态资源 ----------

const testIndexHTML = `<!doctype html><html lang="zh-CN"><body><div id="app"></div></body></html>`

func newWebDirRouter(t testing.TB) (*gin.Engine, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	files := map[string]string{
		"index.html":               testIndexHTML,
		"logo.svg":                 `<svg xmlns="http://www.w3.org/2000/svg"/>`,
		"sw.js":                    "self.addEventListener('push', () => {});",
		"static/index-a1b2c3d4.js": strings.Repeat("export const value = 'cluster';\n", 200),
		"static/index-a1b2c3.css":  strings.Repeat(".el-button{color:#409eff}\n", 200),
		"static/icon-a1b2c3.png":   strings.Repeat("\x89PNG", 1000),
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return NewServer(Config{WebDir: dir}, nil).RouterWeb(), dir
}

func TestWebStaticAssetsAreImmutable(t *testing.T) {
	r, _ := newWebDirRouter(t)
	const immutable = "public, max-age=31536000, immutable"
	for path, wantGzip := range map[string]bool{"/static/index-a1b2c3d4.js": true, "/static/index-a1b2c3.css": true, "/static/icon-a1b2c3.png": false} {
		w := compressionRequest(r, http.MethodGet, path, gzipAccept)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != immutable {
			t.Errorf("%s: code=%d cache-control=%q", path, w.Code, w.Header().Get("Cache-Control"))
		}
		if got := w.Header().Get("Content-Encoding") == "gzip"; got != wantGzip {
			t.Errorf("%s: gzip=%v want %v", path, got, wantGzip)
		}
	}
	w := compressionRequest(r, http.MethodGet, "/static/index-a1b2c3d4.js", nil)
	if w.Header().Get("Last-Modified") == "" {
		t.Fatal("缺少 Last-Modified")
	}
	// 304 仍带缓存头与 Vary；Range 请求返回未压缩的片段；HEAD 与 GET 的缓存头一致。
	notModified := compressionRequest(r, http.MethodGet, "/static/index-a1b2c3d4.js", map[string]string{"If-Modified-Since": w.Header().Get("Last-Modified"), "Accept-Encoding": "gzip"})
	if notModified.Code != http.StatusNotModified || notModified.Header().Get("Cache-Control") != immutable || notModified.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("304: code=%d headers=%v", notModified.Code, notModified.Header())
	}
	partial := compressionRequest(r, http.MethodGet, "/static/index-a1b2c3d4.js", map[string]string{"Range": "bytes=0-1999", "Accept-Encoding": "gzip"})
	if partial.Code != http.StatusPartialContent || partial.Body.Len() != 2000 || partial.Header().Get("Content-Encoding") != "" {
		t.Errorf("206: code=%d len=%d encoding=%q", partial.Code, partial.Body.Len(), partial.Header().Get("Content-Encoding"))
	}
	if head := compressionRequest(r, http.MethodHead, "/static/index-a1b2c3d4.js", gzipAccept); head.Code != http.StatusOK || head.Header().Get("Cache-Control") != immutable {
		t.Errorf("HEAD: code=%d headers=%v", head.Code, head.Header())
	}
}

// 已被新版本替换掉的旧文件名会回退到 index.html：这个响应绝不能带 immutable，否则浏览器会把 HTML 当作 JS 缓存一年。
func TestWebMissingStaticAssetIsNeverCachedLongTerm(t *testing.T) {
	r, _ := newWebDirRouter(t)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, path := range []string{"/static/index-old00000.js", "/static/", "/static/../static/none.js"} {
			w := compressionRequest(r, method, path, gzipAccept)
			if cc := w.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") || strings.Contains(cc, "max-age") {
				t.Errorf("%s %s: code=%d cache-control=%q", method, path, w.Code, cc)
			}
		}
	}
	w := compressionRequest(r, http.MethodGet, "/static/index-old00000.js", nil)
	if w.Header().Get("Cache-Control") != "no-cache" || w.Body.String() != testIndexHTML {
		t.Errorf("fallback: cache-control=%q body=%q", w.Header().Get("Cache-Control"), w.Body.String())
	}
}

func TestWebIndexIsRevalidated(t *testing.T) {
	r, dir := newWebDirRouter(t)
	for _, path := range []string{"/", "/login", "/admin/status", "/user/nodes"} {
		w := compressionRequest(r, http.MethodGet, path, nil)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-cache" || w.Body.String() != testIndexHTML {
			t.Errorf("%s: code=%d cache-control=%q", path, w.Code, w.Header().Get("Cache-Control"))
		}
		if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: content-type=%q", path, w.Header().Get("Content-Type"))
		}
	}
	first := compressionRequest(r, http.MethodGet, "/login", nil)
	validators := map[string]string{"If-None-Match": first.Header().Get("ETag"), "If-Modified-Since": first.Header().Get("Last-Modified")}
	if w := compressionRequest(r, http.MethodGet, "/login", validators); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("未变化时应为 304：code=%d headers=%v", w.Code, w.Header())
	}

	// 回滚：旧版 index.html 的修改时间更早，只比较时间会误判为未修改。
	index := filepath.Join(dir, "index.html")
	rolledBack := strings.Replace(testIndexHTML, "app", "app-previous", 1)
	if err := os.WriteFile(index, []byte(rolledBack), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(index, old, old); err != nil {
		t.Fatal(err)
	}
	if w := compressionRequest(r, http.MethodGet, "/login", validators); w.Code != http.StatusOK || w.Body.String() != rolledBack {
		t.Fatalf("回滚后应返回旧版入口页：code=%d body=%q", w.Code, w.Body.String())
	}

	// 根目录的未哈希文件与 API 的 404 不受影响。
	if w := compressionRequest(r, http.MethodGet, "/logo.svg", nil); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "" {
		t.Errorf("logo: code=%d cache-control=%q", w.Code, w.Header().Get("Cache-Control"))
	}
	// Service Worker 文件名固定，每次都要重新校验；内容类型不是 JavaScript 时浏览器拒绝注册。
	if w := compressionRequest(r, http.MethodGet, "/sw.js", nil); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-cache" || !strings.Contains(w.Header().Get("Content-Type"), "javascript") {
		t.Errorf("sw.js: code=%d headers=%v", w.Code, w.Header())
	}
	if w := compressionRequest(r, http.MethodGet, "/api/none", nil); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "not_found") {
		t.Errorf("api 404: code=%d body=%q", w.Code, w.Body.String())
	}
}

// ---------- 体积测量 ----------

// compressionSampleNodesJSON 生成与 /api/admin/node-monitor 同结构的响应：24 个节点、每节点 8 张卡、数值各不相同。
func compressionSampleNodesJSON(t testing.TB) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(1))
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	views := make([]NodeMonitorView, 0, 24)
	for n := 0; n < 24; n++ {
		ts := at.Add(time.Duration(rng.Intn(60000)) * time.Millisecond)
		v := NodeMonitorView{
			NodeStatus: NodeStatus{
				NodeID: strconv.Itoa(60001 + n), LastSeenAt: ts, LastReportID: fmt.Sprintf("%032x", rng.Uint64()), LastReportTS: ts, IntervalSeconds: 60,
				CPUModel: "Example(R) Server CPU 8000 @ 2.50GHz", CPUCount: 64, GPUModel: "NVIDIA GeForce RTX 3090", GPUCount: 8,
				OSVersion: "ubuntu 22.04", KernelVersion: "5.15.0-100-generic", AgentVersion: "v0.1.1", NodeIP: fmt.Sprintf("192.0.2.%d", 10+n),
				DiskTotalGB: 1000, DiskUsedGB: rng.Float64() * 1000, HomeTotalGB: 8000, HomeUsedGB: rng.Float64() * 8000, CostTotal: rng.Float64() * 10, UpdatedAt: ts,
			},
			MonitorReportTS: &ts, MonitorMetricsAvailable: true, HostCPUPercent: rng.Float64() * 100, HostMemoryTotalMB: 512000, HostMemoryUsedMB: rng.Float64() * 512000,
			HostLoad1: rng.Float64() * 64, HostLoad5: rng.Float64() * 64, HostLoad15: rng.Float64() * 64, HostUptimeSeconds: uint64(rng.Intn(9000000)),
		}
		for g := 0; g < 8; g++ {
			v.GPUDevices = append(v.GPUDevices, GPUDeviceStatus{
				Index: int32(g), UUID: fmt.Sprintf("GPU-%08x-%04x-%04x-%04x-%012x", rng.Uint32(), rng.Intn(65536), rng.Intn(65536), rng.Intn(65536), rng.Int63n(1<<47)),
				Name: "NVIDIA GeForce RTX 3090", BusID: fmt.Sprintf("00000000:%02X:00.0", 16+g*8), UtilizationPct: float64(rng.Intn(101)), MemoryUsedMB: float64(rng.Intn(24576)),
				MemoryTotalMB: 24576, TemperatureC: float64(30 + rng.Intn(55)), PowerDrawW: float64(rng.Intn(35000)) / 100, PowerLimitW: 350, ComputeProcesses: rng.Intn(3),
				PCIeLinkGen: 3, PCIeLinkGenMax: 4, PCIeLinkWidth: 16, PCIeLinkWidthMax: 16,
			})
		}
		views = append(views, v)
	}
	raw, err := json.Marshal(gin.H{"nodes": views, "generated_at": at})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func gzipSize(t testing.TB, raw []byte, level int) int {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(raw)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Len()
}

// TestHTTPCompressionSizes 记录典型响应压缩前后的大小，并守住最低压缩率。
// 设置 GPUOPS_WEB_DIST 时同时测量真实前端产物（例如暂存目录里的 vite build 输出）。
func TestHTTPCompressionSizes(t *testing.T) {
	nodes := compressionSampleNodesJSON(t)
	samples := []struct {
		name        string
		contentType string
		body        []byte
		maxRatio    float64
	}{
		{"node-monitor JSON (24 nodes)", "application/json; charset=utf-8", nodes, 0.35},
		{"JS", "text/javascript; charset=utf-8", []byte(strings.Repeat("const render=(ctx)=>h('el-table',{data:ctx.rows,stripe:true},ctx.slots);\n", 400)), 0.1},
		{"CSS", "text/css; charset=utf-8", []byte(strings.Repeat(".el-button--primary{--el-button-bg-color:var(--el-color-primary)}\n", 400)), 0.1},
	}
	if dist := os.Getenv("GPUOPS_WEB_DIST"); dist != "" {
		paths, _ := filepath.Glob(filepath.Join(dist, "static", "*"))
		for _, p := range paths {
			raw, err := os.ReadFile(p)
			if err != nil || len(raw) < 100<<10 {
				continue
			}
			ct := "text/javascript; charset=utf-8"
			if strings.HasSuffix(p, ".css") {
				ct = "text/css; charset=utf-8"
			}
			samples = append(samples, struct {
				name        string
				contentType string
				body        []byte
				maxRatio    float64
			}{filepath.Base(p), ct, raw, 0.5})
		}
	}
	for _, s := range samples {
		r := compressionRouter(func(r *gin.Engine) {
			r.GET("/x", func(c *gin.Context) { c.Data(http.StatusOK, s.contentType, s.body) })
		})
		w := compressionRequest(r, http.MethodGet, "/x", gzipAccept)
		sent := w.Body.Len()
		if !bytes.Equal(gunzip(t, w.Body.Bytes()), s.body) {
			t.Fatalf("%s: 解压后内容不一致", s.name)
		}
		ratio := float64(sent) / float64(len(s.body))
		t.Logf("%-38s raw=%8d  sent=%7d (%.1f%%)  gzip-6=%7d (%.1f%%)", s.name, len(s.body), sent, ratio*100,
			gzipSize(t, s.body, gzip.DefaultCompression), 100*float64(gzipSize(t, s.body, gzip.DefaultCompression))/float64(len(s.body)))
		if ratio > s.maxRatio {
			t.Errorf("%s: 压缩率 %.3f 高于 %.2f", s.name, ratio, s.maxRatio)
		}
	}
}

func BenchmarkGzipLevels(b *testing.B) {
	nodes := compressionSampleNodesJSON(b)
	for name, level := range map[string]int{"speed": gzip.BestSpeed, "default": gzip.DefaultCompression} {
		b.Run(name, func(b *testing.B) {
			zw, _ := gzip.NewWriterLevel(io.Discard, level)
			b.SetBytes(int64(len(nodes)))
			for b.Loop() {
				zw.Reset(io.Discard)
				_, _ = zw.Write(nodes)
				_ = zw.Close()
			}
		})
	}
}
