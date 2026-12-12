package egress

// 反向代理模式：配了卖家出站代理的资产，
// LiteLLM（api_base = http://egress:4751/x/<资产>/<槽位>/<上游 base 的路径>）、probe 与 worker 的 Go 客户端把请求以明文 HTTP
// 发到这里（只在内网），egress 按 (资产, 槽位) 查路由表 → 解封代理配置 → 经卖家代理与上游建立 TLS（校验证书，SNI = 上游主机）→ 转发。
//
// 为什么不用 CONNECT：LiteLLM 1.108.5 的出站代理只读环境变量，不能按 deployment 配；按目的 host:port 选路会让官方端点不能配代理、
// 热门中转域名被一个卖家的草稿抢占、验真流量与正式流量分不开。
//
// 规则：
//   - 只接受 /x/<ast_…>/<槽位段>/<路径>，其他 404。槽位段是 f / p 加路由版本号（proxyaddr.SlotSegment，如 f3、p1234567），
//     按 (资产, 槽位, 版本号) 精确查路由；缓存没有就补拉一次。路由表从 api 拉（RouteTable），查不到 → 404，原因 proxy_unavailable。
//   - 上游只连 https；不解析上游域名（由卖家代理做远端 DNS），上游是 IP 字面量一律拒绝；上游端口 443 或系统设置 allowed_ports
//     （开发白名单 ST_DEV_UPSTREAM_HOSTS 里的 host:port 也放行，只放宽端口，不走任何直连捷径——critique S5：开发环境也必须真的经过代理）。
//   - 代理主机建连时重新解析，全部地址过 netguard（含平台出口 / 入口 IP），按校验过的 IP 拨号，Control 再查一次（防 DNS 重绑定）；
//     开发假代理（ST_DEV_PROXY_HOSTS，非生产）按主机名拨号、不查网段。
//   - http / https / socks5 代理都用标准库 http.Transport 原生支持（Proxy = 卖家代理 URL）；每个 (资产, 槽位, 版本号) 一个 Transport，
//     密文或 origin 变化时换新的并关闭旧的空闲连接；不再使用的版本按空闲时间回收。
//   - 握手超时（ST_EGRESS_PROXY_HANDSHAKE_SECONDS，默认 10 秒）覆盖代理 TLS、CONNECT / SOCKS 握手与上游 TLS；响应头上限 64KB；
//     每代理并发上限（ST_EGRESS_MAX_PER_PROXY，默认 256）；下行上限与单请求最长与 CONNECT 隧道一致。
//   - 上游 3xx 一律改写为 502（upstream_redirect）：不让 LiteLLM 跟随 Location 绕开卖家代理。
//   - 失败原因写 egress_denied_logs（asset_id 直接取路由），并以响应头 X-ST-Egress-Reason 带回；正文不含代理地址。
//   - 请求头、正文、Authorization 一律不记日志（egress 内存里能看到上游 Key 与请求正文，只转发不落盘）。

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/netguard"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/sealbox"
)

// 槽位。
const (
	SlotFormal  = "f" // 正式流量
	SlotPending = "p" // 待生效变更的验真流量
)

// 反代模式的失败原因（egress_denied_logs.reason，与 CONNECT 模式的原因并列）。
const (
	ReasonProxyForbidden   = "proxy_forbidden"     // 代理主机解析到禁止网段 / 平台 IP
	ReasonProxyUnreachable = "proxy_unreachable"   // 连不上代理、代理 TLS 失败、握手超时
	ReasonProxyAuthFailed  = "proxy_auth_failed"   // 代理鉴权失败（CONNECT 407、SOCKS 用户名密码不对）
	ReasonProxyRefused     = "proxy_refused"       // 代理拒绝转发（CONNECT 非 200、SOCKS 回复码非 0）
	ReasonProxyUnavailable = "proxy_unavailable"   // 缺路由、解封失败、代理配置无效
	ReasonUpstreamRedirect = "upstream_redirect"   // 上游回 3xx（改写为 502）
	ReasonUpstreamTLS      = "upstream_tls_failed" // 经代理到上游的 TLS 握手失败（证书不对等）
)

// ReasonHeader 是失败响应里带回原因码的响应头（LiteLLM 原样转回网关；网关不透传给买家）。
const ReasonHeader = "X-ST-Egress-Reason"

// ReverseOptions 是反代参数。零值字段取默认值。
type ReverseOptions struct {
	Routes       RouteSource
	Keys         *sealbox.Keyring                // nil：所有路由都按 proxy_unavailable 处理
	Policy       proxyaddr.Policy                // 代理准入（PlatformIPs、DevHosts、Resolver）
	AllowedPorts func(ctx context.Context) []int // 上游额外允许的端口；443 恒允许
	DevUpstreams map[string]string               // 开发白名单上游 host:port（只放宽端口）；生产必须为 nil
	RootCAs      *x509.CertPool                  // 校验代理与上游证书；nil 用系统根证书

	ConnectTimeout   time.Duration // 连代理的 TCP 建连，默认 5 秒
	HandshakeTimeout time.Duration // 代理 TLS + CONNECT / SOCKS + 上游 TLS，默认 10 秒
	MaxLifetime      time.Duration // 单请求最长，默认 630 秒（T_MAX + 30）
	MaxDownBytes     int64         // 单请求下行上限，默认 64MB
	MaxHeaderBytes   int64         // 上游与 CONNECT 响应头上限，默认 64KB
	MaxConns         int           // 全局并发，默认 4096
	MaxPerProxy      int           // 每个卖家代理并发，默认 256
	EntryIdle        time.Duration // 连接池多久不用就回收，默认 10 分钟

	OnDeny func(Denial)
	Log    *slog.Logger

	// dialIP 按校验过的代理 IP 拨号（测试替换）；默认 net.Dialer + Control 再查一次禁止网段。
	dialIP func(ctx context.Context, ip netip.Addr, port int) (net.Conn, error)
	// dialHost 按主机名拨开发假代理（测试替换）。
	dialHost func(ctx context.Context, addr string) (net.Conn, error)
}

// Reverse 是反代模式的 http.Handler。
type Reverse struct {
	o        ReverseOptions
	rp       *httputil.ReverseProxy
	sem      chan struct{}
	mu       sync.Mutex
	perProxy map[string]int
	entries  map[entryKey]*routeEntry
	stats    struct{ ok, failed, active atomic.Int64 }
}

// entryKey 是连接池的键：(资产, 槽位, 版本号)。正式代理切换的过渡期里新旧两个版本号的 f 路由同时有流量，各用各的连接池，
// 不会来回重建；不再使用的旧版本由 prune 按空闲时间回收。
type entryKey struct {
	asset int64
	slot  string
	rev   int64
}

// routeEntry 是一个 (资产, 槽位, 版本号) 的连接池与解封后的代理配置。
type routeEntry struct {
	key      entryKey
	assetID  int64
	rev      int64
	sum      [32]byte // 密文摘要
	origin   string
	upHost   string         // 上游主机（Host 头与 SNI）
	hostHdr  string         // Host 头：443 时不带端口
	proxy    proxyaddr.Addr // 不含凭证（凭证只在 Transport.Proxy 的 URL 里）
	proxyStr string         // 脱敏形式，日志用
	proxyKey string         // 每代理并发的键（不含凭证）
	tr       *http.Transport
	err      *reverseErr // 建不起来的原因（解封失败、origin 不合规），缓存到路由变化为止
	lastUsed atomic.Int64
}

// reverseErr 是带原因码的失败。
type reverseErr struct {
	reason string
	status int
	ip     netip.Addr
	err    error
}

func (e *reverseErr) Error() string {
	if e.err != nil {
		return "egress: " + e.reason + ": " + e.err.Error()
	}
	return "egress: " + e.reason
}
func (e *reverseErr) Unwrap() error { return e.err }

func rerr(reason string, status int, err error) *reverseErr {
	return &reverseErr{reason: reason, status: status, err: err}
}

// NewReverse 构造反代。
func NewReverse(o ReverseOptions) *Reverse {
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = 5 * time.Second
	}
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = 10 * time.Second
	}
	if o.MaxLifetime <= 0 {
		o.MaxLifetime = 630 * time.Second
	}
	if o.MaxDownBytes <= 0 {
		o.MaxDownBytes = 64 << 20
	}
	if o.MaxHeaderBytes <= 0 {
		o.MaxHeaderBytes = 64 << 10
	}
	if o.MaxConns <= 0 {
		o.MaxConns = 4096
	}
	if o.MaxPerProxy <= 0 {
		o.MaxPerProxy = 256
	}
	if o.EntryIdle <= 0 {
		o.EntryIdle = 10 * time.Minute
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Policy.Resolver == nil {
		o.Policy.Resolver = net.DefaultResolver
	}
	rv := &Reverse{o: o, sem: make(chan struct{}, o.MaxConns), perProxy: map[string]int{}, entries: map[entryKey]*routeEntry{}}
	if rv.o.dialIP == nil {
		rv.o.dialIP = func(ctx context.Context, ip netip.Addr, port int) (net.Conn, error) {
			return dialChecked(ctx, ip, port, o.ConnectTimeout, o.Policy.PlatformIPs)
		}
	}
	if rv.o.dialHost == nil {
		d := &net.Dialer{Timeout: o.ConnectTimeout}
		rv.o.dialHost = func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }
	}
	rv.rp = &httputil.ReverseProxy{
		Rewrite:        rv.rewrite,
		Transport:      roundTripFunc(rv.roundTrip),
		FlushInterval:  -1,
		ModifyResponse: rv.modifyResponse,
		ErrorHandler:   rv.errorHandler,
		ErrorLog:       slog.NewLogLogger(o.Log.Handler(), slog.LevelWarn),
	}
	return rv
}

// dialChecked 按校验过的 IP 拨号；拨号回调里按即将连接的 IP 再查一次（不会再按域名解析）。
func dialChecked(ctx context.Context, ip netip.Addr, port int, timeout time.Duration, platformIPs []netip.Addr) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return errForbiddenDial
			}
			a, err := netip.ParseAddr(h)
			if err != nil || netguard.ForbiddenOrPlatform(a.Unmap(), platformIPs) {
				return errForbiddenDial
			}
			return nil
		},
	}
	return d.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, uint16(port)).String())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Stats 返回累计成功、失败次数与当前活动请求数。
func (rv *Reverse) Stats() (ok, failed, active int64) {
	return rv.stats.ok.Load(), rv.stats.failed.Load(), rv.stats.active.Load()
}

// Run 定期回收长期不用的连接池，直到 ctx 结束。
func (rv *Reverse) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			rv.closeAll()
			return
		case <-t.C:
			rv.prune(time.Now())
		}
	}
}

func (rv *Reverse) prune(now time.Time) {
	rv.mu.Lock()
	defer rv.mu.Unlock()
	for k, e := range rv.entries {
		if now.Sub(time.Unix(0, e.lastUsed.Load())) >= rv.o.EntryIdle {
			e.close()
			delete(rv.entries, k)
		}
	}
}

func (rv *Reverse) closeAll() {
	rv.mu.Lock()
	defer rv.mu.Unlock()
	for k, e := range rv.entries {
		e.close()
		delete(rv.entries, k)
	}
}

// close 关闭空闲连接（进行中的请求不受影响）。连接池随 entry 一起被回收，凭证（只在 Transport.Proxy 的 URL 里）随之失去引用；
// Go 字符串不能原地清零。
func (e *routeEntry) close() {
	if e.tr != nil {
		e.tr.CloseIdleConnections()
	}
}

// ---- 请求处理 ----

type reqInfoKey struct{}

// reqInfo 是一次请求的上下文：路由、改写后的路径、握手观察器与失败原因。
type reqInfo struct {
	e       *routeEntry
	path    string // 解码后的上游路径
	rawPath string // 原样（转义）的上游路径
	watch   *hsWatch
	reason  string
}

// ServeHTTP 只接受 /x/<资产>/<槽位>/<路径>；/healthz 回计数；其他 404。
func (rv *Reverse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.URL.Path == "/healthz" {
		ok, failed, act := rv.Stats()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"reverse":true,"succeeded":%d,"failed":%d,"active":%d}`, ok, failed, act)
		return
	}
	raw := r.URL.EscapedPath()
	if !strings.HasPrefix(raw, "/x/") || r.Method == http.MethodConnect || r.URL.IsAbs() {
		countRequest(modeReverse, "not_found", "")
		http.Error(w, "egress reverse: not found", http.StatusNotFound)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(raw, "/x/"), "/", 3)
	if len(parts) < 2 {
		countRequest(modeReverse, "not_found", "")
		http.Error(w, "egress reverse: not found", http.StatusNotFound)
		return
	}
	assetID, err := ids.Parse(ids.Asset, parts[0])
	slot, rev, slotOK := proxyaddr.ParseSlotSegment(parts[1])
	if err != nil || !slotOK {
		countRequest(modeReverse, "not_found", "")
		http.Error(w, "egress reverse: not found", http.StatusNotFound)
		return
	}
	rest := "/"
	if len(parts) == 3 {
		rest = "/" + parts[2]
	}
	path, err := url.PathUnescape(rest)
	if err != nil {
		rv.fail(w, r, assetID, slot, rev, "", rerr(ReasonBadRequest, http.StatusBadRequest, err), start)
		return
	}
	var rt Route
	ok, loaded := false, false
	if rv.o.Routes != nil {
		rt, ok, loaded = rv.o.Routes.Route(r.Context(), assetID, slot, rev)
	}
	if !ok {
		why := "route not found"
		if !loaded {
			why = "routes never loaded"
		}
		rv.fail(w, r, assetID, slot, rev, "", rerr(ReasonProxyUnavailable, http.StatusNotFound, errors.New(why)), start)
		return
	}
	e := rv.entryFor(rt)
	e.lastUsed.Store(time.Now().UnixNano())
	if e.err != nil {
		rv.fail(w, r, assetID, slot, rt.Rev, e.upHost, e.err, start)
		return
	}
	release, ok := rv.acquire(e.proxyKey)
	if !ok {
		rv.o.Log.Warn("egress reverse busy", "asset", rt.Asset, "slot", slot, "proxy", e.proxyStr)
		countRequest(modeReverse, "busy", "")
		w.Header().Set(ReasonHeader, "busy")
		http.Error(w, "egress busy", http.StatusServiceUnavailable)
		return
	}
	defer release()

	info := &reqInfo{e: e, path: path, rawPath: rest, watch: &hsWatch{timeout: rv.o.HandshakeTimeout}}
	ctx, cancel := context.WithTimeout(withOrigBody(r), rv.o.MaxLifetime)
	defer cancel()
	ctx = context.WithValue(ctx, reqInfoKey{}, info)
	ctx = context.WithValue(ctx, hsWatchKey{}, info.watch)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{TLSHandshakeDone: info.watch.tlsDone})
	// 全双工：与明文代理同一个坑（B0 截断修复），写响应头时不让 http.Server 读掉并关闭请求正文
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		rv.o.Log.Warn("egress reverse full duplex unsupported", "err", err)
	}
	cw := &countWriter{ResponseWriter: w}
	// 已经开始转发响应正文后复制出错（多见于流式：客户端读完 [DONE] 就关连接、上游的收尾字节写不出去；或读上游中途出错），
	// httputil.ReverseProxy 会 panic(http.ErrAbortHandler)，http.Server 静默吞掉。访问日志与计数放在 defer 里，
	// 这类请求照样记一行（aborted=true），panic 继续向上交给 http.Server 断开连接。
	// 真实中转站联调实测：不这样做时经卖家代理的流式请求约 15%～25% 不留访问日志、也不进 succeeded 计数。
	aborted := true
	defer func() {
		switch info.reason {
		case "":
			rv.stats.ok.Add(1)
			countRequest(modeReverse, "ok", "")
		case "client_canceled":
			countRequest(modeReverse, "client_canceled", "")
		default:
			countRequest(modeReverse, "failed", info.reason)
		}
		addBytes(bytesReverseDown, cw.n)
		// 访问日志：不记请求头、正文、查询串
		rv.o.Log.Info("egress reverse", "asset", rt.Asset, "slot", slot, "rev", rt.Rev, "method", r.Method, "path", path,
			"upstream", e.upHost, "proxy", e.proxyStr, "client", clientIP(r), "status", cw.status, "bytes_down", cw.n,
			"duration_ms", time.Since(start).Milliseconds(), "reason", info.reason, "aborted", aborted)
	}()
	rv.rp.ServeHTTP(cw, proxyRequest(r, ctx))
	drainAfterProxy(cw, r) // 全双工下处理器返回前读完请求正文，见 proxy.go drainRequestBody
	aborted = false
}

// fail 写失败响应与拒绝记录。正文只有原因码，不含代理地址。
func (rv *Reverse) fail(w http.ResponseWriter, r *http.Request, assetID int64, slot string, rev int64, host string, e *reverseErr, start time.Time) {
	rv.stats.failed.Add(1)
	countRequest(modeReverse, "failed", e.reason)
	rv.o.Log.Warn("egress reverse failed", "asset", ids.Format(ids.Asset, assetID), "slot", slot, "rev", rev, "reason", e.reason, "ip", ipStr(e.ip),
		"err", e.err, "client", clientIP(r), "duration_ms", time.Since(start).Milliseconds())
	if rv.o.OnDeny != nil && e.reason != ReasonBadRequest {
		rv.o.OnDeny(Denial{Time: time.Now().UTC(), Host: host, IP: e.ip, Reason: e.reason, Client: clientIP(r), AssetID: assetID, Slot: slot, Rev: rev})
	}
	status := e.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	w.Header().Set(ReasonHeader, e.reason)
	http.Error(w, "egress: "+e.reason, status)
}

func (rv *Reverse) acquire(key string) (func(), bool) {
	select {
	case rv.sem <- struct{}{}:
	default:
		return nil, false
	}
	rv.mu.Lock()
	if rv.perProxy[key] >= rv.o.MaxPerProxy {
		rv.mu.Unlock()
		<-rv.sem
		return nil, false
	}
	rv.perProxy[key]++
	rv.mu.Unlock()
	rv.stats.active.Add(1)
	activeReverse.Inc()
	return func() {
		rv.stats.active.Add(-1)
		activeReverse.Dec()
		rv.mu.Lock()
		if rv.perProxy[key]--; rv.perProxy[key] <= 0 {
			delete(rv.perProxy, key)
		}
		rv.mu.Unlock()
		<-rv.sem
	}, true
}

// entryFor 取 (资产, 槽位, 版本号) 的连接池；密文或 origin 变了就新建，旧的关闭空闲连接。
func (rv *Reverse) entryFor(rt Route) *routeEntry {
	k := entryKey{rt.AssetID, rt.Slot, rt.Rev}
	sum := sha256.Sum256(rt.Sealed)
	rv.mu.Lock()
	defer rv.mu.Unlock()
	if e := rv.entries[k]; e != nil {
		if e.sum == sum && e.origin == rt.Origin {
			return e
		}
		e.close()
	}
	e := rv.buildEntry(rt, sum)
	e.lastUsed.Store(time.Now().UnixNano())
	rv.entries[k] = e
	return e
}

func (rv *Reverse) buildEntry(rt Route, sum [32]byte) *routeEntry {
	e := &routeEntry{key: entryKey{rt.AssetID, rt.Slot, rt.Rev}, assetID: rt.AssetID, rev: rt.Rev, sum: sum, origin: rt.Origin}
	// 上游：只连 https，不接受 IP 字面量，端口 443 / allowed_ports / 开发白名单
	u, err := url.Parse(rt.Origin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		e.err = rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("bad origin"))
		return e
	}
	if !strings.EqualFold(u.Scheme, "https") {
		e.err = rerr(ReasonPlainHTTP, http.StatusForbidden, errors.New("upstream must be https"))
		return e
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := 443
	if ps := u.Port(); ps != "" {
		if port, err = strconv.Atoi(ps); err != nil || port < 1 || port > 65535 {
			e.err = rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("bad origin port"))
			return e
		}
	}
	if a, err := netip.ParseAddr(host); err == nil {
		r := rerr(ReasonHostNotAllowed, http.StatusForbidden, errors.New("ip literal upstream"))
		if netguard.ForbiddenOrPlatform(a.Unmap(), rv.o.Policy.PlatformIPs) {
			r.reason, r.ip = ReasonForbiddenIP, a
		}
		e.err = r
		return e
	}
	hp := net.JoinHostPort(host, strconv.Itoa(port))
	if port != 443 {
		_, dev := rv.o.DevUpstreams[hp]
		if !dev && (rv.o.AllowedPorts == nil || !slices.Contains(rv.o.AllowedPorts(context.Background()), port)) {
			e.err = rerr(ReasonPortNotAllowed, http.StatusForbidden, errors.New("upstream port not allowed"))
			return e
		}
	}
	e.upHost, e.hostHdr = host, host
	if port != 443 {
		e.hostHdr = hp
	}
	// 代理：解封 → 解析 → 按格式规则复核（不解析，建连时再解析）
	if rv.o.Keys == nil {
		e.err = rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("seal keys not configured"))
		return e
	}
	pt, err := rv.o.Keys.Open(rt.Sealed, proxyaddr.SealAAD(rt.Asset))
	if err != nil {
		e.err = rerr(ReasonProxyUnavailable, http.StatusBadGateway, err)
		return e
	}
	pa, err := proxyaddr.ParseSecret(pt)
	clear(pt)
	if err == nil {
		// 再按准入规则规范化一遍（端口、主机格式；开发白名单在这里生效）
		pa, err = rv.o.Policy.FromParts(pa.Scheme.Code(), pa.Host, pa.Port, pa.User, pa.Pass)
	}
	if err != nil {
		e.err = rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("invalid proxy config"))
		return e
	}
	proxyURL := pa.URL()
	e.proxyStr = pa.String()
	pa.User, pa.Pass = "", ""
	e.proxy = pa
	e.proxyKey = pa.Scheme.Code() + "://" + pa.HostPort()
	tlsCfg := &tls.Config{RootCAs: rv.o.RootCAs, MinVersion: tls.VersionTLS12}
	e.tr = &http.Transport{
		Proxy:                  http.ProxyURL(proxyURL),
		DialContext:            func(ctx context.Context, _, addr string) (net.Conn, error) { return rv.dialProxy(ctx, e, addr) },
		TLSClientConfig:        tlsCfg,
		TLSHandshakeTimeout:    rv.o.HandshakeTimeout,
		MaxResponseHeaderBytes: rv.o.MaxHeaderBytes,
		DisableCompression:     true, // 原样转发，不替上游解压
		MaxIdleConns:           64,
		MaxIdleConnsPerHost:    64,
		IdleConnTimeout:        90 * time.Second,
		ExpectContinueTimeout:  time.Second,
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			switch {
			case resp.StatusCode == http.StatusProxyAuthRequired:
				return rerr(ReasonProxyAuthFailed, http.StatusBadGateway, errors.New("proxy CONNECT 407"))
			case resp.StatusCode != http.StatusOK:
				return rerr(ReasonProxyRefused, http.StatusBadGateway, fmt.Errorf("proxy CONNECT %d", resp.StatusCode))
			}
			return nil
		},
	}
	return e
}

// dialProxy 是 Transport.DialContext：只拨这条路由的代理，地址每次建连都重新解析并校验。
func (rv *Reverse) dialProxy(ctx context.Context, e *routeEntry, addr string) (net.Conn, error) {
	if !strings.EqualFold(addr, e.proxy.HostPort()) {
		return nil, rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("unexpected dial target"))
	}
	var (
		conn net.Conn
		err  error
	)
	ips, verr := rv.o.Policy.Validate(ctx, e.proxy)
	if verr != nil {
		var pe *proxyaddr.Error
		if errors.As(verr, &pe) && pe.Code == proxyaddr.CodeForbidden {
			r := rerr(ReasonProxyForbidden, http.StatusBadGateway, errors.New("proxy address forbidden"))
			r.ip = pe.IP
			return nil, r
		}
		return nil, rerr(ReasonProxyUnreachable, http.StatusBadGateway, errors.New("proxy resolve failed"))
	}
	if rv.o.Policy.IsDev(e.proxy) {
		conn, err = rv.o.dialHost(ctx, addr)
	} else {
		for _, ip := range ips {
			conn, err = rv.o.dialIP(ctx, ip, e.proxy.Port)
			if err == nil {
				break
			}
			if errors.Is(err, errForbiddenDial) {
				r := rerr(ReasonProxyForbidden, http.StatusBadGateway, err)
				r.ip = ip
				return nil, r
			}
			if ctx.Err() != nil {
				break
			}
		}
		if conn == nil && err == nil {
			err = errors.New("no address")
		}
	}
	if err != nil {
		return nil, rerr(ReasonProxyUnreachable, http.StatusBadGateway, err)
	}
	if w, ok := ctx.Value(hsWatchKey{}).(*hsWatch); ok && w != nil {
		want := 1 // 上游 TLS
		if e.proxy.Scheme == proxyaddr.HTTPS {
			want = 2 // 先代理 TLS，再上游 TLS
		}
		w.start(conn, want)
	}
	return conn, nil
}

// ---- 握手超时与失败阶段 ----

type hsWatchKey struct{}

// hsWatch 给新建的代理连接设「握手截止时间」，覆盖代理 TLS、CONNECT / SOCKS 与上游 TLS（标准库对 CONNECT 只给 1 分钟、
// 对 SOCKS 不设上限）；上游 TLS 握手完成（httptrace TLSHandshakeDone）后清除。观察器挂在发起拨号的请求上下文里，
// 拨号的连接即使被别的请求复用，握手也只发生在这一次拨号里。
type hsWatch struct {
	timeout time.Duration
	mu      sync.Mutex
	conn    net.Conn
	want    int
	done    int
	failAt  int  // TLS 失败时已完成的握手数
	failed  bool // 有 TLS 握手失败
}

func (w *hsWatch) start(c net.Conn, want int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.conn, w.want, w.done, w.failed = c, want, 0, false
	_ = c.SetDeadline(time.Now().Add(w.timeout))
}

func (w *hsWatch) tlsDone(_ tls.ConnectionState, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return
	}
	if err != nil {
		w.failed, w.failAt = true, w.done
		return
	}
	w.done++
	if w.done >= w.want {
		_ = w.conn.SetDeadline(time.Time{})
		w.conn = nil
	}
}

// proxyTLSFailed 报告是否有 TLS 握手失败，以及失败发生在代理（atProxy）还是上游。
func (w *hsWatch) proxyTLSFailed() (failed, atProxy bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed, w.failed && w.want == 2 && w.failAt == 0
}

// ---- ReverseProxy 回调 ----

func (rv *Reverse) rewrite(pr *httputil.ProxyRequest) {
	info, _ := pr.In.Context().Value(reqInfoKey{}).(*reqInfo)
	if info == nil {
		return
	}
	pr.Out.URL.Scheme = "https"
	pr.Out.URL.Host = info.e.hostHdr
	pr.Out.URL.Path = info.path
	pr.Out.URL.RawPath = ""
	if info.rawPath != info.path {
		pr.Out.URL.RawPath = info.rawPath
	}
	pr.Out.Host = info.e.hostHdr
	pr.Out.Header.Del("Proxy-Authorization")
	pr.Out.Header.Del("Proxy-Connection")
}

func (rv *Reverse) roundTrip(r *http.Request) (*http.Response, error) {
	info, _ := r.Context().Value(reqInfoKey{}).(*reqInfo)
	if info == nil || info.e.tr == nil {
		return nil, rerr(ReasonProxyUnavailable, http.StatusBadGateway, errors.New("no validated route"))
	}
	return info.e.tr.RoundTrip(r)
}

var errRedirect = errors.New("egress: upstream redirect")

func (rv *Reverse) modifyResponse(resp *http.Response) error {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return errRedirect
	}
	resp.Body = &limitBody{rc: resp.Body, left: rv.o.MaxDownBytes}
	return nil
}

var errDownLimit = errors.New("egress: downstream limit exceeded")

type limitBody struct {
	rc   io.ReadCloser
	left int64
}

func (l *limitBody) Read(p []byte) (int, error) {
	n, err := l.rc.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n, errDownLimit
	}
	return n, err
}
func (l *limitBody) Close() error { return l.rc.Close() }

// classify 把 RoundTrip 的错误归到原因码；不属于代理问题的返回空串。
func classify(err error, w *hsWatch) (reason string, ip netip.Addr) {
	var re *reverseErr
	if errors.As(err, &re) {
		return re.reason, re.ip
	}
	if errors.Is(err, errRedirect) {
		return ReasonUpstreamRedirect, netip.Addr{}
	}
	msg := err.Error()
	// 标准库 SOCKS5 客户端的错误没有导出类型，只能按文本判断（net/http socks_bundle.go）
	if strings.Contains(msg, "authentication failed") || strings.Contains(msg, "unsupported authentication method") ||
		strings.Contains(msg, "no acceptable authentication methods") {
		return ReasonProxyAuthFailed, netip.Addr{}
	}
	if strings.Contains(msg, "socks connect") {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return ReasonProxyUnreachable, netip.Addr{}
		}
		return ReasonProxyRefused, netip.Addr{}
	}
	if w != nil {
		if failed, atProxy := w.proxyTLSFailed(); failed {
			if atProxy {
				return ReasonProxyUnreachable, netip.Addr{}
			}
			return ReasonUpstreamTLS, netip.Addr{}
		}
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return ReasonUpstreamTLS, netip.Addr{}
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(msg, "TLS handshake timeout") {
		return ReasonProxyUnreachable, netip.Addr{}
	}
	return "", netip.Addr{}
}

func (rv *Reverse) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	info, _ := r.Context().Value(reqInfoKey{}).(*reqInfo)
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		// 客户端断开：不算代理失败
		if info != nil {
			info.reason = "client_canceled"
		}
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	var watch *hsWatch
	var e *routeEntry
	if info != nil {
		watch, e = info.watch, info.e
	}
	reason, ip := classify(err, watch)
	status := http.StatusBadGateway
	if reason == "" {
		reason = "upstream_error" // 上游连接中途出错等：只回原因头，不写拒绝记录
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "max_lifetime"
		}
	}
	if info != nil {
		info.reason = reason
	}
	rv.stats.failed.Add(1)
	attrs := []any{"reason", reason, "err", err, "ip", ipStr(ip), "client", clientIP(r)}
	if e != nil {
		attrs = append(attrs, "asset", ids.Format(ids.Asset, e.assetID), "slot", e.key.slot, "rev", e.rev, "proxy", e.proxyStr, "upstream", e.upHost)
	}
	rv.o.Log.Warn("egress reverse upstream failed", attrs...)
	drainBeforeError(w, r)
	if e != nil && rv.o.OnDeny != nil && reason != "upstream_error" && reason != "max_lifetime" {
		rv.o.OnDeny(Denial{Time: time.Now().UTC(), Host: e.upHost, IP: ip, Reason: reason, Client: clientIP(r), AssetID: e.assetID, Slot: e.key.slot, Rev: e.rev})
	}
	w.Header().Set(ReasonHeader, reason)
	http.Error(w, "egress: "+reason, status)
}
