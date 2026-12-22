package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// 通知与浏览器推送的地址由用户填写，请求却从主控发出，因此只允许到达公网。
//
// 地址在保存与发送前由 validateExternalEndpointURL 检查。但域名在检查之后、连接之前可能改指内网（DNS 重绑定），
// 所以建立连接时由 outboundGuard 重新解析、逐个校验，并且只连接校验过的 IP。

const (
	outboundLookupTimeout = 3 * time.Second
	outboundDialTimeout   = 10 * time.Second // 解析与全部连接尝试合计
	outboundDialMinPerIP  = 2 * time.Second
)

// blockedOutboundPrefixes 是不属于公网的 IPv4 网段，以及全球单播（2000::/3）里有特殊用途的 IPv6 网段。
var blockedOutboundPrefixes = parsePrefixes(
	"0.0.0.0/8",       // 本网络
	"10.0.0.0/8",      // 内网
	"100.64.0.0/10",   // 运营商级 NAT，Tailscale 的节点也在这里
	"127.0.0.0/8",     // 本机
	"169.254.0.0/16",  // 链路本地，含云主机的元数据服务
	"172.16.0.0/12",   // 内网
	"192.0.0.0/24",    // IETF 协议保留
	"192.0.2.0/24",    // 文档示例
	"192.168.0.0/16",  // 内网
	"198.18.0.0/15",   // 基准测试，代理软件的 fake-ip 也在这里
	"198.51.100.0/24", // 文档示例
	"203.0.113.0/24",  // 文档示例
	"224.0.0.0/4",     // 组播，含 239.0.0.0/8
	"240.0.0.0/4",     // 保留与广播
	"2001::/23",       // IETF 协议保留，含内嵌 IPv4 地址的 Teredo
	"2001:db8::/32",   // 文档示例
	"2002::/16",       // 6to4，内嵌 IPv4 地址
	"3fff::/20",       // 文档示例
)

var (
	ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")
	nat64Prefix       = netip.MustParsePrefix("64:ff9b::/96")
)

func parsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(cidrs))
	for i, cidr := range cidrs {
		out[i] = netip.MustParsePrefix(cidr)
	}
	return out
}

// isLocalOutboundHostname 报告域名是否按约定只在本机、局域网或 Tailscale 内使用。
func isLocalOutboundHostname(host string) bool {
	host = "." + strings.ToLower(strings.TrimRight(host, "."))
	for _, suffix := range []string{".localhost", ".local", ".internal", ".ts.net"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// outboundGuard 解析域名并只连接公网 IP。两个字段供单元测试替换 DNS 与网络。
type outboundGuard struct {
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
}

var (
	publicOutbound = outboundGuard{
		lookup: net.DefaultResolver.LookupIPAddr,
		dial:   (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext,
	}
	// publicOutboundTransport 由各通知通道与浏览器推送共用，以便复用连接。
	publicOutboundTransport = publicOutbound.transport()
)

// resolve 返回主机的全部 IP。解析失败、没有结果，或其中任何一个不在公网时都返回错误，不会挑出公网的几个来用。
func (g outboundGuard) resolve(ctx context.Context, host string) ([]net.IPAddr, error) {
	ctx, cancel := context.WithTimeout(ctx, outboundLookupTimeout)
	defer cancel()
	addrs, err := g.lookup(ctx, host)
	if err != nil {
		// 只保留原因：完整的错误里有主控所用 DNS 服务器的地址，而这段文字会显示给用户。
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			err = errors.New(dnsErr.Err)
		}
		return nil, fmt.Errorf("域名解析失败：%w", err)
	}
	if len(addrs) == 0 {
		return nil, errors.New("域名没有解析结果")
	}
	for _, addr := range addrs {
		if isPrivateOrLocalIP(addr.IP) {
			return nil, errors.New("解析到了内网或本机 IP，已拦截")
		}
	}
	return addrs, nil
}

// dialContext 解析并校验主机后直接连接得到的 IP，不让拨号器再解析一次。
// 依次尝试每个 IP，剩余时间平分给还没试过的，一个连不通的地址不会耗尽全部时间。
func (g outboundGuard) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(outboundDialTimeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	addrs, err := g.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("%s %w", host, err)
	}
	var firstErr error
	for i, addr := range addrs {
		share := time.Until(deadline) / time.Duration(len(addrs)-i)
		if share < outboundDialMinPerIP {
			share = outboundDialMinPerIP
		}
		attemptCtx, attemptCancel := context.WithTimeout(ctx, share)
		conn, err := g.dial(attemptCtx, network, net.JoinHostPort(addr.String(), port))
		attemptCancel()
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// transport 返回只能连接公网的 Transport。不使用环境变量里的代理：经代理时域名由代理解析，这里的校验就不起作用了。
func (g outboundGuard) transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = g.dialContext
	return t
}
