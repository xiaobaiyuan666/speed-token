package wechatpay

// 测试夹具：现场生成的「商户」「微信支付公钥」「平台证书」密钥，假的微信商户 API 服务端（httptest），
// 以及按官方规则构造的签名回调。不连任何真实服务：HTTP 客户端用 guardTransport，主机不是 127.0.0.1 直接失败。

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

const (
	testMchID     = "1900000001"
	testAppID     = "wx0000000000000001"
	testMchSerial = "3775B6A45ACD588826D15E583A95F5DD00000001"
	testPubKeyID  = "PUB_KEY_ID_0000000000000000000000000000"
	testNotify    = "https://pay.example.test"
)

var testAPIv3Key = []byte("0123456789abcdef0123456789abcdef")

type keys struct {
	mch      *rsa.PrivateKey // 商户 API 私钥
	wx       *rsa.PrivateKey // 「微信支付公钥」对应的私钥（只在测试里存在）
	plat     *rsa.PrivateKey // 「平台证书」私钥
	platCert *x509.Certificate
	platSN   string
}

var (
	keysOnce sync.Once
	theKeys  keys
)

func testKeys(t testing.TB) keys {
	t.Helper()
	keysOnce.Do(func() {
		gen := func() *rsa.PrivateKey {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			return k
		}
		theKeys.mch, theKeys.wx, theKeys.plat = gen(), gen(), gen()
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(0x5157F09EFDC096DE),
			Subject:      pkix.Name{CommonName: "Tenpay.com Root CA test"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &theKeys.plat.PublicKey, theKeys.plat)
		if err != nil {
			panic(err)
		}
		theKeys.platCert, err = x509.ParseCertificate(der)
		if err != nil {
			panic(err)
		}
		theKeys.platSN = utils.GetCertificateSerialNumber(*theKeys.platCert)
	})
	return theKeys
}

// guardTransport 拒绝任何发往 127.0.0.1 以外的请求，默认端点写错时测试立刻失败。
var errBlocked = errors.New("guardTransport: 非本机地址")

type guardTransport struct {
	t    testing.TB
	base http.RoundTripper
}

func (g guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h != "127.0.0.1" {
		g.t.Errorf("测试试图连接非本机地址 %s", r.URL.Host)
		return nil, errBlocked
	}
	return g.base.RoundTrip(r)
}

func signB64(t testing.TB, k *rsa.PrivateKey, msg string) string {
	t.Helper()
	h := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// ---- 假的商户 API 服务端 ----

type recorded struct {
	Method, URI string
	Body        []byte
}

type fakeWX struct {
	t       testing.TB
	srv     *httptest.Server
	handler func(r *http.Request, body []byte) (int, string)

	mu       sync.Mutex
	reqs     []recorded
	authFail int
	// 应答签名：默认用「微信支付公钥」私钥 + 公钥 ID；badSign 时故意签错。
	badSign bool
}

var authRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

func newFakeWX(t testing.TB, h func(r *http.Request, body []byte) (int, string)) *fakeWX {
	f := &fakeWX{t: t, handler: h}
	k := testKeys(t)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{Method: r.Method, URI: r.URL.RequestURI(), Body: body})
		h := f.handler
		bad := f.badSign
		f.mu.Unlock()

		// 用商户公钥校验 Authorization（确认 SDK 的请求签名配置正确）。
		if !verifyAuth(r, body, &k.mch.PublicKey) {
			f.mu.Lock()
			f.authFail++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"SIGN_ERROR","message":"签名错误"}`))
			return
		}
		status, resp := h(r, body)
		if status == 0 { // 约定：0 表示处理函数自己已经写过应答（比如挂起）
			return
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := "fakenonce" + ts
		sig := signB64(t, k.wx, ts+"\n"+nonce+"\n"+resp+"\n")
		if bad {
			sig = signB64(t, k.wx, "tampered")
		}
		w.Header().Set("Request-Id", "req-"+ts)
		w.Header().Set(HeaderTimestamp, ts)
		w.Header().Set(HeaderNonce, nonce)
		w.Header().Set(HeaderSerial, testPubKeyID)
		w.Header().Set(HeaderSignature, sig)
		if resp != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func verifyAuth(r *http.Request, body []byte, pub *rsa.PublicKey) bool {
	a := r.Header.Get("Authorization")
	const scheme = "WECHATPAY2-SHA256-RSA2048 "
	if len(a) < len(scheme) || a[:len(scheme)] != scheme {
		return false
	}
	kv := map[string]string{}
	for _, m := range authRe.FindAllStringSubmatch(a, -1) {
		kv[m[1]] = m[2]
	}
	if kv["mchid"] != testMchID || kv["serial_no"] != testMchSerial {
		return false
	}
	msg := r.Method + "\n" + r.URL.RequestURI() + "\n" + kv["timestamp"] + "\n" + kv["nonce_str"] + "\n" + string(body) + "\n"
	sig, err := base64.StdEncoding.DecodeString(kv["signature"])
	if err != nil {
		return false
	}
	h := sha256.Sum256([]byte(msg))
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, h[:], sig) == nil
}

func (f *fakeWX) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

func (f *fakeWX) setHandler(h func(r *http.Request, body []byte) (int, string)) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

// ---- 渠道 ----

func baseConfig(t testing.TB) Config {
	k := testKeys(t)
	return Config{
		MchID: testMchID, AppID: testAppID, CertSerial: testMchSerial, PrivateKey: k.mch, APIv3Key: testAPIv3Key,
		PublicKeyID: testPubKeyID, PublicKey: &k.wx.PublicKey, PlatformCerts: []*x509.Certificate{k.platCert},
		NotifyBase: testNotify, Timeout: 2 * time.Second, ThrottleDelay: 10 * time.Millisecond,
		HTTPClient: &http.Client{Transport: guardTransport{t: t, base: http.DefaultTransport}},
		// 默认把主、备域名都指到一个不存在的本机端口；用到出站的测试会覆盖。
		APIBase: "http://127.0.0.1:1", BackupBase: "http://127.0.0.1:1",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func newChannel(t testing.TB, primary, backup *fakeWX, mutate func(*Config)) *Channel {
	t.Helper()
	cfg := baseConfig(t)
	if primary != nil {
		cfg.APIBase = primary.srv.URL
		cfg.BackupBase = primary.srv.URL
	}
	if backup != nil {
		cfg.BackupBase = backup.srv.URL
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ---- 回调构造 ----

type notifyOpts struct {
	signer    *rsa.PrivateKey
	serial    string
	ts        time.Time
	nonce     string // resource nonce，默认 12 字符
	key       []byte // 加密 resource 用的 APIv3 密钥
	algorithm string
}

func encryptResource(t testing.TB, key []byte, nonce, ad string, plain []byte) string {
	t.Helper()
	b, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	g, err := cipher.NewGCMWithNonceSize(b, len(nonce))
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(g.Seal(nil, []byte(nonce), plain, []byte(ad)))
}

// buildNotify 按官方格式构造回调：resource 用 APIv3 密钥 AES-256-GCM 加密，整个 body 用「微信」私钥签 ts\nnonce\nbody\n。
func buildNotify(t testing.TB, path, event, origType string, plain any, o notifyOpts) (*http.Request, []byte) {
	t.Helper()
	k := testKeys(t)
	if o.signer == nil {
		o.signer, o.serial = k.wx, testPubKeyID
	}
	if o.ts.IsZero() {
		o.ts = time.Now()
	}
	if o.nonce == "" {
		o.nonce = "fdasflkja484"
	}
	if o.key == nil {
		o.key = testAPIv3Key
	}
	if o.algorithm == "" {
		o.algorithm = "AEAD_AES_256_GCM"
	}
	pb, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]any{
		"id": "EV-2018022511223320873", "create_time": o.ts.Format(time.RFC3339), "resource_type": "encrypt-resource",
		"event_type": event, "summary": "通知",
		"resource": map[string]any{
			"algorithm": o.algorithm, "original_type": origType, "associated_data": origType, "nonce": o.nonce,
			"ciphertext": encryptResource(t, o.key, o.nonce, origType, pb),
		},
	}
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	ts := strconv.FormatInt(o.ts.Unix(), 10)
	hdrNonce := "5K8264ILTKCH16CQ2502SI8ZNMTM67VS"
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(HeaderTimestamp, ts)
	r.Header.Set(HeaderNonce, hdrNonce)
	r.Header.Set(HeaderSerial, o.serial)
	r.Header.Set(HeaderSignature, signB64(t, o.signer, ts+"\n"+hdrNonce+"\n"+string(body)+"\n"))
	return r, body
}

func payPlain(totalFen int64) map[string]any {
	return map[string]any{
		"appid": testAppID, "mchid": testMchID, "out_trade_no": "RC20261113ABCDEFGHJKMNP",
		"transaction_id": "4200000000202611130000000001", "trade_type": "NATIVE", "trade_state": "SUCCESS",
		"trade_state_desc": "支付成功", "bank_type": "OTHERS", "success_time": "2026-11-13T10:00:05+08:00",
		"payer":  map[string]any{"openid": "oUpF8uMuAJO_M2pxb1Q9zNjWeS6o"},
		"amount": map[string]any{"total": totalFen, "payer_total": totalFen, "currency": "CNY", "payer_currency": "CNY"},
	}
}

func refundPlain(status string) map[string]any {
	return map[string]any{
		"mchid": testMchID, "out_trade_no": "RC20261113ABCDEFGHJKMNP", "transaction_id": "4200000000202611130000000001",
		"out_refund_no": "RF20261113ABCDEFGHJKMNP", "refund_id": "50000000382019052709732678859", "refund_status": status,
		"success_time": "2026-11-13T11:00:00+08:00", "user_received_account": "招商银行信用卡0403",
		"amount": map[string]any{"total": 999, "refund": 999, "payer_total": 999, "payer_refund": 999},
	}
}
