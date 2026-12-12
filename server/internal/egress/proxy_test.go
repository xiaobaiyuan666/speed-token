package egress

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/netguard"
)

// ---- 测试替身 ----

type staticHosts map[string][]int

func (s staticHosts) Allowed(_ context.Context, host string, port int) (bool, bool) {
	ports, ok := s[host]
	if !ok {
		return false, true
	}
	if port == 0 {
		return true, true
	}
	for _, p := range ports {
		if p == port {
			return true, true
		}
	}
	return false, true
}

// seqResolver 第 n 次解析返回 answers[n]（超出用最后一个），记录调用次数。
type seqResolver struct {
	mu      sync.Mutex
	answers [][]netip.Addr
	calls   int
}

func (r *seqResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.calls
	r.calls++
	if i >= len(r.answers) {
		i = len(r.answers) - 1
	}
	return r.answers[i], nil
}

func addrs(s ...string) []netip.Addr {
	var out []netip.Addr
	for _, x := range s {
		out = append(out, netip.MustParseAddr(x))
	}
	return out
}

type denials struct {
	mu sync.Mutex
	l  []Denial
}

func (d *denials) add(x Denial) { d.mu.Lock(); d.l = append(d.l, x); d.mu.Unlock() }
func (d *denials) last(t *testing.T) Denial {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.l) == 0 {
		t.Fatal("没有拒绝记录")
	}
	return d.l[len(d.l)-1]
}
func (d *denials) n() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.l) }

// startEcho 起一个回显 TCP 服务（模拟上游）。
func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

// newTestProxy 把拨号替换成：记录要拨的 IP，然后连到本地回显服务。
func newTestProxy(t *testing.T, o Options, echo string) (*Proxy, *[]netip.Addr, *denials) {
	t.Helper()
	var dialed []netip.Addr
	var mu sync.Mutex
	dn := &denials{}
	o.OnDeny = dn.add
	o.dialIP = func(ctx context.Context, ip netip.Addr, port int) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, ip)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echo)
	}
	return New(o), &dialed, dn
}

// connect 向代理发 CONNECT，返回状态码与（成功时）隧道连接。
func connect(t *testing.T, proxyAddr, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		c.Close()
		return resp.StatusCode, nil, nil
	}
	return 200, c, br
}

func serve(t *testing.T, p *Proxy) string {
	t.Helper()
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://")
}

// ---- 用例 ----

func TestForbiddenNetworks(t *testing.T) {
	for _, s := range []string{"10.1.2.3", "127.0.0.1", "169.254.169.254", "172.17.0.2", "192.168.1.1", "100.64.0.1",
		"198.18.0.213", "0.0.0.0", "224.0.0.1", "::1", "fd00::1", "fe80::1", "::ffff:10.0.0.1"} {
		if !netguard.Forbidden(netip.MustParseAddr(s)) {
			t.Errorf("%s 应禁止", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "93.184.216.34", "2606:4700::1111"} {
		if netguard.Forbidden(netip.MustParseAddr(s)) {
			t.Errorf("%s 应允许", s)
		}
	}
	// 开发 fake-IP 放行只影响 198.18.0.0/15
	netguard.SetDevAllowed([]netip.Prefix{netguard.FakeIPPrefix})
	defer netguard.SetDevAllowed(nil)
	if netguard.Forbidden(netip.MustParseAddr("198.18.0.213")) || !netguard.Forbidden(netip.MustParseAddr("169.254.169.254")) {
		t.Fatal("开发放行范围不对")
	}
}

func TestConnectForbiddenIPDenied(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34", "10.0.0.5")}} // 任何一个落在禁止网段即拒绝
	p, dialed, dn := newTestProxy(t, Options{Hosts: staticHosts{"up.example.com": {443}}, Resolver: res}, echo)
	addr := serve(t, p)
	if code, _, _ := connect(t, addr, "up.example.com:443"); code != 403 {
		t.Fatalf("code = %d", code)
	}
	d := dn.last(t)
	if d.Reason != ReasonForbiddenIP || d.IP.String() != "10.0.0.5" || d.Host != "up.example.com" || d.Port != 443 {
		t.Fatalf("denial = %+v", d)
	}
	if len(*dialed) != 0 {
		t.Fatal("拒绝时不应拨号")
	}
	// IP 字面量（上游 302 到元数据地址）
	if code, _, _ := connect(t, addr, "169.254.169.254:443"); code != 403 {
		t.Fatalf("code = %d", code)
	}
	if d := dn.last(t); d.Reason != ReasonForbiddenIP || d.IP.String() != "169.254.169.254" {
		t.Fatalf("denial = %+v", d)
	}
	// 平台自己的出口 IP（防回环）
	p2, _, dn2 := newTestProxy(t, Options{Hosts: staticHosts{"up.example.com": {443}}, PlatformIPs: addrs("93.184.216.34"),
		Resolver: &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}}, echo)
	if code, _, _ := connect(t, serve(t, p2), "up.example.com:443"); code != 403 || dn2.last(t).Reason != ReasonForbiddenIP {
		t.Fatalf("平台出口 IP 应拒绝: %d", code)
	}
}

// DNS 重绑定：校验时解析到公网，之后再解析会变成内网。代理只解析一次，并按校验过的 IP 拨号。
func TestDNSRebindingDialsValidatedIP(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34"), addrs("169.254.169.254")}}
	p, dialed, _ := newTestProxy(t, Options{Hosts: staticHosts{"rebind.example.com": {443}}, Resolver: res}, echo)
	addr := serve(t, p)
	code, c, _ := connect(t, addr, "rebind.example.com:443")
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	c.Close()
	if res.calls != 1 {
		t.Fatalf("每次建连只能解析一次，实际 %d 次", res.calls)
	}
	if len(*dialed) != 1 || (*dialed)[0].String() != "93.184.216.34" {
		t.Fatalf("应按校验过的 IP 拨号: %v", *dialed)
	}
	// 第二次建连：这次解析到内网，被拒
	if code, _, _ := connect(t, addr, "rebind.example.com:443"); code != 403 {
		t.Fatalf("重绑定到内网后应拒绝: %d", code)
	}
	// 默认拨号器的 Control 兜底：直接拨禁止网段的 IP 也连不上
	if _, err := New(Options{}).defaultDialIP(context.Background(), netip.MustParseAddr("127.0.0.1"), 443); err == nil ||
		!strings.Contains(err.Error(), errForbiddenDial.Error()) {
		t.Fatalf("Control 应拒绝 127.0.0.1: %v", err)
	}
}

func TestPortRules(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	extra := []int{}
	p, _, dn := newTestProxy(t, Options{Hosts: staticHosts{"up.example.com": {443, 8443}}, Resolver: res,
		AllowedPorts: func(context.Context) []int { return extra }}, echo)
	addr := serve(t, p)
	// 8443 登记了但不在允许端口
	if code, _, _ := connect(t, addr, "up.example.com:8443"); code != 403 || dn.last(t).Reason != ReasonPortNotAllowed {
		t.Fatalf("8443 未放行应拒绝: %d", code)
	}
	// 22 没登记
	if code, _, _ := connect(t, addr, "up.example.com:22"); code != 403 || dn.last(t).Reason != ReasonPortNotAllowed {
		t.Fatalf("22 应拒绝: %d", code)
	}
	// 系统设置加入 8443 后放行
	extra = []int{8443}
	code, c, _ := connect(t, addr, "up.example.com:8443")
	if code != 200 {
		t.Fatalf("加入允许端口后应放行: %d", code)
	}
	c.Close()
}

func TestUnregisteredHostDenied(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	p, dialed, dn := newTestProxy(t, Options{Hosts: staticHosts{"up.example.com": {443}}, Resolver: res}, echo)
	addr := serve(t, p)
	if code, _, _ := connect(t, addr, "evil.example.net:443"); code != 403 {
		t.Fatalf("code = %d", code)
	}
	if d := dn.last(t); d.Reason != ReasonHostNotAllowed || d.Host != "evil.example.net" {
		t.Fatalf("denial = %+v", d)
	}
	if res.calls != 0 || len(*dialed) != 0 {
		t.Fatal("名单外主机不应解析、不应拨号")
	}
	// 名单从未加载：一律拒绝
	p2, _, dn2 := newTestProxy(t, Options{Hosts: &Allowlist{URL: "http://127.0.0.1:1/none", Client: &http.Client{Timeout: time.Second},
		Log: p.o.Log}, Resolver: res}, echo)
	if code, _, _ := connect(t, serve(t, p2), "up.example.com:443"); code != 403 || dn2.last(t).Reason != ReasonAllowlistFailed {
		t.Fatalf("名单不可用应拒绝: %d", code)
	}
}

func TestConnectTunnelForwards(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("2606:4700::1111", "93.184.216.34")}}
	p, dialed, dn := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res}, echo)
	addr := serve(t, p)
	code, c, br := connect(t, addr, "api.example.com:443")
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	defer c.Close()
	for _, msg := range []string{"hello upstream\n", strings.Repeat("x", 100000) + "\n"} {
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != msg {
			t.Fatalf("回显不一致: %v", err)
		}
	}
	if dn.n() != 0 || len(*dialed) != 1 || (*dialed)[0].String() != "2606:4700::1111" {
		t.Fatalf("dialed=%v denials=%d", *dialed, dn.n())
	}
	if _, _, active := p.Stats(); active != 1 {
		t.Fatalf("active = %d", active)
	}
}

func TestTunnelIdleAndDownLimit(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res,
		IdleTimeout: 300 * time.Millisecond, MaxDownBytes: 1000, MaxDownBytesHard: 1000}, echo)
	addr := serve(t, p)
	// 空闲回收
	_, c, br := connect(t, addr, "api.example.com:443")
	start := time.Now()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("空闲隧道应被关闭")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("空闲回收太慢: %v", el)
	}
	c.Close()
	// 下行超限
	_, c, br = connect(t, addr, "api.example.com:443")
	defer c.Close()
	_, _ = io.WriteString(c, strings.Repeat("y", 4000))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _ := io.Copy(io.Discard, br)
	if n > 1000 {
		t.Fatalf("下行应在 1000 字节内截断，实际 %d", n)
	}
}

// startDelayEcho 是每收到一段数据先等 delay 再原样回写的上游（模拟等首字）。
func startDelayEcho(t *testing.T, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						time.Sleep(delay)
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// 连接池复用的隧道过了软上限也不在请求中途断开，只在「响应收完、安静 DrainQuiet」的间隙断；
// 等首字（最后是客户端→上游）时不断；下行软上限同理，硬上限无条件截断。
func TestTunnelSoftLimitsDrainBetweenRequests(t *testing.T) {
	res := func() *seqResolver { return &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}} }

	t.Run("复用隧道过了时长软上限：请求照常完成，间隙才断", func(t *testing.T) {
		p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res(),
			IdleTimeout: 10 * time.Second, MaxLifetime: 150 * time.Millisecond, HardLifetime: 10 * time.Second, DrainQuiet: 250 * time.Millisecond}, startEcho(t))
		addr := serve(t, p)
		_, c, br := connect(t, addr, "api.example.com:443")
		defer c.Close()
		deadline := time.Now().Add(600 * time.Millisecond) // 远超软上限，请求间隔 50ms < DrainQuiet
		for i := 0; time.Now().Before(deadline); i++ {
			msg := fmt.Sprintf("req-%03d", i)
			_, _ = io.WriteString(c, msg)
			got := make([]byte, len(msg))
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.ReadFull(br, got); err != nil || string(got) != msg {
				t.Fatalf("第 %d 个请求被中途掐断: %v", i, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		start := time.Now()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := br.ReadByte(); err == nil {
			t.Fatal("过了软上限、请求间隙应断开")
		}
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("间隙断开太慢: %v", el)
		}
	})

	t.Run("等首字时不断", func(t *testing.T) {
		p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res(),
			IdleTimeout: 10 * time.Second, MaxLifetime: 100 * time.Millisecond, HardLifetime: 10 * time.Second, DrainQuiet: 150 * time.Millisecond}, startDelayEcho(t, 500*time.Millisecond))
		addr := serve(t, p)
		_, c, br := connect(t, addr, "api.example.com:443")
		defer c.Close()
		time.Sleep(200 * time.Millisecond) // 已过软上限，但还没有任何响应
		_, _ = io.WriteString(c, "slow-request")
		got := make([]byte, len("slow-request"))
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != "slow-request" {
			t.Fatalf("等首字期间不应断开: %v", err)
		}
		if _, err := br.ReadByte(); err == nil {
			t.Fatal("响应收完后应在间隙断开")
		}
	})

	t.Run("下行软上限不截断当前响应、硬上限截断", func(t *testing.T) {
		p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res(),
			IdleTimeout: 10 * time.Second, MaxDownBytes: 1000, MaxDownBytesHard: 3000, DrainQuiet: 200 * time.Millisecond}, startEcho(t))
		addr := serve(t, p)
		_, c, br := connect(t, addr, "api.example.com:443")
		_, _ = io.WriteString(c, strings.Repeat("y", 1500))
		got := make([]byte, 1500)
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(br, got); err != nil {
			t.Fatalf("超过软上限的这一个响应应完整收到: %v", err)
		}
		if _, err := br.ReadByte(); err == nil {
			t.Fatal("超过下行软上限后应在间隙断开")
		}
		c.Close()

		_, c, br = connect(t, addr, "api.example.com:443")
		defer c.Close()
		go func() {
			for i := 0; i < 20; i++ {
				if _, err := io.WriteString(c, strings.Repeat("z", 500)); err != nil {
					return
				}
			}
		}()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _ := io.Copy(io.Discard, br)
		if n > 3000 {
			t.Fatalf("下行应在硬上限 3000 字节内截断，实际 %d", n)
		}
	})
}

func TestConcurrencyLimit(t *testing.T) {
	echo := startEcho(t)
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	p, _, _ := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res, MaxPerHost: 1}, echo)
	addr := serve(t, p)
	_, c, _ := connect(t, addr, "api.example.com:443")
	defer c.Close()
	if code, _, _ := connect(t, addr, "api.example.com:443"); code != http.StatusServiceUnavailable {
		t.Fatalf("超过每主机并发应 503: %d", code)
	}
}

// 开发白名单主机（mockupstream:9100）允许明文 HTTP 代理；其他明文请求一律拒绝；上游 302 到元数据地址的下一跳被拒。
func TestPlainHTTPDevWhitelistAndRedirect(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("Proxy-Authorization 不应转给上游")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path, "host": r.Host})
	}))
	defer up.Close()
	dn := &denials{}
	p := New(Options{Hosts: staticHosts{"api.example.com": {443}}, DevHosts: map[string]string{"mockupstream:9100": strings.TrimPrefix(up.URL, "http://")},
		Resolver: &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}, OnDeny: dn.add})
	addr := serve(t, p)
	pu, _ := url.Parse("http://" + addr)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 5 * time.Second}

	resp, err := cl.Get("http://mockupstream:9100/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != 200 || body["path"] != "/v1/models" || body["host"] != "mockupstream:9100" {
		t.Fatalf("白名单主机应放行: %d %v", resp.StatusCode, body)
	}
	// 名单内的正式主机也不允许明文
	resp, err = cl.Get("http://api.example.com:443/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || dn.last(t).Reason != ReasonPlainHTTP {
		t.Fatalf("明文应拒绝: %d", resp.StatusCode)
	}
	resp, err = cl.Get("http://api.example.com/v1/models") // 80 端口
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || dn.last(t).Reason != ReasonPlainHTTP {
		t.Fatalf("登记主机的明文 80 端口按 plain_http 拒: %d %s", resp.StatusCode, dn.last(t).Reason)
	}
	// 302 → 169.254.169.254：客户端跟随时第二跳也经代理，被拒并记录
	resp, err = cl.Get("http://mockupstream:9100/redirect")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("跳到元数据地址应被拒: %d", resp.StatusCode)
	}
	if d := dn.last(t); d.Reason != ReasonForbiddenIP || d.Host != "169.254.169.254" || d.Port != 80 {
		t.Fatalf("denial = %+v", d)
	}
	// 生产（DevHosts 为空）白名单主机同样被拒
	p2 := New(Options{Hosts: staticHosts{}, OnDeny: dn.add})
	pu2, _ := url.Parse("http://" + serve(t, p2))
	resp, err = (&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu2)}}).Get("http://mockupstream:9100/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || dn.last(t).Reason != ReasonHostNotAllowed {
		t.Fatalf("非开发环境不应放行: %d", resp.StatusCode)
	}
}

func TestAllowlistFetchETagAndMissRefetch(t *testing.T) {
	var calls atomic.Int32
	var hosts atomic.Value
	hosts.Store(`[{"host":"a.example.com","port":443,"source":"asset"}]`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h := hosts.Load().(string)
		ver := "v" + string(rune('a'+len(h)%26))
		if r.Header.Get("If-None-Match") == `"`+ver+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"`+ver+`"`)
		_ = json.NewEncoder(w).Encode(map[string]any{"version": ver, "hosts": json.RawMessage(h)})
	}))
	defer srv.Close()
	al := NewAllowlist(srv.URL, nil)
	al.MinRefetch = 50 * time.Millisecond
	ctx := context.Background()
	if err := al.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ok, loaded := al.Allowed(ctx, "a.example.com", 443); !ok || !loaded {
		t.Fatal("a.example.com 应在名单")
	}
	if ok, _ := al.Allowed(ctx, "a.example.com", 8443); ok {
		t.Fatal("端口不一致不应命中")
	}
	if ok, _ := al.Allowed(ctx, "a.example.com", 0); !ok {
		t.Fatal("port=0 按任意端口")
	}
	// 新草稿主机：未命中时补拉一次
	time.Sleep(60 * time.Millisecond)
	hosts.Store(`[{"host":"a.example.com","port":443},{"host":"draft.example.com","port":443}]`)
	if ok, _ := al.Allowed(ctx, "draft.example.com", 443); !ok {
		t.Fatal("未命中时应补拉名单")
	}
	// 补拉有最小间隔（未命中时等间隔满再拉，不再直接放弃）：
	// 并发未命中共用一次补拉；连续未命中的拉取频率不超过每 MinRefetch 一次。
	before := calls.Load()
	tc := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); al.Allowed(ctx, "nope.example.com", 443) }()
	}
	wg.Wait()
	if n, max := calls.Load()-before, int32(time.Since(tc)/al.MinRefetch)+1; n > max {
		t.Fatalf("并发未命中应共用一次补拉（按间隔计）：%d 次 > %d", n, max)
	}
	before = calls.Load()
	t0 := time.Now()
	for i := 0; i < 10; i++ {
		al.Allowed(ctx, "nope.example.com", 443)
	}
	if n, max := calls.Load()-before, int32(time.Since(t0)/al.MinRefetch)+1; n > max {
		t.Fatalf("补拉应受最小间隔限制: %d 次 > %d", n, max)
	}
	// 304 不清空名单
	time.Sleep(60 * time.Millisecond)
	if err := al.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := al.Allowed(ctx, "draft.example.com", 443); !ok {
		t.Fatal("304 后名单应保留")
	}
	// 拉取失败沿用旧名单
	srv.Close()
	_ = al.Refresh(ctx, true)
	if ok, loaded := al.Allowed(ctx, "a.example.com", 443); !ok || !loaded {
		t.Fatal("拉取失败应沿用旧名单")
	}
}

// slowWriteConn 让每次写上游都慢一拍：请求正文写出后、出站请求读「正文是否还有多余字节」之前，
// 上游已经回了响应头，稳定复现下面的竞态。
type slowWriteConn struct{ net.Conn }

func (c slowWriteConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	time.Sleep(50 * time.Millisecond)
	return n, err
}

// 回归（压测「发现的问题」第 5 项）：明文反代流式偶发截断。
// 根因：上游读完正文就开始回流式响应，ReverseProxy 把响应头写给客户端时，http.Server 认为处理器没读完请求正文，
// 会自己把剩余正文读掉并关闭（server.go chunkWriter.writeHeader）；而出站 Transport 的写协程此时还要再读一次正文
// 确认没有多余字节，读到「已关闭」即判请求写失败并关掉上游连接，正在转发的流式响应随之被截断
// （egress 日志 "read error during body copy ... use of closed network connection"）。
func TestPlainStreamNotTruncatedWhenUpstreamAnswersEarly(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			fmt.Fprintf(w, "data: {\"i\":%d}\n\n", i)
			fl.Flush()
			time.Sleep(40 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	p := New(Options{Hosts: staticHosts{}, DevHosts: map[string]string{"mockupstream:9100": strings.TrimPrefix(up.URL, "http://")}})
	p.o.dialDev = func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return slowWriteConn{c}, nil
	}
	pu, _ := url.Parse("http://" + serve(t, p))
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}
	for i := 0; i < 3; i++ {
		resp, err := cl.Post("http://mockupstream:9100/v1/messages", "application/json",
			strings.NewReader(`{"model":"mock-claude-sonnet-4","stream":true,"max_tokens":64}`))
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !strings.HasSuffix(string(b), "data: [DONE]\n\n") {
			t.Fatalf("第 %d 次流式响应被截断: status=%d err=%v body=%q", i+1, resp.StatusCode, err, b)
		}
	}
}

// CONNECT 的「平台自己」含入口 / 负载均衡 IP，挂平台 API 当上游的回环被拒。
func TestPlatformIPsIncludeIngress(t *testing.T) {
	ips := platformIPs("203.0.114.9", "203.0.114.20, 2001:db8::20")
	if len(ips) != 3 || ips[1].String() != "203.0.114.20" {
		t.Fatalf("platformIPs %v", ips)
	}
	res := &seqResolver{answers: [][]netip.Addr{addrs("203.0.114.20")}}
	p, dialed, dn := newTestProxy(t, Options{Hosts: staticHosts{"api.example.com": {443}}, Resolver: res, PlatformIPs: ips}, startEcho(t))
	addr := serve(t, p)
	if code, _, _ := connect(t, addr, "api.example.com:443"); code == http.StatusOK {
		t.Fatal("解析到平台入口 IP 的 CONNECT 应被拒绝")
	}
	if len(*dialed) != 0 || dn.n() == 0 {
		t.Fatalf("dialed=%v denials=%d", *dialed, dn.n())
	}
}

// 买家 Webhook 出口——不看登记名单、任意端口，但逐 IP 查禁止网段与平台 IP，明文 HTTP 拒绝。
func TestOpenHostsWebhookMode(t *testing.T) {
	res := &seqResolver{answers: [][]netip.Addr{addrs("93.184.216.34"), addrs("10.0.0.8"), addrs("203.0.114.9")}}
	p, dialed, _ := newTestProxy(t, Options{OpenHosts: true, Resolver: res, PlatformIPs: []netip.Addr{netip.MustParseAddr("203.0.114.9")}}, startEcho(t))
	addr := serve(t, p)
	code, c, _ := connect(t, addr, "hooks.buyer.example:8443")
	if code != 200 {
		t.Fatalf("未登记的公网主机应放行: %d", code)
	}
	c.Close()
	if code, _, _ := connect(t, addr, "internal.buyer.example:443"); code == 200 {
		t.Fatal("解析到内网的应拒绝")
	}
	if code, _, _ := connect(t, addr, "self.buyer.example:443"); code == 200 {
		t.Fatal("解析到平台 IP 的应拒绝")
	}
	if code, c, _ := connect(t, addr, "93.184.216.35:443"); code != 200 {
		t.Fatalf("公网 IP 字面量应放行: %d", code)
	} else {
		c.Close()
	}
	if code, _, _ := connect(t, addr, "169.254.169.254:443"); code == 200 {
		t.Fatal("元数据地址应拒绝")
	}
	if len(*dialed) != 2 {
		t.Fatalf("dialed %v", *dialed)
	}
	// 明文 HTTP 代理请求拒绝
	pr, _ := http.NewRequest(http.MethodGet, "http://hooks.buyer.example/x", nil)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr})}}
	if r, err := cl.Do(pr); err == nil {
		defer r.Body.Close()
		if r.StatusCode == 200 {
			t.Fatal("明文 HTTP 应拒绝")
		}
	}
}
