package aliguard

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/moderation"
)

// 不连真实阿里云：假服务端校验 V3 签名（ACS3-HMAC-SHA256，与 alisms/fake_test.go 同一独立实现），记录请求，按 respond 返回。

const (
	testAK     = "test-ak"
	testSecret = "test-secret-guard"
	testText   = "这是一段待审正文 ST-SECRET-BODY-7f3a"
)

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
		qs = append(qs, k+"="+url.QueryEscape(query.Get(k)))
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

// 用官方 SDK 自带的签名向量校验上面的独立实现。
func TestACS3SignVendorVector(t *testing.T) {
	signed, sig := acs3Sign("", "", url.Values{"test": {"ok"}, "empty": {""}},
		map[string][]string{"x-acs-test": {"http", "https"}},
		"55e12e91650d2fec56ec74e1d3e4ddbfce2ef3a65890c2a19ecf88a307e76a23", "secret")
	if signed != "x-acs-test" || sig != "4ab59fffe3c5738ff8a2729f90cc04fe18b02a4b15b2102cbaf92f9ff3df2ea3" {
		t.Fatalf("签名向量不符: %s %s", signed, sig)
	}
}

type recorded struct {
	Service string
	Params  map[string]any
	SigOK   bool
	Header  http.Header
}

type fakeGuard struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []recorded
	respond func(r recorded) (status int, body any)
	delay   time.Duration
}

func newFakeGuard(t *testing.T) *fakeGuard {
	f := &fakeGuard{t: t}
	f.respond = func(recorded) (int, any) { return 200, okBody("pass", nil) }
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func okBody(sug string, detail []map[string]any) map[string]any {
	return map[string]any{"Code": 200, "Message": "OK", "RequestId": "AAAA-1111-REQ",
		"Data": map[string]any{"Suggestion": sug, "Detail": detail, "DataId": ""}}
}

func (f *fakeGuard) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

func (f *fakeGuard) verify(r *http.Request, body []byte) bool {
	auth := r.Header.Get("Authorization")
	const pfx = "ACS3-HMAC-SHA256 "
	if !strings.HasPrefix(auth, pfx) {
		return false
	}
	parts := map[string]string{}
	for _, kv := range strings.Split(strings.TrimPrefix(auth, pfx), ",") {
		k, v, _ := strings.Cut(kv, "=")
		parts[k] = v
	}
	if parts["Credential"] != testAK {
		return false
	}
	ph := sha256.Sum256(body)
	if r.Header.Get("x-acs-content-sha256") != hex.EncodeToString(ph[:]) {
		return false
	}
	hs := map[string][]string{"host": {r.Host}}
	for k, v := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-acs-") || lk == "content-type" {
			hs[lk] = v
		}
	}
	signed, sig := acs3Sign(r.Method, r.URL.Path, r.URL.Query(), hs, hex.EncodeToString(ph[:]), testSecret)
	return signed == parts["SignedHeaders"] && hmac.Equal([]byte(sig), []byte(parts["Signature"]))
}

func (f *fakeGuard) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	rec := recorded{Service: form.Get("Service"), SigOK: f.verify(r, body), Header: r.Header.Clone()}
	_ = json.Unmarshal([]byte(form.Get("ServiceParameters")), &rec.Params)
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
	if r.Method != http.MethodPost || r.Header.Get("x-acs-action") != "MultiModalGuard" || r.Header.Get("x-acs-version") != "2022-03-02" {
		w.WriteHeader(404)
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": "InvalidAction.NotFound", "RequestId": "R-404"})
		return
	}
	if !rec.SigOK {
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": "SignatureDoesNotMatch", "Message": "bad sig " + testText, "RequestId": "R-SIG"})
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

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newGuard(t *testing.T, f *fakeGuard, logs *syncBuf, mutate func(*moderation.Config)) *Guard {
	t.Helper()
	cfg := moderation.Config{Provider: moderation.ProviderAliyun, Region: "cn-shanghai", Endpoint: strings.TrimPrefix(f.srv.URL, "https://"),
		ServiceInput: moderation.DefaultServiceInput, ServiceOutput: moderation.DefaultServiceOutput,
		AccessKeyID: testAK, AccessKeySecret: testSecret, Timeout: 2 * time.Second}
	if mutate != nil {
		mutate(&cfg)
	}
	g, err := NewWith(cfg, Options{HTTPClient: f.srv.Client(),
		Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatalf("NewWith: %v", err)
	}
	return g
}

func assertNoLeak(t *testing.T, where, s string) {
	t.Helper()
	for _, x := range []string{"ST-SECRET-BODY-7f3a", testSecret, "待审正文", "敏感词甲"} {
		if strings.Contains(s, x) {
			t.Fatalf("%s 泄露了 %q：%s", where, x, s)
		}
	}
}

func TestCheckPassAndRequestShape(t *testing.T) {
	f := newFakeGuard(t)
	logs := &syncBuf{}
	g := newGuard(t, f, logs, nil)
	before := testutil.ToFloat64(requestsTotal.WithLabelValues("input", "pass"))
	v, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: testText, ChatID: "req_1", AccountHash: "abcd"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Hit || v.Suggestion != "pass" || v.ProviderReqID != "AAAA-1111-REQ" || v.Labels == nil {
		t.Fatalf("%+v", v)
	}
	rs := f.requests()
	if len(rs) != 1 || !rs[0].SigOK {
		t.Fatalf("应发 1 次且签名正确: %+v", rs)
	}
	r := rs[0]
	if r.Service != "query_security_check" || r.Params["content"] != testText || r.Params["chatId"] != "req_1" || r.Params["accountId"] != "abcd" {
		t.Fatalf("请求参数不对: %+v", r)
	}
	if _, ok := r.Params["done"]; ok {
		t.Fatal("非流式输入不应带 done")
	}
	if _, ok := r.Params["sessionId"]; ok {
		t.Fatal("没给 SessionID 不应带 sessionId")
	}
	if got := testutil.ToFloat64(requestsTotal.WithLabelValues("input", "pass")); got != before+1 {
		t.Fatalf("指标 %v → %v", before, got)
	}
	assertNoLeak(t, "日志", logs.String())
}

func TestCheckStreamSegmentParams(t *testing.T) {
	f := newFakeGuard(t)
	g := newGuard(t, f, &syncBuf{}, nil)
	ctx := context.Background()
	if _, err := g.Check(ctx, moderation.Req{Direction: moderation.DirOutput, Text: "段一", ChatID: "req_2", SessionID: "req_2.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Check(ctx, moderation.Req{Direction: moderation.DirOutput, Text: "段二", ChatID: "req_2", SessionID: "req_2.0", Done: true}); err != nil {
		t.Fatal(err)
	}
	rs := f.requests()
	if len(rs) != 2 || rs[0].Service != "response_security_check" || rs[0].Params["sessionId"] != "req_2.0" ||
		rs[0].Params["done"] != false || rs[1].Params["done"] != true {
		t.Fatalf("%+v", rs)
	}
}

func TestCheckVerdictMapping(t *testing.T) {
	f := newFakeGuard(t)
	g := newGuard(t, f, &syncBuf{}, nil)
	detail := func(sug, level string, labels ...string) map[string]any {
		var rs []map[string]any
		for _, l := range labels {
			rs = append(rs, map[string]any{"Label": l, "Level": level, "Confidence": 99.1, "Description": "描述 " + testText,
				"Ext": map[string]any{"RiskWords": "敏感词甲"}})
		}
		return map[string]any{"Suggestion": sug, "Type": "contentModeration", "Level": level, "Result": rs}
	}
	for _, tc := range []struct {
		name   string
		body   map[string]any
		hit    bool
		sug    string
		level  string
		labels []string
	}{
		{"block", okBody("block", []map[string]any{detail("block", "high", "political_entity", "contraband_drug"), detail("pass", "none", "ignored_label")}),
			true, "block", "high", []string{"contraband_drug", "political_entity"}},
		{"mask 不算命中", okBody("mask", []map[string]any{detail("mask", "medium", "sensitive_data")}), false, "mask", "medium", []string{"sensitive_data"}},
		{"watch 不算命中", okBody("watch", []map[string]any{detail("watch", "low", "sexual_suggestive")}), false, "watch", "low", []string{"sexual_suggestive"}},
		{"pass 无标签", okBody("pass", []map[string]any{detail("pass", "none", "x")}), false, "pass", "none", []string{}},
		{"建议缺失取维度最严重", okBody("", []map[string]any{detail("watch", "low", "a"), detail("block", "high", "b")}), true, "block", "high", []string{"a", "b"}},
		{"不像代码的标签丢掉", okBody("block", []map[string]any{detail("block", "high", "自定义词库 甲", "ok_label")}), true, "block", "high", []string{"ok_label"}},
	} {
		f.mu.Lock()
		body := tc.body
		f.respond = func(recorded) (int, any) { return 200, body }
		f.mu.Unlock()
		v, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirOutput, Text: testText})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if v.Hit != tc.hit || v.Suggestion != tc.sug || v.Level != tc.level || strings.Join(v.Labels, ",") != strings.Join(tc.labels, ",") {
			t.Fatalf("%s: %+v", tc.name, v)
		}
		b, _ := json.Marshal(v)
		assertNoLeak(t, tc.name+" 结论", string(b))
	}
	// 不认识的建议按应答无法解析
	f.mu.Lock()
	f.respond = func(recorded) (int, any) { return 200, okBody("review", nil) }
	f.mu.Unlock()
	if _, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("应 ErrInvalid: %v", err)
	}
}

func TestCheckErrorsClassified(t *testing.T) {
	f := newFakeGuard(t)
	logs := &syncBuf{}
	g := newGuard(t, f, logs, nil)
	for _, tc := range []struct {
		name   string
		status int
		body   any
		class  Class
		want   error
	}{
		{"581 超时", 200, map[string]any{"Code": 581, "Message": "TIMEOUT " + testText, "RequestId": "R-581"}, ClassTimeout, moderation.ErrTimeout},
		{"588 限流", 200, map[string]any{"Code": 588, "Message": "EXCEED_QUOTA", "RequestId": "R-588"}, ClassThrottled, moderation.ErrRateLimited},
		{"408 无权限", 200, map[string]any{"Code": 408, "Message": "PERMISSION_DENY", "RequestId": "R-408"}, ClassDenied, ErrDenied},
		{"400 参数错", 200, map[string]any{"Code": 400, "Message": "BAD_REQUEST", "RequestId": "R-400"}, ClassInvalid, ErrInvalid},
		{"500 服务商出错", 200, map[string]any{"Code": 500, "RequestId": "R-500"}, ClassRetryable, ErrRetryable},
		{"HTTP 429 Throttling", 429, map[string]any{"Code": "Throttling.User", "RequestId": "R-429"}, ClassThrottled, moderation.ErrRateLimited},
		{"HTTP 403 AK", 403, map[string]any{"Code": "InvalidAccessKeyId.NotFound", "Message": testText, "RequestId": "R-403"}, ClassDenied, ErrDenied},
		{"HTTP 404 接口", 404, map[string]any{"Code": "InvalidAction.NotFound", "RequestId": "R-404"}, ClassNotFound, ErrNotFound},
		{"HTTP 503", 503, map[string]any{"Code": "ServiceUnavailable", "RequestId": "R-503"}, ClassRetryable, ErrRetryable},
		{"应答不是 JSON", 200, "not json " + testText, ClassInvalid, ErrInvalid},
		{"缺 Data", 200, map[string]any{"Code": 200, "RequestId": "R-nodata"}, ClassInvalid, ErrInvalid},
	} {
		f.mu.Lock()
		st, body := tc.status, tc.body
		f.respond = func(recorded) (int, any) { return st, body }
		f.mu.Unlock()
		before := testutil.ToFloat64(requestsTotal.WithLabelValues("input", string(tc.class)))
		_, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: testText})
		var ge *Error
		if !errors.As(err, &ge) || ge.Class != tc.class || !errors.Is(err, tc.want) || !moderation.IsUnavailable(err) {
			t.Fatalf("%s: %T %v", tc.name, err, err)
		}
		if got := testutil.ToFloat64(requestsTotal.WithLabelValues("input", string(tc.class))); got != before+1 {
			t.Fatalf("%s: 指标没计 %v→%v", tc.name, before, got)
		}
		assertNoLeak(t, tc.name+" 错误", err.Error())
	}
	if n := len(f.requests()); n != 11 {
		t.Fatalf("SDK 不应重试：发了 %d 次", n)
	}
	assertNoLeak(t, "日志", logs.String())
	if !strings.Contains(logs.String(), "R-588") {
		t.Fatalf("日志应带 RequestId: %s", logs.String())
	}
}

func TestCheckSignatureWrongSecret(t *testing.T) {
	f := newFakeGuard(t)
	g := newGuard(t, f, &syncBuf{}, func(c *moderation.Config) { c.AccessKeySecret = "wrong" })
	_, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: "x"})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("签名不对应 denied: %v", err)
	}
}

func TestCheckTimeoutAndCancel(t *testing.T) {
	f := newFakeGuard(t)
	f.delay = 2 * time.Second
	g := newGuard(t, f, &syncBuf{}, func(c *moderation.Config) { c.Timeout = 200 * time.Millisecond })
	start := time.Now()
	_, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: "x"})
	if !errors.Is(err, moderation.ErrTimeout) || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("适配器超时应 ErrTimeout 且及时返回: %v %v", err, time.Since(start))
	}
	g2 := newGuard(t, f, &syncBuf{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := g2.Check(ctx, moderation.Req{Direction: moderation.DirInput, Text: "x"}); !errors.Is(err, moderation.ErrTimeout) {
		t.Fatalf("调用方 ctx 到期应 ErrTimeout: %v", err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel3() }()
	if _, err := g2.Check(ctx3, moderation.Req{Direction: moderation.DirInput, Text: "x"}); !errors.Is(err, ErrCanceled) || !moderation.IsUnavailable(err) {
		t.Fatalf("调用方取消应 ErrCanceled: %v", err)
	}
}

func TestCheckLocalShortcuts(t *testing.T) {
	f := newFakeGuard(t)
	g := newGuard(t, f, &syncBuf{}, nil)
	if _, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: strings.Repeat("字", moderation.MaxChunkRunes+1)}); !errors.Is(err, moderation.ErrTooLong) {
		t.Fatalf("超长应 ErrTooLong: %v", err)
	}
	if v, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirInput}); err != nil || v.Hit || v.Suggestion != "pass" {
		t.Fatalf("空文本应直接通过: %+v %v", v, err)
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("超长与空文本不应发请求: %d", n)
	}
}

func TestConcurrentChecks(t *testing.T) {
	f := newFakeGuard(t)
	g := newGuard(t, f, &syncBuf{}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.Check(context.Background(), moderation.Req{Direction: moderation.DirOutput, Text: "并发"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, r := range f.requests() {
		if !r.SigOK {
			t.Fatal("并发下签名应全部正确")
		}
	}
}

func TestNewValidatesAndRegisters(t *testing.T) {
	if _, err := New(moderation.Config{Provider: moderation.ProviderAliyun}); err == nil ||
		!strings.Contains(err.Error(), "ST_MODERATION_REGION") || !strings.Contains(err.Error(), "AccessKey") {
		t.Fatalf("缺项应一次列全: %v", err)
	}
	t.Setenv("DEBUG", "sql,tea")
	if _, err := New(moderation.Config{Provider: moderation.ProviderAliyun, Region: "cn-shanghai", AccessKeyID: "a", AccessKeySecret: "b"}); err == nil {
		t.Fatal("DEBUG=tea 应拒绝启动")
	}
	t.Setenv("DEBUG", "")
	c, err := moderation.New(moderation.Config{Provider: moderation.ProviderAliyun, Region: "cn-shanghai", AccessKeyID: "a", AccessKeySecret: "b",
		Proxy: "http://127.0.0.1:3128"})
	if err != nil {
		t.Fatalf("moderation.New 应找到登记的 aliyun: %v", err)
	}
	g, ok := c.(*Guard)
	if !ok || g.Name() != "aliyun" || g.Host() != "green-cip-vpc.cn-shanghai.aliyuncs.com" {
		t.Fatalf("%T %v", c, c)
	}
	if c, err := moderation.New(moderation.Config{Provider: moderation.ProviderAliyun}); err == nil || c != nil {
		t.Fatalf("配置不全时工厂应返回 nil 接口与错误: %v %v", c, err)
	}
}

// 不读进程环境里的 HTTPS_PROXY；配了 ST_EGRESS_BIZ_PROXY 才走代理。
func TestHTTPClientProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://evil.example:1")
	hc, err := newHTTPClient("", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if hc.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("没配代理时 Proxy 应为 nil")
	}
	hc, err = newHTTPClient("http://egress-biz:3128", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := hc.Transport.(*http.Transport).Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "green-cip-vpc.cn-shanghai.aliyuncs.com"}})
	if u == nil || u.Host != "egress-biz:3128" {
		t.Fatalf("代理 %v", u)
	}
	if _, err := newHTTPClient("::bad", time.Second); err == nil {
		t.Fatal("坏代理地址应报错")
	}
}
