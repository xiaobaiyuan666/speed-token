package asset

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
)

type fakeResolver map[string][]string

func (f fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	ips, ok := f[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	var out []net.IPAddr
	for _, s := range ips {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

func TestNormalize(t *testing.T) {
	c := &Checker{AllowedPorts: []int{443, 8443}}
	ok := map[string]string{
		"https://API.Example.com/v1/":         "https://api.example.com/v1",
		"https://api.example.com":             "https://api.example.com",
		"https://api.example.com:443/v1":      "https://api.example.com/v1",
		"https://api.example.com:8443/a//b/":  "https://api.example.com:8443/a/b",
		"  https://gw.yunzhan.example.org/  ": "https://gw.yunzhan.example.org",
		"https://api.example.com./v1":         "https://api.example.com/v1",
	}
	for in, want := range ok {
		ep, err := c.Normalize(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if ep.BaseURL != want {
			t.Fatalf("%q → %q want %q", in, ep.BaseURL, want)
		}
	}
	bad := map[string]string{
		"http://api.example.com":          AddrSchemeHTTPS,
		"ftp://api.example.com":           AddrSchemeHTTPS,
		"https://user:pw@api.example.com": AddrUserinfo,
		"https://api.example.com/v1?x=1":  AddrQuery,
		"https://api.example.com/v1#frag": AddrQuery,
		"https://127.0.0.1/v1":            AddrIPLiteral,
		"https://[::1]/v1":                AddrIPLiteral,
		"https://2130706433/":             AddrIPLiteral,
		"https://0x7f.0x0.0x0.0x1/":       AddrIPLiteral,
		"https://127.1/":                  AddrIPLiteral,
		"https://localhost/v1":            AddrHostname,
		"https://foo.localhost/":          AddrHostname,
		"https://svc.internal/":           AddrHostname,
		"https://printer.local/":          AddrHostname,
		"https://intranet/":               AddrHostname,
		"https://api.example.com:8080/v1": AddrPort,
		"https://api.exa_mple.com/":       AddrHostname,
		"not a url":                       AddrInvalid,
		"":                                AddrInvalid,
	}
	for in, cat := range bad {
		_, err := c.Normalize(in)
		var ae *AddrError
		if !errors.As(err, &ae) || ae.Category != cat {
			t.Fatalf("%q: got %v want %s", in, err, cat)
		}
	}
}

func TestCheckResolve(t *testing.T) {
	c := &Checker{Resolver: fakeResolver{
		"pub.example.com":   {"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"},
		"mixed.example.com": {"93.184.216.34", "10.0.0.5"},
		"meta.example.com":  {"169.254.169.254"},
		"cgnat.example.com": {"100.64.1.1"},
		"v6ll.example.com":  {"fe80::1"},
		"map.example.com":   {"::ffff:127.0.0.1"},
		"self.example.com":  {"203.0.114.9"},
	}, PlatformIPs: []netip.Addr{netip.MustParseAddr("203.0.114.9")}}
	ep, err := c.Check(context.Background(), "https://pub.example.com/v1")
	if err != nil || len(ep.ResolvedIPs) != 2 {
		t.Fatalf("public: %v %+v", err, ep)
	}
	for host, cat := range map[string]string{"mixed": AddrPrivate, "meta": AddrPrivate, "cgnat": AddrPrivate, "v6ll": AddrPrivate,
		"map": AddrPrivate, "self": AddrPlatform, "nx": AddrResolve} {
		_, err := c.Check(context.Background(), "https://"+host+".example.com/")
		var ae *AddrError
		if !errors.As(err, &ae) || ae.Category != cat {
			t.Fatalf("%s: got %v want %s", host, err, cat)
		}
	}
}

func TestDevHosts(t *testing.T) {
	m := ParseDevHosts("mockupstream:9100=127.0.0.1:19100, bad, x.test:80")
	if m["mockupstream:9100"] != "127.0.0.1:19100" || len(m) != 2 {
		t.Fatalf("%v", m)
	}
	c := &Checker{DevHosts: m}
	ep, err := c.Check(context.Background(), "http://mockupstream:9100/")
	if err != nil || !ep.Dev || ep.BaseURL != "http://mockupstream:9100" || ep.DialAddr != "127.0.0.1:19100" {
		t.Fatalf("%v %+v", err, ep)
	}
	// 不在白名单的 http 仍然拒绝；白名单只看 host:port 完全一致
	if _, err := c.Check(context.Background(), "http://mockupstream:9101/"); err == nil {
		t.Fatal("port mismatch should be rejected")
	}
}

func TestForbiddenIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1",
		"240.0.0.1", "::1", "fc00::1", "fe80::1", "ff02::1", "::ffff:8.8.8.8"} {
		if !ForbiddenIP(netip.MustParseAddr(s)) {
			t.Fatalf("%s should be forbidden", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "93.184.216.34", "2606:4700:4700::1111"} {
		if ForbiddenIP(netip.MustParseAddr(s)) {
			t.Fatalf("%s should be allowed", s)
		}
	}
}

func TestTextChecks(t *testing.T) {
	for _, s := range []string{"联系 13812345678", "mail a@b.com", "加微信 abc", "官网 www.x.cn", "vx: 123"} {
		if !HasContact(s) {
			t.Fatalf("%q should contain contact", s)
		}
	}
	for _, s := range []string{"自建网关-A", "稳定的 Claude 中转", "gpt-4o 高速"} {
		if HasContact(s) {
			t.Fatalf("%q false positive", s)
		}
	}
	if CheckName("A") == "" || CheckName("OpenAI 官方") == "" || CheckName("自建网关-A") != "" {
		t.Fatal("name rules")
	}
	if CheckSummary(string(make([]rune, 201))) == "" {
		t.Fatal("summary length")
	}
}

func TestCanTransition(t *testing.T) {
	// 第 3 节状态机：13 条合法迁移，其余全部非法
	n := 0
	for from := int16(1); from <= 7; from++ {
		for to := int16(1); to <= 7; to++ {
			if CanTransition(from, to) {
				n++
			}
		}
	}
	if n != 13 {
		t.Fatalf("allowed transitions = %d", n)
	}
	if CanTransition(1, 4) || CanTransition(5, 4) || CanTransition(2, 4) || CanTransition(7, 4) {
		t.Fatal("must not skip verification or review")
	}
}

func TestMaskKey(t *testing.T) {
	if maskKey("0123456789abcdef…9xQ2") != "****9xQ2" {
		t.Fatal(maskKey("0123456789abcdef…9xQ2"))
	}
}

// 平台自己 = 出口 IP + 入口 / 负载均衡 IP + 平台域名；入口走 SLB 时卖家不能把平台 API 挂成上游。
func TestCheckerPlatformIngressAndHostnames(t *testing.T) {
	cfg := &config.Config{Env: "prod", EgressPublicIPs: "203.0.114.9", PlatformIngressIPs: "203.0.114.20",
		PublicAPIBase: "https://API.st-platform.com/", PlatformHostnamesRaw: "www.st-platform.com, admin.st-platform.com"}
	if got := cfg.PlatformIPList(); got != "203.0.114.9,203.0.114.20" {
		t.Fatalf("PlatformIPList %q", got)
	}
	if got := cfg.PlatformHostnames(); len(got) != 3 || got[0] != "api.st-platform.com" {
		t.Fatalf("PlatformHostnames %v", got)
	}
	old := testResolver
	testResolver = fakeResolver{
		"lb.example.com":           {"203.0.114.20"},
		"api.st-platform.com":      {"93.184.216.34"},
		"edge.api.st-platform.com": {"93.184.216.34"},
		"pub.example.com":          {"93.184.216.34"},
	}
	t.Cleanup(func() { testResolver = old })
	c := checkerFor(context.Background(), &app.Deps{Config: cfg})
	for _, u := range []string{"https://lb.example.com/v1", "https://api.st-platform.com/v1", "https://edge.api.st-platform.com/v1"} {
		_, err := c.Check(context.Background(), u)
		var ae *AddrError
		if !errors.As(err, &ae) || ae.Category != AddrPlatform {
			t.Fatalf("%s: got %v want %s", u, err, AddrPlatform)
		}
	}
	if _, err := c.Check(context.Background(), "https://pub.example.com/v1"); err != nil {
		t.Fatalf("public: %v", err)
	}
}
