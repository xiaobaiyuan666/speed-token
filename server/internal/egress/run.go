package egress

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/metrics"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/sealbox"
	"speedtoken/server/internal/platform/settings"
)

// 环境变量（egress 进程专用；通用项 ST_ENV、ST_DB_URL、ST_EGRESS_PUBLIC_IPS、ST_GATEWAY_T_MAX_SECONDS 走 config）。
const (
	EnvListen       = "ST_EGRESS_LISTEN"          // 监听地址，默认 127.0.0.1:14750（容器里 0.0.0.0:4750）
	EnvAllowlistURL = "ST_EGRESS_ALLOWLIST_URL"   // 默认 http://127.0.0.1:18080/internal/egress/allowlist
	EnvRefresh      = "ST_EGRESS_REFRESH_SECONDS" // 名单刷新周期，默认 15
	EnvMaxConns     = "ST_EGRESS_MAX_CONNS"       // 全局并发，默认 4096
	EnvMaxPerHost   = "ST_EGRESS_MAX_PER_HOST"    // 每个目的主机并发，默认 1024
	EnvIdle         = "ST_EGRESS_IDLE_SECONDS"    // 隧道空闲，默认 120
	EnvConnect      = "ST_EGRESS_CONNECT_SECONDS" // 建连，默认 5
	EnvMaxDownMB    = "ST_EGRESS_MAX_DOWN_MB"     // 单条隧道下行上限，默认 64
	EnvAllowedPorts = "ST_EGRESS_ALLOWED_PORTS"   // 额外允许端口（逗号分隔）；连了业务库时另读系统设置 allowed_ports
	EnvDevHosts     = "ST_DEV_UPSTREAM_HOSTS"     // 开发白名单（与 asset、verification 同一个变量），只在非生产生效

	// 反向代理模式（卖家出站代理）
	EnvReverseListen = "ST_EGRESS_REVERSE_LISTEN"          // 反代监听，未设置时 0.0.0.0:4751，设为空串则不开
	EnvRoutesURL     = "ST_EGRESS_ROUTES_URL"              // 默认由名单地址推出（…/allowlist → …/routes）
	EnvSealKeys      = "ST_EGRESS_SEAL_KEYS"               // egress 私钥 kid:base64，逗号分隔，第一把为当前（读完即从环境变量清除）
	EnvSealKeysFile  = "ST_EGRESS_SEAL_KEYS_FILE"          // 同上，生产用 docker secret 文件；两者都设时以文件为准
	EnvHandshake     = "ST_EGRESS_PROXY_HANDSHAKE_SECONDS" // 经代理建连的握手超时，默认 10
	EnvMaxPerProxy   = "ST_EGRESS_MAX_PER_PROXY"           // 每个卖家代理并发，默认 256
	EnvIngressIPs    = "ST_PLATFORM_INGRESS_IPS"           // 平台入口 / 负载均衡 IP（逗号分隔，可空），代理地址不能指向它们
	// EnvWebhookListen 是买家 Webhook 出口的 CONNECT 监听（如 0.0.0.0:4752；未设或空串不开）。任意公网主机、逐 IP 查禁止网段，
	// worker 用 ST_WEBHOOK_PROXY 指向它（worker 只在内部网络，原来 Webhook 在生产根本发不出去）。
	EnvWebhookListen = "ST_EGRESS_WEBHOOK_LISTEN"
	EnvDevProxyHosts = "ST_DEV_PROXY_HOSTS" // 开发假代理主机（如 devproxy），只在非生产生效：跳过代理地址的域名与网段检查
	EnvDevUpstreamCA = "ST_DEV_UPSTREAM_CA" // 开发：额外信任的上游 CA（PEM 文件，mockupstream 的 TLS 监听），只在非生产生效
	EnvDevProxyCA    = "ST_DEV_PROXY_CA"    // 开发：额外信任的 https 代理 CA（PEM 文件，devproxy），只在非生产生效
)

// LoadSealKeys 读 egress 的封装私钥（ST_EGRESS_SEAL_KEYS_FILE 优先，否则 ST_EGRESS_SEAL_KEYS），读完把环境变量清掉。
// 都没配返回 nil：反代模式照常监听，但所有路由都按 proxy_unavailable 失败。错误信息不含密钥内容。
func LoadSealKeys() (*sealbox.Keyring, error) {
	raw := os.Getenv(EnvSealKeys)
	_ = os.Unsetenv(EnvSealKeys)
	if f := strings.TrimSpace(os.Getenv(EnvSealKeysFile)); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("egress: 读 %s: %w", EnvSealKeysFile, err)
		}
		raw = string(b)
		clear(b)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return sealbox.ParseKeyring(raw)
}

// loadRootCAs 返回反代校验代理与上游证书用的根证书：系统根证书，开发环境另加 ST_DEV_UPSTREAM_CA、ST_DEV_PROXY_CA。
// 生产恒为 nil（只用系统根证书），不提供任何跳过校验的开关。
func loadRootCAs(dev bool) (*x509.CertPool, []string, error) {
	if !dev {
		return nil, nil, nil
	}
	var files []string
	for _, k := range []string{EnvDevUpstreamCA, EnvDevProxyCA} {
		if f := strings.TrimSpace(os.Getenv(k)); f != "" && !containsStr(files, f) {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, nil, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, nil, fmt.Errorf("egress: 读开发 CA %s: %w", f, err)
		}
		if !pool.AppendCertsFromPEM(b) {
			return nil, nil, fmt.Errorf("egress: 开发 CA %s 里没有证书", f)
		}
	}
	return pool, files, nil
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// routesURLFrom 由名单地址推出路由表地址。
func routesURLFrom(allowURL string) string {
	if v := strings.TrimSpace(os.Getenv(EnvRoutesURL)); v != "" {
		return v
	}
	if strings.HasSuffix(allowURL, "/allowlist") {
		return strings.TrimSuffix(allowURL, "/allowlist") + "/routes"
	}
	return "http://127.0.0.1:18080/internal/egress/routes"
}

func envInt(name string, def int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func envStr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func parsePorts(s string) []int {
	var out []int
	for _, p := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 && n < 65536 {
			out = append(out, n)
		}
	}
	return out
}

// ParseDevHosts 解析 host:port[=拨号地址]（与 asset.ParseDevHosts 相同格式）。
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

func parseIPs(s string) []netip.Addr {
	var out []netip.Addr
	for _, p := range strings.Split(s, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(p)); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

// Run 是 speedtoken egress 子命令：起代理，直到 ctx 结束。
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	log = log.With("proc", "egress")
	listen := envStr(EnvListen, "127.0.0.1:14750")
	allowURL := envStr(EnvAllowlistURL, "http://127.0.0.1:18080/internal/egress/allowlist")

	var q db.Querier
	var st *settings.Store
	if cfg.DBURL != "" {
		pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-egress")
		if err != nil {
			return fmt.Errorf("egress: 业务库: %w", err)
		}
		defer pool.Close()
		q, st = pool, settings.New(pool)
	} else {
		log.Warn("ST_DB_URL 为空：拒绝记录只进日志，不写 egress_denied_logs；允许端口只看 " + EnvAllowedPorts)
	}
	extraPorts := parsePorts(os.Getenv(EnvAllowedPorts))
	allowedPorts := func(ctx context.Context) []int {
		out := append([]int(nil), extraPorts...)
		if st != nil {
			var ports []int
			if err := st.Get(ctx, settings.AllowedPorts, &ports); err == nil {
				out = append(out, ports...)
			}
		}
		return out
	}

	al := NewAllowlist(allowURL, log)
	al.Interval = time.Duration(envInt(EnvRefresh, 15)) * time.Second
	dl := NewDenyLog(q, log)

	var dev map[string]string
	if cfg.IsDev() {
		v, ok := os.LookupEnv(EnvDevHosts)
		if !ok {
			v = "mockupstream:9100"
		}
		dev = ParseDevHosts(v)
	}
	tmax := cfg.GatewayTMax
	if tmax <= 0 {
		tmax = 600 * time.Second
	}
	p := New(Options{
		Hosts:          al,
		AllowedPorts:   allowedPorts,
		PlatformIPs:    platformIPs(cfg.EgressPublicIPs, os.Getenv(EnvIngressIPs)),
		DevHosts:       dev,
		ConnectTimeout: time.Duration(envInt(EnvConnect, 5)) * time.Second,
		IdleTimeout:    time.Duration(envInt(EnvIdle, 120)) * time.Second,
		MaxLifetime:    tmax + 30*time.Second,
		MaxDownBytes:   int64(envInt(EnvMaxDownMB, 64)) << 20,
		MaxConns:       envInt(EnvMaxConns, 4096),
		MaxPerHost:     envInt(EnvMaxPerHost, 1024),
		OnDeny:         dl.Add,
		Log:            log,
	})

	// 反向代理模式（卖家出站代理）
	reverseListen, set := os.LookupEnv(EnvReverseListen)
	if !set {
		reverseListen = "0.0.0.0:4751"
	}
	reverseListen = strings.TrimSpace(reverseListen)
	var rv *Reverse
	var routes *RouteTable
	if reverseListen != "" {
		keys, err := LoadSealKeys()
		if err != nil {
			return err
		}
		pol := proxyaddr.Policy{PlatformIPs: append(parseIPs(cfg.EgressPublicIPs), parseIPs(os.Getenv(EnvIngressIPs))...)}
		if cfg.IsDev() {
			if v := os.Getenv(EnvDevProxyHosts); strings.TrimSpace(v) != "" {
				pol.DevHosts = proxyaddr.ParseDevHosts(v)
			}
		}
		roots, caFiles, err := loadRootCAs(cfg.IsDev())
		if err != nil {
			return err
		}
		routes = NewRouteTable(routesURLFrom(allowURL), log)
		routes.Interval = al.Interval
		rv = NewReverse(ReverseOptions{
			Routes:           routes,
			Keys:             keys,
			Policy:           pol,
			AllowedPorts:     allowedPorts,
			DevUpstreams:     dev,
			RootCAs:          roots,
			ConnectTimeout:   time.Duration(envInt(EnvConnect, 5)) * time.Second,
			HandshakeTimeout: time.Duration(envInt(EnvHandshake, 10)) * time.Second,
			MaxLifetime:      tmax + 30*time.Second,
			MaxDownBytes:     int64(envInt(EnvMaxDownMB, 64)) << 20,
			MaxConns:         envInt(EnvMaxConns, 4096),
			MaxPerProxy:      envInt(EnvMaxPerProxy, 256),
			OnDeny:           dl.Add,
			Log:              log,
		})
		kids := []string(nil)
		if keys != nil {
			kids = keys.Kids()
		} else {
			log.Warn("egress 封装私钥未配置（" + EnvSealKeys + " / " + EnvSealKeysFile + "）：配了卖家代理的资产全部按 proxy_unavailable 失败")
		}
		log.Info("egress reverse mode", "addr", reverseListen, "routes", routes.URL, "seal_kids", kids,
			"dev_proxy_hosts", len(pol.DevHosts), "dev_ca_files", caFiles)
	}

	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go al.Run(rctx)
	if routes != nil {
		go routes.Run(rctx)
		go rv.Run(rctx)
	}
	dlDone := make(chan struct{})
	go func() { dl.Run(rctx); close(dlDone) }()

	newSrv := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		}
	}
	servers := []*http.Server{newSrv(listen, p)}
	if rv != nil {
		servers = append(servers, newSrv(reverseListen, rv))
	}
	webhookListen := strings.TrimSpace(os.Getenv(EnvWebhookListen))
	if webhookListen != "" {
		servers = append(servers, newSrv(webhookListen, NewWebhookProxy(platformIPs(cfg.EgressPublicIPs, os.Getenv(EnvIngressIPs)), log)))
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		ln, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			cancel()
			<-dlDone
			return fmt.Errorf("egress: 监听 %s: %w", srv.Addr, err)
		}
		go func(srv *http.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(srv, ln)
	}
	// 健康与指标端口：/healthz、/metrics 只绑容器回环；ST_METRICS_ADDR 另开只出 /metrics 的监听给 Prometheus
	if _, err := metrics.StartHealth(rctx, metrics.HealthOptions{Process: "egress", HealthAddr: cfg.HealthAddr, MetricsAddr: cfg.MetricsAddr,
		Gatherer: metrics.NewRegistry(Collectors()...), Log: log}); err != nil {
		if !cfg.IsDev() {
			cancel()
			<-dlDone
			return err
		}
		log.Warn("egress: 健康 / 指标端口没有起来（开发环境继续运行）", "err", err)
	}
	log.Info("egress listening", "addr", listen, "reverse", reverseListen, "webhook", webhookListen, "allowlist", allowURL, "dev_hosts", len(dev), "db", q != nil)
	select {
	case <-ctx.Done():
	case err := <-errc:
		cancel()
		<-dlDone
		return err
	}
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	for _, srv := range servers {
		_ = srv.Shutdown(sctx) // 已劫持的隧道不受 Shutdown 管理，随进程退出断开
	}
	cancel()
	<-dlDone
	return nil
}

// platformIPs 是 CONNECT 拒绝的「平台自己」IP：出口 ST_EGRESS_PUBLIC_IPS 加入口 / 负载均衡 ST_PLATFORM_INGRESS_IPS。
// 只看出口 IP 时，入口走 SLB / EIP 的部署里卖家可以把平台自己的 API 挂成上游、经本代理回环。
func platformIPs(egressIPs, ingressIPs string) []netip.Addr {
	return append(parseIPs(egressIPs), parseIPs(ingressIPs)...)
}

// NewWebhookProxy 是买家 Webhook 出口：不看登记名单，任意公网主机与端口，
// A / AAAA 全部结果逐个查禁止网段与平台 IP、按校验过的 IP 拨号（拨号回调再查一次）；明文 HTTP 拒绝。
// 投递请求小、要快：建连 5 秒、单条 60 秒、下行 1MB、全局 256 路、每主机 16 路。拒绝不写 egress_denied_logs（那张表按卖家资产归因），只记日志。
func NewWebhookProxy(platform []netip.Addr, log *slog.Logger) *Proxy {
	return New(Options{
		OpenHosts:      true,
		PlatformIPs:    platform,
		ConnectTimeout: 5 * time.Second,
		IdleTimeout:    30 * time.Second,
		MaxLifetime:    60 * time.Second,
		HardLifetime:   60 * time.Second,
		MaxDownBytes:   1 << 20,
		MaxConns:       256,
		MaxPerHost:     16,
		Log:            log,
	})
}
