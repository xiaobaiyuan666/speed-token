package asset

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/platform/netguard"
)

// 自定义接口地址的第一层校验。真正的防线是上游出站代理在每次建连时校验（第二层），
// 这里让明显错误的输入尽早失败。回显给卖家的只有错误类别（AddrError.Category），不回显任何上游内容。

// 地址错误类别（给前端选文案用，对应「地址安全检查不通过时的提示」）。
const (
	AddrInvalid     = "invalid_url"        // 地址格式不对
	AddrSchemeHTTPS = "https_only"         // 只支持 https
	AddrUserinfo    = "userinfo_forbidden" // 不允许带用户名密码
	AddrQuery       = "query_forbidden"    // 不允许带查询串或片段
	AddrIPLiteral   = "ip_literal"         // 请填域名，不接受 IP
	AddrHostname    = "hostname_forbidden" // localhost、.local、.internal、单标签主机名
	AddrPort        = "port_forbidden"     // 端口不在允许范围内
	AddrResolve     = "resolve_failed"     // 无法解析
	AddrPrivate     = "private_address"    // 解析到内网或保留地址
	AddrPlatform    = "platform_address"   // 命中平台自己的出口 IP（防回环）
)

// AddrError 是地址校验失败。Message 是给卖家的固定中文文案。
type AddrError struct {
	Category string
	Message  string
}

func (e *AddrError) Error() string { return e.Message }

func addrErr(cat, msg string) *AddrError { return &AddrError{Category: cat, Message: msg} }

// Endpoint 是规范化并通过第一层校验的接口地址。
type Endpoint struct {
	BaseURL     string   // https://host[:port]/path（443 省略端口，路径去掉末尾 /）
	Host        string   // 小写、无末尾点
	Port        int      // 443 或允许列表里的端口
	ResolvedIPs []string // 预检时解析到的地址快照（仅排障与风控参考）
	Dev         bool     // 命中开发环境白名单（ST_DEV_UPSTREAM_HOSTS）
	DialAddr    string   // 开发环境白名单里的拨号地址覆盖（如 mockupstream:9100 在宿主机上是 127.0.0.1:19100）
}

// Resolver 解析主机名（测试可替换）。
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Checker 做地址规范化与第一层安全校验。
type Checker struct {
	Resolver     Resolver
	AllowedPorts []int        // 系统设置 allowed_ports，默认 [443]
	PlatformIPs  []netip.Addr // 平台自己的公网 IP：ST_EGRESS_PUBLIC_IPS + ST_PLATFORM_INGRESS_IPS
	// PlatformHosts 是平台自己的域名（小写，config.PlatformHostnames）：按名字拒绝，入口 IP 没配也挡得住回环
	PlatformHosts []string
	DevHosts      map[string]string // 开发环境白名单：host:port → 拨号地址（可为空串表示直接拨 host:port）
}

// ForbiddenIP 判断一个地址是否落在禁止网段（S2）。禁止网段清单与开发 fake-IP 放行在 platform/netguard，
// 与 verification、egress（上游出站代理）共用一份。
func ForbiddenIP(a netip.Addr) bool { return netguard.Forbidden(a) }

// looksLikeIP 识别各种 IP 字面量写法（十进制整数、十六进制、八进制、点分缩写、IPv6）。
func looksLikeIP(host string) bool {
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return true
	}
	if strings.Contains(host, ":") {
		return true
	}
	// 全部由数字、点、x 与十六进制字符组成且最后一段是数字或 0x 开头 → 按 inet_aton 可被解释为 IP
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	if last == "" {
		return false
	}
	isNum := func(s string) bool {
		if s == "" {
			return false
		}
		s = strings.ToLower(s)
		if strings.HasPrefix(s, "0x") {
			s = s[2:]
			if s == "" {
				return true
			}
			for _, c := range s {
				if !strings.ContainsRune("0123456789abcdef", c) {
					return false
				}
			}
			return true
		}
		for _, c := range s {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	if !isNum(last) {
		return false
	}
	for _, l := range labels {
		if !isNum(l) {
			return false
		}
	}
	return true
}

var hostLabel = func(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// Normalize 规范化接口地址并做第一层校验（不含 DNS）。
func (c *Checker) Normalize(raw string) (*Endpoint, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, addrErr(AddrInvalid, "接口地址格式不对")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, addrErr(AddrInvalid, "接口地址格式不对")
	}
	scheme := strings.ToLower(u.Scheme)
	if u.User != nil {
		return nil, addrErr(AddrUserinfo, "接口地址里不能带用户名或密码")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, addrErr(AddrQuery, "接口地址里不能带查询参数或 # 片段")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	portStr := u.Port()
	port := 443
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return nil, addrErr(AddrPort, "端口不在允许范围内")
		}
		port = p
	} else if scheme == "http" {
		port = 80
	}
	cleanPath := ""
	if u.Path != "" && u.Path != "/" {
		cleanPath = path.Clean("/" + strings.TrimLeft(u.EscapedPath(), "/"))
		if cleanPath == "/" {
			cleanPath = ""
		}
	}
	// 开发环境白名单：只看 host:port 完全一致，允许 http，不做 IP 与 DNS 校验
	if c.DevHosts != nil {
		if dial, ok := c.DevHosts[host+":"+strconv.Itoa(port)]; ok && (scheme == "http" || scheme == "https") {
			base := scheme + "://" + host + ":" + strconv.Itoa(port) + cleanPath
			return &Endpoint{BaseURL: base, Host: host, Port: port, Dev: true, DialAddr: dial}, nil
		}
	}
	if scheme != "https" {
		return nil, addrErr(AddrSchemeHTTPS, "只支持 https 地址")
	}
	if host == "" {
		return nil, addrErr(AddrInvalid, "接口地址格式不对")
	}
	if looksLikeIP(host) || strings.HasPrefix(u.Host, "[") {
		return nil, addrErr(AddrIPLiteral, "请填域名，不接受 IP 地址")
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 || len(host) > 253 {
		return nil, addrErr(AddrHostname, "请填完整的公网域名")
	}
	for _, l := range labels {
		if !hostLabel(l) {
			return nil, addrErr(AddrHostname, "域名格式不对（只支持字母、数字、连字符）")
		}
	}
	tld := labels[len(labels)-1]
	if host == "localhost" || tld == "localhost" || tld == "local" || tld == "internal" || tld == "lan" || tld == "home" ||
		tld == "corp" || tld == "intranet" || tld == "test" || tld == "invalid" || tld == "example" || tld == "arpa" {
		return nil, addrErr(AddrHostname, "不接受内网或保留域名")
	}
	allowed := c.AllowedPorts
	if len(allowed) == 0 {
		allowed = []int{443}
	}
	okPort := false
	for _, p := range allowed {
		if p == port {
			okPort = true
		}
	}
	if !okPort {
		return nil, addrErr(AddrPort, "端口不在允许范围内")
	}
	base := "https://" + host
	if port != 443 {
		base += ":" + strconv.Itoa(port)
	}
	return &Endpoint{BaseURL: base + cleanPath, Host: host, Port: port}, nil
}

// Check 规范化并解析主机名：A / AAAA 全部结果里任何一条落在禁止网段即拒绝（S2），命中平台出口 IP 也拒绝。
func (c *Checker) Check(ctx context.Context, raw string) (*Endpoint, error) {
	ep, err := c.Normalize(raw)
	if err != nil || ep.Dev {
		return ep, err
	}
	if IsPlatformHost(ep.Host, c.PlatformHosts) {
		return nil, addrErr(AddrPlatform, "该地址指向平台自己，不能上架")
	}
	res := c.Resolver
	if res == nil {
		res = netguard.DefaultResolver()
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := res.LookupIPAddr(rctx, ep.Host)
	if err != nil || len(addrs) == 0 {
		return nil, addrErr(AddrResolve, "无法解析该域名")
	}
	seen := map[string]bool{}
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			return nil, addrErr(AddrResolve, "无法解析该域名")
		}
		ip = ip.Unmap()
		if ForbiddenIP(ip) {
			return nil, addrErr(AddrPrivate, "该地址解析到内网或保留地址，不能上架")
		}
		for _, p := range c.PlatformIPs {
			if p == ip {
				return nil, addrErr(AddrPlatform, "该地址指向平台自己，不能上架")
			}
		}
		if s := ip.String(); !seen[s] {
			seen[s] = true
			ep.ResolvedIPs = append(ep.ResolvedIPs, s)
		}
	}
	return ep, nil
}

// IsPlatformHost 判断主机名是否平台自己的域名或其子域名。
func IsPlatformHost(host string, platform []string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, p := range platform {
		if p != "" && (host == p || strings.HasSuffix(host, "."+p)) {
			return true
		}
	}
	return false
}

// SameHost 判断两个规范化地址是否同一主机名（只改路径按换 Key 处理，换主机才重新判定来源）。
func SameHost(a, b *Endpoint) bool { return a.Host == b.Host }

// ---- 开发环境白名单 ----

// DevUpstreamEnv 是开发环境上游白名单的环境变量：逗号分隔的 host:port[=拨号地址]，只在 ST_ENV != prod 时生效。
// 默认 "mockupstream:9100=127.0.0.1:19100"：引擎在容器网络里按 http://mockupstream:9100 访问假上游，
// 宿主机上的 probe 进程做模型发现时改拨 127.0.0.1:19100。mockupstream:9443 是假上游的 TLS 监听，给配了卖家出站代理的资产用
// （egress 反代只连 https 上游）；那条链路经 egress 反代，不用拨号覆盖。
const DevUpstreamEnv = "ST_DEV_UPSTREAM_HOSTS"

const defaultDevUpstream = "mockupstream:9100=127.0.0.1:19100,mockupstream:9443=127.0.0.1:19443"

var (
	devHostsOnce sync.Once
	devHostsVal  map[string]string
)

// ParseDevHosts 解析白名单配置。
func ParseDevHosts(s string) map[string]string {
	out := map[string]string{}
	for _, item := range strings.Split(s, ",") {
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

func devHostsFromEnv() map[string]string {
	devHostsOnce.Do(func() {
		v, ok := os.LookupEnv(DevUpstreamEnv)
		if !ok {
			v = defaultDevUpstream
		}
		devHostsVal = ParseDevHosts(v)
	})
	return devHostsVal
}

// ErrNotDev 表示生产环境不接受开发白名单。
var ErrNotDev = errors.New("asset: 开发白名单只在非生产环境生效")
