package netguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// 地址检查用的域名解析（2026-11-23，生产首次接真实上游时发现）：生产里 api、probe 只在内部网络（docker internal 网段），
// 解析不了外部域名；能出网的是上游出站代理 egress-upstream。所以生产把默认解析器换成「问 egress-upstream」：
// GET {ST_EGRESS_UPSTREAM_PROXY}/_resolve?host=… → {"ips": [...]}。地址安全检查（卖家地址、出站代理地址、验真前复查）都走它，
// 解析结果照旧逐个过 Forbidden；真正的连接仍由 egress 再解析、再检查一次（防 DNS 重绑定）。开发环境不换，照旧用本机解析。

// Resolver 是地址检查用的解析器（*net.Resolver 满足）。
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var defaultResolver atomic.Value // Resolver

// DefaultResolver 返回进程级的默认解析器（没设置时是 net.DefaultResolver）。
func DefaultResolver() Resolver {
	if r, ok := defaultResolver.Load().(Resolver); ok && r != nil {
		return r
	}
	return net.DefaultResolver
}

// SetDefaultResolver 设置进程级的默认解析器（进程启动时调用一次）。
func SetDefaultResolver(r Resolver) { defaultResolver.Store(r) }

// EgressResolver 经上游出站代理的 /_resolve 解析。
type EgressResolver struct {
	base string
	hc   *http.Client
}

// NewEgressResolver 用上游出站代理地址（http://egress-upstream:4750）构造。
func NewEgressResolver(proxyURL string) (*EgressResolver, error) {
	u, err := url.Parse(strings.TrimSpace(proxyURL))
	if err != nil || u.Host == "" {
		return nil, errors.New("netguard: 出站代理地址无法解析")
	}
	tr := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, MaxIdleConns: 4, IdleConnTimeout: 60 * time.Second}
	return &EgressResolver{base: u.Scheme + "://" + u.Host, hc: &http.Client{Transport: tr, Timeout: 8 * time.Second}}, nil
}

// LookupNetIP 实现 Resolver。network 只认 ip / ip4 / ip6。
func (e *EgressResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/_resolve?host="+url.QueryEscape(host), nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netguard: 经出站代理解析失败: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		IPs []string `json:"ips"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out) != nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var addrs []netip.Addr
	for _, s := range out.IPs {
		a, err := netip.ParseAddr(s)
		if err != nil {
			continue
		}
		a = a.Unmap()
		if (network == "ip4" && !a.Is4()) || (network == "ip6" && !a.Is6()) {
			continue
		}
		addrs = append(addrs, a)
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return addrs, nil
}

// LookupIPAddr 实现 Resolver。
func (e *EgressResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	as, err := e.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	out := make([]net.IPAddr, 0, len(as))
	for _, a := range as {
		out = append(out, net.IPAddr{IP: a.AsSlice(), Zone: a.Zone()})
	}
	return out, nil
}
