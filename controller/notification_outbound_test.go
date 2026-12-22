package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestIsPrivateOrLocalIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "127.0.0.1", "127.255.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"100.64.0.0", "100.64.0.7", "100.127.255.255", // 运营商级 NAT / Tailscale
		"198.18.0.1", "198.19.255.255", // 基准测试 / fake-ip
		"192.0.0.1", "192.0.2.1", "198.51.100.1", "203.0.113.1",
		"224.0.0.1", "239.1.2.3", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::127.0.0.1", "::ffff:127.0.0.1", "::ffff:100.64.0.7",
		"64:ff9b::a00:8", "64:ff9b::6440:7", "64:ff9b:1::808:808", // NAT64：10.0.0.8、100.64.0.7，以及本地使用的前缀
		"100::1", "2001::1", "2001:db8::1", "2002:a00:8::1", "3fff::1",
		"fc00::1", "fd7a:115c:a1e0::7", "fe80::1", "fec0::1", "ff02::1", "ff0e::1",
	}
	public := []string{
		"1.1.1.1", "8.8.8.8", "100.63.255.255", "100.128.0.0", "172.15.0.1", "172.32.0.1", "192.0.1.1", "192.0.3.1",
		"198.17.255.255", "198.20.0.0", "223.255.255.254",
		"::ffff:8.8.8.8", "64:ff9b::808:808", "2001:200::1", "2001:4860:4860::8888", "2400:3200::1", "2606:4700:4700::1111",
	}
	check := func(raw string, want bool) {
		t.Helper()
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("%q 不是 IP", raw)
		}
		if got := isPrivateOrLocalIP(ip); got != want {
			t.Errorf("%s：%v，期望 %v", raw, got, want)
		}
		if ip4 := ip.To4(); ip4 != nil && isPrivateOrLocalIP(ip4) != want { // 4 字节与 16 字节写法结果相同
			t.Errorf("%s（4 字节）：期望 %v", raw, want)
		}
	}
	for _, raw := range blocked {
		check(raw, true)
	}
	for _, raw := range public {
		check(raw, false)
	}
	if !isPrivateOrLocalIP(nil) || !isPrivateOrLocalIP(net.IP{1, 2, 3}) {
		t.Error("无效的 IP 应按内网处理")
	}
}

func testIPAddrs(ips ...string) []net.IPAddr {
	out := make([]net.IPAddr, len(ips))
	for i, ip := range ips {
		out[i].IP = net.ParseIP(ip)
	}
	return out
}

// 解析失败、没有结果，或混有任何一个内网地址时都不建立连接。
func TestOutboundGuardFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		addrs []net.IPAddr
		err   error
		want  string
	}{
		"域名不存在":        {nil, &net.DNSError{Err: "no such host", Name: "hooks.example.com", Server: "10.9.8.7:53", IsNotFound: true}, "域名解析失败：no such host"},
		"DNS 超时":       {nil, context.DeadlineExceeded, "域名解析失败"},
		"没有结果":         {nil, nil, "没有解析结果"},
		"内网":           {testIPAddrs("10.0.0.8"), nil, "解析到了内网或本机 IP"},
		"Tailscale":    {testIPAddrs("100.64.0.7"), nil, "解析到了内网或本机 IP"},
		"fake-ip":      {testIPAddrs("198.18.0.1"), nil, "解析到了内网或本机 IP"},
		"IPv6 内网":      {testIPAddrs("fd7a:115c:a1e0::7"), nil, "解析到了内网或本机 IP"},
		"公网与内网混在一起":    {testIPAddrs("8.8.8.8", "127.0.0.1"), nil, "解析到了内网或本机 IP"},
		"IPv4 映射的内网地址": {testIPAddrs("2606:4700:4700::1111", "::ffff:192.168.0.1"), nil, "解析到了内网或本机 IP"},
	} {
		guard := outboundGuard{
			lookup: func(ctx context.Context, host string) ([]net.IPAddr, error) {
				if _, ok := ctx.Deadline(); !ok || host != "hooks.example.com" {
					t.Errorf("%s：解析 %q，应有时限", name, host)
				}
				return tc.addrs, tc.err
			},
			dial: func(_ context.Context, _, address string) (net.Conn, error) {
				t.Errorf("%s：不应连接 %s", name, address)
				return nil, errors.New("unexpected dial")
			},
		}
		_, err := (&http.Client{Transport: guard.transport()}).Get("https://hooks.example.com/notify")
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "10.9.8.7") {
			t.Errorf("%s：err=%v，期望包含 %q，且不带 DNS 服务器地址", name, err, tc.want)
		}
	}
}

// 域名在检查之后改指本机（DNS 重绑定）：连接时重新校验，请求到不了本机的服务。
func TestOutboundGuardBlocksDNSRebinding(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	answers := []string{"8.8.8.8", "127.0.0.1"}
	guard := outboundGuard{
		lookup: func(context.Context, string) ([]net.IPAddr, error) {
			answer := answers[0]
			answers = answers[1:]
			return testIPAddrs(answer), nil
		},
		dial: (&net.Dialer{}).DialContext,
	}
	if _, err := guard.resolve(t.Context(), "rebind.example.com"); err != nil {
		t.Fatalf("检查时是公网地址，应通过：%v", err)
	}
	_, err = (&http.Client{Transport: guard.transport()}).Get("http://rebind.example.com:" + port)
	if err == nil || !strings.Contains(err.Error(), "解析到了内网或本机 IP") || reached || len(answers) != 0 {
		t.Fatalf("连接前应重新解析并拦截：err=%v，请求到达=%v，剩余应答 %v", err, reached, answers)
	}
}

// 校验通过后直接连接解析得到的 IP，不再解析第二次；前一个连不上时换下一个；证书仍按域名验证。
func TestOutboundGuardDialsValidatedIP(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // 客户端拒绝证书时服务器会记日志
	srv.StartTLS()
	defer srv.Close()
	lookups := 0
	var dialed []string
	guard := outboundGuard{
		lookup: func(context.Context, string) ([]net.IPAddr, error) {
			lookups++
			return testIPAddrs("2001:4860:4860::8888", "8.8.8.8"), nil
		},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			if strings.HasPrefix(address, "[") {
				return nil, errors.New("network is unreachable")
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	transport := guard.transport()
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig // 信任测试证书，它只签给 example.com
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Get("https://example.com/hook")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != "example.com" {
		t.Fatalf("Host=%q", body)
	}
	if want := []string{"[2001:4860:4860::8888]:443", "8.8.8.8:443"}; lookups != 1 || !slices.Equal(dialed, want) {
		t.Fatalf("解析 %d 次，连接 %v，期望解析 1 次、连接 %v", lookups, dialed, want)
	}
	if _, err := client.Get("https://hooks.example.net/hook"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("证书应按域名验证：%v", err)
	}

	guard.dial = func(_ context.Context, _, address string) (net.Conn, error) {
		return nil, errors.New("refused " + address)
	}
	if _, err := guard.dialContext(t.Context(), "tcp", "example.com:443"); err == nil || err.Error() != "refused [2001:4860:4860::8888]:443" {
		t.Fatalf("全部连不上时返回第一个原因：%v", err)
	}
}

func TestGuardedNotificationClient(t *testing.T) {
	reached := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer srv.Close()
	get := func(client *http.Client) error {
		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	// 生产环境的客户端没有指定 Transport，连不上本机。
	production := NewServer(Config{}, &Store{}).notifyHTTPClient
	for name, client := range map[string]*http.Client{"NewServer 创建的": production, "没有创建": nil} {
		if err := get(guardedNotificationClient(client, false)); err == nil || !strings.Contains(err.Error(), "解析到了内网或本机 IP") || reached != 0 {
			t.Fatalf("%s：请求 %d 次，err=%v", name, reached, err)
		}
	}
	if production.Transport != nil || production.CheckRedirect != nil {
		t.Fatal("不应改动传入的客户端")
	}
	if publicOutboundTransport.Proxy != nil {
		t.Fatal("经代理时域名由代理解析，不能使用代理")
	}

	// 超级管理员放开内网后可以访问；单元测试注入的 Transport 不替换。
	for name, client := range map[string]*http.Client{
		"放开内网":         guardedNotificationClient(production, true),
		"注入 Transport": guardedNotificationClient(srv.Client(), false),
	} {
		reached = 0
		if err := get(client); err != nil || reached != 1 {
			t.Fatalf("%s：请求 %d 次，err=%v", name, reached, err)
		}
	}
}
