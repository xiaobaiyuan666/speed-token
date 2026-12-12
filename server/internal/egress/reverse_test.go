package egress

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/sealbox"
)

// ---- 证书 ----

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "egress test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return &testCA{cert: c, key: key, pool: pool}
}

func (ca *testCA) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// ---- 假上游与假代理 ----

const (
	upHost    = "api.example.com"
	proxyHost = "proxy.example.net"
	proxyIP   = "8.8.8.8" // 假代理「解析」出的公网地址，拨号时映射到本地监听
)

type upSeen struct {
	Host, Path, RawPath, Query, Auth, ProxyAuth, XFF string
}

// startUpstream 起一个 TLS 上游（证书 api.example.com），返回监听地址。
func startUpstream(t *testing.T, ca *testCA, h http.Handler) string {
	t.Helper()
	if h == nil {
		h = defaultUpstream()
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, upHost)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func defaultUpstream() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/echo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(upSeen{Host: r.Host, Path: r.URL.Path, RawPath: r.URL.RawPath, Query: r.URL.RawQuery,
			Auth: r.Header.Get("Authorization"), ProxyAuth: r.Header.Get("Proxy-Authorization"), XFF: r.Header.Get("X-Forwarded-For")})
	})
	mux.HandleFunc("/v1/redir", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.org/steal", http.StatusFound)
	})
	return mux
}

// fakeProxy 是测试用的卖家代理：http（CONNECT）、https（TLS + CONNECT）或 socks5，带账号校验；无论目标是什么都连到 upstream，
// 并记录收到的目标。
type fakeProxy struct {
	scheme     string
	user, pass string
	upstream   string
	addr       string
	silent     atomic.Bool // 接受连接后不说话（握手超时用例）

	mu      sync.Mutex
	targets []string
	conns   atomic.Int32
}

func startFakeProxy(t *testing.T, scheme, user, pass, upstream string, cert *tls.Certificate) *fakeProxy {
	t.Helper()
	fp := &fakeProxy{scheme: scheme, user: user, pass: pass, upstream: upstream}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if cert != nil {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*cert}})
	}
	fp.addr = ln.Addr().String()
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fp.conns.Add(1)
			go fp.handle(c)
		}
	}()
	return fp
}

func (fp *fakeProxy) port() int {
	_, p, _ := net.SplitHostPort(fp.addr)
	n, _ := strconv.Atoi(p)
	return n
}

func (fp *fakeProxy) seen() []string {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return append([]string(nil), fp.targets...)
}

func (fp *fakeProxy) record(target string) {
	fp.mu.Lock()
	fp.targets = append(fp.targets, target)
	fp.mu.Unlock()
}

func (fp *fakeProxy) handle(c net.Conn) {
	defer c.Close()
	if fp.silent.Load() {
		_, _ = io.Copy(io.Discard, c)
		return
	}
	br := bufio.NewReader(c)
	if fp.scheme == "socks5" {
		fp.handleSOCKS(c, br)
		return
	}
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(fp.user+":"+fp.pass))
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if fp.user != "" && req.Header.Get("Proxy-Authorization") != want {
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
		return
	}
	fp.record(req.Host)
	up, err := net.Dial("tcp", fp.upstream)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer up.Close()
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	pipe(c, br, up)
}

func pipe(c net.Conn, br *bufio.Reader, up net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// handleSOCKS 是最小的 SOCKS5 服务端（RFC 1928 / 1929，只支持 CONNECT 与用户名密码认证）。
func (fp *fakeProxy) handleSOCKS(c net.Conn, br *bufio.Reader) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	if fp.user == "" {
		_, _ = c.Write([]byte{5, 0})
	} else {
		ok := false
		for _, m := range methods {
			ok = ok || m == 2
		}
		if !ok {
			_, _ = c.Write([]byte{5, 0xff})
			return
		}
		_, _ = c.Write([]byte{5, 2})
		v := make([]byte, 2)
		if _, err := io.ReadFull(br, v); err != nil {
			return
		}
		u := make([]byte, v[1])
		_, _ = io.ReadFull(br, u)
		pl, _ := br.ReadByte()
		p := make([]byte, pl)
		_, _ = io.ReadFull(br, p)
		if string(u) != fp.user || string(p) != fp.pass {
			_, _ = c.Write([]byte{1, 1})
			return
		}
		_, _ = c.Write([]byte{1, 0})
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		_, _ = io.ReadFull(br, b)
		host = net.IP(b).String()
	case 3:
		l, _ := br.ReadByte()
		b := make([]byte, l)
		_, _ = io.ReadFull(br, b)
		host = string(b)
	case 4:
		b := make([]byte, 16)
		_, _ = io.ReadFull(br, b)
		host = net.IP(b).String()
	}
	pb := make([]byte, 2)
	_, _ = io.ReadFull(br, pb)
	fp.record(net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb)))))
	up, err := net.Dial("tcp", fp.upstream)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	pipe(c, br, up)
}

// ---- 路由与反代装配 ----

// staticRoutes 与 RouteTable 同语义：rev ≥ 0 精确命中，< 0 取版本号最大的一条。
type staticRoutes struct {
	mu sync.Mutex
	m  map[routeKey]map[int64]Route
}

func (s *staticRoutes) Route(_ context.Context, id int64, slot string, rev int64) (Route, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.m[routeKey{id, slot}]
	if rev >= 0 {
		r, ok := rs[rev]
		return r, ok, true
	}
	var best Route
	ok := false
	for _, r := range rs {
		if !ok || r.Rev > best.Rev {
			best, ok = r, true
		}
	}
	return best, ok, true
}

func (s *staticRoutes) set(r Route) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[routeKey]map[int64]Route{}
	}
	k := routeKey{r.AssetID, r.Slot}
	if s.m[k] == nil {
		s.m[k] = map[int64]Route{}
	}
	s.m[k][r.Rev] = r
}

func (s *staticRoutes) del(id int64, slot string, rev int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m[routeKey{id, slot}], rev)
}

type mapRes struct {
	mu    sync.Mutex
	m     map[string][]netip.Addr
	calls atomic.Int32
}

func (r *mapRes) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.calls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.m[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (r *mapRes) set(host string, a ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[host] = addrs(a...)
}

type revKit struct {
	t      *testing.T
	ca     *testCA
	pub    *sealbox.PublicKey
	keys   *sealbox.Keyring
	routes *staticRoutes
	res    *mapRes
	dn     *denials
	rv     *Reverse
	base   string // http://127.0.0.1:port（LiteLLM 的视角）

	mu     sync.Mutex
	dialed []netip.Addr
	ports  map[netip.Addr]map[int]string // 「公网 IP:端口」→ 本地监听
}

func newRevKit(t *testing.T, mod func(*ReverseOptions)) *revKit {
	t.Helper()
	priv, pubS, err := sealbox.GenerateKey("t1")
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := sealbox.ParseKeyring(priv)
	pub, _ := sealbox.ParsePublicKey(pubS)
	k := &revKit{t: t, ca: newTestCA(t), pub: pub, keys: keys, routes: &staticRoutes{}, res: &mapRes{m: map[string][]netip.Addr{}},
		dn: &denials{}, ports: map[netip.Addr]map[int]string{}}
	k.res.set(proxyHost, proxyIP)
	o := ReverseOptions{Routes: k.routes, Keys: keys, Policy: proxyaddr.Policy{Resolver: k.res}, RootCAs: k.ca.pool,
		HandshakeTimeout: 2 * time.Second, OnDeny: k.dn.add}
	o.dialIP = func(ctx context.Context, ip netip.Addr, port int) (net.Conn, error) {
		k.mu.Lock()
		k.dialed = append(k.dialed, ip)
		local := k.ports[ip][port]
		k.mu.Unlock()
		if local == "" {
			return nil, errors.New("test: connection refused")
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", local)
	}
	if mod != nil {
		mod(&o)
	}
	k.rv = NewReverse(o)
	s := httptest.NewServer(k.rv)
	t.Cleanup(s.Close)
	t.Cleanup(k.rv.closeAll)
	k.base = s.URL
	return k
}

// expose 把代理挂到 proxyIP:port 上。
func (k *revKit) expose(fp *fakeProxy) {
	k.mu.Lock()
	defer k.mu.Unlock()
	ip := netip.MustParseAddr(proxyIP)
	if k.ports[ip] == nil {
		k.ports[ip] = map[int]string{}
	}
	k.ports[ip][fp.port()] = fp.addr
}

// route 登记一条路由，返回资产对外 ID。
func (k *revKit) route(slot, origin string, a proxyaddr.Addr, rev int64) (int64, string) {
	k.t.Helper()
	id := ids.New()
	ext := ids.Format(ids.Asset, id)
	sec, _ := a.Secret()
	sealed, err := sealbox.Seal(k.pub, sec, proxyaddr.SealAAD(ext))
	if err != nil {
		k.t.Fatal(err)
	}
	k.routes.set(Route{AssetID: id, Asset: ext, Slot: slot, Origin: origin, Rev: rev, Sealed: sealed})
	return id, ext
}

func (k *revKit) do(method, path string, hdr map[string]string) (*http.Response, []byte) {
	k.t.Helper()
	req, _ := http.NewRequest(method, k.base+path, nil)
	for h, v := range hdr {
		req.Header.Set(h, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func pAddr(scheme string, port int, user, pass string) proxyaddr.Addr {
	sc, _ := proxyaddr.ParseScheme(scheme)
	return proxyaddr.Addr{Scheme: sc, Host: proxyHost, Port: port, User: user, Pass: pass}
}

// ---- 用例 ----

func TestReverseThreeProxySchemes(t *testing.T) {
	k := newRevKit(t, nil)
	up := startUpstream(t, k.ca, nil)
	proxyCert := k.ca.leaf(t, proxyHost)
	for _, scheme := range []string{"http", "https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			var cert *tls.Certificate
			if scheme == "https" {
				cert = &proxyCert
			}
			fp := startFakeProxy(t, scheme, "alice", "pa:ss@word", up, cert)
			k.expose(fp)
			_, ext := k.route(SlotFormal, "https://"+upHost+":443", pAddr(scheme, fp.port(), "alice", "pa:ss@word"), 1)
			resp, body := k.do("POST", "/x/"+ext+"/f1/v1/echo?a=1&b=%2F", map[string]string{"Authorization": "Bearer sk-up", "X-Forwarded-For": "1.1.1.1"})
			if resp.StatusCode != 200 {
				t.Fatalf("status %d %s reason=%s", resp.StatusCode, body, resp.Header.Get(ReasonHeader))
			}
			var seen upSeen
			_ = json.Unmarshal(body, &seen)
			if seen.Host != upHost || seen.Path != "/v1/echo" || seen.Query != "a=1&b=%2F" || seen.Auth != "Bearer sk-up" {
				t.Fatalf("上游看到的请求不对：%+v", seen)
			}
			if seen.ProxyAuth != "" || seen.XFF != "" {
				t.Fatalf("代理凭证或 X-Forwarded-For 透传到了上游：%+v", seen)
			}
			if got := fp.seen(); len(got) != 1 || got[0] != upHost+":443" {
				t.Fatalf("代理收到的目标 = %v（应为域名，由代理做远端 DNS）", got)
			}
			// 凭证只在 Transport 的代理 URL 里，entry 上的地址与日志字符串都不含
			k.rv.mu.Lock()
			for _, e := range k.rv.entries {
				if e.proxy.User != "" || e.proxy.Pass != "" || strings.Contains(e.proxyStr, "alice") || strings.Contains(e.proxyStr, "word") {
					t.Fatalf("entry 上留了凭证：%+v %s", e.proxy, e.proxyStr)
				}
			}
			k.rv.mu.Unlock()
			// 连接复用：第二次请求不再建连
			before := fp.conns.Load()
			if resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.StatusCode != 200 || fp.conns.Load() != before {
				t.Fatalf("第二次请求 status=%d conns %d→%d", resp.StatusCode, before, fp.conns.Load())
			}
		})
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, ip := range k.dialed {
		if ip.String() != proxyIP {
			t.Fatalf("拨了未校验的地址 %s", ip)
		}
	}
	if k.res.calls.Load() != 3 {
		t.Fatalf("每次新建连接解析一次代理主机，实际 %d 次", k.res.calls.Load())
	}
}

func TestReverseProxyAuthFailed(t *testing.T) {
	k := newRevKit(t, nil)
	up := startUpstream(t, k.ca, nil)
	for _, scheme := range []string{"http", "socks5"} {
		fp := startFakeProxy(t, scheme, "alice", "right", up, nil)
		k.expose(fp)
		id, ext := k.route(SlotFormal, "https://"+upHost, pAddr(scheme, fp.port(), "alice", "wrong"), 1)
		resp, body := k.do("GET", "/x/"+ext+"/f/v1/echo", nil)
		if resp.StatusCode != 502 || resp.Header.Get(ReasonHeader) != ReasonProxyAuthFailed {
			t.Fatalf("%s: status %d reason %q", scheme, resp.StatusCode, resp.Header.Get(ReasonHeader))
		}
		if strings.Contains(string(body), proxyHost) || strings.Contains(string(body), "alice") {
			t.Fatalf("%s: 响应正文泄露代理信息：%s", scheme, body)
		}
		d := k.dn.last(t)
		if d.Reason != ReasonProxyAuthFailed || d.AssetID != id || d.Host != upHost {
			t.Fatalf("%s: 拒绝记录 %+v", scheme, d)
		}
	}
}

func TestReverseProxyForbiddenAndRebinding(t *testing.T) {
	k := newRevKit(t, nil)
	up := startUpstream(t, k.ca, nil)
	fp := startFakeProxy(t, "http", "", "", up, nil)
	k.expose(fp)
	// 代理域名解析出的地址里有一个内网：整体拒绝，一次都不拨
	k.res.set(proxyHost, proxyIP, "10.0.0.7")
	id, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp.port(), "", ""), 1)
	resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil)
	if resp.StatusCode != 502 || resp.Header.Get(ReasonHeader) != ReasonProxyForbidden {
		t.Fatalf("status %d reason %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
	if d := k.dn.last(t); d.Reason != ReasonProxyForbidden || d.AssetID != id || d.IP.String() != "10.0.0.7" {
		t.Fatalf("拒绝记录 %+v", d)
	}
	k.mu.Lock()
	n := len(k.dialed)
	k.mu.Unlock()
	if n != 0 {
		t.Fatalf("命中禁止网段仍拨号 %d 次", n)
	}
	// DNS 重绑定：先解析到公网通过，连接池重建后同一域名解析到内网 → 新连接被拒（每次建连都重新校验）
	k.res.set(proxyHost, proxyIP)
	_, ext2 := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp.port(), "", ""), 1)
	if resp, _ := k.do("GET", "/x/"+ext2+"/f/v1/echo", nil); resp.StatusCode != 200 {
		t.Fatalf("公网解析应通过：%d", resp.StatusCode)
	}
	k.rv.closeAll()
	k.res.set(proxyHost, "169.254.169.254")
	if resp, _ := k.do("GET", "/x/"+ext2+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyForbidden {
		t.Fatalf("重绑定到元数据地址应拒绝：%d %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
	// 拨号回调兜底：按校验过的 IP 拨号时，Control 再查一次（127.0.0.1 上确实有监听，仍被拦）
	if _, err := dialChecked(context.Background(), netip.MustParseAddr("127.0.0.1"), fp.port(), time.Second, nil); !errors.Is(err, errForbiddenDial) {
		t.Fatalf("Control 应拦截禁止网段：%v", err)
	}
	// 代理是 IP 字面量且在禁止网段
	_, ext3 := k.route(SlotFormal, "https://"+upHost, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "192.168.1.10", Port: 3128}, 1)
	if resp, _ := k.do("GET", "/x/"+ext3+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyForbidden {
		t.Fatalf("内网 IP 代理应拒绝：%q", resp.Header.Get(ReasonHeader))
	}
}

func TestReverseRedirectRewritten(t *testing.T) {
	k := newRevKit(t, nil)
	up := startUpstream(t, k.ca, nil)
	fp := startFakeProxy(t, "http", "", "", up, nil)
	k.expose(fp)
	id, ext := k.route(SlotPending, "https://"+upHost, pAddr("http", fp.port(), "", ""), 2)
	resp, _ := k.do("GET", "/x/"+ext+"/p/v1/redir", nil)
	if resp.StatusCode != 502 || resp.Header.Get(ReasonHeader) != ReasonUpstreamRedirect || resp.Header.Get("Location") != "" {
		t.Fatalf("3xx 应改写为 502：status %d reason %q location %q", resp.StatusCode, resp.Header.Get(ReasonHeader), resp.Header.Get("Location"))
	}
	if d := k.dn.last(t); d.Reason != ReasonUpstreamRedirect || d.AssetID != id {
		t.Fatalf("拒绝记录 %+v", d)
	}
}

func TestReverseStreamChunksArriveIncrementally(t *testing.T) {
	k := newRevKit(t, nil)
	gate := make(chan struct{})
	up := startUpstream(t, k.ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select { // 客户端收到第一块之前不发后面的：缓冲了就会卡住
		case <-gate:
		case <-time.After(5 * time.Second):
			return
		}
		for i := 0; i < 3; i++ {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	fp := startFakeProxy(t, "socks5", "", "", up, nil)
	k.expose(fp)
	_, ext := k.route(SlotFormal, "https://"+upHost, pAddr("socks5", fp.port(), "", ""), 1)
	resp, err := http.Post(k.base+"/x/"+ext+"/f/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("第一块没有立即到达：%q %v", line, err)
	}
	close(gate)
	rest, err := io.ReadAll(br)
	if err != nil || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
		t.Fatalf("流式被截断：%q %v", rest, err)
	}
}

func TestReverseRouteMissingAndBadPaths(t *testing.T) {
	k := newRevKit(t, nil)
	missing := ids.New()
	resp, _ := k.do("GET", "/x/"+ids.Format(ids.Asset, missing)+"/f/v1/models", nil)
	if resp.StatusCode != 404 || resp.Header.Get(ReasonHeader) != ReasonProxyUnavailable {
		t.Fatalf("缺路由：%d %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
	if d := k.dn.last(t); d.AssetID != missing || d.Reason != ReasonProxyUnavailable {
		t.Fatalf("拒绝记录 %+v", d)
	}
	for _, p := range []string{"/", "/v1/models", "/x/", "/x/ast_zz/f/v1", "/x/" + ids.Format(ids.Listing, missing) + "/f/v1", "/x/" + ids.Format(ids.Asset, missing) + "/q/v1",
		"/x/" + ids.Format(ids.Asset, missing) + "/f-1/v1", "/x/" + ids.Format(ids.Asset, missing) + "/f1x/v1", "/x/" + ids.Format(ids.Asset, missing) + "/x1/v1"} {
		if resp, _ := k.do("GET", p, nil); resp.StatusCode != 404 || resp.Header.Get(ReasonHeader) != "" {
			t.Fatalf("%s: %d %q", p, resp.StatusCode, resp.Header.Get(ReasonHeader))
		}
	}
	if resp, body := k.do("GET", "/healthz", nil); resp.StatusCode != 200 || !strings.Contains(string(body), `"reverse":true`) {
		t.Fatalf("healthz %d %s", resp.StatusCode, body)
	}
}

func TestReverseUnsealFailures(t *testing.T) {
	k := newRevKit(t, nil)
	// 密文是给别的资产封的（AAD 不符）
	id, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", 3128, "", ""), 1)
	other := ids.Format(ids.Asset, ids.New())
	sec, _ := pAddr("http", 3128, "", "").Secret()
	sealed, _ := sealbox.Seal(k.pub, sec, proxyaddr.SealAAD(other))
	k.routes.set(Route{AssetID: id, Asset: ext, Slot: SlotFormal, Origin: "https://" + upHost, Rev: 2, Sealed: sealed})
	resp, body := k.do("GET", "/x/"+ext+"/f/v1/echo", nil)
	if resp.StatusCode != 502 || resp.Header.Get(ReasonHeader) != ReasonProxyUnavailable {
		t.Fatalf("AAD 不符：%d %q %s", resp.StatusCode, resp.Header.Get(ReasonHeader), body)
	}
	// 没配私钥
	k2 := newRevKit(t, func(o *ReverseOptions) { o.Keys = nil })
	_, ext2 := k2.route(SlotFormal, "https://"+upHost, pAddr("http", 3128, "", ""), 1)
	if resp, _ := k2.do("GET", "/x/"+ext2+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyUnavailable {
		t.Fatalf("没有私钥：%q", resp.Header.Get(ReasonHeader))
	}
	// 密文里的代理配置不合规（端口 22）
	_, ext3 := k.route(SlotFormal, "https://"+upHost, pAddr("http", 22, "", ""), 1)
	if resp, _ := k.do("GET", "/x/"+ext3+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyUnavailable {
		t.Fatalf("代理端口不合规：%q", resp.Header.Get(ReasonHeader))
	}
}

func TestReverseUpstreamRules(t *testing.T) {
	k := newRevKit(t, func(o *ReverseOptions) {
		o.AllowedPorts = func(context.Context) []int { return []int{8443} }
		o.DevUpstreams = map[string]string{"mockupstream:9443": ""}
	})
	a := pAddr("http", 3128, "", "")
	cases := map[string]string{
		"http://" + upHost:          ReasonPlainHTTP,
		"https://10.0.0.1":          ReasonForbiddenIP,
		"https://1.1.1.1":           ReasonHostNotAllowed,
		"https://" + upHost + ":22": ReasonPortNotAllowed,
	}
	for origin, want := range cases {
		_, ext := k.route(SlotFormal, origin, a, 1)
		if resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != want {
			t.Fatalf("%s: %d %q, want %s", origin, resp.StatusCode, resp.Header.Get(ReasonHeader), want)
		}
	}
	// allowed_ports 与开发白名单上游只放宽端口：照样经代理（这里代理连不上 → proxy_unreachable，说明没有走直连）
	for _, origin := range []string{"https://" + upHost + ":8443", "https://mockupstream:9443"} {
		_, ext := k.route(SlotFormal, origin, a, 1)
		if resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyUnreachable {
			t.Fatalf("%s: %q", origin, resp.Header.Get(ReasonHeader))
		}
	}
}

func TestReverseTLSFailures(t *testing.T) {
	k := newRevKit(t, nil)
	up := startUpstream(t, k.ca, nil)
	// https 代理用了不受信任的自签证书：握手失败，没有任何跳过校验的开关
	rogue := newTestCA(t).leaf(t, proxyHost)
	fp := startFakeProxy(t, "https", "", "", up, &rogue)
	k.expose(fp)
	_, ext := k.route(SlotFormal, "https://"+upHost, pAddr("https", fp.port(), "", ""), 1)
	if resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonProxyUnreachable {
		t.Fatalf("代理证书不受信任：%q", resp.Header.Get(ReasonHeader))
	}
	// 上游证书不受信任（例如卖家代理在中间解密）：upstream_tls_failed
	other := newTestCA(t)
	up2 := startUpstream(t, other, nil)
	fp2 := startFakeProxy(t, "http", "", "", up2, nil)
	k.expose(fp2)
	_, ext2 := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp2.port(), "", ""), 1)
	if resp, _ := k.do("GET", "/x/"+ext2+"/f/v1/echo", nil); resp.Header.Get(ReasonHeader) != ReasonUpstreamTLS {
		t.Fatalf("上游证书不受信任：%q", resp.Header.Get(ReasonHeader))
	}
}

func TestReverseHandshakeTimeout(t *testing.T) {
	k := newRevKit(t, func(o *ReverseOptions) { o.HandshakeTimeout = 300 * time.Millisecond })
	fp := startFakeProxy(t, "http", "", "", "127.0.0.1:1", nil)
	fp.silent.Store(true) // 收了 CONNECT 不回（标准库对 CONNECT 默认等 1 分钟）
	k.expose(fp)
	_, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp.port(), "", ""), 1)
	start := time.Now()
	resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil)
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("握手超时没生效：%s", el)
	}
	if resp.StatusCode != 502 || resp.Header.Get(ReasonHeader) != ReasonProxyUnreachable {
		t.Fatalf("status %d reason %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
}

func TestReversePerProxyLimitAndRevChange(t *testing.T) {
	k := newRevKit(t, func(o *ReverseOptions) { o.MaxPerProxy = 1 })
	hold := make(chan struct{})
	entered := make(chan struct{}, 1)
	mux := defaultUpstream().(*http.ServeMux)
	mux.HandleFunc("/v1/slow", func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-hold
	})
	up := startUpstream(t, k.ca, mux)
	fp := startFakeProxy(t, "http", "", "", up, nil)
	k.expose(fp)
	id, ext := k.route(SlotFormal, "https://"+upHost, pAddr("http", fp.port(), "", ""), 1)
	done := make(chan struct{})
	go func() { defer close(done); k.do("GET", "/x/"+ext+"/f/v1/slow", nil) }()
	<-entered
	resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil)
	close(hold)
	<-done
	if resp.StatusCode != 503 {
		t.Fatalf("每代理并发上限应回 503：%d", resp.StatusCode)
	}
	// 版本号变化（正式代理切换）：新版本号用新连接池（重新建连）；过渡期里旧版本号的地址仍命中旧路由、沿用旧连接池，两边不互相顶替
	if resp, _ := k.do("GET", "/x/"+ext+"/f1/v1/echo", nil); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	conns := fp.conns.Load()
	entry := func(rev int64) *routeEntry {
		k.rv.mu.Lock()
		defer k.rv.mu.Unlock()
		return k.rv.entries[entryKey{id, SlotFormal, rev}]
	}
	old := entry(1)
	sec, _ := pAddr("http", fp.port(), "", "").Secret()
	sealed, _ := sealbox.Seal(k.pub, sec, proxyaddr.SealAAD(ext))
	k.routes.set(Route{AssetID: id, Asset: ext, Slot: SlotFormal, Origin: "https://" + upHost, Rev: 2, Sealed: sealed})
	if resp, _ := k.do("GET", "/x/"+ext+"/f2/v1/echo", nil); resp.StatusCode != 200 || fp.conns.Load() != conns+1 {
		t.Fatalf("新版本号应新建连接：status %d conns %d→%d", resp.StatusCode, conns, fp.conns.Load())
	}
	if e := entry(2); e == nil || e == old || e.rev != 2 {
		t.Fatal("新版本号没有自己的连接池")
	}
	if resp, _ := k.do("GET", "/x/"+ext+"/f1/v1/echo", nil); resp.StatusCode != 200 || entry(1) != old || fp.conns.Load() != conns+1 {
		t.Fatalf("旧版本号应沿用旧连接池：status %d conns %d→%d", resp.StatusCode, conns, fp.conns.Load())
	}
	// 不带版本号的旧写法取最新版本
	if resp, _ := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.StatusCode != 200 || fp.conns.Load() != conns+1 {
		t.Fatalf("旧写法：status %d conns %d→%d", resp.StatusCode, conns, fp.conns.Load())
	}
	// 过渡期结束、旧版本号的路由下架：旧地址 404 proxy_unavailable，拒绝记录带槽位与版本号
	k.routes.del(id, SlotFormal, 1)
	if resp, _ := k.do("GET", "/x/"+ext+"/f1/v1/echo", nil); resp.StatusCode != 404 || resp.Header.Get(ReasonHeader) != ReasonProxyUnavailable {
		t.Fatalf("旧版本号下架后：%d %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
	if d := k.dn.last(t); d.Slot != SlotFormal || d.Rev != 1 || d.AssetID != id {
		t.Fatalf("拒绝记录 %+v", d)
	}
	// 同一版本号的密文或 origin 变了（不应发生，兜底）：换新连接池
	sealed2, _ := sealbox.Seal(k.pub, sec, proxyaddr.SealAAD(ext))
	k.routes.set(Route{AssetID: id, Asset: ext, Slot: SlotFormal, Origin: "https://" + upHost, Rev: 2, Sealed: sealed2})
	before := entry(2)
	if resp, _ := k.do("GET", "/x/"+ext+"/f2/v1/echo", nil); resp.StatusCode != 200 || entry(2) == before {
		t.Fatal("同版本号密文变化应重建连接池")
	}
	// 长期不用的连接池回收
	k.rv.prune(time.Now().Add(time.Hour))
	if entry(1) != nil || entry(2) != nil {
		t.Fatal("prune 没回收")
	}
}

// critique S5：开发假代理（ST_DEV_PROXY_HOSTS）只放宽代理地址检查，流量必须真的经过代理。
func TestReverseDevProxyHostGoesThroughProxy(t *testing.T) {
	var fpAddr atomic.Value
	k := newRevKit(t, func(o *ReverseOptions) {
		o.Policy.DevHosts = proxyaddr.ParseDevHosts("devproxy")
		o.dialHost = func(ctx context.Context, addr string) (net.Conn, error) {
			if !strings.HasPrefix(addr, "devproxy:") {
				return nil, errors.New("unexpected dev dial " + addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", fpAddr.Load().(string))
		}
	})
	up := startUpstream(t, k.ca, nil)
	fp := startFakeProxy(t, "socks5", "dev", "devpass", up, nil)
	fpAddr.Store(fp.addr)
	_, ext := k.route(SlotFormal, "https://"+upHost, proxyaddr.Addr{Scheme: proxyaddr.SOCKS5, Host: "devproxy", Port: fp.port(), User: "dev", Pass: "devpass"}, 1)
	if resp, body := k.do("GET", "/x/"+ext+"/f/v1/echo", nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s %q", resp.StatusCode, body, resp.Header.Get(ReasonHeader))
	}
	if got := fp.seen(); len(got) != 1 || got[0] != upHost+":443" {
		t.Fatalf("开发假代理没有收到目标：%v", got)
	}
	if k.res.calls.Load() != 0 {
		t.Fatal("开发假代理不应走解析与网段检查")
	}
}

func TestRouteTableFetchETagAndMiss(t *testing.T) {
	id := ids.New()
	ext := ids.Format(ids.Asset, id)
	var body atomic.Value
	body.Store(`{"version":"v1","routes":[]}`)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b := body.Load().(string)
		var x struct{ Version string }
		_ = json.Unmarshal([]byte(b), &x)
		if r.Header.Get("If-None-Match") == `"`+x.Version+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = io.WriteString(w, b)
	}))
	defer srv.Close()
	rt := NewRouteTable(srv.URL, nil)
	rt.MinRefetch = 50 * time.Millisecond
	ctx := context.Background()
	if _, ok, loaded := rt.Route(ctx, id, SlotFormal, -1); ok || !loaded {
		t.Fatal("空表应已加载且查不到")
	}
	time.Sleep(60 * time.Millisecond)
	body.Store(`{"version":"v2","routes":[{"asset":"` + ext + `","slot":"f","origin":"https://a.example.com:443","rev":3,"sealed":"AQI="},
		{"asset":"bad","slot":"f"},{"asset":"` + ext + `","slot":"x"},{"asset":"` + ext + `","slot":"f","rev":-1}]}`)
	r, ok, _ := rt.Route(ctx, id, SlotFormal, 3)
	if !ok || r.Rev != 3 || string(r.Sealed) != "\x01\x02" || r.Asset != ext {
		t.Fatalf("未命中应补拉：%+v %v", r, ok)
	}
	// 按版本号精确命中（审查问题 1、2）：缓存里有这个版本号不补拉；没有（新的待生效变更、刚切换的正式代理）就补拉一次拿到它，
	// 绝不把缓存里别的版本号的路由当成它
	time.Sleep(60 * time.Millisecond)
	n0 := calls.Load()
	if r, ok, _ := rt.Route(ctx, id, SlotFormal, 3); !ok || r.Rev != 3 || calls.Load() != n0 {
		t.Fatalf("命中不应补拉：%+v calls %d→%d", r, n0, calls.Load())
	}
	// 新版本 4 与过渡期的旧版本 3 同时在表里；p 槽位用 pending_version_id 作版本号
	body.Store(`{"version":"v3","routes":[{"asset":"` + ext + `","slot":"f","origin":"https://b.example.com:443","rev":4,"sealed":"AQM="},
		{"asset":"` + ext + `","slot":"f","origin":"https://a.example.com:443","rev":3,"sealed":"AQI="},
		{"asset":"` + ext + `","slot":"p","origin":"https://c.example.com:443","rev":9000000001,"sealed":"AQQ="}]}`)
	if r, ok, _ := rt.Route(ctx, id, SlotFormal, 4); !ok || r.Rev != 4 || r.Origin != "https://b.example.com:443" || calls.Load() != n0+1 {
		t.Fatalf("新版本号应补拉：%+v calls %d→%d", r, n0, calls.Load())
	}
	if r, ok, _ := rt.Route(ctx, id, SlotFormal, 3); !ok || r.Origin != "https://a.example.com:443" {
		t.Fatalf("过渡期旧版本号应命中旧路由：%+v", r)
	}
	if r, ok, _ := rt.Route(ctx, id, SlotFormal, -1); !ok || r.Rev != 4 {
		t.Fatalf("不带版本号取最新：%+v", r)
	}
	if r, ok, _ := rt.Route(ctx, id, SlotPending, 9000000001); !ok || r.Origin != "https://c.example.com:443" {
		t.Fatalf("p 槽位：%+v", r)
	}
	// 放弃后再提交：新待生效变更的版本号不同，缓存里的旧 p 路由不会被命中
	time.Sleep(60 * time.Millisecond)
	if _, ok, _ := rt.Route(ctx, id, SlotPending, 9000000002); ok {
		t.Fatal("别的版本号不应命中")
	}
	time.Sleep(60 * time.Millisecond)
	// 未命中时等间隔满再拉——并发未命中共用一次补拉，连续未命中的拉取频率不超过每 MinRefetch 一次
	before := calls.Load()
	tc := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); rt.Route(ctx, id, SlotPending, 1) }()
	}
	wg.Wait()
	if n, max := calls.Load()-before, int32(time.Since(tc)/rt.MinRefetch)+1; n > max {
		t.Fatalf("并发未命中应共用一次补拉（按间隔计）：%d 次 > %d", n, max)
	}
	before = calls.Load()
	t0 := time.Now()
	for i := 0; i < 10; i++ {
		rt.Route(ctx, id, SlotPending, 1)
	}
	if n, max := calls.Load()-before, int32(time.Since(t0)/rt.MinRefetch)+1; n > max {
		t.Fatalf("补拉应受最小间隔限制：%d 次 > %d", n, max)
	}
	srv.Close()
	_ = rt.Refresh(ctx, true)
	if _, ok, _ := rt.Route(ctx, id, SlotFormal, 4); !ok {
		t.Fatal("拉取失败应沿用旧表")
	}
	never := NewRouteTable("http://127.0.0.1:1/routes", nil)
	if _, ok, loaded := never.Route(ctx, id, SlotFormal, -1); ok || loaded {
		t.Fatal("从未加载成功应 loaded=false")
	}
}

func TestLoadSealKeysAndRootCAs(t *testing.T) {
	priv, _, _ := sealbox.GenerateKey("k1")
	t.Setenv(EnvSealKeys, priv)
	t.Setenv(EnvSealKeysFile, "")
	kr, err := LoadSealKeys()
	if err != nil || kr == nil || kr.Current().Kid != "k1" {
		t.Fatalf("%v %v", kr, err)
	}
	if _, set := os.LookupEnv(EnvSealKeys); set {
		t.Fatal("读完应清除环境变量")
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "keys")
	priv2, _, _ := sealbox.GenerateKey("k2")
	_ = os.WriteFile(f, []byte(priv2+"\n"+priv+"\n"), 0o600)
	t.Setenv(EnvSealKeysFile, f)
	if kr, err := LoadSealKeys(); err != nil || kr.Current().Kid != "k2" || len(kr.Kids()) != 2 {
		t.Fatalf("文件：%v %v", kr, err)
	}
	t.Setenv(EnvSealKeysFile, "")
	if kr, err := LoadSealKeys(); err != nil || kr != nil {
		t.Fatal("都没配应返回 nil")
	}
	t.Setenv(EnvSealKeys, "k1:bad")
	if _, err := LoadSealKeys(); err == nil || strings.Contains(err.Error(), "bad") {
		t.Fatalf("坏密钥：%v", err)
	}
	// 开发 CA：只在非生产加载
	ca := newTestCA(t)
	pemFile := filepath.Join(dir, "ca.pem")
	_ = os.WriteFile(pemFile, pemCert(ca.cert), 0o644)
	t.Setenv(EnvDevUpstreamCA, pemFile)
	t.Setenv(EnvDevProxyCA, pemFile)
	if pool, files, err := loadRootCAs(true); err != nil || pool == nil || len(files) != 1 {
		t.Fatalf("dev CA: %v %v", files, err)
	}
	if pool, _, _ := loadRootCAs(false); pool != nil {
		t.Fatal("生产不应加载开发 CA")
	}
	if routesURLFrom("http://h:1/internal/egress/allowlist") != "http://h:1/internal/egress/routes" {
		t.Fatal("routes URL 推导不对")
	}
}

func pemCert(c *x509.Certificate) []byte {
	return []byte("-----BEGIN CERTIFICATE-----\n" + base64.StdEncoding.EncodeToString(c.Raw) + "\n-----END CERTIFICATE-----\n")
}
