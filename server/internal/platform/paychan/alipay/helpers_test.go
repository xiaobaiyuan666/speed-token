package alipay

import (
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 测试全部用现场生成的密钥和证书 + httptest 假网关，不连任何真实地址。
// testdata/alipayRootCert.crt 是支付宝公开的根证书（取自 SDK 仓库），用来核对官方文档里的 alipay_root_cert_sn 示例值。

const (
	testAppID    = "2021000000000001"
	testSellerID = "2088000000000001"
	// 支付宝官方文档示例与根证书对应的 alipay_root_cert_sn（RSA 根 + iTrusChina 根，跳过 ECC 根）。
	officialRootSN = "687b59193f3f462dd5336e5abf83c5d8_02941eef3187dddf3d3b83462e1dfcf6"
)

var (
	keyOnce               sync.Once
	appKey, aliKey, aliK2 *rsa.PrivateKey
	caKey                 *rsa.PrivateKey
	caCert                *x509.Certificate
)

func keys(t testing.TB) {
	t.Helper()
	keyOnce.Do(func() {
		gen := func() *rsa.PrivateKey {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			return k
		}
		appKey, aliKey, aliK2, caKey = gen(), gen(), gen(), gen()
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Alipay CA", Organization: []string{"test"}},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &caKey.PublicKey, caKey)
		if err != nil {
			panic(err)
		}
		caCert, _ = x509.ParseCertificate(der)
	})
}

var serial atomic.Int64

func issue(t testing.TB, cn string, pub any) (pemBytes []byte, cert *x509.Certificate) {
	t.Helper()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1000 + serial.Add(1)), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, pub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), c
}

func certSN(c *x509.Certificate) string {
	s := md5.Sum([]byte(c.Issuer.String() + c.SerialNumber.String()))
	return hex.EncodeToString(s[:])
}

// ---- 独立实现的签名（不复用被测代码），用来交叉核对 ----

func tContent(v url.Values, skip ...string) string {
	var pairs []string
	for k, vs := range v {
		if contains(skip, k) {
			continue
		}
		for _, x := range vs {
			pairs = append(pairs, k+"="+x)
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func contains(s []string, x string) bool {
	for _, y := range s {
		if y == x {
			return true
		}
	}
	return false
}

func rsaSign(t testing.TB, k *rsa.PrivateKey, data []byte) string {
	t.Helper()
	h := sha256.Sum256(data)
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func rsaVerify(k *rsa.PublicKey, data []byte, b64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return false
	}
	h := sha256.Sum256(data)
	return rsa.VerifyPKCS1v15(k, crypto.SHA256, h[:], sig) == nil
}

// signedNotify 构造一条按支付宝规则签名的异步通知 body。
func signedNotify(t testing.TB, k *rsa.PrivateKey, fields map[string]string) []byte {
	t.Helper()
	v := url.Values{}
	for a, b := range fields {
		v.Set(a, b)
	}
	v.Set("sign_type", "RSA2")
	v.Set("sign", rsaSign(t, k, []byte(tContent(v, "sign", "sign_type"))))
	return []byte(v.Encode())
}

func baseNotify() map[string]string {
	return map[string]string{
		"notify_type": "trade_status_sync", "notify_time": "2026-11-13 10:00:05", "notify_id": "test-notification-0001",
		"charset": "utf-8", "version": "1.0", "app_id": testAppID, "seller_id": testSellerID, "auth_app_id": testAppID,
		"out_trade_no": "RC20261113ABCDEFGHJKMNP", "trade_no": "2026111322001400000000000001", "trade_status": "TRADE_SUCCESS",
		"total_amount": "12.34", "receipt_amount": "12.34", "buyer_id": "2088000000000001", "buyer_open_id": "test-open-id-buyer-0001",
		"gmt_create": "2026-11-13 09:59:50", "gmt_payment": "2026-11-13 10:00:04", "subject": "SpeedToken 充值",
	}
}

// ---- 假网关 ----

type gwReply struct {
	status int               // 0 = 200
	raw    string            // 非空时原样作为 body
	biz    map[string]any    // 业务应答
	signer *rsa.PrivateKey   // nil = 用 aliKey；签名用的私钥
	certSN string            // 应答里的 alipay_cert_sn；空 = 当前证书
	delay  time.Duration     // 应答前等待
	noSign bool              // 不带签名
	extra  map[string]string // 额外的顶层字段
}

type fakeGW struct {
	t      testing.TB
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []url.Values // 收到的请求（已验签）
	handle func(method string, biz map[string]any, n int) gwReply
	aliSN  string
	appPub *rsa.PublicKey
	wantSN string // 期望请求里的 app_cert_sn
	rootSN string
}

func (g *fakeGW) count(method string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.Get("method") == method {
			n++
		}
	}
	return n
}

func (g *fakeGW) total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

func (g *fakeGW) last(method string) url.Values {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := len(g.calls) - 1; i >= 0; i-- {
		if g.calls[i].Get("method") == method {
			return g.calls[i]
		}
	}
	return nil
}

func (g *fakeGW) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	f := r.PostForm
	// 校验商户请求签名（证书模式：签名串含 sign_type，不含 sign）。
	if !rsaVerify(g.appPub, []byte(tContent(f, "sign")), f.Get("sign")) {
		g.t.Errorf("假网关：请求验签失败")
		http.Error(w, "sign", 400)
		return
	}
	if f.Get("app_id") != testAppID || f.Get("sign_type") != "RSA2" || f.Get("charset") != "utf-8" || f.Get("version") != "1.0" {
		g.t.Errorf("假网关：公共参数不对 %v", f)
	}
	if f.Get("app_cert_sn") != g.wantSN || f.Get("alipay_root_cert_sn") != g.rootSN {
		g.t.Errorf("假网关：证书 SN 不对 app=%q root=%q", f.Get("app_cert_sn"), f.Get("alipay_root_cert_sn"))
	}
	method := f.Get("method")
	var biz map[string]any
	if s := f.Get("biz_content"); s != "" {
		if err := json.Unmarshal([]byte(s), &biz); err != nil {
			g.t.Errorf("假网关：biz_content 不是 JSON: %v", err)
		}
	}
	g.mu.Lock()
	g.calls = append(g.calls, f)
	n := 0
	for _, c := range g.calls {
		if c.Get("method") == method {
			n++
		}
	}
	g.mu.Unlock()
	rep := g.handle(method, biz, n)
	if rep.delay > 0 {
		select {
		case <-time.After(rep.delay):
		case <-r.Context().Done():
			return
		}
	}
	if rep.status != 0 && rep.status != 200 {
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte("<html>busy</html>"))
		return
	}
	if rep.raw != "" {
		_, _ = w.Write([]byte(rep.raw))
		return
	}
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	_, _ = w.Write(g.reply(method, rep))
}

func (g *fakeGW) reply(method string, rep gwReply) []byte {
	bizBytes, _ := json.Marshal(rep.biz)
	field := strings.ReplaceAll(method, ".", "_") + "_response"
	var b strings.Builder
	b.WriteString(`{"` + field + `":`)
	b.Write(bizBytes)
	if !rep.noSign {
		k, sn := rep.signer, rep.certSN
		if k == nil {
			k = aliKey
		}
		if sn == "" {
			sn = g.aliSN
		}
		b.WriteString(`,"alipay_cert_sn":"` + sn + `","sign":"` + rsaSign(g.t, k, bizBytes) + `"`)
	}
	for a, v := range rep.extra {
		b.WriteString(`,"` + a + `":"` + v + `"`)
	}
	b.WriteString("}")
	return []byte(b.String())
}

// guardTransport：只允许连 httptest 的 127.0.0.1，防止默认地址写错时偷偷连到真实服务。
type guardTransport struct {
	t    testing.TB
	base http.RoundTripper
	n    atomic.Int64
}

func (g *guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	g.n.Add(1)
	if h := r.URL.Hostname(); h != "127.0.0.1" {
		g.t.Errorf("测试试图连接非本机地址 %q", h)
		return nil, http.ErrUseLastResponse
	}
	return g.base.RoundTrip(r)
}

type env struct {
	ch    *Channel
	gw    *fakeGW
	guard *guardTransport
	cfg   Config
}

func ok(biz map[string]any) gwReply {
	m := map[string]any{"code": "10000", "msg": "Success"}
	for k, v := range biz {
		m[k] = v
	}
	return gwReply{biz: m}
}

func bizErr(sub, msg string) gwReply {
	return gwReply{biz: map[string]any{"code": "40004", "msg": "Business Failed", "sub_code": sub, "sub_msg": msg}}
}

func newEnv(t *testing.T, handle func(method string, biz map[string]any, n int) gwReply, mod ...func(*Config)) *env {
	t.Helper()
	keys(t)
	appPEM, appCert := issue(t, testSellerID+"-"+testAppID, &appKey.PublicKey)
	aliPEM, aliCert := issue(t, "支付宝(中国)网络技术有限公司-"+testSellerID, &aliKey.PublicKey)
	root, err := os.ReadFile("testdata/alipayRootCert.crt")
	if err != nil {
		t.Fatal(err)
	}
	gw := &fakeGW{t: t, handle: handle, aliSN: certSN(aliCert), appPub: &appKey.PublicKey, wantSN: certSN(appCert), rootSN: officialRootSN}
	if gw.handle == nil {
		gw.handle = func(m string, _ map[string]any, _ int) gwReply {
			t.Errorf("意外的网关请求 %s", m)
			return gwReply{status: 500}
		}
	}
	gw.srv = httptest.NewTLSServer(gw)
	t.Cleanup(gw.srv.Close)
	guard := &guardTransport{t: t, base: gw.srv.Client().Transport}
	cfg := Config{
		AppID: testAppID, SellerID: testSellerID,
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(appKey)}),
		AppCertPEM:    appPEM, PublicCertPEM: aliPEM, RootCertPEM: root,
		NotifyURL: "https://pay.example.test/api/callback/pay/alipay", ReturnURL: "https://www.example.test/console/wallet",
		Gateway: gw.srv.URL + "/gateway.do", Timeout: 2 * time.Second,
		HTTPClient: &http.Client{Transport: guard},
		backoff:    func(int) time.Duration { return time.Millisecond },
	}
	for _, m := range mod {
		m(&cfg)
	}
	ch, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &env{ch: ch, gw: gw, guard: guard, cfg: cfg}
}
