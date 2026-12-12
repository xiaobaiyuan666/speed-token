package proxyaddr

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

type mapResolver map[string][]string

func (m mapResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, s := range m[host] {
		out = append(out, netip.MustParseAddr(s))
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return "other"
	}
	return ""
}

func TestParse(t *testing.T) {
	p := Policy{}
	ok := []struct {
		raw  string
		want string
		user string
		pass string
	}{
		{"http://1.2.3.4:3128", "http://1.2.3.4:3128", "", ""},
		{"HTTPS://Proxy.Example.COM.:443/", "https://proxy.example.com:443", "", ""},
		{"socks5h://u:p%40ss@proxy.example.com:1080", "socks5://proxy.example.com:1080 (auth)", "u", "p@ss"},
		{"socks5://u@[2606:4700::1111]:1080", "socks5://[2606:4700::1111]:1080 (auth)", "u", ""},
		{"http://proxy.example.com:80", "http://proxy.example.com:80", "", ""},
	}
	for _, c := range ok {
		a, err := p.Parse(c.raw)
		if err != nil {
			t.Fatalf("%s: %v", c.raw, err)
		}
		if a.String() != c.want || a.User != c.user || a.Pass != c.pass {
			t.Fatalf("%s → %s user=%q pass=%q", c.raw, a.String(), a.User, a.Pass)
		}
	}
	long := strings.Repeat("a", 256)
	bad := map[string]string{
		"ftp://proxy.example.com:21":                   CodeInvalid,
		"http://proxy.example.com":                     CodePort,
		"http://proxy.example.com:22":                  CodePort,
		"http://proxy.example.com:1023":                CodePort,
		"http://proxy.example.com:3128/path":           CodeInvalid,
		"http://proxy.example.com:3128?a=1":            CodeInvalid,
		"http://proxy.example.com:3128#x":              CodeInvalid,
		"http://localhost:3128":                        CodeInvalid,
		"http://x.internal:3128":                       CodeInvalid,
		"http://devproxy:3128":                         CodeInvalid,
		"http://u%3Ax:p@proxy.example.com:3128":        CodeInvalid, // 用户名含冒号
		"http://u:p%0D%0A@proxy.example.com:3128":      CodeInvalid, // 密码含 CRLF
		"http://" + long + ":p@proxy.example.com:3128": CodeInvalid,
		"http://:p@proxy.example.com:3128":             CodeInvalid, // 有密码没用户名
		"":                                             CodeInvalid,
		"proxy.example.com:3128":                       CodeInvalid,
	}
	for raw, want := range bad {
		_, err := p.Parse(raw)
		if code(err) != want {
			t.Fatalf("%q: code=%s err=%v, want %s", raw, code(err), err, want)
		}
		if err != nil && strings.Contains(err.Error(), "proxy.example.com") {
			t.Fatalf("错误信息回显了输入：%v", err)
		}
	}
	// ExtraPorts 生效
	if _, err := (Policy{ExtraPorts: []int{22}}).Parse("http://proxy.example.com:22"); err != nil {
		t.Fatalf("extra port: %v", err)
	}
}

func TestStringNeverLeaksPassword(t *testing.T) {
	a, err := Policy{}.FromParts("socks5", "proxy.example.com", 1080, "alice", "s3cr3t-pass")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.String(); strings.Contains(s, "s3cr3t") || strings.Contains(s, "alice") {
		t.Fatalf("String 泄露凭证：%s", s)
	}
	if a.URL().String() != "socks5://alice:s3cr3t-pass@proxy.example.com:1080" {
		t.Fatalf("URL = %s", a.URL())
	}
	sec, _ := a.Secret()
	b, err := ParseSecret(sec)
	if err != nil || b != a {
		t.Fatalf("secret round trip %+v %v", b, err)
	}
	if _, err := ParseSecret([]byte(`{"scheme":"ftp","host":"x","port":1}`)); err == nil {
		t.Fatal("非法 scheme 应失败")
	}
	if _, err := ParseSecret([]byte(`not json`)); err == nil {
		t.Fatal("非 JSON 应失败")
	}
	if string(SealAAD("ast_x")) == string(SealAAD("ast_y")) {
		t.Fatal("aad 不区分资产")
	}
}

func TestValidate(t *testing.T) {
	res := mapResolver{
		"good.example.com":  {"8.8.8.8", "2606:4700::1111", "8.8.8.8"},
		"mixed.example.com": {"8.8.8.8", "10.0.0.1"},
		"meta.example.com":  {"169.254.169.254"},
		"fake.example.com":  {"198.18.0.1"},
		"plat.example.com":  {"9.9.9.9"},
	}
	p := Policy{Resolver: res, PlatformIPs: []netip.Addr{netip.MustParseAddr("9.9.9.9")}}
	ctx := context.Background()
	mk := func(host string, port int) Addr {
		a, err := p.FromParts("http", host, port, "", "")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		return a
	}
	ips, err := p.Validate(ctx, mk("good.example.com", 3128))
	if err != nil || len(ips) != 2 {
		t.Fatalf("good: %v %v", ips, err)
	}
	for host, want := range map[string]string{
		"mixed.example.com": CodeForbidden, // 任一个内网整体拒绝
		"meta.example.com":  CodeForbidden,
		"fake.example.com":  CodeForbidden, // 非开发环境不放行 fake-IP
		"plat.example.com":  CodeForbidden, // 平台自己的 IP
		"none.example.com":  CodeResolve,
	} {
		_, err := p.Validate(ctx, mk(host, 3128))
		if code(err) != want {
			t.Fatalf("%s: %v, want %s", host, err, want)
		}
	}
	for _, lit := range []string{"10.0.0.1", "127.0.0.1", "::1", "169.254.169.254", "9.9.9.9", "::ffff:10.0.0.1"} {
		if _, err := p.Validate(ctx, mk(lit, 3128)); code(err) != CodeForbidden {
			t.Fatalf("%s: %v", lit, err)
		}
	}
	if ips, err := p.Validate(ctx, mk("1.1.1.1", 3128)); err != nil || ips[0].String() != "1.1.1.1" {
		t.Fatalf("公网 IP 字面量：%v %v", ips, err)
	}
}

func TestDevHosts(t *testing.T) {
	prod := Policy{}
	if _, err := prod.Parse("socks5://devproxy:1080"); err == nil {
		t.Fatal("没有开发白名单时单标签名应拒绝")
	}
	dev := Policy{DevHosts: ParseDevHosts(" DevProxy , other:3128")}
	a, err := dev.Parse("socks5://u:p@devproxy:1080")
	if err != nil {
		t.Fatal(err)
	}
	ips, err := dev.Validate(context.Background(), a)
	if err != nil || ips != nil {
		t.Fatalf("开发主机应直接通过：%v %v", ips, err)
	}
	if _, err := dev.Parse("http://other:3128"); err != nil {
		t.Fatalf("host:port 形式：%v", err)
	}
	if _, err := dev.Parse("http://other:3129"); err == nil {
		t.Fatal("host:port 形式只放行该端口")
	}
}

// Scheme 与 assets.proxy_scheme（enum.ProxyHTTP/HTTPS/SOCKS5）同值同码。
func TestSchemeMatchesEnum(t *testing.T) {
	for _, c := range []struct {
		s Scheme
		e int16
	}{{HTTP, enum.ProxyHTTP}, {HTTPS, enum.ProxyHTTPS}, {SOCKS5, enum.ProxySOCKS5}} {
		if int16(c.s) != c.e || c.s.Code() != enum.ProxyScheme(c.e).Code() {
			t.Fatalf("%v 与 enum 不一致", c.s)
		}
	}
}

// 槽位段带路由版本号（审查问题 1、2）：egress 按它精确查路由。
func TestSlotSegment(t *testing.T) {
	if SlotSegment(SlotFormal, 3) != "f3" || SlotSegment(SlotPending, 0) != "p0" || SlotSegment(SlotFormal, -1) != "f" {
		t.Fatal("SlotSegment")
	}
	ok := map[string]struct {
		slot string
		rev  int64
	}{"f": {"f", -1}, "p": {"p", -1}, "f0": {"f", 0}, "f12": {"f", 12}, "p987654321012345678": {"p", 987654321012345678}}
	for in, want := range ok {
		s, r, good := ParseSlotSegment(in)
		if !good || s != want.slot || r != want.rev {
			t.Fatalf("%q → %q %d %v", in, s, r, good)
		}
	}
	for _, in := range []string{"", "x", "x1", "f-1", "f+1", "f1a", "fp", "f 1", "f1234567890123456789", "F1"} {
		if _, _, good := ParseSlotSegment(in); good {
			t.Fatalf("%q 应拒绝", in)
		}
	}
}

func TestReverseURL(t *testing.T) {
	if p := ReversePrefix("http://egress:4751/", "ast_abc", SlotPending, 1234567); p != "http://egress:4751/x/ast_abc/p1234567" {
		t.Fatalf("prefix %q", p)
	}
	p := ReversePrefix("http://egress:4751/", "ast_abc", SlotFormal, -1) // 不带版本号的旧写法
	if p != "http://egress:4751/x/ast_abc/f" {
		t.Fatalf("prefix %q", p)
	}
	if ReversePrefix("  ", "ast_abc", SlotFormal, 3) != "" {
		t.Fatal("empty base must give empty prefix")
	}
	cases := map[string]string{
		"https://relay.example.com":                    "http://egress:4751/x/ast_abc/f",
		"https://relay.example.com/v1":                 "http://egress:4751/x/ast_abc/f/v1",
		"https://relay.example.com:8443/api/v1/models": "http://egress:4751/x/ast_abc/f/api/v1/models",
		"https://relay.example.com/v1/models?limit=10": "http://egress:4751/x/ast_abc/f/v1/models?limit=10",
		"https://relay.example.com/a%2Fb/v1":           "http://egress:4751/x/ast_abc/f/a%2Fb/v1",
	}
	for in, want := range cases {
		got, err := ViaReverse(p, in)
		if err != nil || got != want {
			t.Errorf("ViaReverse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ViaReverse(p, "not a url"); err == nil {
		t.Fatal("bad upstream accepted")
	}
}
