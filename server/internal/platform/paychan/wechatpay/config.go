package wechatpay

import (
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/core/consts"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

// 环境变量（docs/07 第 2.4 节「配置项」）。
const (
	EnvMchID             = "ST_PAY_WECHAT_MCH_ID"
	EnvAppID             = "ST_PAY_WECHAT_APP_ID"
	EnvCertSerial        = "ST_PAY_WECHAT_CERT_SERIAL"
	EnvPrivateKeyFile    = "ST_PAY_WECHAT_PRIVATE_KEY_FILE"
	EnvAPIv3Key          = "ST_PAY_WECHAT_API_V3_KEY"
	EnvAPIv3KeyFile      = "ST_PAY_WECHAT_API_V3_KEY_FILE"
	EnvPublicKeyID       = "ST_PAY_WECHAT_PUBLIC_KEY_ID"
	EnvPublicKeyFile     = "ST_PAY_WECHAT_PUBLIC_KEY_FILE"
	EnvPlatformCertFiles = "ST_PAY_WECHAT_PLATFORM_CERT_FILES"
	EnvNotifyBase        = "ST_PAY_NOTIFY_BASE"
	EnvTimeoutMS         = "ST_PAY_TIMEOUT_MS"
	EnvEgressProxy       = "ST_EGRESS_BIZ_PROXY"
)

const (
	defaultTimeout       = 10 * time.Second
	defaultThrottleDelay = time.Second
	maxNotifyURLLen      = 255
)

// Config 是微信支付渠道的配置。密钥材料在 ConfigFromEnv 里已从文件读出；不要打印 Config。
type Config struct {
	MchID      string          // 商户号
	AppID      string          // 与商户号绑定的 AppID
	CertSerial string          // 商户 API 证书序列号（请求签名用）
	PrivateKey *rsa.PrivateKey // 商户 API 私钥 apiclient_key.pem
	APIv3Key   []byte          // APIv3 密钥，32 字节（回调解密）

	// 微信支付公钥模式（新商户默认）：PublicKeyID 形如 PUB_KEY_ID_…
	PublicKeyID string
	PublicKey   *rsa.PublicKey
	// 平台证书（灰度切换期才配）；按证书序列号匹配 Wechatpay-Serial。
	PlatformCerts []*x509.Certificate

	NotifyBase string        // 如 https://www.example.com；回调地址 = NotifyBase + /api/callback/{pay,refund}/wechat
	Timeout    time.Duration // 单次请求超时，默认 10 秒
	Proxy      string        // 出站代理（ST_EGRESS_BIZ_PROXY）；空为直连。不读进程环境的 HTTPS_PROXY

	// 以下只有测试会改。
	HTTPClient    *http.Client     // 为空时按 Proxy 构造
	APIBase       string           // 默认 https://api.mch.weixin.qq.com
	BackupBase    string           // 默认 https://api2.mch.weixin.qq.com
	Now           func() time.Time // 回调时间戳校验用的时钟
	ThrottleDelay time.Duration    // FREQUENCY_LIMITED 后的退避，默认 1 秒

	Log *slog.Logger
	// OnVerifyFailed 在回调验签失败时调用（kind=pay/refund，reason 见 docs/07 指标表），
	// 计数器 st_payment_callback_verify_failed_total 之外的钩子，可为空。
	OnVerifyFailed func(kind, reason string)
}

// ConfigFromEnv 读 ST_PAY_WECHAT_* 等变量并加载密钥文件。env 通常传 os.Getenv（与 aliyun.Env 同型）。
// 错误信息只含变量名和路径，不含密钥内容。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	cfg := Config{
		MchID:       get(EnvMchID),
		AppID:       get(EnvAppID),
		CertSerial:  get(EnvCertSerial),
		PublicKeyID: get(EnvPublicKeyID),
		NotifyBase:  get(EnvNotifyBase),
		Proxy:       get(EnvEgressProxy),
	}
	// 缺的变量、读不了的文件按固定顺序一次列全（启动报错时运维一次补齐；读文件失败不提前返回）
	var errs []error
	var missing []string
	for _, kv := range [][2]string{{EnvMchID, cfg.MchID}, {EnvAppID, cfg.AppID}, {EnvCertSerial, cfg.CertSerial}, {EnvNotifyBase, cfg.NotifyBase}} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if get(EnvPrivateKeyFile) == "" {
		missing = append(missing, EnvPrivateKeyFile)
	}
	hasV3 := strings.TrimSpace(env(EnvAPIv3Key)) != "" || get(EnvAPIv3KeyFile) != ""
	if !hasV3 {
		missing = append(missing, EnvAPIv3Key+" 或 "+EnvAPIv3KeyFile)
	}
	if len(missing) > 0 {
		errs = append(errs, fmt.Errorf("wechatpay: 缺少 %s", strings.Join(missing, "、")))
	}
	if s := get(EnvTimeoutMS); s != "" {
		ms, err := strconv.Atoi(s)
		if err != nil || ms <= 0 || ms > 60_000 {
			errs = append(errs, fmt.Errorf("wechatpay: %s 应为 1–60000 的毫秒数", EnvTimeoutMS))
		} else {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	if p := get(EnvPrivateKeyFile); p != "" {
		if key, err := utils.LoadPrivateKeyWithPath(p); err != nil {
			errs = append(errs, fmt.Errorf("wechatpay: 读取商户私钥 %s 失败（需要 PKCS#8 PEM）", p))
		} else {
			cfg.PrivateKey = key
		}
	}
	if hasV3 {
		if v3, err := secretValue(env, EnvAPIv3Key, EnvAPIv3KeyFile); err != nil {
			errs = append(errs, err)
		} else {
			cfg.APIv3Key = []byte(v3)
		}
	}
	if p := get(EnvPublicKeyFile); p != "" {
		if pub, err := utils.LoadPublicKeyWithPath(p); err != nil {
			errs = append(errs, fmt.Errorf("wechatpay: 读取微信支付公钥 %s 失败", p))
		} else {
			cfg.PublicKey = pub
		}
	}
	for _, p := range strings.Split(get(EnvPlatformCertFiles), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if c, err := utils.LoadCertificateWithPath(p); err != nil {
			errs = append(errs, fmt.Errorf("wechatpay: 读取平台证书 %s 失败", p))
		} else {
			cfg.PlatformCerts = append(cfg.PlatformCerts, c)
		}
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// secretValue 读 `X` 或 `X_FILE`，两个都设时以文件为准（与 ST_EGRESS_SEAL_KEYS_FILE 同一口径）。
func secretValue(env func(string) string, key, fileKey string) (string, error) {
	if p := strings.TrimSpace(env(fileKey)); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("wechatpay: 读取 %s 指向的文件失败", fileKey)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	if v := env(key); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("wechatpay: 缺少 %s 或 %s", key, fileKey)
}

func (cfg *Config) validate() error {
	switch {
	case cfg.MchID == "" || cfg.AppID == "":
		return errors.New("wechatpay: 商户号和 AppID 必填")
	case cfg.CertSerial == "" || cfg.PrivateKey == nil:
		return errors.New("wechatpay: 商户证书序列号和私钥必填")
	case len(cfg.APIv3Key) != 32:
		return errors.New("wechatpay: APIv3 密钥必须是 32 字节")
	case cfg.PublicKey == nil && len(cfg.PlatformCerts) == 0:
		return errors.New("wechatpay: 微信支付公钥和平台证书至少配一种")
	case cfg.PublicKey != nil && cfg.PublicKeyID == "":
		return errors.New("wechatpay: 配了微信支付公钥就必须配公钥 ID")
	}
	for _, c := range cfg.PlatformCerts {
		if _, ok := c.PublicKey.(*rsa.PublicKey); !ok {
			return errors.New("wechatpay: 平台证书不是 RSA 公钥")
		}
	}
	u, err := url.Parse(cfg.NotifyBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("wechatpay: ST_PAY_NOTIFY_BASE 必须是不带参数的 https 地址")
	}
	cfg.NotifyBase = strings.TrimRight(cfg.NotifyBase, "/")
	if len(cfg.NotifyBase)+len(RefundCallbackPath) > maxNotifyURLLen {
		return errors.New("wechatpay: 回调地址超过 255 字符")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.ThrottleDelay <= 0 {
		cfg.ThrottleDelay = defaultThrottleDelay
	}
	if cfg.APIBase == "" {
		cfg.APIBase = consts.WechatPayAPIServer
	}
	if cfg.BackupBase == "" {
		cfg.BackupBase = consts.WechatPayAPIServerBackup
	}
	cfg.APIBase = strings.TrimRight(cfg.APIBase, "/")
	cfg.BackupBase = strings.TrimRight(cfg.BackupBase, "/")
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.HTTPClient == nil {
		hc, err := newHTTPClient(cfg.Proxy)
		if err != nil {
			return err
		}
		cfg.HTTPClient = hc
	}
	return nil
}

// newHTTPClient 构造出站客户端：固定代理（不读 HTTPS_PROXY）、TLS ≥ 1.2。单次超时由调用处的 context 控制。
// 设计里由 aliyun.HTTPClient 统一构造；该公共包落地后换成它，行为相同。
func newHTTPClient(proxy string) (*http.Client, error) {
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("wechatpay: %s 不是合法的代理地址", EnvEgressProxy)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr}, nil
}
