package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startProxy 起三种监听；目标一律拨到 upstream（模拟容器网络里的 mockupstream）。
func startProxy(t *testing.T, upstream string, tlsCfg *tls.Config) (p *proxy, httpAddr, httpsAddr, socksAddr string) {
	t.Helper()
	p = &proxy{user: "dev", pass: "devpass", ports: parsePorts("443,9443"), dial: func(string) (net.Conn, error) { return net.Dial("tcp", upstream) }}
	ln := func(cfg *tls.Config, proto string) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		if cfg != nil {
			l = tls.NewListener(l, cfg)
		}
		go p.serve(l, proto)
		return l.Addr().String()
	}
	return p, ln(nil, "http"), ln(tlsCfg, "https"), ln(nil, "socks5")
}

func TestProxiesAndGenCerts(t *testing.T) {
	dir := t.TempDir()
	made, err := genCerts(dir)
	if err != nil || !made {
		t.Fatalf("gencerts: %v %v", made, err)
	}
	if again, _ := genCerts(dir); again {
		t.Fatal("证书未过期时不应重写")
	}
	if st, _ := os.Stat(filepath.Join(dir, "devproxy-key.pem")); st.Mode().Perm() != 0o600 {
		t.Fatalf("私钥权限 %v", st.Mode().Perm())
	}
	caPEM, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	upCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "mockupstream.pem"), filepath.Join(dir, "mockupstream-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	pxCert, _ := tls.LoadX509KeyPair(filepath.Join(dir, "devproxy.pem"), filepath.Join(dir, "devproxy-key.pem"))

	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello "+r.Host) }))
	up.TLS = &tls.Config{Certificates: []tls.Certificate{upCert}}
	up.StartTLS()
	defer up.Close()
	p, httpAddr, httpsAddr, socksAddr := startProxy(t, up.Listener.Addr().String(), &tls.Config{Certificates: []tls.Certificate{pxCert}})

	get := func(proxyURL string) (string, error) {
		u, _ := url.Parse(proxyURL)
		tr := &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: ""}}
		// https 代理的证书签给 devproxy：把 devproxy 解析到本地监听
		tr.DialContext = func(ctx context.Context, n, addr string) (net.Conn, error) {
			addr = strings.Replace(addr, "devproxy", "127.0.0.1", 1)
			var d net.Dialer
			return d.DialContext(ctx, n, addr)
		}
		c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, err := c.Get("https://mockupstream:9443/v1/models")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}
	_, hp, _ := net.SplitHostPort(httpsAddr)
	for _, u := range []string{"http://dev:devpass@" + httpAddr, "https://dev:devpass@devproxy:" + hp, "socks5://dev:devpass@" + socksAddr} {
		body, err := get(u)
		if err != nil || body != "hello mockupstream:9443" {
			t.Fatalf("%s: %q %v", u, body, err)
		}
	}
	for _, u := range []string{"http://dev:wrong@" + httpAddr, "socks5://dev:wrong@" + socksAddr, "http://" + httpAddr} {
		if _, err := get(u); err == nil {
			t.Fatalf("%s: 密码错误应失败", u)
		}
	}
	// 日志：三次成功、三次鉴权失败，目标是域名
	rec := httptest.NewRecorder()
	p.admin().ServeHTTP(rec, httptest.NewRequest("GET", "/_log", nil))
	var log []entry
	_ = json.Unmarshal(rec.Body.Bytes(), &log)
	ok, failed := 0, 0
	for _, e := range log {
		switch e.Result {
		case "ok":
			ok++
			if e.Target != "mockupstream:9443" {
				t.Fatalf("目标应是域名：%+v", e)
			}
		case "auth_failed":
			failed++
		}
	}
	if ok != 3 || failed != 3 {
		t.Fatalf("log = %+v", log)
	}
}

func TestPortDenied(t *testing.T) {
	_, httpAddr, _, _ := startProxy(t, "127.0.0.1:1", nil)
	c, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("dev:devpass"))
	_, _ = io.WriteString(c, "CONNECT internal:22 HTTP/1.1\r\nHost: internal:22\r\nProxy-Authorization: Basic "+auth+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 403 {
		t.Fatalf("非允许端口应 403：%v %v", resp, err)
	}
}
