package alisms

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// acs3Sign 是独立实现的 ACS3-HMAC-SHA256 签名（阿里云 OpenAPI V3 签名），用来在假服务端校验 SDK 发出的请求。
// headers 的键必须是小写；只参与 x-acs-*、host、content-type。
func acs3Sign(method, path string, query url.Values, headers map[string][]string, payloadHash, secret string) (signedHeaders, signature string) {
	if path == "" {
		path = "/"
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qs []string
	for _, k := range keys {
		v := query.Get(k)
		qs = append(qs, k+"="+url.QueryEscape(v))
	}
	cq := strings.Join(qs, "&")
	cq = strings.ReplaceAll(cq, "+", "%20")
	cq = strings.ReplaceAll(cq, "*", "%2A")
	cq = strings.ReplaceAll(cq, "%7E", "~")

	var names []string
	for k := range headers {
		if strings.HasPrefix(k, "x-acs-") || k == "host" || k == "content-type" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		vals := make([]string, 0, len(headers[n]))
		for _, v := range headers[n] {
			vals = append(vals, strings.TrimSpace(v))
		}
		sort.Strings(vals)
		ch.WriteString(n + ":" + strings.Join(vals, ",") + "\n")
	}
	signedHeaders = strings.Join(names, ";")
	canonical := method + "\n" + path + "\n" + cq + "\n" + ch.String() + "\n" + signedHeaders + "\n" + payloadHash
	h := sha256.Sum256([]byte(canonical))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("ACS3-HMAC-SHA256\n" + hex.EncodeToString(h[:])))
	return signedHeaders, hex.EncodeToString(mac.Sum(nil))
}

// 用阿里云官方 SDK（darabonba-openapi v2.2.2 utils/client_test.go 的 Test_GetAuthorization）自带的签名向量
// 校验上面的独立实现，确保假服务端的验签本身是对的。
func TestACS3SignVendorVector(t *testing.T) {
	signed, sig := acs3Sign("", "", url.Values{"test": {"ok"}, "empty": {""}},
		map[string][]string{"x-acs-test": {"http", "https"}},
		"55e12e91650d2fec56ec74e1d3e4ddbfce2ef3a65890c2a19ecf88a307e76a23", "secret")
	got := "ACS3-HMAC-SHA256 Credential=acesskey,SignedHeaders=" + signed + ",Signature=" + sig
	want := "ACS3-HMAC-SHA256 Credential=acesskey,SignedHeaders=x-acs-test,Signature=4ab59fffe3c5738ff8a2729f90cc04fe18b02a4b15b2102cbaf92f9ff3df2ea3"
	if got != want {
		t.Fatalf("签名向量不符\n got %s\nwant %s", got, want)
	}
}

// fakeSMS 是假的 dysmsapi 服务端：校验 SDK 签名，记录请求，按 respond 返回。
type fakeSMS struct {
	t       *testing.T
	srv     *httptest.Server
	secrets map[string]string // AccessKeyId → Secret

	mu      sync.Mutex
	reqs    []recorded
	respond func(r recorded) (status int, body any)
	delay   time.Duration
}

type recorded struct {
	Query  url.Values
	Header http.Header
	SigOK  bool
}

func newFakeSMS(t *testing.T) *fakeSMS {
	f := &fakeSMS{t: t, secrets: map[string]string{"test-ak": "test-secret"}}
	f.respond = func(recorded) (int, any) {
		return 200, map[string]string{"Code": "OK", "Message": "OK", "BizId": "900619746936498440^0", "RequestId": "F655A8D5-B967-440B-8683-DAD6FF8DE990"}
	}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // 超时用例会让服务端打 TLS 握手噪音
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSMS) endpoint() string { return strings.TrimPrefix(f.srv.URL, "https://") }

func (f *fakeSMS) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

func (f *fakeSMS) verify(r *http.Request, body []byte) (code string) {
	auth := r.Header.Get("Authorization")
	const pfx = "ACS3-HMAC-SHA256 "
	if !strings.HasPrefix(auth, pfx) {
		return "IncompleteSignature"
	}
	parts := map[string]string{}
	for _, kv := range strings.Split(strings.TrimPrefix(auth, pfx), ",") {
		k, v, _ := strings.Cut(kv, "=")
		parts[k] = v
	}
	secret, ok := f.secrets[parts["Credential"]]
	if !ok {
		return "InvalidAccessKeyId.NotFound"
	}
	ph := sha256.Sum256(body)
	if r.Header.Get("x-acs-content-sha256") != hex.EncodeToString(ph[:]) {
		return "SignatureDoesNotMatch"
	}
	d, err := time.Parse("2006-01-02T15:04:05Z", r.Header.Get("x-acs-date"))
	if err != nil || time.Since(d).Abs() > 15*time.Minute {
		return "InvalidTimeStamp.Expired"
	}
	if r.Header.Get("x-acs-signature-nonce") == "" {
		return "IncompleteSignature"
	}
	hs := map[string][]string{"host": {r.Host}}
	for k, v := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-acs-") || lk == "content-type" {
			hs[lk] = v
		}
	}
	signed, sig := acs3Sign(r.Method, r.URL.Path, r.URL.Query(), hs, hex.EncodeToString(ph[:]), secret)
	if signed != parts["SignedHeaders"] || !hmac.Equal([]byte(sig), []byte(parts["Signature"])) {
		return "SignatureDoesNotMatch"
	}
	return ""
}

func (f *fakeSMS) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recorded{Query: r.URL.Query(), Header: r.Header.Clone()}
	sigCode := f.verify(r, body)
	rec.SigOK = sigCode == ""
	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	respond, delay := f.respond, f.delay
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	if r.Method != http.MethodPost || r.URL.Path != "/" ||
		r.Header.Get("x-acs-action") != "SendSms" || r.Header.Get("x-acs-version") != "2017-05-25" {
		w.WriteHeader(404)
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": "InvalidAction.NotFound", "RequestId": "R-404"})
		return
	}
	if sigCode != "" {
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": sigCode, "Message": "Specified signature does not match our calculation.", "RequestId": "R-SIG"})
		return
	}
	status, out := respond(rec)
	w.WriteHeader(status)
	if s, ok := out.(string); ok {
		_, _ = w.Write([]byte(s))
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}
