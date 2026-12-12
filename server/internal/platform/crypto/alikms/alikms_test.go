package alikms

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	stcrypto "speedtoken/server/internal/platform/crypto"
)

var allKeys = map[stcrypto.Purpose]string{
	stcrypto.PurposeUpstreamKey:    "key-upstream",
	stcrypto.PurposeEngineUserKey:  "key-engine",
	stcrypto.PurposeTOTPSecret:     "key-totp",
	stcrypto.PurposeIDNo:           "key-idno",
	stcrypto.PurposeAccountNo:      "key-account",
	stcrypto.PurposeVerifyQuestion: "key-verify",
	stcrypto.PurposeContentHit:     "key-content-hit",
	stcrypto.PurposeChannelSecret:  "key-channel-secret",
}

func keyList(ps ...stcrypto.Purpose) []string {
	var out []string
	for _, p := range ps {
		out = append(out, allKeys[p])
	}
	return out
}

type env struct {
	fake *fakeKMS
	srv  *httptest.Server

	mu       sync.Mutex
	decrypts []string // "purpose/result"
	requests []string // "op/result"
}

// newEnv 起假 KMS：worker-ak 全部权限；api-ak 全部 Encrypt + 两把 Decrypt（按 RAM 策略）。
func newEnv(t *testing.T) *env {
	t.Helper()
	f := newFakeKMS(t)
	for _, id := range allKeys {
		f.addKey(id)
	}
	all := keyList(stcrypto.KnownPurposes...)
	f.addUser("worker-ak", "worker-secret", all, all)
	f.addUser("api-ak", "api-secret", all, keyList(stcrypto.PurposeEngineUserKey, stcrypto.PurposeTOTPSecret))
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &env{fake: f, srv: srv}
}

func (e *env) cfg(t *testing.T, ak, secret string, allow ...stcrypto.Purpose) Config {
	return Config{
		Region:          "cn-hangzhou",
		Endpoint:        e.srv.URL,
		AccessKeyID:     ak,
		AccessKeySecret: secret,
		KeyIDs:          allKeys,
		AllowUnwrap:     allow,
		Timeout:         2 * time.Second,
		Backoff:         []time.Duration{time.Millisecond, 2 * time.Millisecond},
		HTTPClient:      &http.Client{Transport: guardTransport{t: t, base: http.DefaultTransport}},
		Hooks: Hooks{
			OnDecrypt: func(p stcrypto.Purpose, r string) {
				e.mu.Lock()
				e.decrypts = append(e.decrypts, string(p)+"/"+r)
				e.mu.Unlock()
			},
			OnRequest: func(op, r string, _ time.Duration) {
				e.mu.Lock()
				e.requests = append(e.requests, op+"/"+r)
				e.mu.Unlock()
			},
		},
	}
}

func (e *env) worker(t *testing.T) *KMS {
	return mustNew(t, e.cfg(t, "worker-ak", "worker-secret", stcrypto.KnownPurposes...))
}

func (e *env) api(t *testing.T) *KMS {
	return mustNew(t, e.cfg(t, "api-ak", "api-secret", stcrypto.PurposeEngineUserKey, stcrypto.PurposeTOTPSecret))
}

func (e *env) snapshot() (dec, req []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.decrypts...), append([]string(nil), e.requests...)
}

func mustNew(t *testing.T, c Config) *KMS {
	t.Helper()
	k, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func dek() []byte { return bytes.Repeat([]byte{7}, 32) }

func TestWrapUnwrapRoundTrip(t *testing.T) {
	e := newEnv(t)
	k := e.worker(t)
	ctx := context.Background()
	for _, p := range stcrypto.KnownPurposes {
		w, ver, err := k.WrapDEK(ctx, p, dek())
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		want := VersionPrefix + ":" + string(p) + ":ver-" + allKeys[p] + "-1"
		if ver != want {
			t.Fatalf("kekVersion = %q, want %q", ver, want)
		}
		if k.CurrentVersion(p) != "ver-"+allKeys[p]+"-1" {
			t.Fatalf("CurrentVersion = %q", k.CurrentVersion(p))
		}
		got, err := k.UnwrapDEK(ctx, p, w, ver)
		if err != nil || !bytes.Equal(got, dek()) {
			t.Fatalf("%s unwrap: %v", p, err)
		}
	}
	if e.fake.sigErrors.Load() != 0 {
		t.Fatalf("SDK 的签名应通过假服务端按官方规则重算的校验，失败 %d 次", e.fake.sigErrors.Load())
	}
}

// 与 crypto.Envelope 联用：SealFor / OpenFor / Rewrap 往返，Sealed.Pack 能装下版本号。
func TestEnvelopeIntegration(t *testing.T) {
	e := newEnv(t)
	env := stcrypto.NewEnvelope(e.worker(t))
	ctx := context.Background()
	s, err := env.SealFor(ctx, stcrypto.PurposeUpstreamKey, []byte("sk-upstream-secret"), "asset:9")
	if err != nil {
		t.Fatal(err)
	}
	u, err := stcrypto.Unpack(s.Pack())
	if err != nil {
		t.Fatal(err)
	}
	pt, err := env.OpenFor(ctx, stcrypto.PurposeUpstreamKey, u, "asset:9")
	if err != nil || string(pt) != "sk-upstream-secret" {
		t.Fatalf("OpenFor: %v %q", err, pt)
	}
	if _, err := env.OpenFor(ctx, stcrypto.PurposeUpstreamKey, u, "asset:10"); err == nil {
		t.Fatal("AAD 不同应解密失败")
	}
	r, err := env.Rewrap(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := env.OpenFor(ctx, stcrypto.PurposeUpstreamKey, r, "asset:9"); err != nil || string(pt) != "sk-upstream-secret" {
		t.Fatalf("Rewrap 后: %v", err)
	}
	if _, err := env.Seal(ctx, []byte("x"), "asset:1"); !errors.Is(err, ErrUnsupportedPurpose) {
		t.Fatalf("不带用途的旧接口应报 ErrUnsupportedPurpose: %v", err)
	}
}

// api 进程：上游 Key 用途被 AllowUnwrap 本地拦下（不发请求）；去掉本地拦截后 RAM 拒绝，同样映射为 ErrDecryptNotPermitted。
func TestAPIProcessIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	worker := stcrypto.NewEnvelope(e.worker(t))
	up, _ := worker.SealFor(ctx, stcrypto.PurposeUpstreamKey, []byte("sk-upstream"), "asset:9")
	ek, _ := worker.SealFor(ctx, stcrypto.PurposeEngineUserKey, []byte("sk-st-engine"), "engine_user_key:usr_1")

	api := stcrypto.NewEnvelope(e.api(t)) // 绕过 Scoped，直接用完整 Envelope
	before := e.fake.count("Decrypt")
	if _, err := api.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:9"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 不应能解上游 Key: %v", err)
	}
	if _, err := api.Rewrap(ctx, up); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("api 不应能重新包裹上游 Key: %v", err)
	}
	if n := e.fake.count("Decrypt") - before; n != 0 {
		t.Fatalf("本地拦截不应发出 Decrypt 请求，实际 %d", n)
	}
	if pt, err := api.OpenFor(ctx, stcrypto.PurposeEngineUserKey, ek, "engine_user_key:usr_1"); err != nil || string(pt) != "sk-st-engine" {
		t.Fatalf("api 应能解引擎 Key: %v", err)
	}
	// api 也能加密全部用途。
	if _, err := api.SealFor(ctx, stcrypto.PurposeIDNo, []byte("110"), "iv:1"); err != nil {
		t.Fatal(err)
	}

	// AllowUnwrap 配错（放大成全部用途），RAM 仍是硬边界。
	misconf := stcrypto.NewEnvelope(mustNew(t, e.cfg(t, "api-ak", "api-secret", stcrypto.KnownPurposes...)))
	before = e.fake.count("Decrypt")
	_, err := misconf.OpenFor(ctx, stcrypto.PurposeUpstreamKey, up, "asset:9")
	if !errors.Is(err, stcrypto.ErrDecryptNotPermitted) || !errors.Is(err, ErrDenied) {
		t.Fatalf("RAM 拒绝应映射为 ErrDecryptNotPermitted: %v", err)
	}
	if !strings.Contains(err.Error(), "Forbidden.NoPermission") {
		t.Fatalf("错误里应带 KMS 错误码: %v", err)
	}
	if n := e.fake.count("Decrypt") - before; n != 1 {
		t.Fatalf("无权限不应重试，请求 %d 次", n)
	}
	dec, _ := e.snapshot()
	if dec[len(dec)-1] != "upstream_key/denied" {
		t.Fatalf("解密指标应记 denied: %v", dec)
	}
}

// 签名错误（Secret 不对）、未知 AccessKey：不重试；Decrypt 映射为 ErrDecryptNotPermitted，Encrypt 为 ErrDenied。
func TestSignatureErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w, ver, err := e.worker(t).WrapDEK(ctx, stcrypto.PurposeTOTPSecret, dek())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ ak, secret, code string }{
		{"worker-ak", "wrong-secret", "SignatureDoesNotMatch"},
		{"ghost-ak", "whatever", "InvalidAccessKeyId.NotFound"},
	} {
		bad := mustNew(t, e.cfg(t, c.ak, c.secret, stcrypto.KnownPurposes...))
		before := e.fake.sigErrors.Load()
		_, _, err := bad.WrapDEK(ctx, stcrypto.PurposeTOTPSecret, dek())
		if !errors.Is(err, ErrDenied) || errors.Is(err, stcrypto.ErrDecryptNotPermitted) || !strings.Contains(err.Error(), c.code) {
			t.Fatalf("%s: Encrypt 应为 ErrDenied(%s): %v", c.ak, c.code, err)
		}
		_, err = bad.UnwrapDEK(ctx, stcrypto.PurposeTOTPSecret, w, ver)
		if !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
			t.Fatalf("%s: Decrypt 应为 ErrDecryptNotPermitted: %v", c.ak, err)
		}
		if n := e.fake.sigErrors.Load() - before; n != 2 {
			t.Fatalf("签名错误不应重试，假服务端拒绝 %d 次", n)
		}
	}
}

// 挪用：用途与 kekVersion 不符、EncryptionContext 不符、KeyId 不符、KeyVersionId 不符、前缀不对。
func TestMisuseRejected(t *testing.T) {
	e := newEnv(t)
	k := e.worker(t)
	ctx := context.Background()
	w, ver, err := k.WrapDEK(ctx, stcrypto.PurposeUpstreamKey, dek())
	if err != nil {
		t.Fatal(err)
	}
	// kekVersion 记的是 upstream_key，参数却是 account_no：本地拒绝，不发请求。
	before := e.fake.count("Decrypt")
	if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeAccountNo, w, ver); !errors.Is(err, ErrBadVersion) {
		t.Fatalf("用途与版本不符: %v", err)
	}
	if e.fake.count("Decrypt") != before {
		t.Fatal("用途不符不应发请求")
	}
	// 伪造 kekVersion 把用途改成 account_no：KMS 的 EncryptionContext 不符而拒绝。
	forged := strings.Replace(ver, string(stcrypto.PurposeUpstreamKey), string(stcrypto.PurposeAccountNo), 1)
	if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeAccountNo, w, forged); !errors.Is(err, ErrRejected) || errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("EncryptionContext 不符应被 KMS 拒绝: %v", err)
	}
	// 版本号被改：KMS 返回的 KeyVersionId 与记录不符。
	p, v, _ := ParseVersion(ver)
	if _, err := k.UnwrapDEK(ctx, p, w, VersionPrefix+":"+string(p)+":"+v+"x"); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("版本不符应报 ErrKeyMismatch: %v", err)
	}
	// 配置里该用途的主密钥换成了别的：KMS 返回的 KeyId 不符。
	c := e.cfg(t, "worker-ak", "worker-secret", stcrypto.KnownPurposes...)
	c.KeyIDs = map[stcrypto.Purpose]string{}
	for q, id := range allKeys {
		c.KeyIDs[q] = id
	}
	c.KeyIDs[stcrypto.PurposeUpstreamKey] = "key-other"
	if _, err := mustNew(t, c).UnwrapDEK(ctx, stcrypto.PurposeUpstreamKey, w, ver); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("KeyId 不符应报 ErrKeyMismatch: %v", err)
	}
	// 开发环境 LocalKMS 的版本号、乱写的版本号。
	for _, bad := range []string{"v1", "", "alikms1:upstream_key", "alikms2:upstream_key:x", "alikms1::x"} {
		if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeUpstreamKey, w, bad); !errors.Is(err, ErrBadVersion) {
			t.Fatalf("%q 应报 ErrBadVersion: %v", bad, err)
		}
		if _, _, err := k.RewrapDEK(ctx, w, bad); !errors.Is(err, ErrBadVersion) {
			t.Fatalf("Rewrap %q 应报 ErrBadVersion: %v", bad, err)
		}
	}
	// 未配置的用途、空用途。
	if _, _, err := k.WrapDEK(ctx, "unknown", dek()); !errors.Is(err, ErrUnsupportedPurpose) {
		t.Fatal(err)
	}
	if _, _, err := k.WrapDEK(ctx, "", dek()); !errors.Is(err, ErrUnsupportedPurpose) {
		t.Fatal(err)
	}
}

// 轮换：主版本变了以后 Rewrap 拿到新版本，旧密文仍能解；对同一份旧密文重复 Rewrap 是幂等的（DEK 不变）。
func TestRotationAndRewrapIdempotent(t *testing.T) {
	e := newEnv(t)
	k := e.worker(t)
	ctx := context.Background()
	p := stcrypto.PurposeAccountNo
	w1, v1, err := k.WrapDEK(ctx, p, dek())
	if err != nil {
		t.Fatal(err)
	}
	newVer := e.fake.rotate(allKeys[p])
	w2, v2, err := k.RewrapDEK(ctx, w1, v1)
	if err != nil {
		t.Fatal(err)
	}
	if v2 != VersionPrefix+":"+string(p)+":"+newVer || k.CurrentVersion(p) != newVer {
		t.Fatalf("Rewrap 后应是新版本: %s / %s", v2, k.CurrentVersion(p))
	}
	w3, v3, err := k.RewrapDEK(ctx, w1, v1)
	if err != nil || v3 != v2 {
		t.Fatalf("重复 Rewrap: %v %s", err, v3)
	}
	for _, c := range []struct {
		w []byte
		v string
	}{{w1, v1}, {w2, v2}, {w3, v3}} {
		got, err := k.UnwrapDEK(ctx, p, c.w, c.v)
		if err != nil || !bytes.Equal(got, dek()) {
			t.Fatalf("%s: %v", c.v, err)
		}
	}
}

// 幂等：同一密文多次解得到同一 DEK；Encrypt 遇 5xx 重试后结果可用；并发调用（-race）。
func TestIdempotentAndConcurrent(t *testing.T) {
	e := newEnv(t)
	k := e.worker(t)
	ctx := context.Background()
	p := stcrypto.PurposeVerifyQuestion
	e.fake.inject("Encrypt", 1, 503, "ServiceUnavailable")
	before := e.fake.count("Encrypt")
	w, ver, err := k.WrapDEK(ctx, p, dek())
	if err != nil {
		t.Fatal(err)
	}
	if n := e.fake.count("Encrypt") - before; n != 2 {
		t.Fatalf("5xx 应重试一次，请求 %d 次", n)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			got, err := k.UnwrapDEK(ctx, p, w, ver)
			if err == nil && !bytes.Equal(got, dek()) {
				err = errors.New("DEK 不一致")
			}
			errs <- err
		}()
		go func(i int) {
			defer wg.Done()
			d := bytes.Repeat([]byte{byte(i)}, 32)
			w2, v2, err := k.WrapDEK(ctx, p, d)
			if err == nil {
				var got []byte
				got, err = k.UnwrapDEK(ctx, p, w2, v2)
				if err == nil && !bytes.Equal(got, d) {
					err = errors.New("并发往返不一致")
				}
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// 限流：KMS 回 Throttling 两次后成功；三次则 ErrThrottled（重试用完）。
func TestThrottlingRetry(t *testing.T) {
	e := newEnv(t)
	k := e.worker(t)
	ctx := context.Background()
	p := stcrypto.PurposeIDNo
	w, ver, err := k.WrapDEK(ctx, p, dek())
	if err != nil {
		t.Fatal(err)
	}
	e.fake.inject("Decrypt", 2, 429, "Throttling.User")
	before := e.fake.count("Decrypt")
	if _, err := k.UnwrapDEK(ctx, p, w, ver); err != nil {
		t.Fatalf("两次限流后应成功: %v", err)
	}
	if n := e.fake.count("Decrypt") - before; n != 3 {
		t.Fatalf("应请求 3 次，实际 %d", n)
	}
	e.fake.inject("Decrypt", 3, 400, "Throttling.Concurrent")
	if _, err := k.UnwrapDEK(ctx, p, w, ver); !errors.Is(err, ErrThrottled) {
		t.Fatalf("重试用完应报 ErrThrottled: %v", err)
	}
	dec, req := e.snapshot()
	if dec[len(dec)-1] != "id_no/throttled" || dec[len(dec)-2] != "id_no/ok" {
		t.Fatalf("解密指标: %v", dec)
	}
	if req[len(req)-1] != "decrypt/throttled" {
		t.Fatalf("请求指标: %v", req)
	}
}

// 超时：单次超时按可重试处理，用完后 ErrUnavailable 且带 DeadlineExceeded；调用方 ctx 取消立即返回、不再重试。
func TestTimeout(t *testing.T) {
	e := newEnv(t)
	c := e.cfg(t, "worker-ak", "worker-secret", stcrypto.KnownPurposes...)
	c.Timeout = 50 * time.Millisecond
	k := mustNew(t, c)
	e.fake.setDelay("Encrypt", 300*time.Millisecond)
	before := e.fake.count("Encrypt")
	start := time.Now()
	_, _, err := k.WrapDEK(context.Background(), stcrypto.PurposeIDNo, dek())
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应超时: %v", err)
	}
	if n := e.fake.count("Encrypt") - before; n != 3 {
		t.Fatalf("超时应重试 2 次（共 3 次），实际 %d", n)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("超时控制无效，用了 %s", el)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	before = e.fake.count("Encrypt")
	_, _, err = k.WrapDEK(ctx, stcrypto.PurposeIDNo, dek())
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("调用方 ctx 到期应原样返回: %v", err)
	}
	if n := e.fake.count("Encrypt") - before; n != 1 {
		t.Fatalf("调用方 ctx 到期后不应重试，实际 %d 次", n)
	}
}

// 进程内令牌桶：超限立即 ErrThrottled，不发请求；时间推进后恢复。
func TestDecryptRateLimit(t *testing.T) {
	e := newEnv(t)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	c := e.cfg(t, "worker-ak", "worker-secret", stcrypto.KnownPurposes...)
	c.DecryptQPS, c.DecryptBurst = 1, 2
	c.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	k := mustNew(t, c)
	ctx := context.Background()
	w, ver, _ := k.WrapDEK(ctx, stcrypto.PurposeTOTPSecret, dek())
	for i := 0; i < 2; i++ {
		if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeTOTPSecret, w, ver); err != nil {
			t.Fatal(err)
		}
	}
	before := e.fake.count("Decrypt")
	if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeTOTPSecret, w, ver); !errors.Is(err, ErrThrottled) {
		t.Fatalf("应被令牌桶拦下: %v", err)
	}
	if e.fake.count("Decrypt") != before {
		t.Fatal("令牌桶拦下的不应发请求")
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if _, err := k.UnwrapDEK(ctx, stcrypto.PurposeTOTPSecret, w, ver); err != nil {
		t.Fatalf("一秒后应恢复: %v", err)
	}
	dec, _ := e.snapshot()
	want := []string{"totp_secret/ok", "totp_secret/ok", "totp_secret/throttled", "totp_secret/ok"}
	if fmt.Sprint(dec) != fmt.Sprint(want) {
		t.Fatalf("解密指标 = %v, want %v", dec, want)
	}
}

// 错误映射表。
func TestClassifyCode(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   class
	}{
		{429, "", classThrottled},
		{400, "Throttling.User", classThrottled},
		{403, "Forbidden.NoPermission", classDenied},
		{403, "Forbidden.KeyNotFound", classNotFound},
		{404, "Forbidden.KeyNotFound", classNotFound},
		{400, "SignatureDoesNotMatch", classDenied},
		{404, "InvalidAccessKeyId.NotFound", classDenied},
		{400, "InvalidAccessKeyId.Inactive", classDenied},
		{400, "NoPermission", classDenied},
		{401, "Whatever", classDenied},
		{503, "ServiceUnavailable", classRetryable},
		{500, "InternalFailure", classRetryable},
		{400, "InternalFailure", classRetryable},
		{400, "InvalidParameter", classInvalid},
		{400, "Rejected.InvalidCiphertext", classInvalid},
	}
	for _, c := range cases {
		if got := classifyCode(c.status, c.code); got != c.want {
			t.Errorf("classifyCode(%d, %q) = %d, want %d", c.status, c.code, got, c.want)
		}
	}
	if classify(context.Background(), context.DeadlineExceeded) != classRetryable {
		t.Error("单次超时应可重试")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if classify(ctx, context.Canceled) != classCanceled {
		t.Error("调用方取消不应重试")
	}
}

// 走真 TLS：专属网关的实例 CA 通过 CAFile 加载；不配 CA 时证书校验失败且不重试。
func TestTLSWithInstanceCA(t *testing.T) {
	f := newFakeKMS(t)
	f.addKey("key-engine")
	f.addUser("ak", "sk", []string{"key-engine"}, []string{"key-engine"})
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	caFile := filepath.Join(t.TempDir(), "kms-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o400); err != nil {
		t.Fatal(err)
	}
	c := Config{
		Region: "cn-hangzhou", Endpoint: strings.TrimPrefix(srv.URL, "https://"), CAFile: caFile,
		AccessKeyID: "ak", AccessKeySecret: "sk",
		KeyIDs:      map[stcrypto.Purpose]string{stcrypto.PurposeEngineUserKey: "key-engine"},
		AllowUnwrap: []stcrypto.Purpose{stcrypto.PurposeEngineUserKey},
		Backoff:     []time.Duration{time.Millisecond},
	}
	k := mustNew(t, c)
	ctx := context.Background()
	w, ver, err := k.WrapDEK(ctx, stcrypto.PurposeEngineUserKey, dek())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k.UnwrapDEK(ctx, stcrypto.PurposeEngineUserKey, w, ver); err != nil || !bytes.Equal(got, dek()) {
		t.Fatal(err)
	}
	c.CAFile = ""
	before := f.count("Encrypt")
	_, _, err = mustNew(t, c).WrapDEK(ctx, stcrypto.PurposeEngineUserKey, dek())
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("不信任的证书应报错: %v", err)
	}
	if f.count("Encrypt") != before {
		t.Fatal("TLS 握手失败不应到达服务端")
	}
}

func TestNewValidation(t *testing.T) {
	base := func() Config {
		return Config{Region: "cn-hangzhou", Endpoint: "kst-abc.cryptoservice.kms.aliyuncs.com", AccessKeyID: "a", AccessKeySecret: "b", KeyIDs: allKeys}
	}
	if _, err := New(base()); err != nil {
		t.Fatalf("合法配置: %v", err)
	}
	bad := map[string]func(*Config){
		"空 endpoint": func(c *Config) { c.Endpoint = "" },
		"公网 http":    func(c *Config) { c.Endpoint = "http://kms.cn-hangzhou.aliyuncs.com" },
		"带路径":        func(c *Config) { c.Endpoint = "https://kms.example/x" },
		"别名":         func(c *Config) { c.KeyIDs = map[stcrypto.Purpose]string{stcrypto.PurposeIDNo: "alias/st/id_no"} },
		"空 key":      func(c *Config) { c.KeyIDs = map[stcrypto.Purpose]string{stcrypto.PurposeIDNo: " "} },
		"AllowUnwrap 未配": func(c *Config) {
			c.KeyIDs = map[stcrypto.Purpose]string{stcrypto.PurposeIDNo: "key-1"}
			c.AllowUnwrap = []stcrypto.Purpose{stcrypto.PurposeUpstreamKey}
		},
		"缺 secret": func(c *Config) { c.AccessKeySecret = "" },
		"缺地域":      func(c *Config) { c.Region = "" },
		"坏 CA":     func(c *Config) { c.CAFile = filepath.Join(t.TempDir(), "missing.pem") },
		"坏代理":      func(c *Config) { c.Proxy = "socks5://x:1" },
	}
	for name, mut := range bad {
		c := base()
		mut(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
	// AllowUnwrap 为 nil：一律不允许解包（失败即关闭），且不发请求。
	k, _ := New(base())
	if _, err := k.UnwrapDEK(context.Background(), stcrypto.PurposeIDNo, []byte{1}, "alikms1:id_no:v"); !errors.Is(err, stcrypto.ErrDecryptNotPermitted) {
		t.Fatalf("默认不应允许解包: %v", err)
	}
	// 打日志不泄露 Secret。
	c := base()
	c.AccessKeySecret = "super-secret-value"
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c)} {
		if strings.Contains(s, "super-secret-value") {
			t.Fatalf("Config 打印泄露了 Secret: %s", s)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "kms_sk")
	if err := os.WriteFile(secretFile, []byte("from-file\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	srv.Close()
	caFile := filepath.Join(dir, "kms_ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o400); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"ST_KMS_REGION":                 "cn-hangzhou",
		"ST_KMS_ENDPOINT":               "kst-abc.cryptoservice.kms.aliyuncs.com",
		"ST_KMS_CA_FILE":                caFile,
		"ST_KMS_ACCESS_KEY_ID":          "LTAI-test",
		"ST_KMS_ACCESS_KEY_SECRET":      "from-env",
		"ST_KMS_ACCESS_KEY_SECRET_FILE": secretFile,
		"ST_KMS_TIMEOUT_MS":             "1500",
		"ST_KMS_DECRYPT_QPS":            "20",
		"ST_EGRESS_BIZ_PROXY":           "http://egress-biz:3128",
	}
	for p, name := range EnvKeyVars {
		m[name] = "key-" + string(p)
	}
	c, err := ConfigFromEnv(func(k string) string { return m[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeySecret != "from-file" {
		t.Fatalf("_FILE 应优先: %q", c.AccessKeySecret)
	}
	if c.Timeout != 1500*time.Millisecond || c.DecryptQPS != 20 || c.Proxy != "http://egress-biz:3128" || len(c.KeyIDs) != len(stcrypto.KnownPurposes) {
		t.Fatalf("解析结果不对: %v", c)
	}
	if c.AllowUnwrap != nil {
		t.Fatal("AllowUnwrap 不应从环境变量读")
	}

	delete(m, "ST_KMS_KEY_ID_NO")
	delete(m, "ST_KMS_ACCESS_KEY_SECRET_FILE")
	delete(m, "ST_KMS_ACCESS_KEY_SECRET")
	_, err = ConfigFromEnv(func(k string) string { return m[k] })
	if err == nil || !strings.Contains(err.Error(), "ST_KMS_KEY_ID_NO") || !strings.Contains(err.Error(), "ST_KMS_ACCESS_KEY_SECRET") {
		t.Fatalf("应列出缺少的变量: %v", err)
	}
	m["ST_KMS_KEY_ID_NO"] = "key-x"
	m["ST_KMS_ACCESS_KEY_SECRET"] = "s"
	m["ST_KMS_TIMEOUT_MS"] = "abc"
	if _, err := ConfigFromEnv(func(k string) string { return m[k] }); err == nil {
		t.Fatal("非法超时应报错")
	}
}

// 审查发现：Secret 文件读失败、CA 文件读失败时不提前返回，同一次报错里仍列出缺的主密钥变量。
func TestConfigFromEnvListsAllProblems(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "not.pem")
	if err := os.WriteFile(notPEM, []byte("hello"), 0o400); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"ST_KMS_REGION":                 "cn-hangzhou",
		"ST_KMS_ENDPOINT":               "kst-abc.cryptoservice.kms.aliyuncs.com",
		"ST_KMS_CA_FILE":                filepath.Join(dir, "missing_ca.pem"),
		"ST_KMS_ACCESS_KEY_SECRET_FILE": filepath.Join(dir, "missing_sk"),
		"ST_KMS_TIMEOUT_MS":             "abc",
	}
	_, err := ConfigFromEnv(func(k string) string { return m[k] })
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	want := []string{"ST_KMS_ACCESS_KEY_SECRET_FILE", "ST_KMS_CA_FILE", "ST_KMS_ACCESS_KEY_ID", "ST_KMS_TIMEOUT_MS"}
	for p, name := range EnvKeyVars {
		if !stcrypto.IsOptionalPurpose(p) { // 新增用途可暂缺，不报缺
			want = append(want, name)
		}
	}
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("报错里没有 %s: %v", w, msg)
		}
	}
	// CA 文件不是 PEM 也在这一步就报
	m["ST_KMS_CA_FILE"] = notPEM
	if _, err := ConfigFromEnv(func(k string) string { return m[k] }); err == nil || !strings.Contains(err.Error(), "PEM") {
		t.Fatalf("CA 不是 PEM 应报错: %v", err)
	}
}
