package alioss

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"speedtoken/server/internal/platform/storage"
)

const (
	testBucket = "st-files"
	testAK     = "LTAI-test-ak"
	testSecret = "test-secret-not-real"
)

func newTestStore(t *testing.T, f *fakeOSS, mod func(*Config)) *Store {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg := Config{
		Region:          "cn-hangzhou",
		Endpoint:        srv.URL, // IP 端点，SDK 自动改用路径风格
		Bucket:          testBucket,
		AccessKeyID:     testAK,
		AccessKeySecret: testSecret,
		Timeout:         2 * time.Second,
		TempDir:         t.TempDir(),
		HTTPClient:      srv.Client(),
		retryBaseDelay:  5 * time.Millisecond,
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readAll(t *testing.T, s *Store, key string) []byte {
	t.Helper()
	rc, err := s.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("open %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return b
}

// 签名算法先用 SDK 仓库 signer_test.go 中的官方向量校准，保证假服务端的验签本身是对的。
func TestV4VerifierOfficialVector(t *testing.T) {
	q := url.Values{}
	q.Add("param1", "value1")
	q.Add("+param1", "value3")
	q.Add("|param1", "value4")
	q.Add("+param2", "")
	q.Add("|param2", "")
	q.Add("param2", "")
	h := http.Header{}
	h.Add("x-oss-head1", "value")
	h.Add("abc", "value")
	h.Add("ZAbc", "value")
	h.Add("XYZ", "value")
	h.Add("content-type", "text/plain")
	h.Add("x-oss-content-sha256", "UNSIGNED-PAYLOAD")

	cases := []struct {
		unix       int64
		additional []string
		want       string
	}{
		{1702743657, nil, "e21d18daa82167720f9b1047ae7e7f1ce7cb77a31e8203a7d5f4624fa0284afe"},
		{1702747512, []string{"abc", "zabc"}, "4a4183c187c07c8947db7620deb0a6b38d9fbdd34187b6dbaccb316fa251212f"},
	}
	for _, c := range cases {
		hh := h.Clone()
		dt := time.Unix(c.unix, 0).UTC().Format("20060102T150405Z")
		hh.Set("x-oss-date", dt)
		got := v4Signature("sk", "PUT", "bucket", "1234+-/123/1.txt", q.Encode(), hh, c.additional, dt, "cn-hangzhou", "oss")
		if got != c.want {
			t.Fatalf("官方向量不符: got %s want %s", got, c.want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, func(c *Config) { c.Prefix = "prod/" })
	ctx := context.Background()

	obj, err := s.Put(ctx, "kyc/2026/11/fil_abc.png", strings.NewReader("hello"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if obj.Key != "kyc/2026/11/fil_abc.png" || obj.Size != 5 ||
		obj.SHA256 != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("%+v", obj)
	}
	if b, ok := f.object("prod/kyc/2026/11/fil_abc.png"); !ok || string(b) != "hello" {
		t.Fatalf("前缀未拼接或内容不符: %q %v", b, ok)
	}
	if got := readAll(t, s, obj.Key); string(got) != "hello" {
		t.Fatal(string(got))
	}
	// 同键覆盖
	if _, err := s.Put(ctx, obj.Key, strings.NewReader("world"), 0); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, obj.Key); string(got) != "world" {
		t.Fatal(string(got))
	}
	// 空对象
	if o, err := s.Put(ctx, "verification/empty.json", strings.NewReader(""), 10); err != nil || o.Size != 0 {
		t.Fatalf("%+v %v", o, err)
	}
	if err := s.Delete(ctx, obj.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, obj.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("删除后应为 ErrNotFound: %v", err)
	}
}

// SHA-256 / Size 与开发替身 LocalDir 逐字节一致。
func TestMatchesLocalDir(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	local, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 300_000)
	_, _ = rand.Read(data)
	a, err := s.Put(context.Background(), "kyc/x.bin", bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := local.Put(context.Background(), "kyc/x.bin", bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("oss %+v local %+v", a, b)
	}
}

func TestTooLargeLeavesNothing(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	tmp := t.TempDir()
	s := newTestStore(t, f, func(c *Config) { c.SpillBytes = 4; c.TempDir = tmp })
	ctx := context.Background()
	for _, n := range []int{11, 3} { // 一个超过 spill 走临时文件，一个在内存
		_, err := s.Put(ctx, "kyc/big.bin", strings.NewReader(strings.Repeat("x", n)), int64(n-1))
		if !errors.Is(err, storage.ErrTooLarge) {
			t.Fatalf("n=%d: %v", n, err)
		}
	}
	if c := f.count("PUT"); c != 0 {
		t.Fatalf("超限不应发出 PUT，实际 %d 次", c)
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("临时文件未清理: %v", ents)
	}
	// 恰好等于上限可以写
	if _, err := s.Put(ctx, "kyc/ok.bin", strings.NewReader("12345"), 5); err != nil {
		t.Fatal(err)
	}
	// maxBytes<=0 时套用 MaxObjectBytes 兜底
	s2 := newTestStore(t, f, func(c *Config) { c.MaxObjectBytes = 8 })
	if _, err := s2.Put(ctx, "kyc/huge.bin", strings.NewReader("123456789"), 0); !errors.Is(err, storage.ErrTooLarge) {
		t.Fatal(err)
	}
}

func TestSpillToTempFileAndCleanup(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	tmp := t.TempDir()
	f.set(func() { f.failNext = 1 }) // 首次 500，验证临时文件 body 能重放
	s := newTestStore(t, f, func(c *Config) { c.SpillBytes = 1024; c.TempDir = tmp })
	data := make([]byte, 64*1024+7)
	_, _ = rand.Read(data)
	obj, err := s.Put(context.Background(), "verification/evidence/e1.json", bytes.NewReader(data), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if obj.Size != int64(len(data)) {
		t.Fatal(obj.Size)
	}
	if got, _ := f.object("verification/evidence/e1.json"); !bytes.Equal(got, data) {
		t.Fatal("重试后内容不一致")
	}
	if c := f.count("PUT"); c != 2 {
		t.Fatalf("应重试一次，实际 PUT %d 次", c)
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("临时文件未清理: %v", ents)
	}
	if !bytes.Equal(readAll(t, s, obj.Key), data) {
		t.Fatal("读回不一致")
	}
}

func TestRetryOn5xxThenGiveUp(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	f.set(func() { f.failNext = 2 })
	if _, err := s.Put(context.Background(), "kyc/r.bin", strings.NewReader("abc"), 0); err != nil {
		t.Fatalf("两次 500 后第三次应成功: %v", err)
	}
	f.set(func() { f.failNext = 3 })
	_, err := s.Put(context.Background(), "kyc/r2.bin", strings.NewReader("abc"), 0)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("三次都 500 应为 ErrUnavailable: %v", err)
	}
	if _, ok := f.object("kyc/r2.bin"); ok {
		t.Fatal("失败的写入不应留下对象")
	}
	f.set(func() { f.failNext, f.failCode = 1, http.StatusServiceUnavailable })
	if err := s.Delete(context.Background(), "kyc/r.bin"); err != nil {
		t.Fatalf("delete 503 后重试应成功: %v", err)
	}
}

func TestSignatureErrors(t *testing.T) {
	ctx := context.Background()
	f := newFakeOSS(testBucket, testAK, testSecret)

	wrongSecret := newTestStore(t, f, func(c *Config) { c.AccessKeySecret = "wrong" })
	_, err := wrongSecret.Put(ctx, "kyc/a.bin", strings.NewReader("x"), 0)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("错误密钥: %v", err)
	}
	if strings.Contains(err.Error(), "wrong") || strings.Contains(err.Error(), testSecret) {
		t.Fatal("错误信息泄露了密钥")
	}
	if _, err := wrongSecret.Open(ctx, "kyc/a.bin"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Open 签名错误应为 ErrForbidden 而不是 ErrNotFound: %v", err)
	}
	if err := wrongSecret.Delete(ctx, "kyc/a.bin"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Delete 签名错误不能当成功: %v", err)
	}

	wrongAK := newTestStore(t, f, func(c *Config) { c.AccessKeyID = "LTAI-other" })
	if _, err := wrongAK.Put(ctx, "kyc/a.bin", strings.NewReader("x"), 0); !errors.Is(err, ErrForbidden) ||
		!strings.Contains(err.Error(), "InvalidAccessKeyId") {
		t.Fatalf("错误 AK: %v", err)
	}
	if _, ok := f.object("kyc/a.bin"); ok {
		t.Fatal("验签失败不应写入")
	}

	// 桶不存在：配置错误，不能映射成 ErrNotFound，删除也不能当成功。
	noBucket := newTestStore(t, f, func(c *Config) { c.Bucket = "nope" })
	if _, err := noBucket.Open(ctx, "kyc/a.bin"); errors.Is(err, storage.ErrNotFound) || err == nil {
		t.Fatalf("NoSuchBucket: %v", err)
	}
	if err := noBucket.Delete(ctx, "kyc/a.bin"); err == nil {
		t.Fatal("NoSuchBucket 删除不应成功")
	}
}

func TestSSEHeader(t *testing.T) {
	ctx := context.Background()
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	if _, err := s.Put(ctx, "kyc/k.bin", strings.NewReader("x"), 0); err != nil {
		t.Fatalf("默认应带 AES256 头（SSE-OSS，00 D75：不需要 KMS 实例）: %v", err)
	}
	f.set(func() { f.sse = SSEKMS })
	if _, err := s.Put(ctx, "kyc/k.bin", strings.NewReader("x"), 0); err == nil {
		t.Fatal("假服务端期望 KMS，AES256 头应被拒")
	}
	s2 := newTestStore(t, f, func(c *Config) { c.SSE = "kms" })
	if _, err := s2.Put(ctx, "kyc/k.bin", strings.NewReader("x"), 0); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrityChecks(t *testing.T) {
	ctx := context.Background()
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)

	f.set(func() { f.badCRC = true }) // 服务端回的 CRC64 与上传内容不符：SDK 判失败（会重试，最终失败）
	if _, err := s.Put(ctx, "kyc/c.bin", strings.NewReader("data"), 0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("上传 CRC 不符: %v", err)
	}
	f.set(func() { f.badCRC = false })

	if _, err := s.Put(ctx, "kyc/c.bin", strings.NewReader("data"), 0); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.corruptGet = true })
	rc, err := s.Open(ctx, "kyc/c.bin")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(rc)
	rc.Close()
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("下载内容被改应报错: %v", err)
	}
}

func TestTimeouts(t *testing.T) {
	ctx := context.Background()
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, func(c *Config) { c.Timeout = 150 * time.Millisecond })
	f.set(func() { f.delay = 2 * time.Second })

	start := time.Now()
	_, err := s.Put(ctx, "kyc/t.bin", strings.NewReader("x"), 0)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("put 超时: %v", err)
	}
	if _, err := s.Open(ctx, "kyc/t.bin"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("open 超时: %v", err)
	}
	if err := s.Delete(ctx, "kyc/t.bin"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("delete 超时不能当成功: %v", err)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("超时没有生效，耗时 %v", d)
	}

	// 调用方取消
	f.set(func() { f.delay = 0 })
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Put(cctx, "kyc/t.bin", strings.NewReader("x"), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消: %v", err)
	}
}

// 下载正文的空闲超时：读得慢的调用方不受总时限约束，但每次 Read 不能卡住超过 Timeout。
func TestOpenBodyNotBoundByHeaderTimeout(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, func(c *Config) { c.Timeout = 200 * time.Millisecond })
	if _, err := s.Put(context.Background(), "kyc/slow.bin", strings.NewReader("abcdef"), 0); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open(context.Background(), "kyc/slow.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	p := make([]byte, 2)
	var got []byte
	for {
		time.Sleep(120 * time.Millisecond) // 累计超过 Timeout，但单次空闲没超
		n, err := rc.Read(p)
		got = append(got, p[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if string(got) != "abcdef" {
		t.Fatal(string(got))
	}
}

func TestIdempotentDeleteAndNotFound(t *testing.T) {
	ctx := context.Background()
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	if err := s.Delete(ctx, "kyc/none.bin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "kyc/none.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, "kyc/none.bin"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestInvalidKeys(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	for _, bad := range []string{"../etc/passwd", "/abs", "a/../b", "A/upper", "a//b", "dir/", ""} {
		if _, err := s.Put(context.Background(), bad, strings.NewReader("x"), 0); err == nil {
			t.Fatalf("非法键 %q 被接受", bad)
		}
		if _, err := s.Open(context.Background(), bad); err == nil {
			t.Fatalf("非法键 %q 被接受", bad)
		}
		if err := s.Delete(context.Background(), bad); err == nil {
			t.Fatalf("非法键 %q 被接受", bad)
		}
	}
	if n := f.count(""); n != 0 {
		t.Fatalf("非法键不应发请求: %d", n)
	}
}

func TestConfigFromEnv(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "sk")
	if err := os.WriteFile(secretFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"ST_OSS_REGION":                 "cn-shanghai",
		"ST_OSS_BUCKET":                 "b",
		"ST_OSS_ACCESS_KEY_ID":          "ak",
		"ST_OSS_ACCESS_KEY_SECRET":      "plain",
		"ST_OSS_ACCESS_KEY_SECRET_FILE": secretFile,
		"ST_OSS_TIMEOUT_MS":             "1500",
		"ST_OSS_PREFIX":                 "prod/",
		"ST_EGRESS_BIZ_PROXY":           "http://egress-biz:3128",
	}
	env := func(k string) string { return m[k] }
	cfg, err := ConfigFromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKeySecret != "from-file" || cfg.Endpoint != "oss-cn-shanghai-internal.aliyuncs.com" ||
		cfg.SSE != SSEAES256 || cfg.Timeout != 1500*time.Millisecond || cfg.Prefix != "prod/" {
		t.Fatalf("%+v", cfg)
	}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}

	bad := []map[string]string{
		{"ST_OSS_SSE": "none"},
		{"ST_OSS_PREFIX": "prod"},
		{"ST_OSS_PREFIX": "../"},
		{"ST_OSS_TIMEOUT_MS": "-1"},
		{"ST_OSS_REGION": ""},
		{"ST_OSS_BUCKET": ""},
		{"ST_OSS_ACCESS_KEY_ID": ""},
		{"ST_OSS_ACCESS_KEY_SECRET_FILE": filepath.Join(dir, "missing")},
		{"ST_EGRESS_BIZ_PROXY": "socks5://x"},
	}
	for _, over := range bad {
		mm := map[string]string{}
		for k, v := range m {
			mm[k] = v
		}
		for k, v := range over {
			mm[k] = v
		}
		if _, err := ConfigFromEnv(func(k string) string { return mm[k] }); err == nil {
			t.Fatalf("应拒绝 %v", over)
		} else if strings.Contains(err.Error(), "from-file") || strings.Contains(err.Error(), "plain") {
			t.Fatalf("错误信息泄露密钥: %v", err)
		}
	}
}

func TestMetrics(t *testing.T) {
	f := newFakeOSS(testBucket, testAK, testSecret)
	s := newTestStore(t, f, nil)
	before := counterValue(t, requests.WithLabelValues("get", "not_found"))
	_, _ = s.Open(context.Background(), "kyc/missing.bin")
	if got := counterValue(t, requests.WithLabelValues("get", "not_found")); got != before+1 {
		t.Fatalf("not_found 计数 %v -> %v", before, got)
	}
	if len(Collectors()) != 3 {
		t.Fatal("collectors")
	}
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}
