// Package proxyaddr 是卖家出站代理地址的准入规则。
// asset（上架与换代理时校验）、verification（V0-2 与每日复查）、egress（建连前再校验一次）共用这一份，避免三处各写一份。
//
// 规则：
//   - scheme 只接受 http、https、socks5（socks5h 归一为 socks5：一律由代理做远端 DNS）；端口必填，只允许 80、443、1024～65535
//     （Policy.ExtraPorts 可追加）；不接受 path（除了单个 /）、query、fragment。
//   - 主机可以是 IP 字面量或域名；域名规则与上游地址一致：至少两段、只含字母数字连字符，拒绝 localhost、.local、.internal 等保留后缀。
//   - 用户名、密码各不超过 255 字节（RFC 1929 上限），都不能含 CR、LF，用户名不能含 ':'；有密码必须有用户名。
//   - Validate 解析全部 A / AAAA（IP 字面量直接取本身），逐个过 netguard.ForbiddenOrPlatform（禁止网段、平台出口与入口 IP），任何一个命中即拒绝。
//   - 开发白名单 Policy.DevHosts（ST_DEV_PROXY_HOSTS，只由 cmd / egress 在非生产时填入）：命中的主机跳过域名规则、解析与网段检查
//     （开发假代理 devproxy 是单标签名、容器私网地址；api 在宿主机上也解析不到它）。
//
// 错误信息是给卖家的固定中文文案，永远不回显输入原文（输入里可能有密码）。Addr.String() 永远不输出账号密码。
package proxyaddr

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/netguard"
)

// Scheme 是代理类型，取值与 enum.ProxyHTTP / ProxyHTTPS / ProxySOCKS5（assets.proxy_scheme）一致。
type Scheme int16

const (
	HTTP   Scheme = 1
	HTTPS  Scheme = 2
	SOCKS5 Scheme = 3
)

// Code 返回英文码（http / https / socks5），未知值返回空串。
func (s Scheme) Code() string {
	switch s {
	case HTTP:
		return "http"
	case HTTPS:
		return "https"
	case SOCKS5:
		return "socks5"
	}
	return ""
}

// ParseScheme 解析英文码（不区分大小写；socks5h 归一为 socks5）。
func ParseScheme(s string) (Scheme, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "http":
		return HTTP, true
	case "https":
		return HTTPS, true
	case "socks5", "socks5h":
		return SOCKS5, true
	}
	return 0, false
}

// 错误码（给 asset 转成 400 的 code 用）。
const (
	CodeInvalid   = "proxy_invalid"   // 格式不对（scheme、主机、账号密码）
	CodePort      = "proxy_port"      // 端口不允许
	CodeForbidden = "proxy_forbidden" // 解析到内网、保留地址或平台自己
	CodeResolve   = "proxy_resolve"   // 无法解析
)

// Error 是准入失败。Message 是给卖家的固定中文文案，不含输入原文。
type Error struct {
	Code    string
	Message string
	IP      netip.Addr // CodeForbidden 时命中的地址（只进日志与拒绝记录，不回显给卖家）
}

func (e *Error) Error() string { return e.Message }

func errf(code, msg string) *Error { return &Error{Code: code, Message: msg} }

// Addr 是规范化后的代理地址。User、Pass 是凭证，只在内存里使用；String() 不输出它们。
type Addr struct {
	Scheme Scheme
	Host   string // 小写域名或 IP 字面量（IPv6 不带方括号）
	Port   int
	User   string
	Pass   string
}

// HostPort 返回 host:port（IPv6 带方括号）。
func (a Addr) HostPort() string { return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) }

// HasAuth 报告是否配了账号。
func (a Addr) HasAuth() bool { return a.User != "" }

// String 返回脱敏形式 scheme://host:port，有账号时加「 (auth)」；永远不含账号密码。
func (a Addr) String() string {
	s := a.Scheme.Code() + "://" + a.HostPort()
	if a.HasAuth() {
		s += " (auth)"
	}
	return s
}

// URL 返回带凭证的代理 URL（只给 http.Transport.Proxy 用，不要打印）。
func (a Addr) URL() *url.URL {
	u := &url.URL{Scheme: a.Scheme.Code(), Host: a.HostPort()}
	if a.User != "" {
		if a.Pass != "" {
			u.User = url.UserPassword(a.User, a.Pass)
		} else {
			u.User = url.User(a.User)
		}
	}
	return u
}

// secretJSON 是封装进 sealbox 的明文（{scheme, host, port, user, pass}）。
type secretJSON struct {
	Scheme string `json:"scheme"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	User   string `json:"user,omitempty"`
	Pass   string `json:"pass,omitempty"`
}

// Secret 返回要封装的明文 JSON（调用方封装后清零）。
func (a Addr) Secret() ([]byte, error) {
	return json.Marshal(secretJSON{Scheme: a.Scheme.Code(), Host: a.Host, Port: a.Port, User: a.User, Pass: a.Pass})
}

// ParseSecret 解析解封后的明文 JSON，并按格式规则（不含解析与网段检查）复核一遍。
func ParseSecret(b []byte) (Addr, error) {
	var s secretJSON
	if err := json.Unmarshal(b, &s); err != nil {
		return Addr{}, errf(CodeInvalid, "代理配置格式不对")
	}
	sc, ok := ParseScheme(s.Scheme)
	if !ok {
		return Addr{}, errf(CodeInvalid, "代理类型只支持 http、https、socks5")
	}
	a := Addr{Scheme: sc, Host: strings.ToLower(s.Host), Port: s.Port, User: s.User, Pass: s.Pass}
	if err := checkCreds(a.User, a.Pass); err != nil {
		return Addr{}, err
	}
	if a.Host == "" || a.Port < 1 || a.Port > 65535 {
		return Addr{}, errf(CodeInvalid, "代理配置格式不对")
	}
	return a, nil
}

// SealAAD 是封装代理配置时绑定的附加数据：同一份密文挪到别的资产上解不开。assetExt 是对外 ID（ast_…）。
// api（封装）与 egress（解封）都用它，正式与待生效槽位共用（ApplyPendingChange 只搬列，不用重新封装）。
func SealAAD(assetExt string) []byte { return []byte("speedtoken-proxy-v1|" + assetExt) }

// Resolver 解析主机名的全部 A / AAAA（测试替换）。
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Policy 是准入参数。零值可用（只允许默认端口，用系统解析器，不放行任何开发主机）。
type Policy struct {
	PlatformIPs []netip.Addr    // 平台出口 IP（ST_EGRESS_PUBLIC_IPS）与入口 IP（ST_PLATFORM_INGRESS_IPS）
	ExtraPorts  []int           // 额外允许的端口
	DevHosts    map[string]bool // 开发白名单（主机名或 host:port，小写）；生产必须为 nil
	Resolver    Resolver
	Timeout     time.Duration // 解析超时，默认 5 秒
}

// ParseDevHosts 解析 ST_DEV_PROXY_HOSTS（逗号分隔的主机名或 host:port）。
func ParseDevHosts(s string) map[string]bool {
	out := map[string]bool{}
	for _, item := range strings.Split(s, ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			out[item] = true
		}
	}
	return out
}

// IsDev 报告地址是否命中开发白名单（按主机名或 host:port）。
func (p Policy) IsDev(a Addr) bool {
	if p.DevHosts == nil {
		return false
	}
	return p.DevHosts[a.Host] || p.DevHosts[strings.ToLower(a.HostPort())]
}

// Parse 解析 URL 形式的代理地址（scheme://[user[:pass]@]host:port[/]）。
func (p Policy) Parse(raw string) (Addr, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\t ") {
		return Addr{}, errf(CodeInvalid, "代理地址格式不对")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return Addr{}, errf(CodeInvalid, "代理地址格式不对，应为 类型://主机:端口")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return Addr{}, errf(CodeInvalid, "代理地址不能带查询串或片段")
	}
	if u.Path != "" && u.Path != "/" {
		return Addr{}, errf(CodeInvalid, "代理地址不能带路径")
	}
	if u.Port() == "" {
		return Addr{}, errf(CodePort, "代理地址必须写端口")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return Addr{}, errf(CodePort, "代理端口不对")
	}
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	return p.FromParts(u.Scheme, u.Hostname(), port, user, pass)
}

// FromParts 用分开填写的字段构造并规范化（界面分栏填写时用）。
func (p Policy) FromParts(scheme, host string, port int, user, pass string) (Addr, error) {
	sc, ok := ParseScheme(scheme)
	if !ok {
		return Addr{}, errf(CodeInvalid, "代理类型只支持 http、https、socks5")
	}
	if err := checkCreds(user, pass); err != nil {
		return Addr{}, err
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	a := Addr{Scheme: sc, Host: host, Port: port, User: user, Pass: pass}
	if host == "" {
		return Addr{}, errf(CodeInvalid, "请填写代理主机")
	}
	if port < 1 || port > 65535 {
		return Addr{}, errf(CodePort, "代理端口不对")
	}
	if p.IsDev(a) {
		return a, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return Addr{}, errf(CodeInvalid, "代理主机格式不对")
		}
		a.Host = ip.Unmap().String()
	} else if err := checkHostname(host); err != nil {
		return Addr{}, err
	}
	if !p.portAllowed(port) {
		return Addr{}, errf(CodePort, "代理端口只允许 80、443 或 1024～65535")
	}
	return a, nil
}

func (p Policy) portAllowed(port int) bool {
	if port == 80 || port == 443 || (port >= 1024 && port <= 65535) {
		return true
	}
	for _, x := range p.ExtraPorts {
		if x == port {
			return true
		}
	}
	return false
}

func checkCreds(user, pass string) *Error {
	if len(user) > 255 || len(pass) > 255 {
		return errf(CodeInvalid, "代理用户名和密码各不能超过 255 字节")
	}
	if strings.ContainsAny(user, "\r\n:") || strings.ContainsAny(pass, "\r\n") {
		return errf(CodeInvalid, "代理用户名不能含冒号或换行，密码不能含换行")
	}
	if user == "" && pass != "" {
		return errf(CodeInvalid, "填了代理密码就必须填用户名")
	}
	return nil
}

func hostLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// checkHostname 与 asset.Checker.Normalize 的域名规则一致。
func checkHostname(host string) *Error {
	labels := strings.Split(host, ".")
	if len(labels) < 2 || len(host) > 253 {
		return errf(CodeInvalid, "请填完整的公网域名或 IP")
	}
	for _, l := range labels {
		if !hostLabel(l) {
			return errf(CodeInvalid, "代理域名格式不对（只支持字母、数字、连字符）")
		}
	}
	switch labels[len(labels)-1] {
	case "localhost", "local", "internal", "lan", "home", "corp", "intranet", "test", "invalid", "example", "arpa":
		return errf(CodeInvalid, "不接受内网或保留域名")
	}
	return nil
}

// Validate 解析代理主机，全部地址逐个过禁止网段与平台 IP；返回去重后的地址（按解析顺序）。
// 开发白名单主机直接通过，返回空列表（由调用方按主机名拨号）。
func (p Policy) Validate(ctx context.Context, a Addr) ([]netip.Addr, error) {
	if p.IsDev(a) {
		return nil, nil
	}
	if ip, err := netip.ParseAddr(a.Host); err == nil {
		ip = ip.Unmap()
		if netguard.ForbiddenOrPlatform(ip, p.PlatformIPs) {
			return nil, &Error{Code: CodeForbidden, Message: "代理地址指向内网、保留地址或平台自己，不能使用", IP: ip}
		}
		return []netip.Addr{ip}, nil
	}
	res := p.Resolver
	if res == nil {
		res = netguard.DefaultResolver()
	}
	to := p.Timeout
	if to <= 0 {
		to = 5 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	addrs, err := res.LookupNetIP(rctx, "ip", a.Host)
	if err != nil || len(addrs) == 0 {
		return nil, errf(CodeResolve, "无法解析代理域名")
	}
	seen := map[netip.Addr]bool{}
	var out []netip.Addr
	for _, ip := range addrs {
		ip = ip.WithZone("").Unmap()
		if netguard.ForbiddenOrPlatform(ip, p.PlatformIPs) {
			return nil, &Error{Code: CodeForbidden, Message: "代理地址解析到内网、保留地址或平台自己，不能使用", IP: ip}
		}
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out, nil
}

// ---- egress 反代地址（配了代理的资产，LiteLLM / probe / worker 把请求明文发给 egress 的 /x/<资产>/<槽位>/<上游路径>） ----

// 反代槽位（与 egress.SlotFormal / SlotPending 同值；egress 不被业务包 import，这里另写一份）。
const (
	SlotFormal  = "f" // 正式流量（正式配置）
	SlotPending = "p" // 待生效变更的验真流量
)

// 槽位段：反代路径 /x/<资产>/<槽位段>/<上游路径> 里的槽位段写成「槽位字母 + 路由版本号」，如 f3、p1234567：
//   - f 的版本号是 assets.proxy_rev（正式代理或正式地址每变一次加一）；
//   - p 的版本号是 assets.pending_version_id（每次待生效变更唯一，放弃后再提交也不会重复）。
// 版本号写在地址里（LiteLLM 的 api_base、probe / worker 的请求地址），egress 按 (资产, 槽位, 版本号) 精确查路由，
// 缓存里没有就补拉一次路由表；所以旧地址不会被新路由「顶替」，新地址也不会命中旧路由。只有字母、不带版本号的旧写法取该槽位最新的一条。

// SlotSegment 拼槽位段：slot + 版本号（rev < 0 时只写字母，兼容旧写法）。
func SlotSegment(slot string, rev int64) string {
	if rev < 0 {
		return slot
	}
	return slot + strconv.FormatInt(rev, 10)
}

// ParseSlotSegment 解析槽位段：返回槽位字母与版本号（不带版本号时为 -1）。只接受 f / p 开头、后跟至多 18 位十进制数字。
func ParseSlotSegment(seg string) (slot string, rev int64, ok bool) {
	if seg == "" {
		return "", 0, false
	}
	slot = seg[:1]
	if slot != SlotFormal && slot != SlotPending {
		return "", 0, false
	}
	num := seg[1:]
	if num == "" {
		return slot, -1, true
	}
	if len(num) > 18 {
		return "", 0, false
	}
	for i := 0; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return "", 0, false
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil {
		return "", 0, false
	}
	return slot, n, true
}

// ReversePrefix 返回反代前缀 base + /x/<资产>/<槽位><版本号>（base 去掉末尾 /）。base 为空返回空串。
func ReversePrefix(base, assetExt, slot string, rev int64) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	return base + "/x/" + assetExt + "/" + SlotSegment(slot, rev)
}

// ViaReverse 把上游 URL 改写为经反代的 URL：prefix + 上游的路径（保留转义形式）与查询串。
// 上游的 scheme、主机、端口由 egress 路由表决定（不在 URL 里），所以这里丢弃。
func ViaReverse(prefix, upstream string) (string, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" {
		return "", errf(CodeInvalid, "上游地址格式不对")
	}
	out := strings.TrimRight(prefix, "/") + u.EscapedPath()
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out, nil
}
