// Package egress 是上游出站代理：LiteLLM 与 probe 访问卖家上游的唯一出口。
//
// 规则（每一次建连都校验，上游 3xx 跳转后的新连接同样经过这里）：
//   - 只放行业务层登记过的主机（asset 的 GET /internal/egress/allowlist：在册资产 base_host、待生效新地址、24 小时内的草稿主机、
//     官方端点表），名单定时拉取并缓存；名单未命中时立即补拉一次（最小间隔 1 秒），快速上架第一步刚建的草稿也能马上探测。
//   - 只接受 CONNECT host:443（或系统设置 allowed_ports 里、且与名单登记端口一致的端口）；只建隧道，不解密 TLS。
//   - 明文 HTTP 代理请求一律拒绝，只有开发环境白名单主机（ST_DEV_UPSTREAM_HOSTS，如 mockupstream:9100）例外。
//   - 代理自己解析域名，A / AAAA 全部结果逐个查禁止网段（platform/netguard，与 asset、verification 同一份）与平台出口 IP，
//     任何一个命中即拒绝；然后按校验过的 IP 字面量拨号（不再按域名解析，DNS 重绑定无效），拨号回调里再查一次。
//   - 拒绝记录写 risk 的 egress_denied_logs（表契约：host、port、ip、reason、asset_id、listing_id、created_at）。
//   - 超时：建连 5 秒；隧道空闲（双向都无字节）120 秒断开；单条隧道最长 T_MAX + 30 秒、下行字节上限 64MB（软上限：
//     LiteLLM 连接池会复用同一条隧道跑多个请求，到软上限后只在「一个响应刚收完、上游安静 DrainQuiet」的请求间隙断开，
//     不在请求中途掐；硬上限 = 软上限再加一个 T_MAX + 30 秒 / 4 倍字节，到了无条件断开）；
//     全局并发与每个目的主机的并发上限。访问日志只记目的主机、IP、字节数、时长、结论，不记请求内容（CONNECT 下本来也看不到）。
package egress

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/platform/netguard"
)

// 拒绝原因（egress_denied_logs.reason，管理端原样展示）。
const (
	ReasonHostNotAllowed  = "host_not_allowed"      // 主机不在登记名单
	ReasonPortNotAllowed  = "port_not_allowed"      // 端口不在允许列表，或与名单登记端口不一致
	ReasonForbiddenIP     = "forbidden_ip"          // 解析结果（或 IP 字面量）落在禁止网段 / 平台出口 IP
	ReasonPlainHTTP       = "plain_http"            // 明文 HTTP 代理请求（只有开发白名单主机可用）
	ReasonResolveFailed   = "resolve_failed"        // 无法解析
	ReasonBadRequest      = "bad_request"           // 目标格式不对
	ReasonAllowlistFailed = "allowlist_unavailable" // 从未成功拉到名单（失败即拒绝）
)

// Resolver 解析主机名的全部 A / AAAA 记录（测试替换）。
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// HostList 是登记主机名单。
type HostList interface {
	// Allowed 报告 host:port 是否登记（port 为 0 表示任意端口）；loaded 为 false 表示名单从未成功加载。
	Allowed(ctx context.Context, host string, port int) (ok, loaded bool)
}

// Denial 是一次拒绝。
type Denial struct {
	Time   time.Time
	Host   string
	Port   int
	IP     netip.Addr // 无则 !IsValid()
	Reason string
	Client string
	// AssetID 是反代模式下路由里的资产（直接写 egress_denied_logs.asset_id）；CONNECT 模式为 0，按 host 尽力关联。
	AssetID int64
	// Slot、Rev 是反代模式下的槽位（f / p）与路由版本号（f：proxy_rev；p：pending_version_id；路径没带版本号时为 -1），
	// 写进 egress_denied_logs.route_slot / route_rev，资产详情按它们把失败算到对应的代理名下。CONNECT 模式 Slot 为空。
	Slot string
	Rev  int64
}

// Options 是代理参数。零值字段取默认值。
type Options struct {
	Hosts        HostList
	AllowedPorts func(ctx context.Context) []int // 额外允许的端口（系统设置 allowed_ports）；443 恒允许
	PlatformIPs  []netip.Addr                    // ST_EGRESS_PUBLIC_IPS
	DevHosts     map[string]string               // 开发白名单 host:port → 拨号地址（空串直接拨 host:port）；生产必须为 nil
	// OpenHosts 为真时不看登记名单：任意公网主机、任意端口都可 CONNECT（含公网 IP 字面量），A / AAAA 全部结果照样逐个查
	// 禁止网段与平台 IP，按校验过的 IP 拨号。只给买家 Webhook 出口用（ST_EGRESS_WEBHOOK_LISTEN）：
	// worker 不在能出公网的网络上，经它投递；SSRF 检查在这里做（客户端用代理后本地拨号检查只能看到代理地址）。明文 HTTP 一律拒绝。
	OpenHosts bool
	Resolver  Resolver

	ConnectTimeout time.Duration // 建连，默认 5 秒
	IdleTimeout    time.Duration // 隧道双向空闲，默认 120 秒
	MaxLifetime    time.Duration // 单条隧道软上限时长，默认 630 秒（T_MAX + 30）；过了之后在请求间隙断开
	MaxDownBytes   int64         // 单条隧道下行软上限，默认 64MB；超过后在请求间隙断开
	// HardLifetime 是单条隧道无条件断开的时长，默认 2 × MaxLifetime（软上限后再留一个完整请求的时间）。
	HardLifetime time.Duration
	// MaxDownBytesHard 是单条隧道无条件断开的下行字节数，默认 4 × MaxDownBytes。
	MaxDownBytesHard int64
	// DrainQuiet 是到软上限后判定「请求间隙」的静默时长：最后一次有字节是上游→客户端（响应已收完）且之后双向安静这么久，
	// 就断开隧道（客户端连接池会新建连接重试下一个请求）。默认 3 秒。
	DrainQuiet time.Duration
	MaxConns   int // 全局并发，默认 4096
	MaxPerHost int // 每个目的主机并发，默认 1024（压测：64 时单个卖家 100 路流式就回 503）

	OnDeny func(Denial)
	Log    *slog.Logger

	// dialIP 按校验过的 IP 拨号（测试替换）；默认 net.Dialer + Control 再查一次禁止网段。
	dialIP func(ctx context.Context, ip netip.Addr, port int) (net.Conn, error)
	// dialDev 拨开发白名单地址（测试替换）。
	dialDev func(ctx context.Context, addr string) (net.Conn, error)
}

// Proxy 是 http.Handler：CONNECT 建隧道；绝对 URI 的明文请求只给开发白名单主机。
type Proxy struct {
	o       Options
	sem     chan struct{}
	mu      sync.Mutex
	perHost map[string]int
	devRP   *httputil.ReverseProxy
	stats   struct{ allowed, denied, active atomic.Int64 }
}

// New 构造代理。
func New(o Options) *Proxy {
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = 5 * time.Second
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 120 * time.Second
	}
	if o.MaxLifetime <= 0 {
		o.MaxLifetime = 630 * time.Second
	}
	if o.MaxDownBytes <= 0 {
		o.MaxDownBytes = 64 << 20
	}
	if o.HardLifetime < o.MaxLifetime {
		o.HardLifetime = 2 * o.MaxLifetime
	}
	if o.MaxDownBytesHard < o.MaxDownBytes {
		o.MaxDownBytesHard = 4 * o.MaxDownBytes
	}
	if o.DrainQuiet <= 0 {
		o.DrainQuiet = 3 * time.Second
	}
	if o.MaxConns <= 0 {
		o.MaxConns = 4096
	}
	if o.MaxPerHost <= 0 {
		o.MaxPerHost = 1024
	}
	if o.Resolver == nil {
		o.Resolver = net.DefaultResolver
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	p := &Proxy{o: o, sem: make(chan struct{}, o.MaxConns), perHost: map[string]int{}}
	if p.o.dialIP == nil {
		p.o.dialIP = p.defaultDialIP
	}
	if p.o.dialDev == nil {
		d := &net.Dialer{Timeout: o.ConnectTimeout}
		p.o.dialDev = func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }
	}
	p.devRP = p.newDevReverseProxy()
	return p
}

// Stats 返回累计放行、拒绝次数与当前活动连接数。
func (p *Proxy) Stats() (allowed, denied, active int64) {
	return p.stats.allowed.Load(), p.stats.denied.Load(), p.stats.active.Load()
}

var errForbiddenDial = errors.New("egress: forbidden ip at dial")

func (p *Proxy) defaultDialIP(ctx context.Context, ip netip.Addr, port int) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: p.o.ConnectTimeout,
		// 拨号回调里按即将连接的那个 IP 再查一次（与校验用的是同一个 IP，不会再解析域名）
		Control: func(_, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return errForbiddenDial
			}
			a, err := netip.ParseAddr(h)
			if err != nil || netguard.ForbiddenOrPlatform(a.Unmap(), p.o.PlatformIPs) {
				return errForbiddenDial
			}
			return nil
		},
	}
	return d.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, uint16(port)).String())
}

// target 是一次校验通过的目的地。
type target struct {
	host  string
	port  int
	ips   []netip.Addr // 已校验的 IP（按解析顺序）；dev 时为空
	dev   string       // 开发白名单的拨号地址（dev 为真时有效）
	isDev bool
}

// decision 是校验结论。
type decision struct {
	t      target
	reason string
	ip     netip.Addr // 拒绝时命中的 IP
}

// check 按规则校验 host:port。plain 为真表示明文 HTTP 代理请求。
func (p *Proxy) check(ctx context.Context, host string, port int, plain bool) decision {
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	d := decision{t: target{host: host, port: port}}
	if host == "" || port < 1 || port > 65535 {
		d.reason = ReasonBadRequest
		return d
	}
	// IP 字面量从不在名单里；落在禁止网段的单独标出（上游 302 到元数据地址就是这一类）
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.WithZone("").Unmap()
		d.ip = a
		if netguard.ForbiddenOrPlatform(a, p.o.PlatformIPs) {
			d.reason = ReasonForbiddenIP
		} else if p.o.OpenHosts && !plain {
			d.t.ips = []netip.Addr{a} // Webhook 出口：公网 IP 字面量照样放行（已查过禁止网段）
		} else {
			d.reason = ReasonHostNotAllowed
		}
		return d
	}
	if p.o.OpenHosts {
		if plain {
			d.reason = ReasonPlainHTTP
			return d
		}
		return p.resolveChecked(ctx, d)
	}
	// 开发白名单（只在非生产由 cmd 填入）：允许明文 HTTP、跳过 IP 校验（mockupstream 在容器网络里是私网地址）
	if p.o.DevHosts != nil {
		if dial, ok := p.o.DevHosts[net.JoinHostPort(host, strconv.Itoa(port))]; ok {
			d.t.isDev = true
			d.t.dev = dial
			if dial == "" {
				d.t.dev = net.JoinHostPort(host, strconv.Itoa(port))
			}
			return d
		}
	}
	if p.o.Hosts == nil {
		d.reason = ReasonAllowlistFailed
		return d
	}
	ok, loaded := p.o.Hosts.Allowed(ctx, host, port)
	if !loaded {
		d.reason = ReasonAllowlistFailed
		return d
	}
	if plain {
		// 明文请求：登记主机（任意端口）按 plain_http 拒，名单外按 host_not_allowed 拒
		if hostOnly, _ := p.o.Hosts.Allowed(ctx, host, 0); ok || hostOnly {
			d.reason = ReasonPlainHTTP
		} else {
			d.reason = ReasonHostNotAllowed
		}
		return d
	}
	if !ok {
		// 主机登记了但端口不一致按端口拒绝，便于排查
		if hostOnly, _ := p.o.Hosts.Allowed(ctx, host, 0); hostOnly {
			d.reason = ReasonPortNotAllowed
		} else {
			d.reason = ReasonHostNotAllowed
		}
		return d
	}
	if !p.portAllowed(ctx, port) {
		d.reason = ReasonPortNotAllowed
		return d
	}
	return p.resolveChecked(ctx, d)
}

// resolveChecked 解析 d.t.host 的全部 A / AAAA，任何一个落在禁止网段或平台 IP 即拒绝；通过的 IP 记进 d.t.ips。
func (p *Proxy) resolveChecked(ctx context.Context, d decision) decision {
	host := d.t.host
	rctx, cancel := context.WithTimeout(ctx, p.o.ConnectTimeout)
	defer cancel()
	addrs, err := p.o.Resolver.LookupNetIP(rctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		d.reason = ReasonResolveFailed
		return d
	}
	seen := map[netip.Addr]bool{}
	for _, a := range addrs {
		// IPv4 映射的 IPv6 按其 IPv4 判定（解析库可能把 A 记录返回成 ::ffff:a.b.c.d）
		a = a.WithZone("").Unmap()
		if netguard.ForbiddenOrPlatform(a, p.o.PlatformIPs) {
			d.reason = ReasonForbiddenIP
			d.ip = a
			return d
		}
		if !seen[a] {
			seen[a] = true
			d.t.ips = append(d.t.ips, a)
		}
	}
	return d
}

func (p *Proxy) portAllowed(ctx context.Context, port int) bool {
	if port == 443 {
		return true
	}
	if p.o.AllowedPorts == nil {
		return false
	}
	return slices.Contains(p.o.AllowedPorts(ctx), port)
}

// acquire 占用全局与目的主机的并发名额。
func (p *Proxy) acquire(host string, active prometheus.Gauge) (release func(), ok bool) {
	select {
	case p.sem <- struct{}{}:
	default:
		return nil, false
	}
	p.mu.Lock()
	if p.perHost[host] >= p.o.MaxPerHost {
		p.mu.Unlock()
		<-p.sem
		return nil, false
	}
	p.perHost[host]++
	p.mu.Unlock()
	p.stats.active.Add(1)
	active.Inc()
	return func() {
		p.stats.active.Add(-1)
		active.Dec()
		p.mu.Lock()
		if p.perHost[host]--; p.perHost[host] <= 0 {
			delete(p.perHost, host)
		}
		p.mu.Unlock()
		<-p.sem
	}, true
}

// dial 连接校验过的目的地：按 IP 逐个尝试，不再按域名解析。
func (p *Proxy) dial(ctx context.Context, t target) (net.Conn, netip.Addr, error) {
	if t.isDev {
		c, err := p.o.dialDev(ctx, t.dev)
		return c, netip.Addr{}, err
	}
	var last error
	for _, ip := range t.ips {
		c, err := p.o.dialIP(ctx, ip, t.port)
		if err == nil {
			return c, ip, nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	if last == nil {
		last = errors.New("egress: no address")
	}
	return nil, netip.Addr{}, last
}

func (p *Proxy) deny(r *http.Request, d decision, method string, start time.Time) {
	p.stats.denied.Add(1)
	countRequest(modeOf(method), "denied", d.reason)
	p.o.Log.Warn("egress denied", "method", method, "host", d.t.host, "port", d.t.port, "ip", ipStr(d.ip),
		"reason", d.reason, "client", clientIP(r), "duration_ms", time.Since(start).Milliseconds())
	if p.o.OnDeny != nil {
		p.o.OnDeny(Denial{Time: time.Now().UTC(), Host: d.t.host, Port: d.t.port, IP: d.ip, Reason: d.reason, Client: clientIP(r)})
	}
}

func ipStr(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// ServeHTTP 分派 CONNECT 与明文代理请求；其他请求（非代理形式）只回健康检查。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	if r.URL.IsAbs() || r.URL.Host != "" {
		p.servePlain(w, r)
		return
	}
	if r.URL.Path == "/_resolve" && r.Method == http.MethodGet {
		p.serveResolve(w, r)
		return
	}
	if r.URL.Path == "/healthz" {
		a, d, act := p.Stats()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"allowed":%d,"denied":%d,"active":%d}`, a, d, act)
		return
	}
	http.Error(w, "egress proxy", http.StatusNotFound)
}

func splitTarget(hostport string, defPort int) (string, int, bool) {
	h, ps, err := net.SplitHostPort(hostport)
	if err != nil {
		if defPort == 0 || strings.Contains(hostport, ":") && !strings.HasPrefix(hostport, "[") {
			return "", 0, false
		}
		return strings.Trim(hostport, "[]"), defPort, hostport != ""
	}
	n, err := strconv.Atoi(ps)
	if err != nil {
		return "", 0, false
	}
	return h, n, true
}

func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	host, port, ok := splitTarget(r.Host, 0)
	if !ok {
		p.deny(r, decision{t: target{host: r.Host}, reason: ReasonBadRequest}, "CONNECT", start)
		http.Error(w, "bad CONNECT target", http.StatusBadRequest)
		return
	}
	d := p.check(r.Context(), host, port, false)
	if d.reason != "" {
		p.deny(r, d, "CONNECT", start)
		http.Error(w, "egress denied: "+d.reason, http.StatusForbidden)
		return
	}
	release, ok := p.acquire(d.t.host, activeConnect)
	if !ok {
		countRequest(modeConnect, "busy", "")
		p.o.Log.Warn("egress busy", "method", "CONNECT", "host", d.t.host, "port", d.t.port)
		http.Error(w, "egress busy", http.StatusServiceUnavailable)
		return
	}
	defer release()
	dctx, cancel := context.WithTimeout(r.Context(), p.o.ConnectTimeout)
	up, ip, err := p.dial(dctx, d.t)
	cancel()
	if err != nil {
		p.o.Log.Warn("egress dial failed", "method", "CONNECT", "host", d.t.host, "port", d.t.port, "err", err,
			"duration_ms", time.Since(start).Milliseconds())
		if errors.Is(err, errForbiddenDial) {
			d.reason, d.ip = ReasonForbiddenIP, ip
			p.deny(r, d, "CONNECT", start)
			http.Error(w, "egress denied: "+d.reason, http.StatusForbidden)
			return
		}
		countRequest(modeConnect, "dial_failed", "")
		http.Error(w, "egress: upstream unreachable", http.StatusBadGateway)
		return
	}
	defer up.Close()
	hj, ok := w.(http.Hijacker)
	if !ok {
		countRequest(modeConnect, "error", "")
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	cl, brw, err := hj.Hijack()
	if err != nil {
		countRequest(modeConnect, "error", "")
		return
	}
	defer cl.Close()
	if _, err := cl.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	p.stats.allowed.Add(1)
	countRequest(modeConnect, "allowed", "")
	upB, downB, why := p.tunnel(cl, brw.Reader, up)
	addBytes(bytesConnectUp, upB)
	addBytes(bytesConnectDown, downB)
	p.o.Log.Info("egress tunnel", "host", d.t.host, "port", d.t.port, "ip", ipStr(ip), "dev", d.t.isDev, "client", clientIP(r),
		"bytes_up", upB, "bytes_down", downB, "duration_ms", time.Since(start).Milliseconds(), "end", why)
}

// tunnel 双向转发。空闲按「双向都没有字节」计时。
//
// 时长与下行字节分软、硬两档。LiteLLM 的连接池会把一条 CONNECT 隧道复用给多个请求，
// 原来到 630 秒 / 64MB 就立即断开，会掐断正在进行的流式响应（买家请求失败、算到卖家头上）。现在到软上限后只在
// 「最后一次有字节是上游→客户端（响应收完）且双向安静 DrainQuiet」时断开——请求刚发出、等首字（最后是客户端→上游）
// 时不断；硬上限到了无条件断开（防卖家无限下发）。
func (p *Proxy) tunnel(client net.Conn, buffered *bufio.Reader, up net.Conn) (upBytes, downBytes int64, why string) {
	start := time.Now()
	soft := start.Add(p.o.MaxLifetime)
	hard := start.Add(p.o.HardLifetime)
	var lastUp, lastDown, downCnt atomic.Int64
	lastUp.Store(start.UnixNano())
	var once sync.Once
	var reason atomic.Value
	reason.Store("eof")
	closeBoth := func(r string) {
		once.Do(func() {
			reason.Store(r)
			_ = client.Close()
			_ = up.Close()
		})
	}
	tick := p.o.IdleTimeout / 4
	if tick > 5*time.Second {
		tick = 5 * time.Second
	}
	if tick <= 0 {
		tick = time.Second
	}
	drainTick := p.o.DrainQuiet / 2
	if drainTick < 20*time.Millisecond {
		drainTick = 20 * time.Millisecond
	}
	// draining 返回到了哪个软上限（空串表示都没到）。
	draining := func(now time.Time) string {
		if now.After(soft) {
			return "max_lifetime"
		}
		if downCnt.Load() > p.o.MaxDownBytes {
			return "down_limit"
		}
		return ""
	}
	// betweenRequests：最后一次有字节是下行（响应已收完），且之后双向安静 DrainQuiet。
	betweenRequests := func(now time.Time) bool {
		d := lastDown.Load()
		return d > lastUp.Load() && now.Sub(time.Unix(0, d)) >= p.o.DrainQuiet
	}
	pump := func(dst net.Conn, src io.Reader, srcConn net.Conn, down bool, counter *int64) {
		buf := make([]byte, 32<<10)
		for {
			now := time.Now()
			if now.After(hard) {
				closeBoth("max_lifetime")
				return
			}
			step := tick
			if r := draining(now); r != "" {
				if betweenRequests(now) {
					closeBoth(r)
					return
				}
				step = min(step, drainTick)
			}
			next := now.Add(step)
			if next.After(hard) {
				next = hard
			}
			_ = srcConn.SetReadDeadline(next)
			n, err := src.Read(buf)
			if n > 0 {
				ts := time.Now().UnixNano()
				*counter += int64(n)
				if down {
					lastDown.Store(ts)
					if downCnt.Add(int64(n)) > p.o.MaxDownBytesHard {
						closeBoth("down_limit")
						return
					}
				} else {
					lastUp.Store(ts)
				}
				if _, werr := dst.Write(buf[:n]); werr != nil {
					closeBoth("write_error")
					return
				}
			}
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					last := max(lastUp.Load(), lastDown.Load())
					if time.Since(time.Unix(0, last)) >= p.o.IdleTimeout {
						closeBoth("idle")
						return
					}
					continue
				}
				// 一侧读完：半关闭另一侧的写，等对向结束
				if cw, ok := dst.(interface{ CloseWrite() error }); ok && errors.Is(err, io.EOF) {
					_ = cw.CloseWrite()
					return
				}
				closeBoth("eof")
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	var src io.Reader = client
	if buffered != nil && buffered.Buffered() > 0 {
		src = io.MultiReader(io.LimitReader(buffered, int64(buffered.Buffered())), client)
	}
	go func() { defer wg.Done(); pump(up, src, client, false, &upBytes) }()
	go func() { defer wg.Done(); pump(client, up, up, true, &downBytes) }()
	wg.Wait()
	closeBoth("eof")
	return upBytes, downBytes, reason.Load().(string)
}

// ---- 明文 HTTP（只给开发白名单主机） ----

type devTargetKey struct{}

func (p *Proxy) newDevReverseProxy() *httputil.ReverseProxy {
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			t, _ := ctx.Value(devTargetKey{}).(target)
			if !t.isDev {
				return nil, errors.New("egress: no validated target")
			}
			c, _, err := p.dial(ctx, t)
			return c, err
		},
		MaxIdleConns:          64,
		IdleConnTimeout:       p.o.IdleTimeout,
		ResponseHeaderTimeout: p.o.MaxLifetime,
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.Header.Del("Proxy-Authorization")
			pr.Out.Header.Del("Proxy-Connection")
		},
		Transport:     tr,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.o.Log.Warn("egress plain upstream error", "host", r.URL.Host, "err", err)
			drainBeforeError(w, r)
			http.Error(w, "egress: upstream unreachable", http.StatusBadGateway)
		},
	}
}

func (p *Proxy) servePlain(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if !strings.EqualFold(r.URL.Scheme, "http") {
		p.deny(r, decision{t: target{host: r.URL.Hostname()}, reason: ReasonBadRequest}, r.Method, start)
		http.Error(w, "egress denied: "+ReasonBadRequest, http.StatusForbidden)
		return
	}
	host, port, ok := splitTarget(r.URL.Host, 80)
	if !ok {
		p.deny(r, decision{t: target{host: r.URL.Host}, reason: ReasonBadRequest}, r.Method, start)
		http.Error(w, "egress denied: "+ReasonBadRequest, http.StatusForbidden)
		return
	}
	d := p.check(r.Context(), host, port, true)
	if d.reason == "" && !d.t.isDev {
		d.reason = ReasonPlainHTTP
	}
	if d.reason != "" {
		p.deny(r, d, r.Method, start)
		http.Error(w, "egress denied: "+d.reason, http.StatusForbidden)
		return
	}
	release, ok := p.acquire(d.t.host, activePlain)
	if !ok {
		countRequest(modePlain, "busy", "")
		http.Error(w, "egress busy", http.StatusServiceUnavailable)
		return
	}
	defer release()
	p.stats.allowed.Add(1)
	countRequest(modePlain, "allowed", "")
	ctx, cancel := context.WithTimeout(context.WithValue(withOrigBody(r), devTargetKey{}, d.t), p.o.MaxLifetime)
	defer cancel()
	// 全双工：写响应头时不让 http.Server 自己读掉并关闭请求正文。否则上游读完正文就开始回流式响应时，
	// 出站 Transport 的写协程还要再读一次正文确认没有多余字节，读到「已关闭」即判请求写失败、关掉上游连接，
	// 正在转发的流式响应被截断（压测 0.1%～0.7%，日志 "read error during body copy ... use of closed network connection"）。
	// 正文由 Transport 读完；处理器返回后 http.Server 照常收尾。
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		p.o.Log.Warn("egress plain full duplex unsupported", "err", err)
	}
	cw := &countWriter{ResponseWriter: w}
	p.devRP.ServeHTTP(cw, proxyRequest(r, ctx))
	drainAfterProxy(cw, r)
	addBytes(bytesPlainDown, cw.n)
	p.o.Log.Info("egress plain", "method", r.Method, "host", d.t.host, "port", d.t.port, "dev", true, "client", clientIP(r),
		"status", cw.status, "bytes_down", cw.n, "duration_ms", time.Since(start).Milliseconds())
}

// ---- 全双工下处理器返回前读完请求正文 ----
//
// EnableFullDuplex 之后 http.Server 不再在写响应头前替处理器读掉请求正文（server.go chunkWriter.writeHeader 的丢弃分支
// 在 fullDuplex 时跳过），而 httputil.ReverseProxy 给出站请求包了 noopCloseReader，Transport 连上游失败时根本没读正文。
// 处理器返回后 finishRequest 的顺序是：先 abortPendingRead（此时没有后台读，什么也不做）→ 再 reqBody.Close()，
// Close 把剩余正文读到 EOF，EOF 触发 onHitEOF → startBackgroundRead（inRead=true，后台协程等下一个请求的首字节）；
// 随后 serve 循环为下一个请求 Peek → connReader.Read 发现 inRead → panic("invalid concurrent Body.Read call")。
// net/http 兜住 panic 并断开这条连接（客户端 keep-alive 连接被打断）。实测：卖家代理宕机时每笔失败请求各 panic 一次。
// 修法：处理器返回前自己把剩余正文读到 EOF，后台读在处理器内启动，finishRequest 的 abortPendingRead 能收掉它。
// 读不完（超上限或出错）时：还没写响应头就加 Connection: close（不复用连接，不会走到 Peek）；
// 已写响应头的（上游没读完正文就回了响应）读剩余部分，读失败时把读截止时间留在过去，Close 立即失败、不会读到 EOF。

const (
	drainTimeout    = 10 * time.Second
	drainErrorLimit = 256 << 10 // 与 net/http maxPostHandlerReadBytes 一致
	drainAfterLimit = 64 << 20  // 已写响应头时的上限；正文只来自内网 LiteLLM / probe / worker
)

// origBodyKey 存处理器收到的原始请求正文：ReverseProxy 交给 ErrorHandler 的是出站请求，
// 正文是已被关闭的 noopCloseReader，读不了，只能从这里拿原始正文。
type origBodyKey struct{}

// proxyRequest 是交给 httputil.ReverseProxy 的请求：浅拷贝 r，正文换成 noCloseBody。
// Go 1.27 起 ReverseProxy 在处理请求时 defer 关闭出站请求正文（防止处理器返回后还有协程读正文），
// Transport 在请求失败或结束时也会关它；出站正文与原始正文原本是同一个对象，关掉后 drainBeforeError / drainAfterProxy
// 读不到 EOF（「invalid Read on closed Body」），只能回 Connection: close，keep-alive 连接不再复用。
// 包一层后，关闭只让 ReverseProxy / Transport 这一侧停止读取，原始正文留给本处理器读掉，仍由 http.Server 在处理器返回后关闭。
func proxyRequest(r *http.Request, ctx context.Context) *http.Request {
	out := r.WithContext(ctx)
	if r.Body != nil && r.Body != http.NoBody {
		out.Body = &noCloseBody{r: r.Body}
	}
	return out
}

// noCloseBody 转发读取；Close 只把自己标为已关闭（之后 Transport 的写正文协程再读立即失败、不再消费正文），
// 不关闭原始正文，剩余部分留给 drainAfterProxy / drainBeforeError 读掉（与 Go 1.26 ReverseProxy 内部的 noopCloseReader 同义）。
type noCloseBody struct {
	r      io.Reader
	closed atomic.Bool
}

var errBodyDetached = errors.New("egress: 出站请求正文已关闭")

func (b *noCloseBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, errBodyDetached
	}
	return b.r.Read(p)
}

func (b *noCloseBody) Close() error {
	b.closed.Store(true)
	return nil
}

func withOrigBody(r *http.Request) context.Context {
	return context.WithValue(r.Context(), origBodyKey{}, r.Body)
}

// drainRequestBody 读掉请求正文剩余部分，最多 limit 字节；读到 EOF 返回 true。
func drainRequestBody(w http.ResponseWriter, body io.Reader, limit int64) bool {
	if body == nil || body == http.NoBody {
		return true
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(drainTimeout))
	_, err := io.CopyN(io.Discard, body, limit)
	if errors.Is(err, io.EOF) {
		_ = rc.SetReadDeadline(time.Time{})
		return true
	}
	// 没读到 EOF：截止时间留在过去，finishRequest 里的 Close 立即失败，不会读到 EOF 再启动后台读
	_ = rc.SetReadDeadline(time.Unix(1, 0))
	return false
}

// drainBeforeError 在 ErrorHandler 写响应头之前调用（r 是出站请求，原始正文从 context 取）：读不完就不复用这条连接。
func drainBeforeError(w http.ResponseWriter, r *http.Request) {
	body, _ := r.Context().Value(origBodyKey{}).(io.Reader)
	if !drainRequestBody(w, body, drainErrorLimit) {
		w.Header().Set("Connection", "close")
	}
}

// drainAfterProxy 在 ReverseProxy.ServeHTTP 正常返回后调用（r 是处理器收到的原始请求）。
func drainAfterProxy(w http.ResponseWriter, r *http.Request) {
	if w.Header().Get("Connection") == "close" {
		return
	}
	drainRequestBody(w, r.Body, drainAfterLimit)
}

type countWriter struct {
	http.ResponseWriter
	n      int64
	status int
}

func (c *countWriter) WriteHeader(code int) { c.status = code; c.ResponseWriter.WriteHeader(code) }
func (c *countWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}
func (c *countWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (c *countWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// serveResolve 是 GET /_resolve?host=…：生产里 api、probe 在内部网络解析不了外部域名，地址安全检查经这里解析
// （netguard.EgressResolver）。只解析公网形态的主机名（不接受 IP、单标签名、带端口），结果原样返回，由调用方逐个过 Forbidden；
// 真正转发时 egress 照旧自己再解析、再检查。
func (p *Proxy) serveResolve(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.URL.Query().Get("host")), "."))
	if len(host) == 0 || len(host) > 253 || !strings.Contains(host, ".") || strings.ContainsAny(host, ":/@ []") {
		http.Error(w, "bad host", http.StatusBadRequest)
		return
	}
	if _, err := netip.ParseAddr(host); err == nil {
		http.Error(w, "bad host", http.StatusBadRequest)
		return
	}
	rctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	addrs, err := p.o.Resolver.LookupNetIP(rctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.Unmap().String())
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ips": ips})
}
