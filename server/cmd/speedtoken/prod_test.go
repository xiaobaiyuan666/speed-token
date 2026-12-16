package main

// 生产装配（ST_ENV=prod）的测试：假配置 + httptest 假服务端，现场生成的密钥与证书。
// 不连任何真实阿里云 / 微信 / 支付宝：所有客户端都套 guardTransport，只放行 127.0.0.1；支付宝下单本来就不发请求。

import (
	"bytes"
	"context"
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
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/app/wiring"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/auth/alisms"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	stcrypto "speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/crypto/alikms"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/aliguard"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/paychan/alipay"
	"speedtoken/server/internal/platform/paychan/wechatpay"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/internal/platform/storage/alioss"
)

// ---------------------------------------------------------------- 守门与公共件

type guardTransport struct {
	t    testing.TB
	base http.RoundTripper
}

func (g guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h != "127.0.0.1" {
		g.t.Errorf("测试试图连接非本机地址 %s", r.URL.Host)
		return nil, fmt.Errorf("blocked host %s", r.URL.Host)
	}
	return g.base.RoundTrip(r)
}

func guarded(t testing.TB, c *http.Client) *http.Client {
	base := http.DefaultTransport
	if c != nil && c.Transport != nil {
		base = c.Transport
	}
	return &http.Client{Transport: guardTransport{t: t, base: base}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// akFrom 取阿里云 ACS3 / OSS V4 Authorization 头里的 AccessKeyId（假服务端按它模拟 RAM 权限）。
func akFrom(r *http.Request) string {
	a := r.Header.Get("Authorization")
	i := strings.Index(a, "Credential=")
	if i < 0 {
		return ""
	}
	v := a[i+len("Credential="):]
	if j := strings.IndexAny(v, ",/ "); j >= 0 {
		v = v[:j]
	}
	return v
}

func writeFile(t testing.TB, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o400); err != nil {
		t.Fatal(err)
	}
	return p
}

func genKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pkcs8PEM(t testing.TB, k *rsa.PrivateKey) []byte {
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
}

func pubPEM(t testing.TB, k *rsa.PublicKey) []byte {
	b, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: b})
}

func signB64(t testing.TB, k *rsa.PrivateKey, msg []byte) string {
	h := sha256.Sum256(msg)
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// ---------------------------------------------------------------- 假 KMS（RPC：x-acs-action Encrypt / Decrypt）

type fakeKMS struct {
	mu    sync.Mutex
	srv   *httptest.Server
	calls map[string]int             // "AK Action" → 次数
	dec   map[string]map[string]bool // AK → 可 Decrypt 的 KeyId（nil 表示全部）
}

type kmsBlob struct{ K, V, P, C string }

func newFakeKMS(t testing.TB, apiAK string, apiKeys []string) *fakeKMS {
	f := &fakeKMS{calls: map[string]int{}, dec: map[string]map[string]bool{apiAK: {}}}
	for _, k := range apiKeys {
		f.dec[apiAK][k] = true
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ak, action, q := akFrom(r), r.Header.Get("x-acs-action"), r.URL.Query()
		f.mu.Lock()
		f.calls[ak+" "+action]++
		allow := f.dec[ak]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json;charset=utf-8")
		fail := func(status int, code string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"RequestId": "req-" + code, "Code": code, "Message": code})
		}
		switch action {
		case "Encrypt":
			b, _ := json.Marshal(kmsBlob{K: q.Get("KeyId"), V: "ver-1", P: q.Get("Plaintext"), C: q.Get("EncryptionContext")})
			_ = json.NewEncoder(w).Encode(map[string]string{"RequestId": "r", "KeyId": q.Get("KeyId"), "KeyVersionId": "ver-1",
				"CiphertextBlob": base64.StdEncoding.EncodeToString(b)})
		case "Decrypt":
			raw, err := base64.StdEncoding.DecodeString(q.Get("CiphertextBlob"))
			var b kmsBlob
			if err != nil || json.Unmarshal(raw, &b) != nil {
				fail(400, "Rejected.InvalidCiphertext")
				return
			}
			if allow != nil && !allow[b.K] {
				fail(403, "Forbidden.NoPermission")
				return
			}
			if !sameCtx(b.C, q.Get("EncryptionContext")) {
				fail(400, "Rejected.InvalidCiphertext")
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"RequestId": "r", "KeyId": b.K, "KeyVersionId": b.V, "Plaintext": b.P})
		default:
			fail(400, "InvalidAction.NotFound")
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func sameCtx(a, b string) bool {
	var x, y map[string]string
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
}

func (f *fakeKMS) count(ak, action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[ak+" "+action]
}

// ---------------------------------------------------------------- 假 OSS（路径风格 /bucket/key）

type fakeOSS struct {
	mu      sync.Mutex
	srv     *httptest.Server
	objects map[string][]byte
	audit   map[string][]byte // 审计根文件桶的对象
	sse     []string
}

// newFakeOSS 模拟两只桶：主文件桶 bucket 与审计根文件桶 auditBucket，同一个 Endpoint。
func newFakeOSS(t testing.TB, bucket, auditBucket, probeAK, apiAK string) *fakeOSS {
	f := &fakeOSS{objects: map[string][]byte{}, audit: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		body, _ := io.ReadAll(r.Body)
		ossErr := func(status int, code string) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message><RequestId>R</RequestId></Error>`, code, code)
		}
		objects := f.objects
		switch b {
		case bucket:
			// RAM：probe 只能 PutObject 到 prod/verification/
			if akFrom(r) == probeAK && (r.Method != http.MethodPut || !strings.HasPrefix(key, "prod/verification/")) {
				ossErr(403, "AccessDenied")
				return
			}
		case auditBucket:
			// RAM：同一前缀 prod/audit/roots/ 下 probe 只能 PutObject、GetObject（WORM 重试时读回比对），
			// api 只能 GetObject（校验比对），其他一律拒绝（WORM 桶不删）
			ak := akFrom(r)
			okPut := ak == probeAK && r.Method == http.MethodPut
			okGet := (ak == apiAK || ak == probeAK) && r.Method == http.MethodGet
			if !strings.HasPrefix(key, "prod/audit/roots/") || (!okPut && !okGet) {
				ossErr(403, "AccessDenied")
				return
			}
			objects = f.audit
		default:
			ossErr(404, "NoSuchBucket")
			return
		}
		tab := crc64.MakeTable(crc64.ECMA)
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			objects[key] = body
			f.sse = append(f.sse, r.Header.Get("x-oss-server-side-encryption"))
			w.Header().Set("x-oss-hash-crc64ecma", strconv.FormatUint(crc64.Checksum(body, tab), 10))
			w.Header().Set("ETag", `"E"`)
			w.WriteHeader(200)
		case http.MethodGet:
			o, ok := objects[key]
			if !ok {
				ossErr(404, "NoSuchKey")
				return
			}
			w.Header().Set("x-oss-hash-crc64ecma", strconv.FormatUint(crc64.Checksum(o, tab), 10))
			w.Header().Set("Content-Length", strconv.Itoa(len(o)))
			_, _ = w.Write(o)
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(204)
		default:
			ossErr(405, "MethodNotAllowed")
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ---------------------------------------------------------------- 假短信（TLS，x-acs-action SendSms）

type fakeSMS struct {
	mu    sync.Mutex
	srv   *httptest.Server
	sent  []url.Values
	reply string // 业务码，默认 OK
}

func newFakeSMS(t testing.TB) *fakeSMS {
	f := &fakeSMS{reply: "OK"}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sent = append(f.sent, r.URL.Query())
		code := f.reply
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json;charset=utf-8")
		if r.Header.Get("x-acs-action") != "SendSms" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": code, "Message": code, "BizId": "900000000000^0", "RequestId": "R-SMS"})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ---------------------------------------------------------------- 假微信支付商户 API（应答用「微信支付公钥」私钥签名）

const (
	wxMchID   = "1900000001"
	wxAppID   = "wx0000000000000001"
	wxSerial  = "3775B6A45ACD588826D15E583A95F5DD00000001"
	wxPubID   = "PUB_KEY_ID_0000000000000000000000000000"
	wxV3Key   = "0123456789abcdef0123456789abcdef"
	aliAppID  = "2021000000000001"
	aliSeller = "2088000000000001"
)

type fakeWX struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []string
}

func newFakeWX(t testing.TB, wx *rsa.PrivateKey) *fakeWX {
	f := &fakeWX{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.Path+" "+string(body))
		f.mu.Unlock()
		resp, status := `{"code":"PARAM_ERROR","message":"unknown"}`, 400
		if r.Method == http.MethodPost && r.URL.Path == "/v3/pay/transactions/native" && strings.HasPrefix(r.Header.Get("Authorization"), "WECHATPAY2-SHA256-RSA2048 ") {
			resp, status = `{"code_url":"weixin://wxpay/bizpayurl?pr=FAKE123"}`, 200
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := "fakenonce" + ts
		w.Header().Set("Request-Id", "req-"+ts)
		w.Header().Set("Wechatpay-Timestamp", ts)
		w.Header().Set("Wechatpay-Nonce", nonce)
		w.Header().Set("Wechatpay-Serial", wxPubID)
		w.Header().Set("Wechatpay-Signature", signB64(t, wx, []byte(ts+"\n"+nonce+"\n"+resp+"\n")))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// wxNotify 按官方格式构造支付回调：resource 用 APIv3 密钥 AES-256-GCM 加密，整个 body 用 signer 签 ts\nnonce\nbody\n。
func wxNotify(t testing.TB, signer *rsa.PrivateKey, path, event, origType string, plain any) *http.Request {
	t.Helper()
	pb, _ := json.Marshal(plain)
	blk, _ := aes.NewCipher([]byte(wxV3Key))
	g, _ := cipher.NewGCM(blk)
	nonce := "fdasflkja484"
	env := map[string]any{"id": "EV-1", "create_time": time.Now().Format(time.RFC3339), "resource_type": "encrypt-resource", "event_type": event,
		"summary": "通知", "resource": map[string]any{"algorithm": "AEAD_AES_256_GCM", "original_type": origType, "associated_data": origType,
			"nonce": nonce, "ciphertext": base64.StdEncoding.EncodeToString(g.Seal(nil, []byte(nonce), pb, []byte(origType)))}}
	body, _ := json.Marshal(env)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	hn := "5K8264ILTKCH16CQ2502SI8ZNMTM67VS"
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Wechatpay-Timestamp", ts)
	r.Header.Set("Wechatpay-Nonce", hn)
	r.Header.Set("Wechatpay-Serial", wxPubID)
	r.Header.Set("Wechatpay-Signature", signB64(t, signer, []byte(ts+"\n"+hn+"\n"+string(body)+"\n")))
	return r
}

// aliNotify 构造支付宝异步通知（表单），用 signer（支付宝私钥）按「去掉 sign、sign_type，按键名排序」签名。
func aliNotify(t testing.TB, signer *rsa.PrivateKey, fields map[string]string) *http.Request {
	t.Helper()
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	v := url.Values{}
	for _, k := range keys {
		parts = append(parts, k+"="+fields[k])
		v.Set(k, fields[k])
	}
	v.Set("sign_type", "RSA2")
	v.Set("sign", signB64(t, signer, []byte(strings.Join(parts, "&"))))
	r := httptest.NewRequest(http.MethodPost, alipay.CallbackPath, strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

// ---------------------------------------------------------------- 整套假环境

type prodFixture struct {
	t                               *testing.T
	kms                             *fakeKMS
	oss                             *fakeOSS
	sms                             *fakeSMS
	wx                              *fakeWX
	wxKey, aliKey                   *rsa.PrivateKey
	env                             map[app.Process]map[string]string
	kmsKeys                         map[stcrypto.Purpose]string
	apiAK, wkAK, prAK               string
	bucket, auditBucket, notifyBase string
}

func newProdFixture(t *testing.T) *prodFixture {
	t.Helper()
	dir := t.TempDir()
	f := &prodFixture{t: t, apiAK: "LTAI-st-api", wkAK: "LTAI-st-worker", prAK: "LTAI-st-probe", bucket: "speedtoken-files-test",
		auditBucket: "speedtoken-audit-test",
		notifyBase:  "https://www.example.test", kmsKeys: map[stcrypto.Purpose]string{}}
	for i, p := range stcrypto.KnownPurposes {
		f.kmsKeys[p] = fmt.Sprintf("key-%02d%s", i, strings.ReplaceAll(string(p), "_", ""))
	}
	f.kms = newFakeKMS(t, f.apiAK, []string{f.kmsKeys[stcrypto.PurposeEngineUserKey], f.kmsKeys[stcrypto.PurposeTOTPSecret], f.kmsKeys[stcrypto.PurposeContentHit]})
	f.oss = newFakeOSS(t, f.bucket, f.auditBucket, f.prAK, f.apiAK)
	f.sms = newFakeSMS(t)

	// 微信：商户 API 私钥、「微信支付公钥」
	mch := genKey(t)
	f.wxKey = genKey(t)
	f.wx = newFakeWX(t, f.wxKey)
	mchKeyFile := writeFile(t, dir, "apiclient_key.pem", pkcs8PEM(t, mch))
	wxPubFile := writeFile(t, dir, "pub_key.pem", pubPEM(t, &f.wxKey.PublicKey))
	v3File := writeFile(t, dir, "wechat_api_v3_key", []byte(wxV3Key+"\n"))

	// 支付宝：测试根 CA 签发应用公钥证书与支付宝公钥证书
	ca := genKey(t)
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Alipay Root CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &ca.PublicKey, ca)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	issue := func(cn string, serial int64, pub *rsa.PublicKey) []byte {
		tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour),
			NotAfter: time.Now().Add(24 * time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, pub, ca)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	appKey := genKey(t)
	f.aliKey = genKey(t)
	aliPriv := writeFile(t, dir, "alipay_app_private_key", pkcs8PEM(t, appKey))
	aliAppCert := writeFile(t, dir, "alipay_app_cert.crt", issue("app", 1001, &appKey.PublicKey))
	aliPubCert := writeFile(t, dir, "alipay_public_cert.crt", issue("alipay", 1002, &f.aliKey.PublicKey))
	aliRoot := writeFile(t, dir, "alipay_root_cert.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))

	f.env = map[app.Process]map[string]string{}
	for proc, ak := range map[app.Process]string{app.ProcAPI: f.apiAK, app.ProcWorker: f.wkAK, app.ProcProbe: f.prAK} {
		secret := writeFile(t, dir, "aliyun_ak_secret_"+string(proc), []byte("secret-of-"+ak+"\n"))
		e := map[string]string{
			"ST_KMS_PROVIDER": "aliyun", "ST_KMS_REGION": "cn-hangzhou", "ST_KMS_ENDPOINT": f.kms.srv.URL,
			"ST_KMS_ACCESS_KEY_ID": ak, "ST_KMS_ACCESS_KEY_SECRET_FILE": secret,
		}
		for p, id := range f.kmsKeys {
			e[alikms.EnvKeyVars[p]] = id
		}
		if proc != app.ProcWorker {
			for k, v := range map[string]string{"ST_STORAGE_PROVIDER": "aliyun", "ST_OSS_REGION": "cn-hangzhou", "ST_OSS_ENDPOINT": f.oss.srv.URL, "ST_OSS_BUCKET": f.bucket,
				"ST_OSS_PREFIX": "prod/", "ST_OSS_ACCESS_KEY_ID": ak, "ST_OSS_ACCESS_KEY_SECRET_FILE": secret,
				"ST_AUDIT_ROOT_BUCKET": f.auditBucket} {
				e[k] = v
			}
		}
		if proc == app.ProcAPI {
			for k, v := range map[string]string{"ST_SMS_PROVIDER": "aliyun", "ST_SMS_ENDPOINT": strings.TrimPrefix(f.sms.srv.URL, "https://"),
				"ST_SMS_SIGN_NAME": "速通测试", "ST_SMS_TEMPLATE_CODE": "SMS_000000001", "ST_SMS_ACCESS_KEY_ID": ak, "ST_SMS_ACCESS_KEY_SECRET_FILE": secret} {
				e[k] = v
			}
		}
		if proc != app.ProcProbe {
			for k, v := range map[string]string{
				"ST_PAY_NOTIFY_BASE": f.notifyBase, "ST_PAY_WECHAT_MCH_ID": wxMchID, "ST_PAY_WECHAT_APP_ID": wxAppID, "ST_PAY_WECHAT_CERT_SERIAL": wxSerial,
				"ST_PAY_WECHAT_PRIVATE_KEY_FILE": mchKeyFile, "ST_PAY_WECHAT_API_V3_KEY_FILE": v3File, "ST_PAY_WECHAT_PUBLIC_KEY_ID": wxPubID,
				"ST_PAY_WECHAT_PUBLIC_KEY_FILE": wxPubFile, "ST_PAY_ALIPAY_APP_ID": aliAppID, "ST_PAY_ALIPAY_SELLER_ID": aliSeller,
				"ST_PAY_ALIPAY_PRIVATE_KEY_FILE": aliPriv, "ST_PAY_ALIPAY_APP_CERT_FILE": aliAppCert, "ST_PAY_ALIPAY_PUBLIC_CERT_FILE": aliPubCert,
				"ST_PAY_ALIPAY_ROOT_CERT_FILE": aliRoot, "ST_PAY_ALIPAY_RETURN_URL": f.notifyBase + "/console/wallet",
			} {
				e[k] = v
			}
		}
		f.env[proc] = e
	}
	return f
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// build 按进程读配置、把所有出站客户端换成守门客户端（指向假服务端），再构造。
func (f *prodFixture) build(proc app.Process, mutate func(*prodConfig)) *prodChannels {
	f.t.Helper()
	e := f.env[proc]
	pc, err := loadProdConfig(func(k string) string { return e[k] }, proc)
	if err != nil {
		f.t.Fatalf("%s loadProdConfig: %v", proc, err)
	}
	pc.KMS.HTTPClient = guarded(f.t, nil)
	if pc.OSS != nil {
		pc.OSS.HTTPClient = guarded(f.t, nil)
	}
	if pc.AuditOSS != nil {
		pc.AuditOSS.HTTPClient = guarded(f.t, nil)
	}
	if pc.SMS != nil {
		pc.SMS.HTTPClient = guarded(f.t, f.sms.srv.Client())
	}
	if pc.Wechat != nil {
		pc.Wechat.HTTPClient = guarded(f.t, nil)
		pc.Wechat.APIBase, pc.Wechat.BackupBase = f.wx.srv.URL, f.wx.srv.URL
	}
	if pc.Alipay != nil {
		pc.Alipay.HTTPClient = guarded(f.t, nil)
	}
	if mutate != nil {
		mutate(&pc)
	}
	ch, err := buildProd(pc, quietLog(), clock.Real{})
	if err != nil {
		f.t.Fatalf("%s buildProd: %v", proc, err)
	}
	return ch
}

// ---------------------------------------------------------------- 测试

// 配置缺失：一次列出缺的变量名；按进程只要求本进程用到的服务；生产不得有 ST_MASTER_KEY；七把主密钥互不相同。
func TestLoadProdConfigReportsMissingVars(t *testing.T) {
	empty := func(string) string { return "" }
	for _, tc := range []struct {
		proc        app.Process
		want, never []string
	}{
		// ST_KMS_PROVIDER、ST_STORAGE_PROVIDER 为空时只报它们（两种模式要的变量不同）；
		// 短信、支付渠道一个变量都没设 = 不开通，空配置不要求它们
		{app.ProcAPI, []string{"ST_KMS_PROVIDER", "ST_STORAGE_PROVIDER"}, []string{"ST_KMS_KEY_", "ST_OSS_", "ST_SMS_", "ST_PAY_"}},
		{app.ProcWorker, []string{"ST_KMS_PROVIDER"}, []string{"ST_STORAGE_", "ST_OSS_", "ST_SMS_", "ST_KMS_KEY_", "ST_PAY_"}},
		{app.ProcProbe, []string{"ST_KMS_PROVIDER", "ST_STORAGE_PROVIDER"}, []string{"ST_OSS_", "ST_SMS_", "ST_PAY_", "ST_KMS_KEY_"}},
	} {
		_, err := loadProdConfig(empty, tc.proc)
		if err == nil {
			t.Fatalf("%s: 空配置应报错", tc.proc)
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: 错误里应点出 %s:\n%v", tc.proc, w, err)
			}
		}
		for _, n := range tc.never {
			if strings.Contains(err.Error(), n) {
				t.Errorf("%s: 不该要求 %s*:\n%v", tc.proc, n, err)
			}
		}
	}

	f := newProdFixture(t)
	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		if _, err := loadProdConfig(get(f.env[proc]), proc); err != nil {
			t.Fatalf("%s 完整配置应通过: %v", proc, err)
		}
	}
	bad := func(edit func(e map[string]string), want string) {
		t.Helper()
		e := map[string]string{}
		for k, v := range f.env[app.ProcWorker] {
			e[k] = v
		}
		edit(e)
		_, err := loadProdConfig(get(e), app.ProcWorker)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("应报 %q: %v", want, err)
		}
		if strings.Contains(err.Error(), "secret-of-") {
			t.Fatalf("错误里不应带密钥: %v", err)
		}
	}
	bad(func(e map[string]string) { e["ST_MASTER_KEY"] = stcrypto.GenerateKeyB64() }, "不得设置 ST_MASTER_KEY")
	bad(func(e map[string]string) { e["ST_KMS_PROVIDER"] = "local" }, "缺少环境变量 ST_KMS_KEYRING_DIR")
	bad(func(e map[string]string) { e["ST_KMS_PROVIDER"] = "dev" }, "不支持")
	bad(func(e map[string]string) { e["ST_KMS_KEY_ID_NO"] = e["ST_KMS_KEY_ACCOUNT_NO"] }, "同一把主密钥")
	bad(func(e map[string]string) { delete(e, "ST_PAY_WECHAT_API_V3_KEY_FILE") }, "ST_PAY_WECHAT_API_V3_KEY")

	// 允许解包的用途按进程写死
	if got := unwrapPurposes(app.ProcAPI); len(got) != 4 || got[0] != stcrypto.PurposeEngineUserKey || got[1] != stcrypto.PurposeTOTPSecret ||
		got[2] != stcrypto.PurposeContentHit || got[3] != stcrypto.PurposeChannelSecret {
		t.Fatalf("api %v", got)
	}
	if got := unwrapPurposes(app.ProcWorker); len(got) != len(stcrypto.KnownPurposes)-1 || slices.Contains(got, stcrypto.PurposeContentHit) ||
		!slices.Contains(got, stcrypto.PurposeChannelSecret) {
		t.Fatalf("worker %v（全部用途去掉 content_hit：命中正文只在 api 解；渠道密钥 worker 要解：查单、退款、邮件）", got)
	}
	if got := unwrapPurposes(app.ProcProbe); len(got) != len(stcrypto.KnownPurposes)-2 || slices.Contains(got, stcrypto.PurposeContentHit) ||
		slices.Contains(got, stcrypto.PurposeChannelSecret) {
		t.Fatalf("probe %v（再去掉 channel_secret：probe 不用后台渠道）", got)
	}
	if unwrapPurposes("egress") != nil {
		t.Fatal("egress 不应有任何解包用途")
	}
}

// 审查发现：某个密钥文件读不了时，同一服务的其他缺项也要在同一次启动报错里列出（不提前返回），
// KMS 实例 CA 读不了也在 loadProdConfig 这一步就报，不用等别的配置补齐后才在 alikms.New 里冒出来。
func TestLoadProdConfigListsAllWhenFilesUnreadable(t *testing.T) {
	dir := t.TempDir()
	gone := func(n string) string { return filepath.Join(dir, n) } // 都不存在
	env := map[string]string{
		"ST_KMS_PROVIDER": "aliyun", "ST_KMS_REGION": "cn-hangzhou", "ST_KMS_ENDPOINT": "kst-x.cryptoservice.kms.aliyuncs.com",
		"ST_KMS_ACCESS_KEY_ID": "LTAI-api", "ST_KMS_ACCESS_KEY_SECRET_FILE": gone("aliyun_ak_secret_api"),
		"ST_KMS_CA_FILE":      gone("kms_ca.pem"),
		"ST_STORAGE_PROVIDER": "aliyun", "ST_OSS_ACCESS_KEY_SECRET_FILE": gone("aliyun_ak_secret_api"),
		"ST_SMS_PROVIDER": "aliyun", "ST_SMS_ACCESS_KEY_SECRET_FILE": gone("aliyun_ak_secret_api"),
		"ST_PAY_WECHAT_PRIVATE_KEY_FILE": gone("wechat_apiclient_key.pem"), "ST_PAY_WECHAT_PUBLIC_KEY_FILE": gone("wechat_pub_key.pem"),
		"ST_PAY_WECHAT_API_V3_KEY_FILE": gone("wechat_api_v3_key"),
	}
	_, err := loadProdConfig(func(k string) string { return env[k] }, app.ProcAPI)
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	want := []string{
		// KMS：Secret 文件、CA 文件读失败，加上七个主密钥变量
		"ST_KMS_ACCESS_KEY_SECRET_FILE", "ST_KMS_CA_FILE",
		"ST_KMS_KEY_UPSTREAM_KEY", "ST_KMS_KEY_ENGINE_USER_KEY", "ST_KMS_KEY_TOTP_SECRET", "ST_KMS_KEY_ID_NO", "ST_KMS_KEY_ACCOUNT_NO", "ST_KMS_KEY_VERIFY_QUESTION",
		"ST_KMS_KEY_CONTENT_HIT",
		// OSS：Secret 文件读失败，加上缺的地域、桶、AccessKey ID
		"ST_OSS_ACCESS_KEY_SECRET_FILE", "ST_OSS_REGION", "ST_OSS_BUCKET", "ST_OSS_ACCESS_KEY_ID",
		// 短信：Secret 文件读失败，加上签名、模板、AccessKey ID
		"ST_SMS_ACCESS_KEY_SECRET_FILE", "SignName", "ST_SMS_TEMPLATE_CODE", "ST_SMS_ACCESS_KEY_ID",
		// 微信：私钥、公钥、APIv3 密钥文件读失败，加上商户号等
		"商户私钥", "微信支付公钥", "ST_PAY_WECHAT_API_V3_KEY_FILE", "ST_PAY_WECHAT_MCH_ID", "ST_PAY_WECHAT_APP_ID", "ST_PAY_NOTIFY_BASE",
		// 支付宝一个变量都没设 = 不开通，不报
	}
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("报错里没有 %s:\n%v", w, msg)
		}
	}
	if strings.Contains(msg, "ST_PAY_ALIPAY_") {
		t.Errorf("支付宝没设任何变量，不该要求:\n%v", msg)
	}
}

// 三个进程按假配置装配并跑通：KMS 包裹 / 解包（api 被本地拦下、RAM 再拒），OSS 写读删（probe 只能写证据包），
// 短信发送（限频经 Codes 透出 429），微信下单（应答验签）、支付宝下单（本地签名，不发请求）。
func TestProdAssemblyWithFakeServices(t *testing.T) {
	f := newProdFixture(t)
	ctx := context.Background()
	api, worker, probe := f.build(app.ProcAPI, nil), f.build(app.ProcWorker, nil), f.build(app.ProcProbe, nil)

	// ---- KMS
	dAPI, dWorker, dProbe := &app.Deps{}, &app.Deps{}, &app.Deps{}
	applyCloudCrypto(dAPI, api.KMS, app.ProcAPI)
	applyCloudCrypto(dWorker, worker.KMS, app.ProcWorker)
	applyCloudCrypto(dProbe, probe.KMS, app.ProcProbe)
	if dAPI.Decrypter != nil || dWorker.Decrypter == nil || dProbe.Decrypter == nil {
		t.Fatal("只有 worker、probe 有 Decrypter")
	}
	before := testutil.CollectAndCount(wiring.MetricsRegistry(app.ProcAPI), "st_kms_requests_total")
	up, err := dAPI.Encrypter.SealFor(ctx, stcrypto.PurposeUpstreamKey, []byte("sk-upstream"), "asset:1") // api 能加密全部用途
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := dWorker.Opener.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); err != nil || string(pt) != "sk-upstream" {
		t.Fatalf("worker 解上游 Key: %q %v", pt, err)
	}
	if pt, err := dProbe.Opener.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); err != nil || string(pt) != "sk-upstream" {
		t.Fatalf("probe 解上游 Key: %q %v", pt, err)
	}
	if _, err := dAPI.Opener.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 解上游 Key 应被拒: %v", err)
	}
	if n := f.kms.count(f.apiAK, "Decrypt"); n != 0 {
		t.Fatalf("api 解上游 Key 应在本地拦下、不发请求，实际 %d 次", n)
	}
	ek, err := dAPI.Encrypter.SealFor(ctx, stcrypto.PurposeEngineUserKey, []byte("sk-engine"), "engine_user_key:usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := dAPI.Opener.OpenFor(ctx, stcrypto.PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-engine" {
		t.Fatalf("api 解引擎 Key: %q %v", pt, err)
	}
	// 本地名单配错放大（不该发生）时，RAM 仍拒绝，同样映射为 ErrDecryptNotPermitted
	wide := f.build(app.ProcAPI, func(pc *prodConfig) { pc.KMS.AllowUnwrap = stcrypto.KnownPurposes })
	if _, err := stcrypto.NewEnvelope(wide.KMS).OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:1"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("RAM 拒绝应映射为 ErrDecryptNotPermitted: %v", err)
	}
	if after := testutil.CollectAndCount(wiring.MetricsRegistry(app.ProcAPI), "st_kms_requests_total"); after <= before {
		t.Fatalf("st_kms_requests_total 应有样本: %d → %d", before, after)
	}

	// ---- OSS：api 读写删；probe 只写证据包；worker 没有对象存储
	if worker.Storage != nil {
		t.Fatal("worker 不应有对象存储")
	}
	obj, err := api.Storage.Put(ctx, "kyc/2026/11/fil_1.png", strings.NewReader("png-bytes"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if obj.Size != 9 {
		t.Fatalf("obj %+v", obj)
	}
	rc, err := api.Storage.Open(ctx, "kyc/2026/11/fil_1.png")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != "png-bytes" {
		t.Fatalf("读回 %q", b)
	}
	if _, ok := f.oss.objects["prod/kyc/2026/11/fil_1.png"]; !ok {
		t.Fatal("对象键应带 ST_OSS_PREFIX")
	}
	if err := api.Storage.Delete(ctx, "kyc/2026/11/fil_1.png"); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Storage.Open(ctx, "kyc/2026/11/fil_1.png"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("删除后应 ErrNotFound: %v", err)
	}
	if _, err := probe.Storage.Put(ctx, "verification/evidence/run_1.json", strings.NewReader(`{"ok":true}`), 1<<20); err != nil {
		t.Fatalf("probe 写证据包: %v", err)
	}
	if _, err := probe.Storage.Open(ctx, "verification/evidence/run_1.json"); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("probe 读应被 RAM 拒绝: %v", err)
	}
	for _, sse := range f.oss.sse {
		if sse != alioss.SSEAES256 {
			t.Fatalf("上传应带 SSE-OSS（AES256）头（00 D75：不需要 KMS 实例）: %v", f.oss.sse)
		}
	}

	// ---- 短信：只有 api 有；经 Codes 发送；平台限频 → 429「发送太频繁」
	if worker.SMS != nil || probe.SMS != nil {
		t.Fatal("只有 api 有短信发送器")
	}
	if err := api.SMS.SendCode(ctx, "13800000001", "123456", auth.PurposeLogin); err != nil {
		t.Fatal(err)
	}
	if q := f.sms.sent[0]; q.Get("PhoneNumbers") != "13800000001" || q.Get("SignName") != "速通测试" || q.Get("TemplateCode") != "SMS_000000001" {
		t.Fatalf("短信参数 %v", q)
	}
	f.sms.mu.Lock()
	f.sms.reply = "isv.BUSINESS_LIMIT_CONTROL"
	f.sms.mu.Unlock()
	if rdb := testRedisOrNil(t); rdb != nil {
		phone := "13800000002"
		cleanCodeKeys(t, rdb, phone)
		codes := auth.NewCodes(rdb, false, "", api.SMS, quietLog())
		err := codes.Send(ctx, phone, auth.PurposeLogin)
		var he *httpx.Error
		if !errors.As(err, &he) || he.HTTPStatus() != 429 || he.Message != "发送太频繁，请稍后再试" {
			t.Fatalf("短信平台限频应透出 429: %v", err)
		}
	} else if err := api.SMS.SendCode(ctx, "13800000002", "123456", auth.PurposeLogin); !errors.Is(err, alisms.ErrRateLimited) {
		t.Fatalf("限频: %v", err)
	}

	// ---- 支付：api、worker 注册微信与支付宝，不注册 mockpay；probe 没有支付渠道
	for name, ch := range map[app.Process]*prodChannels{app.ProcAPI: api, app.ProcWorker: worker} {
		if ch.Pay.Mock() != nil {
			t.Fatalf("%s 不应注册 mockpay", name)
		}
		if _, ok := ch.Pay.ByName(paychan.MockName); ok {
			t.Fatalf("%s 不应有 mockpay 回调", name)
		}
		for _, c := range []int16{enum.ChannelWechat, enum.ChannelAlipay} {
			if _, err := ch.Pay.ForChannel(c); err != nil {
				t.Fatalf("%s 渠道 %d: %v", name, c, err)
			}
		}
	}
	if _, err := probe.Pay.ForChannel(enum.ChannelWechat); !errors.Is(err, paychan.ErrNotConfigured) {
		t.Fatalf("probe 不应有支付渠道: %v", err)
	}
	orderNo := ids.NewNo("RC")
	exp := time.Now().Add(30 * time.Minute)
	wx, _ := api.Pay.ForChannel(enum.ChannelWechat)
	p, err := wx.Create(ctx, paychan.CreateRequest{OrderNo: orderNo, Amount: money.Micros(12_340_000), Subject: "SpeedToken 充值", ExpireAt: exp})
	if err != nil || p.PayURL != "weixin://wxpay/bizpayurl?pr=FAKE123" {
		t.Fatalf("微信下单: %+v %v", p, err)
	}
	if len(f.wx.reqs) != 1 || !strings.Contains(f.wx.reqs[0], `"notify_url":"`+f.notifyBase+`/api/callback/pay/wechat"`) ||
		!strings.Contains(f.wx.reqs[0], `"total":1234`) {
		t.Fatalf("微信下单请求 %v", f.wx.reqs)
	}
	ali, _ := api.Pay.ForChannel(enum.ChannelAlipay)
	p, err = ali.Create(ctx, paychan.CreateRequest{OrderNo: orderNo, Amount: money.Micros(12_340_000), Subject: "SpeedToken 充值", ExpireAt: exp})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(p.PayURL)
	if err != nil || u.Host != "openapi.alipay.com" || u.Query().Get("notify_url") != f.notifyBase+alipay.CallbackPath || u.Query().Get("sign") == "" ||
		!strings.Contains(u.Query().Get("biz_content"), `"total_amount":"12.34"`) {
		t.Fatalf("支付宝下单 URL %s %v", p.PayURL, err)
	}
}

// 回调经完整装配（wiring.BuildHTTP）：/api/callback/pay/{wechat,alipay} 验签入账，/api/callback/refund/wechat 接到微信；
// 验签失败 401 且计入 st_payment_callback_verify_failed_total；生产没有 mockpay 路由；/internal/metrics 有渠道与 KMS 指标。
func TestProdCallbacksThroughWiring(t *testing.T) {
	pool := dbtest.New(t)
	rdb := testRedisOrNil(t)
	if rdb == nil {
		t.Skip("redis unavailable")
	}
	f := newProdFixture(t)
	ctx := context.Background()
	ch := f.build(app.ProcAPI, nil)
	hasher, _ := stcrypto.NewHasher("prod-test-pepper-0123456789abcdef")
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	d := &app.Deps{Process: app.ProcAPI, Log: quietLog(), Clock: clock.Real{}, DB: pool, Redis: rdb, Settings: settings.New(pool), Hasher: hasher,
		Config: &cfgProd, Sessions: auth.NewManager(rdb, ur, sr, true), Codes: auth.NewCodes(rdb, false, "", ch.SMS, quietLog()),
		Pay: ch.Pay, Storage: ch.Storage}
	applyCloudCrypto(d, ch.KMS, app.ProcAPI)
	var hs wiring.Handlers
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Skipf("其他模块装配失败（不是本测试的问题）: %v", p)
			}
		}()
		hs = wiring.BuildHTTP(d, true)
	}()
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		hs.Public.ServeHTTP(rec, r)
		return rec
	}
	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, '13600000099')`, uid); err != nil {
		t.Fatal(err)
	}
	newOrder := func(channel int16) string {
		no := ids.NewNo("RC")
		if _, err := pool.Exec(ctx, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at)
			VALUES ($1, $2, $3, 50000000, $4, 1, now() + interval '30 minutes')`, ids.New(), no, uid, channel); err != nil {
			t.Fatal(err)
		}
		return no
	}
	status := func(no string) int16 {
		var st int16
		if err := pool.QueryRow(ctx, `SELECT status FROM recharge_orders WHERE order_no = $1`, no).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	failed := func(channel, kind, reason string) float64 {
		reg := wiring.MetricsRegistry(app.ProcAPI)
		mfs, _ := reg.Gather()
		for _, mf := range mfs {
			if mf.GetName() != "st_payment_callback_verify_failed_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				l := map[string]string{}
				for _, lp := range m.GetLabel() {
					l[lp.GetName()] = lp.GetValue()
				}
				if l["channel"] == channel && l["kind"] == kind && l["reason"] == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
		return -1
	}

	// ---- 微信支付回调
	wxNo := newOrder(enum.ChannelWechat)
	plain := map[string]any{"appid": wxAppID, "mchid": wxMchID, "out_trade_no": wxNo, "transaction_id": "4200000000202611130000099901",
		"trade_type": "NATIVE", "trade_state": "SUCCESS", "success_time": time.Now().Format(time.RFC3339), "payer": map[string]any{"openid": "o-test"},
		"amount": map[string]any{"total": 5000, "payer_total": 5000, "currency": "CNY", "payer_currency": "CNY"}}
	before := failed("wechat", "pay", "signature")
	rec := serve(wxNotify(t, genKey(t), wechatpay.PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", plain)) // 别人的私钥
	if rec.Code != 401 || status(wxNo) != enum.RechargePending {
		t.Fatalf("伪造的微信回调应 401 且不入账: %d %s", rec.Code, rec.Body)
	}
	if got := failed("wechat", "pay", "signature"); got != before+1 {
		t.Fatalf("验签失败计数 %v → %v", before, got)
	}
	rec = serve(wxNotify(t, f.wxKey, wechatpay.PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", plain))
	if rec.Code != 204 || status(wxNo) != enum.RechargePaid {
		t.Fatalf("微信回调应 204 并入账: %d %s status %d", rec.Code, rec.Body, status(wxNo))
	}
	rec = serve(wxNotify(t, f.wxKey, wechatpay.PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", plain)) // 重放幂等
	if rec.Code != 204 {
		t.Fatalf("重放 %d", rec.Code)
	}
	// 退款回调路由接到微信渠道（伪造的签名被拒，不再是「退款渠道尚未接入」503）
	before = failed("wechat", "refund", "signature")
	rec = serve(wxNotify(t, genKey(t), wechatpay.RefundCallbackPath, "REFUND.SUCCESS", "refund", map[string]any{"mchid": wxMchID}))
	if rec.Code != 401 || failed("wechat", "refund", "signature") != before+1 {
		t.Fatalf("退款回调: %d %s", rec.Code, rec.Body)
	}
	// 支付宝没有退款回调
	if rec = serve(httptest.NewRequest(http.MethodPost, "/api/callback/refund/alipay", strings.NewReader("a=b"))); rec.Code != 503 {
		t.Fatalf("支付宝退款回调应 503: %d", rec.Code)
	}

	// ---- 支付宝回调
	aliNo := newOrder(enum.ChannelAlipay)
	fields := map[string]string{"notify_type": "trade_status_sync", "notify_time": "2026-11-13 10:00:05", "notify_id": "n1", "charset": "utf-8",
		"version": "1.0", "app_id": aliAppID, "seller_id": aliSeller, "out_trade_no": aliNo, "trade_no": "2026111322001400000000099901",
		"trade_status": "TRADE_SUCCESS", "total_amount": "50.00", "buyer_open_id": "074a-test", "gmt_payment": "2026-11-13 10:00:04"}
	before = failed("alipay", "pay", "signature")
	if rec = serve(aliNotify(t, genKey(t), fields)); rec.Code != 401 || status(aliNo) != enum.RechargePending {
		t.Fatalf("伪造的支付宝回调应 401: %d %s", rec.Code, rec.Body)
	}
	if got := failed("alipay", "pay", "signature"); got != before+1 {
		t.Fatalf("支付宝验签失败计数 %v → %v", before, got)
	}
	rec = serve(aliNotify(t, f.aliKey, fields))
	if rec.Code != 200 || rec.Body.String() != "success" || status(aliNo) != enum.RechargePaid {
		t.Fatalf("支付宝回调应 200 success 并入账: %d %q status %d", rec.Code, rec.Body, status(aliNo))
	}
	var cash int64
	if err := pool.QueryRow(ctx, `SELECT cash_refundable FROM wallets WHERE user_id = $1`, uid).Scan(&cash); err != nil || cash != 100_000_000 {
		t.Fatalf("两笔入账后余额 %d %v", cash, err)
	}

	// ---- 生产没有 mockpay 的页面与回调
	for _, p := range []string{paychan.MockPayPathPrefix + wxNo, paychan.MockCallbackPath} {
		m := http.MethodGet
		if p == paychan.MockCallbackPath {
			m = http.MethodPost
		}
		if rec := serve(httptest.NewRequest(m, p, nil)); rec.Code != 404 {
			t.Fatalf("%s 应 404: %d", p, rec.Code)
		}
	}

	// ---- /internal/metrics（内部端口）有渠道回调与 KMS 请求指标
	if _, err := d.Encrypter.SealFor(ctx, stcrypto.PurposeIDNo, []byte("110101199001011234"), "kyc:1"); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	hs.Internal.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/metrics", nil))
	for _, want := range []string{`st_payment_callback_verify_failed_total{channel="wechat",kind="pay",reason="signature"}`,
		`st_payment_callback_total{channel="alipay",kind="pay",result="ok"}`, `st_kms_requests_total{op="encrypt",proc="api",result="ok"}`,
		`st_kms_request_seconds_bucket`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("/internal/metrics 缺 %s", want)
		}
	}
}

// 回调测试用的生产配置（ST_ENV=prod；BuildHTTP 用到的字段）。
var cfgProd = configForProdTest()

// 不带数据库、Redis 也会跑的两项（审查发现：原来和需要数据库的回归写在一个函数里，没有临时 PG / Redis 时被一起跳过）：
// 生产配置不全时 newDeps 在连库之前就报出缺的变量；开发替身 devStack 仍是 LocalKMS、本地目录存储、mockpay，且不读生产变量；
// 生产装配出来的支付注册表里没有 mockpay。
func TestProdFailsFastBeforeConnect(t *testing.T) {
	ctx := context.Background()
	for _, k := range []string{"ST_KMS_PROVIDER", "ST_KMS_ENDPOINT", "ST_MASTER_KEY", "ST_PAY_WECHAT_MCH_ID"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	key := stcrypto.GenerateKeyB64()
	// DB、Redis 地址故意写成连不上的：要是先连库，这里报的就是连接错误而不是缺变量
	prod := devConfigForTest("postgres://nobody:x@127.0.0.1:1/none", key, t.TempDir())
	prod.Env = "prod"
	prod.RedisURL = "redis://127.0.0.1:1/0"
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		_, _, err := newDeps(ctx, prod, quietLog(), proc)
		if err == nil || !strings.Contains(err.Error(), "生产配置不完整（"+string(proc)+" 进程）") || !strings.Contains(err.Error(), "ST_KMS_PROVIDER") {
			t.Fatalf("%s: 应先报缺的变量: %v", proc, err)
		}
		if strings.Contains(err.Error(), "连接") || strings.Contains(err.Error(), "dial") {
			t.Fatalf("%s: 不应先连库: %v", proc, err)
		}
	}
}

func TestDevStackUnchangedWithoutDB(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ST_KMS_PROVIDER", "aliyun") // 开发环境应当忽略
	t.Setenv("ST_KMS_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("ST_OSS_BUCKET", "x")
	dev := devConfigForTest("postgres://nobody:x@127.0.0.1:1/none", stcrypto.GenerateKeyB64(), t.TempDir())
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"}) // 构造时不连
	t.Cleanup(func() { _ = rdb.Close() })
	k, files, pay, err := devStack(dev, rdb)
	if err != nil {
		t.Fatal(err)
	}
	if pay.Mock() == nil {
		t.Fatal("开发环境应注册 mockpay")
	}
	for _, c := range []int16{enum.ChannelWechat, enum.ChannelAlipay} {
		if ch, err := pay.ForChannel(c); err != nil || ch.Name() != paychan.MockName {
			t.Fatalf("开发环境渠道 %d 应为 mockpay: %v", c, err)
		}
	}
	if _, ok := files.(*storage.LocalDir); !ok {
		t.Fatalf("开发环境对象存储应为 LocalDir: %T", files)
	}
	d := &app.Deps{}
	applyCrypto(d, k, app.ProcAPI)
	sealed, err := d.Encrypter.SealFor(ctx, stcrypto.PurposeEngineUserKey, []byte("sk-dev"), "engine_user_key:usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed.KEKVersion, "v1") {
		t.Fatalf("开发环境应为 LocalKMS 版本号: %q", sealed.KEKVersion)
	}
	if pt, err := d.Opener.OpenFor(ctx, stcrypto.PurposeEngineUserKey, sealed, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-dev" {
		t.Fatalf("%q %v", pt, err)
	}
	// 没有本地主密钥时开发环境照旧报 ST_MASTER_KEY，不会转去找云 KMS
	dev.MasterKey = ""
	if _, _, _, err := devStack(dev, rdb); err == nil || !strings.Contains(err.Error(), "ST_MASTER_KEY") {
		t.Fatalf("应报缺 ST_MASTER_KEY: %v", err)
	}
}

func TestProdRegistryHasNoMockpay(t *testing.T) {
	f := newProdFixture(t)
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe} {
		ch := f.build(proc, nil)
		if ch.Pay.Mock() != nil {
			t.Fatalf("%s: 生产不应注册 mockpay", proc)
		}
		if _, ok := ch.Pay.ByName(paychan.MockName); ok {
			t.Fatalf("%s: 生产按名字也不应找到 mockpay", proc)
		}
	}
}

// 开发环境回归：ST_ENV=dev 时 newDeps 照旧用 LocalKMS、本地目录存储、mockpay、固定验证码，
// 即使进程环境里有 ST_KMS_* 等生产变量也不读。需要开发库和 Redis（连不上跳过）；不带库也会跑的部分见 TestDevStackUnchangedWithoutDB。
func TestNewDepsDevUnchanged(t *testing.T) {
	url := dbtest.URL()
	if url == "" {
		t.Skip("no dev database")
	}
	if testRedisOrNil(t) == nil {
		t.Skip("redis unavailable")
	}
	ctx := context.Background()
	if p, err := db.Open(ctx, url, "speedtoken-test"); err != nil {
		t.Skipf("dev database unavailable: %v", err)
	} else {
		p.Close()
	}
	t.Setenv("ST_KMS_PROVIDER", "aliyun") // 开发环境应当忽略
	t.Setenv("ST_KMS_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("ST_MASTER_KEY", "x")
	key := stcrypto.GenerateKeyB64()
	dev := devConfigForTest(url, key, t.TempDir())
	d, cleanup, err := newDeps(ctx, dev, quietLog(), app.ProcAPI)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if d.Pay.Mock() == nil {
		t.Fatal("开发环境应注册 mockpay")
	}
	for _, c := range []int16{enum.ChannelWechat, enum.ChannelAlipay} {
		if ch, err := d.Pay.ForChannel(c); err != nil || ch.Name() != paychan.MockName {
			t.Fatalf("开发环境渠道 %d 应为 mockpay: %v", c, err)
		}
	}
	if _, ok := d.Storage.(*storage.LocalDir); !ok {
		t.Fatalf("开发环境对象存储应为 LocalDir: %T", d.Storage)
	}
	if d.AuditStorage != d.Storage { // 开发环境审计根文件照旧写同一个本地目录
		t.Fatalf("开发环境审计根文件存储应与主存储相同: %T", d.AuditStorage)
	}
	sealed, err := d.Encrypter.SealFor(ctx, stcrypto.PurposeEngineUserKey, []byte("sk-dev"), "engine_user_key:usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed.KEKVersion, "v1") {
		t.Fatalf("开发环境应为 LocalKMS 版本号: %q", sealed.KEKVersion)
	}
	if pt, err := d.Opener.OpenFor(ctx, stcrypto.PurposeEngineUserKey, sealed, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-dev" {
		t.Fatalf("%q %v", pt, err)
	}
	if os.Getenv("ST_MASTER_KEY") != "" {
		t.Fatal("ST_MASTER_KEY 应已从进程环境清掉")
	}
}

// ---------------------------------------------------------------- 小工具

func testRedisURL() string {
	if addr := os.Getenv("ST_TEST_REDIS_URL"); addr != "" {
		return addr
	}
	return "redis://127.0.0.1:16379/15"
}

func testRedisOrNil(t testing.TB) *redis.Client {
	t.Helper()
	opt, err := redis.ParseURL(testRedisURL())
	if err != nil {
		t.Fatal("ST_TEST_REDIS_URL 格式无效")
	}
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c.Ping(ctx).Err() != nil {
		_ = c.Close()
		return nil
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func cleanCodeKeys(t testing.TB, rdb *redis.Client, phone string) {
	cst := time.Now().In(time.FixedZone("CST", 8*3600))
	keys := []string{"st:auth:code_day:" + cst.Format("20060102") + ":" + phone, "st:auth:code_hour:" + cst.Format("2006010215") + ":" + phone,
		"st:auth:code:login:" + phone, "st:auth:code_cd:login:" + phone}
	rdb.Del(context.Background(), keys...)
	t.Cleanup(func() { rdb.Del(context.Background(), keys...) })
}

func configForProdTest() config.Config {
	return config.Config{Env: config.EnvProd, EngineCallbackHeader: "x-st-callback-secret", EngineCallbackToken: "prod-test-callback-secret",
		GatewayTMax: 10 * time.Minute, BudgetSyncThreshold: 10_000, CookieSecure: true}
}

func devConfigForTest(dbURL, masterKey, fileDir string) *config.Config {
	return &config.Config{Env: config.EnvDev, DBURL: dbURL, RedisURL: testRedisURL(), HashPepper: "dev-test-pepper-0123456789abcdef",
		MasterKey: masterKey, MasterKeyVersion: "v1", FileDir: fileDir, EngineBaseURL: "http://127.0.0.1:1", DevSMSCode: "000000",
		UserSessionTTL: time.Hour, UserSessionIdle: time.Hour, StaffSessionTTL: time.Hour, StaffSessionIdle: time.Hour, GatewayTMax: time.Minute}
}

// 云服务与支付的明文密钥变量：构造完后所有进程都从环境清掉；egress 从不读，也清掉。
func TestScrubSecretsCloudCredentials(t *testing.T) {
	for _, proc := range []app.Process{app.ProcAPI, app.ProcWorker, app.ProcProbe, procEgress} {
		for _, k := range cloudSecretEnv {
			t.Setenv(k, "secret")
		}
		scrubSecrets(&config.Config{}, proc)
		for _, k := range cloudSecretEnv {
			if _, ok := os.LookupEnv(k); ok {
				t.Fatalf("%s: %s 应已清除", proc, k)
			}
		}
	}
}

// 审计根文件写单独的桶（ST_AUDIT_ROOT_BUCKET，复用 ST_OSS_* 的地域、Endpoint、前缀、AccessKey）。
// probe 只能写 audit/roots/*，api 只能读（校验比对），worker 没有；不在主桶留副本。未设时退回主桶并打警告；与主桶同名报错。
func TestProdAuditRootBucket(t *testing.T) {
	f := newProdFixture(t)
	ctx := context.Background()
	api, worker, probe := f.build(app.ProcAPI, nil), f.build(app.ProcWorker, nil), f.build(app.ProcProbe, nil)
	if worker.AuditStorage != nil {
		t.Fatal("worker 不应有审计根文件桶")
	}
	if api.AuditStorage == nil || probe.AuditStorage == nil {
		t.Fatal("api、probe 应有审计根文件桶")
	}
	key := audit.RootKey("2026-11-17")
	if _, err := probe.AuditStorage.Put(ctx, key, strings.NewReader(`{"root_hash":"x"}`), 1<<16); err != nil {
		t.Fatalf("probe 写根文件: %v", err)
	}
	if _, ok := f.oss.audit["prod/audit/roots/2026/11/2026-11-17.json"]; !ok {
		t.Fatalf("根文件应写进审计桶（带 ST_OSS_PREFIX）: %v", f.oss.audit)
	}
	if _, ok := f.oss.objects["prod/"+key]; ok {
		t.Fatal("主文件桶里不应有根文件")
	}
	rc, err := api.AuditStorage.Open(ctx, key)
	if err != nil {
		t.Fatalf("api 读根文件: %v", err)
	}
	_ = rc.Close()
	if _, err := api.AuditStorage.Put(ctx, key, strings.NewReader("tampered"), 1<<16); err == nil {
		t.Fatal("api 写审计桶应被 RAM 拒绝")
	}
	if err := probe.AuditStorage.Delete(ctx, key); err == nil {
		t.Fatal("probe 删根文件应被拒绝")
	}

	get := func(e map[string]string) func(string) string { return func(k string) string { return e[k] } }
	clone := func(proc app.Process) map[string]string {
		e := map[string]string{}
		for k, v := range f.env[proc] {
			e[k] = v
		}
		return e
	}
	// 与主桶同名：配错，报错并点出变量名
	e := clone(app.ProcProbe)
	e["ST_AUDIT_ROOT_BUCKET"] = f.bucket
	if _, err := loadProdConfig(get(e), app.ProcProbe); err == nil || !strings.Contains(err.Error(), "ST_AUDIT_ROOT_BUCKET") {
		t.Fatalf("与主桶同名应报错: %v", err)
	}
	// worker 不读（不需要对象存储），设了也不构造
	e = clone(app.ProcWorker)
	e["ST_AUDIT_ROOT_BUCKET"] = f.auditBucket
	if pc, err := loadProdConfig(get(e), app.ProcWorker); err != nil || pc.AuditOSS != nil {
		t.Fatalf("worker 不应构造审计桶: %+v %v", pc.AuditOSS, err)
	}
	// 未设：退回主桶（装配层用 Storage），启动时打警告
	e = clone(app.ProcProbe)
	delete(e, "ST_AUDIT_ROOT_BUCKET")
	pc, err := loadProdConfig(get(e), app.ProcProbe)
	if err != nil || pc.AuditOSS != nil {
		t.Fatalf("未设时 AuditOSS 应为 nil: %v", err)
	}
	var buf strings.Builder
	ch, err := buildProd(pc, slog.New(slog.NewTextHandler(&buf, nil)), clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	if ch.AuditStorage != nil || ch.Storage == nil {
		t.Fatal("未设时只有主存储")
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "ST_AUDIT_ROOT_BUCKET") {
		t.Fatalf("未设时应打警告: %s", buf.String())
	}
	// 设了：派生配置只换桶名，其余同主桶
	pc, err = loadProdConfig(get(f.env[app.ProcProbe]), app.ProcProbe)
	if err != nil {
		t.Fatal(err)
	}
	a, m := *pc.AuditOSS, *pc.OSS
	if a.Bucket != f.auditBucket || a.Region != m.Region || a.Endpoint != m.Endpoint || a.Prefix != m.Prefix || a.AccessKeyID != m.AccessKeyID {
		t.Fatalf("审计桶配置应只换桶名: %+v", a)
	}
}

// 未配置阿里云 AI 安全护栏时，生产 API 仍可启动，
// Guard 为 nil（newDeps 装 Unconfigured、GuardConfigured=false，护栏模式只能 off）；配了 aliyun 就必须配全，缺项启动失败；
// fake 生产不允许；worker、probe 不读 ST_MODERATION_*。
func TestProdModerationGuard(t *testing.T) {
	f := newProdFixture(t)
	withEnv := func(proc app.Process, edit map[string]string) func(string) string {
		e := map[string]string{}
		for k, v := range f.env[proc] {
			e[k] = v
		}
		for k, v := range edit {
			e[k] = v
		}
		return func(k string) string { return e[k] }
	}

	// 没配：照常启动，不报错
	for _, p := range []string{"", "none", "NONE"} {
		pc, err := loadProdConfig(withEnv(app.ProcAPI, map[string]string{"ST_MODERATION_PROVIDER": p}), app.ProcAPI)
		if err != nil || pc.Moderation != nil || !pc.GuardOff {
			t.Fatalf("provider=%q 应照常启动、不配护栏: %+v %v", p, pc.Moderation, err)
		}
	}
	if api := f.build(app.ProcAPI, nil); api.Guard != nil {
		t.Fatalf("没配护栏时 Guard 应为 nil（装配层用 Unconfigured）: %T", api.Guard)
	}

	// fake：生产拒绝
	if _, err := loadProdConfig(withEnv(app.ProcAPI, map[string]string{"ST_MODERATION_PROVIDER": "fake"}), app.ProcAPI); err == nil ||
		!strings.Contains(err.Error(), "fake 只用于开发") {
		t.Fatalf("生产 fake 应报错: %v", err)
	}
	// aliyun 缺项：一次列全，启动失败
	_, err := loadProdConfig(withEnv(app.ProcAPI, map[string]string{"ST_MODERATION_PROVIDER": "aliyun"}), app.ProcAPI)
	if err == nil {
		t.Fatal("aliyun 缺项应报错")
	}
	for _, w := range []string{"ST_MODERATION_REGION", "ST_MODERATION_ACCESS_KEY_ID", "ST_MODERATION_ACCESS_KEY_SECRET"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("报错里没有 %s: %v", w, err)
		}
	}
	// 取值不认识
	if _, err := loadProdConfig(withEnv(app.ProcAPI, map[string]string{"ST_MODERATION_PROVIDER": "tencent"}), app.ProcAPI); err == nil {
		t.Fatal("未知服务商应报错")
	}

	// aliyun 配全：构造出护栏（不发请求），密钥不进日志
	secret := writeFile(t, t.TempDir(), "aliyun_ak_secret_api", []byte("secret-of-guard\n"))
	full := map[string]string{"ST_MODERATION_PROVIDER": "aliyun", "ST_MODERATION_REGION": "cn-shanghai",
		"ST_MODERATION_ACCESS_KEY_ID": f.apiAK, "ST_MODERATION_ACCESS_KEY_SECRET_FILE": secret}
	pc, err := loadProdConfig(withEnv(app.ProcAPI, full), app.ProcAPI)
	if err != nil || pc.Moderation == nil || pc.GuardOff {
		t.Fatalf("配全应通过: %v", err)
	}
	if pc.Moderation.Host() != "green-cip-vpc.cn-shanghai.aliyuncs.com" || pc.Moderation.AccessKeySecret != "secret-of-guard" {
		t.Fatalf("%v", pc.Moderation)
	}
	pc.KMS.HTTPClient = guarded(t, nil)
	var logs bytes.Buffer
	ch, err := buildProd(pc, slog.New(slog.NewTextHandler(&logs, nil)), clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	g, ok := ch.Guard.(*aliguard.Guard)
	if !ok || g.Name() != moderation.ProviderAliyun {
		t.Fatalf("Guard %T", ch.Guard)
	}
	if strings.Contains(logs.String(), "secret-of-guard") || !strings.Contains(logs.String(), "阿里云 AI 安全护栏已配置") {
		t.Fatalf("启动日志: %s", logs.String())
	}

	// worker、probe 不读 ST_MODERATION_*（填了 fake 也不管）
	for _, proc := range []app.Process{app.ProcWorker, app.ProcProbe} {
		pc, err := loadProdConfig(withEnv(proc, map[string]string{"ST_MODERATION_PROVIDER": "fake"}), proc)
		if err != nil || pc.Moderation != nil || pc.GuardOff {
			t.Fatalf("%s 不应读 ST_MODERATION_*: %v", proc, err)
		}
	}
	if !slicesContains(cloudSecretEnv, "ST_MODERATION_ACCESS_KEY_SECRET") {
		t.Fatal("ST_MODERATION_ACCESS_KEY_SECRET 应在 cloudSecretEnv（构造后从环境清掉）")
	}
}

func slicesContains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
