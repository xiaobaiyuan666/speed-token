package alikms

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	stcrypto "speedtoken/server/internal/platform/crypto"
)

// secretDEK 的 base64 与 URL 编码形式都不应出现在任何错误文本里。
var secretDEK = []byte("SECRETDEK0123456SECRETDEK0123456")

func assertNoLeak(t *testing.T, err error, secrets ...[]byte) {
	t.Helper()
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	for _, s := range secrets {
		b64 := base64.StdEncoding.EncodeToString(s)
		for _, form := range []string{b64, url.QueryEscape(b64), strings.TrimRight(b64, "=")} {
			if strings.Contains(msg, form) {
				t.Fatalf("错误文本带出了敏感数据: %s", msg)
			}
		}
	}
	for _, kw := range []string{"Plaintext", "CiphertextBlob", "EncryptionContext", "?"} {
		if strings.Contains(msg, kw) {
			t.Fatalf("错误文本带出了请求查询串（%s）: %s", kw, msg)
		}
	}
}

// 连接被拒（网络错误）：错误里不能有请求 URL（Encrypt 的查询串里是 base64 的 DEK，Decrypt 的是密文）。
func TestNetworkErrorDoesNotLeakDEK(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	ep := dead.URL
	dead.Close() // 端口随即关闭：连接被拒
	k := mustNew(t, Config{
		Region: "cn-hangzhou", Endpoint: ep, AccessKeyID: "a", AccessKeySecret: "b",
		KeyIDs: allKeys, AllowUnwrap: stcrypto.KnownPurposes, MaxRetries: -1,
		HTTPClient: &http.Client{Transport: guardTransport{t: t, base: http.DefaultTransport}},
	})
	_, _, err := k.WrapDEK(context.Background(), stcrypto.PurposeUpstreamKey, secretDEK)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("应是 ErrUnavailable: %v", err)
	}
	assertNoLeak(t, err, secretDEK)
	if !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("应保留主机便于排查: %v", err)
	}

	wrapped := []byte("WRAPPED-CIPHERTEXT-BLOB-0123456789")
	_, err = k.UnwrapDEK(context.Background(), stcrypto.PurposeUpstreamKey, wrapped, "alikms1:upstream_key:v1")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("应是 ErrUnavailable: %v", err)
	}
	assertNoLeak(t, err, wrapped)

	_, _, err = k.RewrapDEK(context.Background(), wrapped, "alikms1:upstream_key:v1")
	assertNoLeak(t, err, wrapped)
}

// 单次超时（重试用完）：同样不带 URL，且仍能 errors.Is(context.DeadlineExceeded)。
func TestTimeoutErrorDoesNotLeakDEK(t *testing.T) {
	e := newEnv(t)
	c := e.cfg(t, "worker-ak", "worker-secret", stcrypto.KnownPurposes...)
	c.Timeout = 30 * time.Millisecond
	c.MaxRetries = -1
	k := mustNew(t, c)
	e.fake.setDelay("Encrypt", 300*time.Millisecond)
	_, _, err := k.WrapDEK(context.Background(), stcrypto.PurposeIDNo, secretDEK)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应超时: %v", err)
	}
	assertNoLeak(t, err, secretDEK)
}

func TestScrubURL(t *testing.T) {
	inner := errors.New("dial tcp 127.0.0.1:1: connect: connection refused")
	ue := &url.Error{Op: "Post", URL: "http://kms.example/?KeyId=key-1&Plaintext=U0VDUkVU", Err: inner}
	got := scrubURL(ue)
	if strings.Contains(got.Error(), "Plaintext") || !strings.Contains(got.Error(), "kms.example") || !errors.Is(got, inner) {
		t.Fatalf("got %v", got)
	}
	// 最里层原因里也带了查询串（例如别的库把 URL 拼进了错误）：整段隐去，但仍可 Unwrap。
	ue.Err = errors.New("bad thing at /?Plaintext=U0VDUkVU")
	if got := scrubURL(ue); strings.Contains(got.Error(), "U0VDUkVU") {
		t.Fatalf("got %v", got)
	}
	if got := scrubURL(errors.New("x CiphertextBlob=abc")); strings.Contains(got.Error(), "abc") {
		t.Fatalf("got %v", got)
	}
	plain := errors.New("plain")
	if scrubURL(plain) != plain {
		t.Fatal("不含 URL 的错误应原样返回")
	}
}

// DEBUG 含 dara / tea / credential 时拒绝启动：SDK 会把带 DEK 明文的完整 URL 打到标准输出。
func TestNewRejectsSDKDebug(t *testing.T) {
	base := Config{Region: "cn-hangzhou", Endpoint: "kst-abc.cryptoservice.kms.aliyuncs.com", AccessKeyID: "a", AccessKeySecret: "b", KeyIDs: allKeys}
	for _, v := range []string{"dara", "tea", "credential", "foo,dara", "x, tea "} {
		t.Setenv("DEBUG", v)
		if _, err := New(base); err == nil || !strings.Contains(err.Error(), "DEBUG") {
			t.Errorf("DEBUG=%q 应拒绝启动: %v", v, err)
		}
	}
	for _, v := range []string{"", "foo", "darax"} {
		t.Setenv("DEBUG", v)
		if _, err := New(base); err != nil {
			t.Errorf("DEBUG=%q 不应拒绝: %v", v, err)
		}
	}
}

// 两个用途配成同一把主密钥：New 与 ConfigFromEnv 都拒绝（RAM 按密钥隔离会失效）。
func TestDuplicateKeyIDsRejected(t *testing.T) {
	keys := map[stcrypto.Purpose]string{}
	for p, id := range allKeys {
		keys[p] = id
	}
	keys[stcrypto.PurposeUpstreamKey] = keys[stcrypto.PurposeEngineUserKey]
	_, err := New(Config{Region: "cn-hangzhou", Endpoint: "kst-abc.cryptoservice.kms.aliyuncs.com", AccessKeyID: "a", AccessKeySecret: "b", KeyIDs: keys})
	if err == nil || !strings.Contains(err.Error(), string(stcrypto.PurposeUpstreamKey)) || !strings.Contains(err.Error(), string(stcrypto.PurposeEngineUserKey)) {
		t.Fatalf("应拒绝重复的主密钥: %v", err)
	}
	// 首尾空格不同也算同一把。
	keys[stcrypto.PurposeUpstreamKey] = " " + keys[stcrypto.PurposeEngineUserKey] + " "
	if _, err := New(Config{Region: "cn-hangzhou", Endpoint: "kst-abc.cryptoservice.kms.aliyuncs.com", AccessKeyID: "a", AccessKeySecret: "b", KeyIDs: keys}); err == nil {
		t.Fatal("去掉空格后相同的主密钥也应拒绝")
	}

	m := map[string]string{
		"ST_KMS_REGION": "cn-hangzhou", "ST_KMS_ENDPOINT": "kst-abc.cryptoservice.kms.aliyuncs.com",
		"ST_KMS_ACCESS_KEY_ID": "a", "ST_KMS_ACCESS_KEY_SECRET": "b",
	}
	for p, name := range EnvKeyVars {
		m[name] = "key-" + string(p)
	}
	m["ST_KMS_KEY_UPSTREAM_KEY"] = "key-same"
	m["ST_KMS_KEY_ENGINE_USER_KEY"] = "key-same"
	_, err = ConfigFromEnv(func(k string) string { return m[k] })
	if err == nil || !strings.Contains(err.Error(), "ST_KMS_KEY_UPSTREAM_KEY") || !strings.Contains(err.Error(), "ST_KMS_KEY_ENGINE_USER_KEY") {
		t.Fatalf("ConfigFromEnv 应点出两个变量: %v", err)
	}
}

// 出站代理地址不合法：错误里不能带出代理 URL 里的账号密码。
func TestProxyErrorRedactsCredentials(t *testing.T) {
	for _, p := range []string{"socks5://user:s3cretPW@squid:3128", "http://user:s3cretPW@", "://user:s3cretPW@x"} {
		_, err := New(Config{Region: "cn-hangzhou", Endpoint: "kst-abc.cryptoservice.kms.aliyuncs.com", AccessKeyID: "a", AccessKeySecret: "b",
			KeyIDs: allKeys, Proxy: p})
		if err == nil {
			t.Fatalf("%s: 应报错", p)
		}
		if strings.Contains(err.Error(), "s3cretPW") || strings.Contains(err.Error(), "user:") {
			t.Fatalf("错误信息带出了代理账号密码: %v", err)
		}
	}
}
