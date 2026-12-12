// Package alikms 是 crypto.KMS 的阿里云 KMS 实现（设计见 docs/07 第 2.1 节）。
//
//   - 每个用途一把对称主密钥（Config.KeyIDs），DEK 由调用方本地生成，这里只调 Encrypt / Decrypt。
//   - EncryptionContext 固定为 {"st_purpose":"<purpose>"}，用途在 KMS 层也绑定一次；解密时必须一致。
//   - kekVersion = "alikms1:<purpose>:<KeyVersionId>"，RewrapDEK 从这里取回用途；前缀不对直接报错。
//   - RewrapDEK 用 Decrypt + Encrypt 实现（官方 ReEncrypt 不支持 KMS 实例专属网关）。
//   - 进程权限：RAM 是硬边界；Config.AllowUnwrap 是本地第一道检查，不在名单里的用途不发请求，直接返回
//     crypto.ErrDecryptNotPermitted。KMS 返回无权限类错误（Forbidden.*、NoPermission、签名错误等）时，
//     Decrypt 同样映射为 crypto.ErrDecryptNotPermitted。
//   - 指标不直接依赖 prometheus：通过 Hooks 回调输出，装配层把回调接到 st_kms_decrypt_total 等指标上。
//
// 只用静态 AccessKey，不走阿里云默认凭证链（不读 ECS 元数据、~/.alibabacloud、ALIBABA_CLOUD_* 环境变量），
// 也不读进程环境里的 HTTP(S)_PROXY：出站代理只认 Config.Proxy。
package alikms

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	openapiutil "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	kms "github.com/alibabacloud-go/kms-20160120/v3/client"
	"github.com/alibabacloud-go/tea/dara"

	stcrypto "speedtoken/server/internal/platform/crypto"
)

// VersionPrefix 是本适配器产生的 kekVersion 的前缀（带格式版本号，以后换格式时可以并存）。
const VersionPrefix = "alikms1"

// ContextKey 是 EncryptionContext 里放用途的键。
const ContextKey = "st_purpose"

// 解密结果标签（st_kms_decrypt_total 的 result）。
const (
	ResultOK        = "ok"
	ResultDenied    = "denied"
	ResultThrottled = "throttled"
	ResultError     = "error"
)

// 请求操作标签（st_kms_requests_total / st_kms_request_seconds 的 op）。
const (
	OpEncrypt = "encrypt"
	OpDecrypt = "decrypt"
)

var (
	// ErrThrottled：进程内令牌桶超限，或 KMS 限流且重试用完。
	ErrThrottled = errors.New("alikms: KMS 调用被限流")
	// ErrDenied：KMS 拒绝（RAM 无权限、AccessKey 无效、签名不符）。Decrypt 时同时满足 errors.Is(err, crypto.ErrDecryptNotPermitted)。
	ErrDenied = errors.New("alikms: KMS 拒绝请求")
	// ErrUnavailable：网络错误、超时或 KMS 5xx，重试用完。
	ErrUnavailable = errors.New("alikms: KMS 暂不可用")
	// ErrRejected：KMS 返回其余 4xx（参数、密文、EncryptionContext 不符等），不重试。
	ErrRejected = errors.New("alikms: KMS 拒绝了请求参数")
	// ErrBadVersion：kekVersion 不是本适配器的格式，或其中的用途与参数不符。
	ErrBadVersion = errors.New("alikms: kek_version 格式不对或用途不符")
	// ErrKeyMismatch：KMS 解密结果的 KeyId / KeyVersionId 与该用途配置的主密钥、kek_version 记录的版本不符。
	ErrKeyMismatch = errors.New("alikms: 密文不属于该用途的主密钥")
	// ErrUnsupportedPurpose：用途为空（不带用途的旧接口）或未配置主密钥。
	ErrUnsupportedPurpose = errors.New("alikms: 不支持的用途（未配置主密钥，或不带用途的旧接口）")
	// ErrBadResponse：KMS 应答缺字段或不是合法 base64。
	ErrBadResponse = errors.New("alikms: KMS 应答格式不对")
)

// Hooks 是指标回调，均可为 nil。回调在调用方 goroutine 里同步执行，要快、不能阻塞。
type Hooks struct {
	// OnDecrypt 每次 UnwrapDEK 调一次（含本地拦下的、限流的），对应 st_kms_decrypt_total{purpose,result}。
	OnDecrypt func(p stcrypto.Purpose, result string)
	// OnRequest 每次真正发出的 HTTP 请求调一次（含重试），对应 st_kms_requests_total{op,result} 与 st_kms_request_seconds{op}。
	OnRequest func(op, result string, d time.Duration)
}

// Config 是适配器配置。ConfigFromEnv 从 ST_KMS_* 读取；AllowUnwrap 与 Hooks 由装配层按进程类型写死。
type Config struct {
	Region   string // 如 cn-hangzhou
	Endpoint string // 主机名（默认 https），或带 scheme 的 URL；http:// 只允许回环地址（测试用）
	CAFile   string // KMS 实例 CA 证书（PEM）；设了就只信任它

	AccessKeyID     string
	AccessKeySecret string

	// KeyIDs 是每个用途的主密钥 ID（key-…，不接受 alias/…：解密应答返回的是真实 KeyId，要拿来核对）。
	KeyIDs map[stcrypto.Purpose]string
	// AllowUnwrap 是本进程允许解包的用途。nil 表示不允许任何解包（失败即关闭）。
	// api：engine_user_key、totp_secret、content_hit；worker、probe：crypto.KnownPurposes 去掉 content_hit。
	AllowUnwrap []stcrypto.Purpose

	Timeout        time.Duration   // 单次请求超时，默认 3s
	ConnectTimeout time.Duration   // 建连超时，默认 1s
	MaxRetries     int             // 可重试错误的最多重试次数，默认 2；<0 表示不重试
	Backoff        []time.Duration // 第 i 次重试前的基础等待（再加最多 50% 抖动），默认 100ms、400ms
	DecryptQPS     float64         // 进程内解密令牌桶速率，默认 50
	DecryptBurst   int             // 令牌桶容量，默认 2×QPS

	Proxy string // 出站代理（ST_EGRESS_BIZ_PROXY），空表示直连；不读环境变量里的代理

	// HTTPClient 非 nil 时直接使用（测试注入守门 Transport 用），CAFile、Proxy、ConnectTimeout 不再生效。
	HTTPClient *http.Client

	Hooks Hooks

	now func() time.Time // 测试注入（令牌桶）
}

// String 隐去 AccessKeySecret，防止 %v 打日志时泄露。
func (c Config) String() string {
	return fmt.Sprintf("alikms.Config{Region:%s Endpoint:%s CAFile:%s AccessKeyID:%s AccessKeySecret:%s KeyIDs:%v AllowUnwrap:%v Timeout:%s}",
		c.Region, c.Endpoint, c.CAFile, c.AccessKeyID, mask(c.AccessKeySecret), c.KeyIDs, c.AllowUnwrap, c.Timeout)
}

// GoString 同 String（%#v）。
func (c Config) GoString() string { return c.String() }

func mask(s string) string {
	if s == "" {
		return ""
	}
	return "***"
}

// KMS 实现 crypto.KMS。并发安全。
type KMS struct {
	// SDK 的 Client 不是并发安全的（每次调用都会写 Client.Headers，-race 能测出来），
	// 所以按 goroutine 从池里借用；池里的 Client 共享同一个 http.Client（连接复用不受影响）。
	clients  sync.Pool
	newCli   func() (*kms.Client, error)
	keys     map[stcrypto.Purpose]string
	allow    map[stcrypto.Purpose]bool
	timeout  time.Duration
	retries  int
	backoff  []time.Duration
	hooks    Hooks
	limiter  *bucket
	mu       sync.Mutex
	versions map[stcrypto.Purpose]string
}

var _ stcrypto.KMS = (*KMS)(nil)

// New 校验配置并创建客户端。不发任何网络请求。
func New(cfg Config) (*KMS, error) {
	if err := checkSDKDebug(os.Getenv("DEBUG")); err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, errors.New("alikms: Region 不能为空")
	}
	if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return nil, errors.New("alikms: AccessKeyID / AccessKeySecret 不能为空")
	}
	scheme, host, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if len(cfg.KeyIDs) == 0 {
		return nil, errors.New("alikms: 至少要配置一个用途的主密钥")
	}
	keys := make(map[stcrypto.Purpose]string, len(cfg.KeyIDs))
	owner := make(map[string]stcrypto.Purpose, len(cfg.KeyIDs)) // KeyId → 用途，查重用
	for _, p := range sortedPurposes(cfg.KeyIDs) {
		id := cfg.KeyIDs[p]
		if err := checkPurpose(p); err != nil {
			return nil, err
		}
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, fmt.Errorf("alikms: 用途 %s 的主密钥 ID 为空", p)
		}
		if strings.HasPrefix(id, "alias/") {
			return nil, fmt.Errorf("alikms: 用途 %s 的主密钥要填 key-… 形式的 ID，不能用别名（解密应答要核对真实 KeyId）", p)
		}
		// 每个用途必须是不同的主密钥：RAM 按密钥资源授权 kms:Decrypt，EncryptionContext 由调用方自己填，
		// 两个用途共用一把密钥时，有其中一个用途解密权限的进程就能解开另一个用途的密文。
		if q, dup := owner[id]; dup {
			return nil, fmt.Errorf("alikms: 用途 %s 与 %s 配成了同一把主密钥 %s，每个用途必须用不同的主密钥（RAM 按密钥隔离）", q, p, id)
		}
		owner[id] = p
		keys[p] = id
	}
	allow := map[stcrypto.Purpose]bool{}
	for _, p := range cfg.AllowUnwrap {
		if _, ok := keys[p]; !ok {
			if stcrypto.IsOptionalPurpose(p) {
				continue // 新增用途可以暂不配主密钥（加解密该用途时报错，渠道回落到环境变量）
			}
			return nil, fmt.Errorf("alikms: AllowUnwrap 里的用途 %q 没有配置主密钥", p)
		}
		allow[p] = true
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = time.Second
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 2
	} else if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if len(cfg.Backoff) == 0 {
		cfg.Backoff = []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}
	}
	if cfg.DecryptQPS <= 0 {
		cfg.DecryptQPS = 50
	}
	if cfg.DecryptBurst <= 0 {
		cfg.DecryptBurst = int(2 * cfg.DecryptQPS)
		if cfg.DecryptBurst < 1 {
			cfg.DecryptBurst = 1
		}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc, err = buildHTTPClient(cfg)
		if err != nil {
			return nil, err
		}
	}
	ms := func(d time.Duration) *int { return dara.Int(int(d / time.Millisecond)) }
	oc := &openapiutil.Config{
		AccessKeyId:     dara.String(cfg.AccessKeyID),
		AccessKeySecret: dara.String(cfg.AccessKeySecret),
		RegionId:        dara.String(cfg.Region),
		Endpoint:        dara.String(host),
		Protocol:        dara.String(scheme),
		ReadTimeout:     ms(cfg.Timeout),
		ConnectTimeout:  ms(cfg.ConnectTimeout),
		UserAgent:       dara.String("speedtoken-alikms"),
		HttpClient:      daraHTTP{hc},
	}
	newCli := func() (*kms.Client, error) {
		c := *oc
		cli, err := kms.NewClient(&c)
		if err != nil {
			return nil, fmt.Errorf("alikms: 创建 SDK 客户端失败: %w", err)
		}
		// 拿原始错误类型（ClientError / ServerError / ThrottlingError）做分类；重试由本包自己做（SDK 不配 RetryOptions 即不重试）。
		cli.Client.DisableSDKError = dara.Bool(true)
		return cli, nil
	}
	first, err := newCli()
	if err != nil {
		return nil, err
	}
	k := &KMS{
		newCli:   newCli,
		keys:     keys,
		allow:    allow,
		timeout:  cfg.Timeout,
		retries:  cfg.MaxRetries,
		backoff:  cfg.Backoff,
		hooks:    cfg.Hooks,
		limiter:  newBucket(cfg.DecryptQPS, cfg.DecryptBurst, cfg.now),
		versions: map[stcrypto.Purpose]string{},
	}
	k.clients.Put(first)
	return k, nil
}

// withClient 借一个 SDK Client 执行 fn。
func (k *KMS) withClient(fn func(*kms.Client) error) error {
	cli, _ := k.clients.Get().(*kms.Client)
	if cli == nil {
		var err error
		if cli, err = k.newCli(); err != nil {
			return err
		}
	}
	defer k.clients.Put(cli)
	return fn(cli)
}

// CurrentVersion 返回本进程最近一次 Encrypt 看到的该用途主密钥版本（KeyVersionId），还没加密过时返回 ""。
func (k *KMS) CurrentVersion(p stcrypto.Purpose) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.versions[p]
}

// WrapDEK 用该用途的主密钥（KMS 当前主版本）加密 DEK。
func (k *KMS) WrapDEK(ctx context.Context, p stcrypto.Purpose, dek []byte) ([]byte, string, error) {
	keyID, ok := k.keys[p]
	if !ok || p == "" {
		return nil, "", ErrUnsupportedPurpose
	}
	if len(dek) == 0 || len(dek) > 4096 {
		return nil, "", errors.New("alikms: DEK 长度不对")
	}
	req := &kms.EncryptRequest{
		KeyId:             dara.String(keyID),
		Plaintext:         dara.String(base64.StdEncoding.EncodeToString(dek)),
		EncryptionContext: encCtx(p),
	}
	var resp *kms.EncryptResponse
	err := k.do(ctx, OpEncrypt, func(c context.Context) error {
		return k.withClient(func(cli *kms.Client) error {
			r, err := cli.EncryptWithContext(c, req, &dara.RuntimeOptions{})
			resp = r
			return err
		})
	})
	if err != nil {
		return nil, "", err
	}
	if resp == nil || resp.Body == nil {
		return nil, "", ErrBadResponse
	}
	b := resp.Body
	ver := dara.StringValue(b.KeyVersionId)
	if ver == "" || strings.ContainsAny(ver, ":|") || dara.StringValue(b.KeyId) != keyID {
		return nil, "", fmt.Errorf("%w（Encrypt 应答 KeyId/KeyVersionId 不符，RequestId %s）", ErrBadResponse, dara.StringValue(b.RequestId))
	}
	wrapped, err := base64.StdEncoding.DecodeString(dara.StringValue(b.CiphertextBlob))
	if err != nil || len(wrapped) == 0 {
		return nil, "", fmt.Errorf("%w（CiphertextBlob 不是 base64）", ErrBadResponse)
	}
	version := VersionPrefix + ":" + string(p) + ":" + ver
	if len(version) > 255 { // Sealed.Pack 用 1 字节存长度
		return nil, "", fmt.Errorf("%w（版本号过长）", ErrBadResponse)
	}
	k.mu.Lock()
	k.versions[p] = ver
	k.mu.Unlock()
	return wrapped, version, nil
}

// UnwrapDEK 解开 DEK。用途不在 AllowUnwrap 或 KMS 拒绝时返回 crypto.ErrDecryptNotPermitted（可用 errors.Is 判断）。
func (k *KMS) UnwrapDEK(ctx context.Context, p stcrypto.Purpose, wrapped []byte, kekVersion string) ([]byte, error) {
	dek, err := k.unwrap(ctx, p, wrapped, kekVersion)
	k.reportDecrypt(p, err)
	return dek, err
}

// RewrapDEK 用该用途的当前主版本重新包裹（Decrypt + Encrypt），用途从 kekVersion 取。
func (k *KMS) RewrapDEK(ctx context.Context, wrapped []byte, kekVersion string) ([]byte, string, error) {
	p, _, err := ParseVersion(kekVersion)
	if err != nil {
		return nil, "", err
	}
	dek, err := k.UnwrapDEK(ctx, p, wrapped, kekVersion)
	if err != nil {
		return nil, "", err
	}
	defer stcrypto.Zero(dek)
	return k.WrapDEK(ctx, p, dek)
}

// ParseVersion 拆开 "alikms1:<purpose>:<KeyVersionId>"。
func ParseVersion(v string) (stcrypto.Purpose, string, error) {
	parts := strings.SplitN(v, ":", 3)
	if len(parts) != 3 || parts[0] != VersionPrefix || parts[1] == "" || parts[2] == "" {
		return "", "", ErrBadVersion
	}
	return stcrypto.Purpose(parts[1]), parts[2], nil
}

func (k *KMS) unwrap(ctx context.Context, p stcrypto.Purpose, wrapped []byte, kekVersion string) ([]byte, error) {
	vp, ver, err := ParseVersion(kekVersion)
	if err != nil {
		return nil, err
	}
	if vp != p {
		return nil, ErrBadVersion
	}
	keyID, ok := k.keys[p]
	if !ok {
		return nil, ErrUnsupportedPurpose
	}
	if !k.allow[p] {
		return nil, stcrypto.ErrDecryptNotPermitted
	}
	if len(wrapped) == 0 {
		return nil, errors.New("alikms: 密文为空")
	}
	if !k.limiter.take() {
		return nil, fmt.Errorf("%w（进程内解密限频）", ErrThrottled)
	}
	req := &kms.DecryptRequest{
		CiphertextBlob:    dara.String(base64.StdEncoding.EncodeToString(wrapped)),
		EncryptionContext: encCtx(p),
	}
	var resp *kms.DecryptResponse
	err = k.do(ctx, OpDecrypt, func(c context.Context) error {
		return k.withClient(func(cli *kms.Client) error {
			r, err := cli.DecryptWithContext(c, req, &dara.RuntimeOptions{})
			resp = r
			return err
		})
	})
	if err != nil {
		if errors.Is(err, ErrDenied) {
			return nil, fmt.Errorf("%w: %w", stcrypto.ErrDecryptNotPermitted, err)
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		return nil, ErrBadResponse
	}
	b := resp.Body
	if dara.StringValue(b.KeyId) != keyID || dara.StringValue(b.KeyVersionId) != ver {
		return nil, fmt.Errorf("%w（RequestId %s）", ErrKeyMismatch, dara.StringValue(b.RequestId))
	}
	dek, err := base64.StdEncoding.DecodeString(dara.StringValue(b.Plaintext))
	if err != nil || len(dek) == 0 {
		return nil, fmt.Errorf("%w（Plaintext 不是 base64）", ErrBadResponse)
	}
	return dek, nil
}

func (k *KMS) reportDecrypt(p stcrypto.Purpose, err error) {
	if k.hooks.OnDecrypt == nil {
		return
	}
	k.hooks.OnDecrypt(p, decryptResult(err))
}

func decryptResult(err error) string {
	switch {
	case err == nil:
		return ResultOK
	case errors.Is(err, stcrypto.ErrDecryptNotPermitted):
		return ResultDenied
	case errors.Is(err, ErrThrottled):
		return ResultThrottled
	default:
		return ResultError
	}
}

func encCtx(p stcrypto.Purpose) map[string]interface{} {
	return map[string]interface{}{ContextKey: string(p)}
}

func checkPurpose(p stcrypto.Purpose) error {
	if p == "" || len(p) > 64 || strings.ContainsAny(string(p), ":|") {
		return fmt.Errorf("alikms: 用途 %q 不合法", p)
	}
	return nil
}

// do 执行一次 KMS 调用：每次尝试单独计时，可重试错误按 Backoff 退避重试。
func (k *KMS) do(ctx context.Context, op string, call func(context.Context) error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, cancel := context.WithTimeout(ctx, k.timeout)
		start := time.Now()
		err := call(c)
		cancel()
		cl := classify(ctx, err)
		if k.hooks.OnRequest != nil {
			k.hooks.OnRequest(op, cl.label(), time.Since(start))
		}
		if cl == classOK {
			return nil
		}
		if cl == classCanceled {
			return ctx.Err()
		}
		if (cl != classRetryable && cl != classThrottled) || attempt >= k.retries {
			return wrapErr(cl, op, err)
		}
		d := k.backoff[min(attempt, len(k.backoff)-1)]
		d += time.Duration(rand.Int64N(int64(d)/2 + 1))
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func wrapErr(cl class, op string, err error) error {
	var sentinel error
	switch cl {
	case classThrottled:
		sentinel = ErrThrottled
	case classDenied:
		sentinel = ErrDenied
	case classRetryable:
		sentinel = ErrUnavailable
	default:
		sentinel = ErrRejected
	}
	code, rid := apiInfo(err)
	if code != "" {
		return fmt.Errorf("%w（%s：%s，RequestId %s）", sentinel, op, code, rid)
	}
	return fmt.Errorf("%w（%s）: %w", sentinel, op, scrubURL(err))
}

// scrubURL 去掉错误里的请求 URL。KMS 的 Encrypt / Decrypt 把 Plaintext（base64 的 DEK）、CiphertextBlob、
// EncryptionContext 放在查询串里，http.Client 返回的 *url.Error 的 Error() 带完整 URL，原样往上抛就会把 DEK 打进日志。
// 这里只保留方法和主机，最里层原因用 %w 保留（errors.Is(err, context.DeadlineExceeded) 等仍然成立）。
func scrubURL(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		if strings.Contains(err.Error(), "Plaintext=") || strings.Contains(err.Error(), "CiphertextBlob=") {
			return errors.New("（错误信息含请求参数，已隐去）")
		}
		return err
	}
	host := ""
	if u, perr := url.Parse(ue.URL); perr == nil {
		host = u.Host
	}
	inner := ue.Err
	if inner == nil {
		return fmt.Errorf("%s %s 失败", ue.Op, host)
	}
	if strings.Contains(inner.Error(), "Plaintext=") || strings.Contains(inner.Error(), "CiphertextBlob=") {
		return &scrubbedErr{msg: fmt.Sprintf("%s %s: （错误信息含请求参数，已隐去）", ue.Op, host), cause: inner}
	}
	return &scrubbedErr{msg: fmt.Sprintf("%s %s: %s", ue.Op, host, inner.Error()), cause: inner}
}

// scrubbedErr 显示改写过的文本，但仍能 Unwrap 到原始原因（判断超时、取消用）。
type scrubbedErr struct {
	msg   string
	cause error
}

func (e *scrubbedErr) Error() string { return e.msg }
func (e *scrubbedErr) Unwrap() error { return e.cause }

// checkSDKDebug 拒绝在打开 SDK 调试日志时启动：tea/dara 在 DEBUG 含 dara 或 tea 时把完整请求 URL 打到标准输出，
// Encrypt 的 URL 里就有 base64 的 DEK 明文；DEBUG=credential 会打印凭证相关信息。
func checkSDKDebug(v string) error {
	for _, f := range strings.Split(v, ",") {
		switch f = strings.TrimSpace(f); f {
		case "dara", "tea", "credential":
			return fmt.Errorf("alikms: 环境变量 DEBUG 含 %q，阿里云 SDK 会把含 DEK 明文的请求 URL 打进日志，拒绝启动", f)
		}
	}
	return nil
}

// sortedPurposes 让配置校验的报错顺序稳定（map 遍历顺序随机）。
func sortedPurposes(m map[stcrypto.Purpose]string) []stcrypto.Purpose {
	ps := make([]stcrypto.Purpose, 0, len(m))
	for p := range m {
		ps = append(ps, p)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i] < ps[j] })
	return ps
}

// daraHTTP 让 SDK 用我们自己的 http.Client（自己控制 CA、代理、超时），忽略 SDK 按环境变量拼的 Transport。
type daraHTTP struct{ c *http.Client }

func (d daraHTTP) Call(req *http.Request, _ *http.Transport) (*http.Response, error) {
	return d.c.Do(req)
}

func parseEndpoint(ep string) (scheme, host string, err error) {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return "", "", errors.New("alikms: Endpoint 不能为空（不使用 SDK 的默认公网端点）")
	}
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", "", fmt.Errorf("alikms: Endpoint %q 不合法", ep)
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if ip == nil || !ip.IsLoopback() {
			return "", "", errors.New("alikms: 明文 http 只允许回环地址（测试用）")
		}
	default:
		return "", "", fmt.Errorf("alikms: Endpoint scheme %q 不支持", u.Scheme)
	}
	return u.Scheme, u.Host, nil
}

func buildHTTPClient(cfg Config) (*http.Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("alikms: 读 KMS 实例 CA 失败: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("alikms: KMS 实例 CA 文件里没有 PEM 证书")
		}
		tlsCfg.RootCAs = pool
	}
	tr := &http.Transport{
		Proxy:                 nil, // 不读 HTTP(S)_PROXY 环境变量
		DialContext:           (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   cfg.ConnectTimeout + time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if cfg.Proxy != "" {
		pu, err := url.Parse(cfg.Proxy)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https") {
			// 不带出原值：代理地址可能含账号密码（user:pass@host）。
			return nil, errors.New("alikms: 出站代理地址（ST_EGRESS_BIZ_PROXY）不合法，应为 http(s)://host:port")
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	return &http.Client{
		Transport: tr,
		// 不跟随重定向：KMS 不会重定向，跟随了可能把签名请求发到别处。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
