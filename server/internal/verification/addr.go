package verification

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"speedtoken/server/internal/platform/netguard"
)

// 地址安全复查（S1、S2、S4）。asset 在提交时做第一次校验；验真开始时和每日地址复查时再查一次，
// 因为 DNS 解析结果会变（S9）。这里是本模块的最小本地实现，asset 导出同等能力后可改为调用它（README「跨模块需求」）。

// Resolver 解析主机名的全部 A / AAAA 记录。测试替换成固定结果。
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ForbiddenIP 判断一个地址是否落在禁止网段，或是平台自有公网 IP。禁止网段清单与开发 fake-IP 放行在 platform/netguard，
// 与 asset、egress（上游出站代理）共用一份。
func ForbiddenIP(a netip.Addr, platformIPs []netip.Addr) bool {
	return netguard.ForbiddenOrPlatform(a, platformIPs)
}

// AddrResult 是一次地址安全检查的结果。
type AddrResult struct {
	OK      bool     `json:"ok"`
	Reason  string   `json:"reason,omitempty"` // invalid_address / forbidden_ip / unreachable
	Host    string   `json:"host"`
	Port    int      `json:"port"`
	IPs     []string `json:"resolved_ips"`
	Elapsed int64    `json:"duration_ms"`
}

// AddrPolicy 是地址校验的参数。
type AddrPolicy struct {
	AllowedPorts []int
	PlatformIPs  []netip.Addr
	// PlatformHosts 是平台自己的域名（小写）：命中（含子域名）按 forbidden_ip 处理
	PlatformHosts []string
	Resolver      Resolver
	// DevHosts 是开发环境上游白名单（host:port，与 asset 的 ST_DEV_UPSTREAM_HOSTS 同一份配置）：命中的地址允许 http、
	// 跳过端口、IP 与 DNS 校验。只在非生产环境由 Service 填入。
	DevHosts map[string]string
}

// DevUpstreamEnv 与 asset.DevUpstreamEnv 相同（verification 不能 import asset：asset → verification）。
const DevUpstreamEnv = "ST_DEV_UPSTREAM_HOSTS"

const defaultDevUpstream = "mockupstream:9100=127.0.0.1:19100,mockupstream:9443=127.0.0.1:19443"

// devHostsFromEnv 解析开发白名单：逗号分隔的 host:port[=拨号地址]；未设置时默认放行 mockupstream:9100。
func devHostsFromEnv() map[string]string {
	v, ok := os.LookupEnv(DevUpstreamEnv)
	if !ok {
		v = defaultDevUpstream
	}
	out := map[string]string{}
	for _, item := range strings.Split(v, ",") {
		item = strings.TrimSpace(strings.ToLower(item))
		if item == "" {
			continue
		}
		hp, dial, _ := strings.Cut(item, "=")
		if _, _, err := net.SplitHostPort(hp); err != nil {
			continue
		}
		out[hp] = dial
	}
	return out
}

// devHost 判断地址是否命中开发白名单。
func devHost(raw string, dev map[string]string) (host string, port int, ok bool) {
	if len(dev) == 0 {
		return "", 0, false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", 0, false
	}
	host = strings.ToLower(u.Hostname())
	p := u.Port()
	if p == "" {
		p = "443"
		if u.Scheme == "http" {
			p = "80"
		}
	}
	if _, hit := dev[net.JoinHostPort(host, p)]; !hit {
		return "", 0, false
	}
	port, _ = strconv.Atoi(p)
	return host, port, true
}

// ValidateAddress 按 S1、S2 检查接口地址：只允许 https、端口在名单内、无用户名密码、主机名不是 IP 字面量、
// 全部解析结果都不在禁止网段。
func ValidateAddress(ctx context.Context, raw string, pol AddrPolicy) AddrResult {
	start := time.Now()
	res := AddrResult{}
	done := func(reason string) AddrResult {
		res.OK = reason == ""
		res.Reason = reason
		res.Elapsed = time.Since(start).Milliseconds()
		if res.IPs == nil {
			res.IPs = []string{}
		}
		return res
	}
	if h, p, ok := devHost(raw, pol.DevHosts); ok {
		res.Host, res.Port = h, p
		return done("")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return done(ReasonInvalidAddress)
	}
	host := strings.ToLower(u.Hostname())
	res.Host = host
	port := 443
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return done(ReasonInvalidAddress)
		}
		port = n
	}
	res.Port = port
	allowed := pol.AllowedPorts
	if len(allowed) == 0 {
		allowed = []int{443}
	}
	if !slices.Contains(allowed, port) {
		return done(ReasonInvalidAddress)
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return done(ReasonInvalidAddress) // 不接受 IP 字面量
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".") {
		return done(ReasonInvalidAddress)
	}
	for _, p := range pol.PlatformHosts {
		if p != "" && (host == p || strings.HasSuffix(host, "."+p)) {
			return done(ReasonForbiddenIP)
		}
	}
	r := pol.Resolver
	if r == nil {
		r = netguard.DefaultResolver()
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := r.LookupNetIP(rctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return done(ReasonUnreachable)
	}
	bad := false
	for _, a := range addrs {
		res.IPs = append(res.IPs, a.String())
		if ForbiddenIP(a, pol.PlatformIPs) {
			bad = true
		}
	}
	slices.Sort(res.IPs)
	if bad {
		return done(ReasonForbiddenIP)
	}
	return done("")
}

// ParsePlatformIPs 解析 ST_EGRESS_PUBLIC_IPS（逗号分隔）。
func ParsePlatformIPs(s string) []netip.Addr {
	var out []netip.Addr
	for _, p := range strings.Split(s, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(p)); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

// errForbiddenDial 表示建连时目标 IP 落在禁止网段（DNS 重绑定兜底）。
var errForbiddenDial = errors.New("verification: forbidden ip at dial")

// dialGuard 返回 net.Dialer.Control：按建连时实际要连的 IP 再查一次 S2，防止 ValidateAddress 之后 DNS 被重绑定。
func dialGuard(platformIPs []netip.Addr) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return errForbiddenDial
		}
		a, err := netip.ParseAddr(host)
		if err != nil || ForbiddenIP(a.Unmap(), platformIPs) {
			return errForbiddenDial
		}
		return nil
	}
}

// egressReasonHeader 与 egress.ReasonHeader 相同（verification 不 import egress）：egress 反代自己判的失败原因。
const egressReasonHeader = "X-St-Egress-Reason"

// newReverseClient 返回经 egress 反代访问配了卖家出站代理的资产的客户端：目标是平台内网的 egress，
// 不经上游出站代理、不做 IP 校验（安全检查在 egress），不跟随重定向。transport 非空时（测试）直接使用。
func newReverseClient(timeout time.Duration, transport http.RoundTripper) *http.Client {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		t.DisableKeepAlives = true
		t.ResponseHeaderTimeout = timeout
		transport = t
	}
	return &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// newDirectClient 返回 probe 直连卖家地址用的客户端：不跟随重定向；配置了上游出站代理时只经代理（S3），
// 由代理做 IP 校验；未配代理时在建连时按实际 IP 校验（dialGuard）。证书校验保持默认（S5）。transport 非空时（测试）直接使用。
func newDirectClient(proxy string, platformIPs []netip.Addr, timeout time.Duration, transport http.RoundTripper) *http.Client {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		d := &net.Dialer{Timeout: 10 * time.Second, Control: dialGuard(platformIPs)}
		if proxy != "" {
			if pu, err := url.Parse(proxy); err == nil && pu.Host != "" {
				t.Proxy = http.ProxyURL(pu)
				d.Control = nil // 本地看到的是代理地址；目标 IP 由代理校验
			}
		}
		t.DialContext = d.DialContext
		t.DisableKeepAlives = true
		t.ResponseHeaderTimeout = timeout
		transport = t
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
