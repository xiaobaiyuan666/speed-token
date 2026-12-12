package webhook

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 地址校验——生产只收 https 公网；开发另放行 http 与本机回环；内网、元数据地址、带账号密码一律拒绝。
func TestValidateURL(t *testing.T) {
	ok := []string{"https://hooks.example.com/st", "https://example.com:8443/a?b=1", "https://203.0.114.5/x"}
	for _, u := range ok {
		if _, err := ValidateURL(u, false); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := []string{"", "http://example.com/x", "ftp://example.com", "https://user:pw@example.com/", "https://10.0.0.8/x",
		"https://127.0.0.1/x", "https://169.254.169.254/latest", "https://[::1]/x", "https://localhost/x", "https://foo.internal/x",
		"https://192.168.1.1/", "https://[::ffff:10.0.0.1]/", "https://intranet/x", "https://example.com/#frag", "notaurl",
		"https://" + strings.Repeat("a", 500) + ".com"}
	for _, u := range bad {
		if _, err := ValidateURL(u, false); err == nil {
			t.Errorf("prod accepted %s", u)
		}
	}
	for _, u := range []string{"http://127.0.0.1:18099/hook", "http://localhost:3000/x", "https://[::1]:9/x"} {
		if _, err := ValidateURL(u, true); err != nil {
			t.Errorf("dev %s: %v", u, err)
		}
	}
	for _, u := range []string{"http://10.0.0.8/x", "http://169.254.169.254/", "https://foo.internal/"} {
		if _, err := ValidateURL(u, true); err == nil {
			t.Errorf("dev accepted %s", u)
		}
	}
}

func TestSignVerify(t *testing.T) {
	body := []byte(`{"id":"whd_x","event":"balance.low"}`)
	now := time.Unix(1_800_000_000, 0)
	sig := Sign("whsec_abc", now, body)
	if !strings.HasPrefix(sig, "t=1800000000,v1=") || len(sig) != len("t=1800000000,v1=")+64 {
		t.Fatal(sig)
	}
	if !Verify("whsec_abc", sig, body, now.Add(time.Minute), 5*time.Minute) {
		t.Fatal("verify")
	}
	if !Verify("whsec_abc", strings.Replace(sig, ",", ", ", 1), body, now, 5*time.Minute) {
		t.Fatal("verify with space")
	}
	if Verify("whsec_abd", sig, body, now, 5*time.Minute) || Verify("whsec_abc", sig, append(body, ' '), now, 5*time.Minute) ||
		Verify("whsec_abc", sig, body, now.Add(10*time.Minute), 5*time.Minute) || Verify("whsec_abc", "v1=00", body, now, time.Minute) {
		t.Fatal("must reject")
	}
}

// 建连时按实际 IP 拦截：生产模式下连不上回环地址（防 DNS 重绑定 / 改 hosts 绕过校验）；也不跟随重定向。
func TestClientSSRFAndRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	ctx := context.Background()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/x", nil)
	if _, err := Client(2*time.Second, false).Do(req); err == nil || !strings.Contains(err.Error(), errBlockedDial.Error()) {
		t.Fatalf("prod dial loopback: %v", err)
	}
	req, _ = http.NewRequestWithContext(ctx, "GET", srv.URL+"/redir", nil)
	resp, err := Client(2*time.Second, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect followed: %d", resp.StatusCode)
	}
}

func TestNormalizeEvents(t *testing.T) {
	ev, err := normalizeEvents([]string{"balance.low", "balance.low", " key.quota_exhausted "})
	if err != nil || len(ev) != 2 {
		t.Fatal(ev, err)
	}
	if _, err := normalizeEvents([]string{"nope"}); err == nil {
		t.Fatal("unknown")
	}
	all := []string{}
	for _, e := range Events {
		all = append(all, e.Code)
	}
	if ev, _ := normalizeEvents(all); len(ev) != 0 {
		t.Fatal("all selected should collapse to empty (= all)")
	}
}

// 配了 ST_WEBHOOK_PROXY 时经 CONNECT 代理投递（代理本身是内网地址也能连），不直连目标。
func TestClientViaProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		got <- strings.TrimSpace(line)
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
	}()
	hc, err := ClientVia(2*time.Second, false, "http://"+ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hc.Post("https://hooks.buyer-example.com/x", "application/json", strings.NewReader("{}")); err == nil {
		t.Fatal("代理拒绝时应失败")
	}
	select {
	case l := <-got:
		if l != "CONNECT hooks.buyer-example.com:443 HTTP/1.1" {
			t.Fatalf("应经代理 CONNECT 目标: %q", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有经代理")
	}
	if _, err := ClientVia(time.Second, false, "socks5://x:1"); err == nil {
		t.Fatal("非 http 代理地址应报错")
	}
}
