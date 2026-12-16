package alisms

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/httpx"
)

const (
	testPhone = "13812345678"
	testCode  = "482916"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func baseConfig(f *fakeSMS, logs *syncBuf) Config {
	return Config{
		Endpoint:        f.endpoint(),
		SignName:        "速令",
		TemplateCode:    "SMS_100000001",
		TemplateCodes:   map[auth.CodePurpose]string{auth.PurposeReset: "SMS_100000003"},
		AccessKeyID:     "test-ak",
		AccessKeySecret: "test-secret",
		Timeout:         2 * time.Second,
		HTTPClient:      f.srv.Client(),
		Logger:          slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

func newSender(t *testing.T, cfg Config) *Sender {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// assertNoLeak 断言手机号、验证码、AK Secret 不出现在日志和错误文本里。
func assertNoLeak(t *testing.T, where, text string) {
	t.Helper()
	for _, s := range []string{testPhone, testCode, "test-secret"} {
		if strings.Contains(text, s) {
			t.Fatalf("%s 泄露了 %q：%s", where, s, text)
		}
	}
}

func TestSendCodeOK(t *testing.T) {
	f := newFakeSMS(t)
	logs := &syncBuf{}
	s := newSender(t, baseConfig(f, logs))
	before := testutil.ToFloat64(sendTotal.WithLabelValues("register", "ok"))

	if err := s.SendCode(context.Background(), testPhone, testCode, auth.PurposeRegister); err != nil {
		t.Fatalf("SendCode: %v", err)
	}
	if err := s.SendCode(context.Background(), testPhone, testCode, auth.PurposeReset); err != nil {
		t.Fatalf("SendCode reset: %v", err)
	}
	reqs := f.requests()
	if len(reqs) != 2 {
		t.Fatalf("请求数 %d，应为 2", len(reqs))
	}
	q := reqs[0].Query
	if !reqs[0].SigOK || !reqs[1].SigOK {
		t.Fatal("SDK 签名没有通过独立验签")
	}
	checks := map[string]string{
		"PhoneNumbers":  testPhone,
		"SignName":      "速令",
		"TemplateCode":  "SMS_100000001",
		"TemplateParam": `{"code":"482916"}`,
	}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("%s = %q，应为 %q", k, got, want)
		}
	}
	if got := reqs[1].Query.Get("TemplateCode"); got != "SMS_100000003" {
		t.Errorf("reset 用途模板 = %q，应为按用途覆盖的 SMS_100000003", got)
	}
	o1, o2 := q.Get("OutId"), reqs[1].Query.Get("OutId")
	if !strings.HasPrefix(o1, "st") || o1 == o2 {
		t.Errorf("OutId 应为 st 开头且每次不同：%q %q", o1, o2)
	}
	if got := testutil.ToFloat64(sendTotal.WithLabelValues("register", "ok")) - before; got != 1 {
		t.Errorf("st_sms_send_total{register,ok} 增量 %v", got)
	}
	l := logs.String()
	assertNoLeak(t, "日志", l)
	if !strings.Contains(l, "138****5678") || !strings.Contains(l, "900619746936498440^0") {
		t.Errorf("日志应含脱敏手机号和 BizId：%s", l)
	}
}

func TestSendCodeBadSignature(t *testing.T) {
	f := newFakeSMS(t)
	logs := &syncBuf{}
	cfg := baseConfig(f, logs)
	cfg.AccessKeySecret = "wrong-secret"
	s := newSender(t, cfg)

	err := s.SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
	var se *SendError
	if !errors.As(err, &se) || !errors.Is(err, ErrConfig) {
		t.Fatalf("签名错应映射为 ErrConfig，得到 %v", err)
	}
	if se.Code != "SignatureDoesNotMatch" || se.HTTPStatus != 400 || se.RequestID != "R-SIG" || se.MaybeSent {
		t.Errorf("SendError 字段不对：%+v", se)
	}
	var he *httpx.Error
	if !errors.As(err, &he) || he.Code != httpx.CodeUnavailable {
		t.Errorf("用户可见错误应为 503，得到 %v", he)
	}
	if len(f.requests()) != 1 || f.requests()[0].SigOK {
		t.Error("假服务端应收到 1 个验签失败的请求")
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) {
		t.Error("配置类错误应打 Error 日志告警")
	}
	assertNoLeak(t, "错误", err.Error())
	assertNoLeak(t, "日志", logs.String())

	// 未知 AccessKeyId 同样是配置问题。
	cfg.AccessKeyID, cfg.AccessKeySecret = "nobody", "x"
	err = newSender(t, cfg).SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
	if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "InvalidAccessKeyId.NotFound") {
		t.Errorf("未知 AK 应为 ErrConfig/InvalidAccessKeyId.NotFound，得到 %v", err)
	}
}

func TestSendCodeErrorMapping(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      any
		kind      error
		httpCode  httpx.Code
		maybeSent bool
	}{
		{"号码流控", 200, map[string]string{"Code": "isv.BUSINESS_LIMIT_CONTROL", "Message": "触发小时级流控Permits:5", "RequestId": "R1"}, ErrRateLimited, httpx.CodeTooManyRequests, false},
		{"日流控", 200, map[string]string{"Code": "isv.DAY_LIMIT_CONTROL", "Message": "触发日发送限额", "RequestId": "R2"}, ErrRateLimited, httpx.CodeTooManyRequests, false},
		{"非法号码", 200, map[string]string{"Code": "isv.MOBILE_NUMBER_ILLEGAL", "Message": "非法手机号", "RequestId": "R3"}, ErrInvalidPhone, httpx.CodeInvalidRequest, false},
		{"号码数超限", 200, map[string]string{"Code": "isv.MOBILE_COUNT_OVER_LIMIT", "RequestId": "R4"}, ErrInvalidPhone, httpx.CodeInvalidRequest, false},
		{"签名不合法", 200, map[string]string{"Code": "isv.SMS_SIGNATURE_ILLEGAL", "RequestId": "R5"}, ErrConfig, httpx.CodeUnavailable, false},
		{"模板不合法", 200, map[string]string{"Code": "isv.SMS_TEMPLATE_ILLEGAL", "RequestId": "R6"}, ErrConfig, httpx.CodeUnavailable, false},
		{"签名名称不合法", 200, map[string]string{"Code": "isv.SMS_SIGN_ILLEGAL", "RequestId": "R7"}, ErrConfig, httpx.CodeUnavailable, false},
		{"模板缺参数", 200, map[string]string{"Code": "isv.TEMPLATE_MISSING_PARAMETERS", "RequestId": "R8"}, ErrConfig, httpx.CodeUnavailable, false},
		{"欠费", 200, map[string]string{"Code": "isv.AMOUNT_NOT_ENOUGH", "RequestId": "R9"}, ErrConfig, httpx.CodeUnavailable, false},
		{"停机", 200, map[string]string{"Code": "isv.OUT_OF_SERVICE", "RequestId": "R10"}, ErrConfig, httpx.CodeUnavailable, false},
		{"未知 isv", 200, map[string]string{"Code": "isv.SOMETHING_NEW", "RequestId": "R11"}, ErrConfig, httpx.CodeUnavailable, false},
		{"新的流控码", 200, map[string]string{"Code": "isv.WHATEVER_LIMIT_CONTROL", "RequestId": "R12"}, ErrRateLimited, httpx.CodeTooManyRequests, false},
		{"系统错误", 200, map[string]string{"Code": "isp.SYSTEM_ERROR", "RequestId": "R13"}, ErrUnavailable, httpx.CodeUnavailable, false},
		{"RAM 无权限", 403, map[string]string{"Code": "Forbidden.RAM", "Message": "User not authorized", "RequestId": "R14"}, ErrConfig, httpx.CodeUnavailable, false},
		{"API 限流", 400, map[string]string{"Code": "Throttling.User", "Message": "Request was denied due to user flow control.", "RequestId": "R15"}, ErrUnavailable, httpx.CodeUnavailable, false},
		{"5xx", 503, map[string]string{"Code": "ServiceUnavailable", "Message": "The request has failed due to a temporary failure of the server.", "RequestId": "R16"}, ErrUnavailable, httpx.CodeUnavailable, true},
		{"500 无 Code", 500, map[string]string{"RequestId": "R17"}, ErrUnavailable, httpx.CodeUnavailable, true},
		{"200 无 Code", 200, map[string]string{"RequestId": "R18"}, ErrUnavailable, httpx.CodeUnavailable, true},
		{"200 非 JSON", 200, "<html>gateway</html>", ErrUnavailable, httpx.CodeUnavailable, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeSMS(t)
			f.respond = func(recorded) (int, any) { return c.status, c.body }
			logs := &syncBuf{}
			s := newSender(t, baseConfig(f, logs))
			before := testutil.ToFloat64(sendTotal.WithLabelValues("login", metricResult(c.kind)))

			err := s.SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
			var se *SendError
			if !errors.As(err, &se) || !errors.Is(err, c.kind) {
				t.Fatalf("得到 %v，应为 %v", err, c.kind)
			}
			var he *httpx.Error
			if !errors.As(err, &he) || he.Code != c.httpCode {
				t.Errorf("httpx 错误 %v，应为 %s", he, c.httpCode)
			}
			if se.MaybeSent != c.maybeSent {
				t.Errorf("MaybeSent=%v，应为 %v", se.MaybeSent, c.maybeSent)
			}
			if n := len(f.requests()); n != 1 {
				t.Errorf("请求数 %d，应为 1（不自动重试）", n)
			}
			if got := testutil.ToFloat64(sendTotal.WithLabelValues("login", metricResult(c.kind))) - before; got != 1 {
				t.Errorf("指标增量 %v", got)
			}
			if m, ok := c.body.(map[string]string); ok && m["RequestId"] != "" && se.RequestID != m["RequestId"] {
				t.Errorf("RequestID=%q，应为 %q", se.RequestID, m["RequestId"])
			}
			assertNoLeak(t, "错误", err.Error())
			assertNoLeak(t, "日志", logs.String())
		})
	}
}

// 阿里云的错误消息偶尔回显入参，适配器要把手机号和验证码抹掉。
func TestSendCodeRedactsEchoedParams(t *testing.T) {
	f := newFakeSMS(t)
	f.respond = func(recorded) (int, any) {
		return 200, map[string]string{"Code": "isv.INVALID_PARAMETERS",
			"Message": "参数异常: PhoneNumbers=" + testPhone + " TemplateParam={\"code\":\"" + testCode + "\"}", "RequestId": "R"}
	}
	logs := &syncBuf{}
	err := newSender(t, baseConfig(f, logs)).SendCode(context.Background(), testPhone, testCode, auth.PurposeBind)
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("得到 %v", err)
	}
	assertNoLeak(t, "错误", err.Error())
	assertNoLeak(t, "日志", logs.String())
	if !strings.Contains(err.Error(), "[phone]") || !strings.Contains(err.Error(), "[code]") {
		t.Errorf("应保留脱敏后的说明：%v", err)
	}
}

// 超时：不重试（假服务端只收到 1 次），标记可能已发出，错误文本不带 URL（URL 里有手机号和验证码）。
func TestSendCodeTimeoutNoRetry(t *testing.T) {
	f := newFakeSMS(t)
	f.delay = 2 * time.Second
	logs := &syncBuf{}
	cfg := baseConfig(f, logs)
	cfg.Timeout = 150 * time.Millisecond
	s := newSender(t, cfg)

	start := time.Now()
	err := s.SendCode(context.Background(), testPhone, testCode, auth.PurposeRegister)
	if el := time.Since(start); el > time.Second {
		t.Errorf("超时没生效，耗时 %s", el)
	}
	var se *SendError
	if !errors.As(err, &se) || se.Kind != ErrUnavailable || se.Code != "net.timeout" || !se.MaybeSent {
		t.Fatalf("超时应为 ErrUnavailable/net.timeout/MaybeSent，得到 %#v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.requests()); n != 1 {
		t.Errorf("请求数 %d，应为 1", n)
	}
	assertNoLeak(t, "错误", err.Error())
	assertNoLeak(t, "日志", logs.String())
	if !strings.Contains(logs.String(), `"maybe_sent":true`) {
		t.Errorf("日志应标出 maybe_sent：%s", logs.String())
	}
}

func TestSendCodeContextCanceled(t *testing.T) {
	f := newFakeSMS(t)
	f.delay = 2 * time.Second
	s := newSender(t, baseConfig(f, &syncBuf{}))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	err := s.SendCode(ctx, testPhone, testCode, auth.PurposeRegister)
	var se *SendError
	if !errors.As(err, &se) || se.Code != "net.canceled" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("得到 %v", err)
	}
	assertNoLeak(t, "错误", err.Error())
}

// 连不上（端口没人监听）：肯定没发出，MaybeSent=false；错误文本不带 URL。
func TestSendCodeDialError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	logs := &syncBuf{}
	cfg := Config{Endpoint: addr, SignName: "速令", TemplateCode: "SMS_1", AccessKeyID: "test-ak",
		AccessKeySecret: "test-secret", Timeout: time.Second,
		Logger: slog.New(slog.NewJSONHandler(logs, nil))}
	err = newSender(t, cfg).SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
	var se *SendError
	if !errors.As(err, &se) || se.Code != "net.dial" || se.MaybeSent || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("得到 %#v", err)
	}
	assertNoLeak(t, "错误", err.Error())
	assertNoLeak(t, "日志", logs.String())
}

// 幂等：每次 SendCode 恰好一次请求、OutId 各不相同；并发安全（配合 -race）。
func TestSendCodeConcurrentOneRequestEach(t *testing.T) {
	f := newFakeSMS(t)
	var mu sync.Mutex
	n := 0
	f.respond = func(recorded) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n%3 == 0 {
			return 500, map[string]string{"Code": "InternalError", "RequestId": "R"}
		}
		return 200, map[string]string{"Code": "OK", "BizId": fmt.Sprint(n), "RequestId": "R"}
	}
	s := newSender(t, baseConfig(f, &syncBuf{}))
	const N = 24
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
		}()
	}
	wg.Wait()
	reqs := f.requests()
	if len(reqs) != N {
		t.Fatalf("请求数 %d，应为 %d（失败不重试）", len(reqs), N)
	}
	seen := map[string]bool{}
	for _, r := range reqs {
		id := r.Query.Get("OutId")
		if seen[id] {
			t.Fatalf("OutId 重复：%s", id)
		}
		seen[id] = true
	}
}

// 本地预检不通过时不发请求。
func TestSendCodeLocalValidation(t *testing.T) {
	f := newFakeSMS(t)
	logs := &syncBuf{}
	s := newSender(t, baseConfig(f, logs))
	cases := []struct {
		phone, code string
		purpose     auth.CodePurpose
		kind        error
		errCode     string
	}{
		{"+8613812345678", testCode, auth.PurposeLogin, ErrInvalidPhone, "local.phone"},
		{"23812345678", testCode, auth.PurposeLogin, ErrInvalidPhone, "local.phone"},
		{"1381234567", testCode, auth.PurposeLogin, ErrInvalidPhone, "local.phone"},
		{testPhone, "12ab56", auth.PurposeLogin, ErrConfig, "local.code"},
		{testPhone, `1"}`, auth.PurposeLogin, ErrConfig, "local.code"},
		{testPhone, testCode, auth.CodePurpose("withdraw"), ErrConfig, "local.purpose"},
	}
	for _, c := range cases {
		err := s.SendCode(context.Background(), c.phone, c.code, c.purpose)
		var se *SendError
		if !errors.As(err, &se) || se.Kind != c.kind || se.Code != c.errCode {
			t.Errorf("%q/%q/%s：得到 %v", c.phone, c.code, c.purpose, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("预检失败不应发请求，实际 %d 次", n)
	}
	assertNoLeak(t, "日志", logs.String())
}

// 出站走 ST_EGRESS_BIZ_PROXY 指定的代理，不读进程环境里的 HTTPS_PROXY。
func TestSendCodeUsesConfiguredProxy(t *testing.T) {
	var mu sync.Mutex
	var connects []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		connects = append(connects, r.Method+" "+r.Host)
		mu.Unlock()
		http.Error(w, "denied by test proxy", http.StatusForbidden)
	}))
	defer proxy.Close()
	envProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应走环境变量里的代理：%s %s", r.Method, r.Host)
	}))
	defer envProxy.Close()
	t.Setenv("HTTPS_PROXY", envProxy.URL)
	t.Setenv("HTTP_PROXY", envProxy.URL)

	cfg := Config{Endpoint: "dysmsapi.aliyuncs.com", SignName: "速令", TemplateCode: "SMS_1",
		AccessKeyID: "test-ak", AccessKeySecret: "test-secret", Timeout: 2 * time.Second, Proxy: proxy.URL,
		Logger: slog.New(slog.NewTextHandler(&syncBuf{}, nil))}
	err := newSender(t, cfg).SendCode(context.Background(), testPhone, testCode, auth.PurposeLogin)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("代理拒绝应为 ErrUnavailable，得到 %v", err)
	}
	assertNoLeak(t, "错误", err.Error())
	mu.Lock()
	defer mu.Unlock()
	if len(connects) != 1 || connects[0] != "CONNECT dysmsapi.aliyuncs.com:443" {
		t.Fatalf("代理应只收到一次 CONNECT dysmsapi.aliyuncs.com:443，实际 %v", connects)
	}
}

func TestNewRejectsSDKDebug(t *testing.T) {
	for _, v := range []string{"dara", "sdk,tea", "credential"} {
		if checkSDKDebug(v) == nil {
			t.Errorf("DEBUG=%q 应被拒绝", v)
		}
	}
	if checkSDKDebug("sdk,app") != nil || checkSDKDebug("") != nil {
		t.Error("无关的 DEBUG 值不应拒绝")
	}
}

func TestConfigFromEnv(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "sms_secret")
	if err := os.WriteFile(secretFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"ST_SMS_PROVIDER":               "aliyun",
		"ST_SMS_SIGN_NAME":              "速令",
		"ST_SMS_TEMPLATE_CODE":          "SMS_100000001",
		"ST_SMS_TEMPLATE_CODE_RESET":    "SMS_100000003",
		"ST_SMS_ACCESS_KEY_ID":          "LTAI-test",
		"ST_SMS_ACCESS_KEY_SECRET":      "plain-secret",
		"ST_SMS_ACCESS_KEY_SECRET_FILE": secretFile,
		"ST_SMS_TIMEOUT_MS":             "3000",
		"ST_EGRESS_BIZ_PROXY":           "http://egress-biz:3128",
	}
	get := func(k string) string { return env[k] }
	cfg, err := ConfigFromEnv(get)
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Endpoint != DefaultEndpoint || cfg.AccessKeySecret != "file-secret" || cfg.Timeout != 3*time.Second ||
		cfg.Proxy != "http://egress-biz:3128" {
		t.Errorf("配置不对：%s", cfg)
	}
	if cfg.templateFor(auth.PurposeReset) != "SMS_100000003" || cfg.templateFor(auth.PurposeLogin) != "SMS_100000001" {
		t.Error("模板按用途覆盖不对")
	}
	// 打印不带 Secret。
	var lb bytes.Buffer
	slog.New(slog.NewTextHandler(&lb, nil)).Info("cfg", "cfg", cfg)
	for _, out := range []string{cfg.String(), fmt.Sprintf("%v", cfg), lb.String()} {
		if strings.Contains(out, "file-secret") {
			t.Errorf("打印泄露了 Secret：%s", out)
		}
	}
	if _, err := New(cfg); err != nil {
		t.Errorf("New: %v", err)
	}

	bad := []struct {
		name string
		mod  func(m map[string]string)
	}{
		{"provider 不是 aliyun", func(m map[string]string) { m["ST_SMS_PROVIDER"] = "tencent" }},
		{"缺签名", func(m map[string]string) { delete(m, "ST_SMS_SIGN_NAME") }},
		{"缺模板", func(m map[string]string) { delete(m, "ST_SMS_TEMPLATE_CODE") }},
		{"模板格式", func(m map[string]string) { m["ST_SMS_TEMPLATE_CODE_LOGIN"] = "login" }},
		{"缺 AK", func(m map[string]string) { delete(m, "ST_SMS_ACCESS_KEY_ID") }},
		{"secret 文件不存在", func(m map[string]string) { m["ST_SMS_ACCESS_KEY_SECRET_FILE"] = filepath.Join(dir, "nope") }},
		{"超时非法", func(m map[string]string) { m["ST_SMS_TIMEOUT_MS"] = "abc" }},
		{"超时过大", func(m map[string]string) { m["ST_SMS_TIMEOUT_MS"] = "60000" }},
		{"endpoint 带协议", func(m map[string]string) { m["ST_SMS_ENDPOINT"] = "https://dysmsapi.aliyuncs.com" }},
		{"代理无端口", func(m map[string]string) { m["ST_EGRESS_BIZ_PROXY"] = "http://egress-biz" }},
	}
	for _, b := range bad {
		m := map[string]string{}
		for k, v := range env {
			m[k] = v
		}
		b.mod(m)
		if _, err := ConfigFromEnv(func(k string) string { return m[k] }); err == nil {
			t.Errorf("%s：应报错", b.name)
		} else if strings.Contains(err.Error(), "file-secret") || strings.Contains(err.Error(), "plain-secret") {
			t.Errorf("%s：错误泄露 Secret：%v", b.name, err)
		}
	}

	// 只给明文 Secret 也行。
	delete(env, "ST_SMS_ACCESS_KEY_SECRET_FILE")
	cfg, err = ConfigFromEnv(get)
	if err != nil || cfg.AccessKeySecret != "plain-secret" {
		t.Errorf("明文 Secret：%v %q", err, cfg.AccessKeySecret)
	}
}

func TestCollectors(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	for _, c := range Collectors() {
		if err := reg.Register(c); err != nil {
			t.Fatalf("注册指标: %v", err)
		}
	}
	sendTotal.WithLabelValues("login", "ok").Add(0)
	if n, err := testutil.GatherAndCount(reg, "st_sms_send_total"); err != nil || n == 0 {
		t.Fatalf("st_sms_send_total 未采集到：%d %v", n, err)
	}
}

func TestNoticeOnlyUsesDedicatedTemplate(t *testing.T) {
	f := newFakeSMS(t)
	s := newSender(t, baseConfig(f, &syncBuf{}))
	for _, template := range []string{"", "SMS_100000001", "SMS_100000003", "not-a-template"} {
		if err := s.SendNotice(context.Background(), testPhone, template); err == nil {
			t.Fatalf("意外允许模板 %s", template)
		}
	}
	if err := s.SendNotice(context.Background(), testPhone, "SMS_100000009"); err != nil {
		t.Fatal(err)
	}
	got := f.requests()
	if len(got) != 1 || !got[0].SigOK || got[0].Query.Get("TemplateCode") != "SMS_100000009" || got[0].Query.Has("TemplateParam") {
		t.Fatal("应只发送一条签名通过、无模板变量的通知")
	}
}
