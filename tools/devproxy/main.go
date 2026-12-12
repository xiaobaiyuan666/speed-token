// devproxy 是开发环境的假「卖家出站代理」：
//
//	http   :3128  HTTP CONNECT 代理（Proxy-Authorization: Basic）
//	https  :3129  TLS 之上的 HTTP CONNECT 代理（证书由 gencerts 签发，egress 用 ST_DEV_PROXY_CA 信任）
//	socks5 :1080  SOCKS5（RFC 1928 / 1929，只支持 CONNECT 与用户名密码认证；目的地址按域名交给本代理解析）
//	admin  :3130  GET /_log 最近 500 次连接（协议、目标、账号是否正确、结果），DELETE /_log 清空；GET /healthz
//
// 账号密码取 -user / -pass（默认读 DEVPROXY_USER / DEVPROXY_PASS，再默认 dev / devpass）；-user 为空时不要求认证。
// 只允许 CONNECT（反代模式只连 https 上游）；目标端口只放行 -ports（默认 443,9443）。
//
// 子命令 gencerts <dir>：生成开发 CA 与两张服务端证书（mockupstream、devproxy），已存在且未过期时不重写。
// 文件：ca.pem（egress 信任它）、mockupstream.pem / mockupstream-key.pem、devproxy.pem / devproxy-key.pem。CA 私钥不落盘。
package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// entry 是一次连接的记录（测试脚本断言「流量真的经过了代理」）。
type entry struct {
	Time   time.Time `json:"time"`
	Proto  string    `json:"proto"`  // http / https / socks5
	Target string    `json:"target"` // host:port（SOCKS5 域名形式时是域名）
	AuthOK bool      `json:"auth_ok"`
	Result string    `json:"result"` // ok / auth_failed / port_denied / dial_failed / bad_request
}

type proxy struct {
	user, pass string
	ports      map[int]bool
	dial       func(addr string) (net.Conn, error)

	mu  sync.Mutex
	log []entry
}

func (p *proxy) record(e entry) {
	e.Time = time.Now().UTC()
	p.mu.Lock()
	p.log = append(p.log, e)
	if len(p.log) > 500 {
		p.log = p.log[len(p.log)-500:]
	}
	p.mu.Unlock()
	log.Printf("devproxy %s target=%s auth_ok=%v result=%s", e.Proto, e.Target, e.AuthOK, e.Result)
}

func (p *proxy) portOK(target string) bool {
	_, ps, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	n, _ := strconv.Atoi(ps)
	return p.ports[n]
}

func (p *proxy) serve(ln net.Listener, proto string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			if proto == "socks5" {
				p.handleSOCKS(c)
			} else {
				p.handleConnect(c, proto)
			}
		}()
	}
}

func (p *proxy) handleConnect(c net.Conn, proto string) {
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		p.record(entry{Proto: proto, Target: req.Host, Result: "bad_request"})
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	authOK := p.user == "" || req.Header.Get("Proxy-Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass))
	if !authOK {
		p.record(entry{Proto: proto, Target: req.Host, Result: "auth_failed"})
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"devproxy\"\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if !p.portOK(req.Host) {
		p.record(entry{Proto: proto, Target: req.Host, AuthOK: true, Result: "port_denied"})
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		return
	}
	up, err := p.dial(req.Host)
	if err != nil {
		p.record(entry{Proto: proto, Target: req.Host, AuthOK: true, Result: "dial_failed"})
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer up.Close()
	p.record(entry{Proto: proto, Target: req.Host, AuthOK: true, Result: "ok"})
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	pipe(c, br, up)
}

// pipe 双向转发；bufio 里已经缓冲的字节先写给上游。
func pipe(c net.Conn, br *bufio.Reader, up net.Conn) {
	_ = c.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func (p *proxy) handleSOCKS(c net.Conn) {
	br := bufio.NewReader(c)
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	authOK := true
	if p.user == "" {
		_, _ = c.Write([]byte{5, 0})
	} else {
		has := false
		for _, m := range methods {
			has = has || m == 2
		}
		if !has {
			_, _ = c.Write([]byte{5, 0xff})
			p.record(entry{Proto: "socks5", Result: "auth_failed"})
			return
		}
		_, _ = c.Write([]byte{5, 2})
		v := make([]byte, 2)
		if _, err := io.ReadFull(br, v); err != nil || v[0] != 1 {
			return
		}
		u := make([]byte, v[1])
		if _, err := io.ReadFull(br, u); err != nil {
			return
		}
		pl, err := br.ReadByte()
		if err != nil {
			return
		}
		pw := make([]byte, pl)
		if _, err := io.ReadFull(br, pw); err != nil {
			return
		}
		authOK = string(u) == p.user && string(pw) == p.pass
		if !authOK {
			_, _ = c.Write([]byte{1, 1})
			p.record(entry{Proto: "socks5", Result: "auth_failed"})
			return
		}
		_, _ = c.Write([]byte{1, 0})
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[0] != 5 {
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		n := 4
		if req[3] == 4 {
			n = 16
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		l, err := br.ReadByte()
		if err != nil {
			return
		}
		b := make([]byte, l)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	default:
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb))))
	reply := func(code byte) { _, _ = c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}) }
	if req[1] != 1 { // 只支持 CONNECT
		reply(7)
		p.record(entry{Proto: "socks5", Target: target, AuthOK: authOK, Result: "bad_request"})
		return
	}
	if !p.portOK(target) {
		reply(2) // connection not allowed by ruleset
		p.record(entry{Proto: "socks5", Target: target, AuthOK: authOK, Result: "port_denied"})
		return
	}
	up, err := p.dial(target)
	if err != nil {
		reply(5) // connection refused
		p.record(entry{Proto: "socks5", Target: target, AuthOK: authOK, Result: "dial_failed"})
		return
	}
	defer up.Close()
	reply(0)
	p.record(entry{Proto: "socks5", Target: target, AuthOK: authOK, Result: "ok"})
	pipe(c, br, up)
}

func (p *proxy) admin() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_log", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		out := append([]entry{}, p.log...)
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("DELETE /_log", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.log = nil
		p.mu.Unlock()
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	return mux
}

// ---- gencerts ----

var certNames = map[string][]string{
	"mockupstream": {"mockupstream", "localhost"},
	"devproxy":     {"devproxy", "localhost"},
}

func writePEM(path, typ string, der []byte, mode os.FileMode) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), mode)
}

func certValid(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return false
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	return err == nil && time.Until(c.NotAfter) > 30*24*time.Hour
}

// genCerts 生成开发 CA 与服务端证书；都已存在且未过期时不动（多次 compose up 不会换证书）。
func genCerts(dir string) (bool, error) {
	files := []string{"ca.pem"}
	for n := range certNames {
		files = append(files, n+".pem", n+"-key.pem")
	}
	fresh := certValid(filepath.Join(dir, "ca.pem"))
	for n := range certNames {
		fresh = fresh && certValid(filepath.Join(dir, n+".pem"))
		if _, err := os.Stat(filepath.Join(dir, n+"-key.pem")); err != nil {
			fresh = false
		}
	}
	if fresh {
		return false, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return false, err
	}
	now := time.Now()
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "SpeedToken dev CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(5, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return false, err
	}
	caCert, _ := x509.ParseCertificate(caDER)
	for n, names := range certNames {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return false, err
		}
		serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
		tpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
			IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(2, 0, 0),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			return false, err
		}
		kder, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return false, err
		}
		if err := writePEM(filepath.Join(dir, n+".pem"), "CERTIFICATE", der, 0o644); err != nil {
			return false, err
		}
		if err := writePEM(filepath.Join(dir, n+"-key.pem"), "PRIVATE KEY", kder, 0o600); err != nil {
			return false, err
		}
	}
	// CA 最后写：中途失败时下次会整体重来
	if err := writePEM(filepath.Join(dir, "ca.pem"), "CERTIFICATE", caDER, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

func parsePorts(s string) map[int]bool {
	out := map[int]bool{}
	for _, p := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			out[n] = true
		}
	}
	return out
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "gencerts" {
		if len(os.Args) < 3 {
			log.Fatal("用法: devproxy gencerts <dir>")
		}
		made, err := genCerts(os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("devproxy gencerts dir=%s generated=%v", os.Args[2], made)
		return
	}
	httpAddr := flag.String("http", ":3128", "HTTP CONNECT 代理监听（空则不开）")
	httpsAddr := flag.String("https", ":3129", "HTTPS CONNECT 代理监听（空则不开，需要 -cert -key）")
	socksAddr := flag.String("socks", ":1080", "SOCKS5 监听（空则不开）")
	adminAddr := flag.String("admin", ":3130", "管理接口 /_log")
	cert := flag.String("cert", "", "HTTPS 代理证书")
	key := flag.String("key", "", "HTTPS 代理私钥")
	user := flag.String("user", envOr("DEVPROXY_USER", "dev"), "账号（空则不认证）")
	pass := flag.String("pass", envOr("DEVPROXY_PASS", "devpass"), "密码")
	ports := flag.String("ports", "443,9443", "允许的目标端口")
	flag.Parse()
	d := &net.Dialer{Timeout: 5 * time.Second}
	p := &proxy{user: *user, pass: *pass, ports: parsePorts(*ports), dial: func(a string) (net.Conn, error) { return d.Dial("tcp", a) }}
	listen := func(addr, proto string, tlsCfg *tls.Config) {
		if addr == "" {
			return
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatal(err)
		}
		if tlsCfg != nil {
			ln = tls.NewListener(ln, tlsCfg)
		}
		log.Printf("devproxy %s listening on %s", proto, addr)
		go p.serve(ln, proto)
	}
	listen(*httpAddr, "http", nil)
	if *httpsAddr != "" {
		c, err := tls.LoadX509KeyPair(*cert, *key)
		if err != nil {
			log.Fatal(fmt.Errorf("https 代理证书: %w", err))
		}
		listen(*httpsAddr, "https", &tls.Config{Certificates: []tls.Certificate{c}, MinVersion: tls.VersionTLS12})
	}
	listen(*socksAddr, "socks5", nil)
	log.Printf("devproxy admin on %s (auth=%v)", *adminAddr, *user != "")
	log.Fatal(http.ListenAndServe(*adminAddr, p.admin()))
}
