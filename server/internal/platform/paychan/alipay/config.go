package alipay

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// 默认值。
const (
	DefaultGateway    = "https://openapi.alipay.com/gateway.do"
	DefaultTimeout    = 10 * time.Second
	DefaultMaxRetries = 2
	// CallbackPath 是支付异步通知的路径（payment 的 /api/callback/pay/{Name}）。
	CallbackPath = "/api/callback/pay/" + Name
)

// Config 是支付宝渠道的配置。证书与私钥都是 PEM 内容（ConfigFromEnv 负责从文件读出）。
type Config struct {
	AppID    string // 开放平台应用 APPID
	SellerID string // 商户 PID（2088 开头），回调里的 seller_id 必须等于它

	PrivateKeyPEM []byte // 应用私钥（PKCS#1 或 PKCS#8，RSA2048）
	AppCertPEM    []byte // 应用公钥证书 appCertPublicKey_<APPID>.crt
	PublicCertPEM []byte // 支付宝公钥证书 alipayCertPublicKey_RSA2.crt
	RootCertPEM   []byte // 支付宝根证书 alipayRootCert.crt

	NotifyURL string // 完整回调地址：{ST_PAY_NOTIFY_BASE}/api/callback/pay/alipay
	ReturnURL string // 支付完成后浏览器跳回的页面
	Gateway   string // 默认 DefaultGateway

	Timeout    time.Duration // 单次请求超时，默认 10 秒
	MaxRetries int           // 幂等操作（查单、关单、退款、查退款）在网络错误/5xx/系统繁忙时的重试次数，默认 2；<0 表示不重试

	// Proxy 是出站代理（ST_EGRESS_BIZ_PROXY，squid egress-biz）；空表示直连。不读进程环境里的 HTTPS_PROXY。
	Proxy string
	// HTTPClient 不为空时直接使用（测试注入）；为空时按 Proxy、Timeout 构造。
	HTTPClient *http.Client

	// 以下只供测试注入。
	now     func() time.Time
	backoff func(attempt int) time.Duration
}

// ConfigFromEnv 从环境变量读配置（「配置项」）。env 一般是 os.Getenv；
// 参数类型写成 func(string) string，aliyun.Env 可以直接传入。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	var cfg Config
	var errs []error
	need := func(k string) string {
		v := get(k)
		if v == "" {
			errs = append(errs, fmt.Errorf("缺少 %s", k))
		}
		return v
	}
	readFile := func(k string) []byte {
		p := need(k)
		if p == "" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("读取 %s 指向的文件失败: %w", k, err))
			return nil
		}
		return b
	}

	cfg.AppID = need("ST_PAY_ALIPAY_APP_ID")
	cfg.SellerID = need("ST_PAY_ALIPAY_SELLER_ID")
	// 私钥：…_FILE 优先（docker secret），其次明文变量。
	if get("ST_PAY_ALIPAY_PRIVATE_KEY_FILE") != "" {
		cfg.PrivateKeyPEM = readFile("ST_PAY_ALIPAY_PRIVATE_KEY_FILE")
	} else if v := get("ST_PAY_ALIPAY_PRIVATE_KEY"); v != "" {
		cfg.PrivateKeyPEM = []byte(v)
	} else {
		errs = append(errs, errors.New("缺少 ST_PAY_ALIPAY_PRIVATE_KEY_FILE（或 ST_PAY_ALIPAY_PRIVATE_KEY）"))
	}
	cfg.AppCertPEM = readFile("ST_PAY_ALIPAY_APP_CERT_FILE")
	cfg.PublicCertPEM = readFile("ST_PAY_ALIPAY_PUBLIC_CERT_FILE")
	cfg.RootCertPEM = readFile("ST_PAY_ALIPAY_ROOT_CERT_FILE")
	cfg.ReturnURL = need("ST_PAY_ALIPAY_RETURN_URL")
	cfg.Gateway = get("ST_PAY_ALIPAY_GATEWAY")
	if base := need("ST_PAY_NOTIFY_BASE"); base != "" {
		cfg.NotifyURL = strings.TrimRight(base, "/") + CallbackPath
	}
	if v := get("ST_PAY_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			errs = append(errs, fmt.Errorf("ST_PAY_TIMEOUT_MS 不是正整数: %q", v))
		} else {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	cfg.Proxy = get("ST_EGRESS_BIZ_PROXY")
	if len(errs) > 0 {
		return Config{}, fmt.Errorf("alipay: 配置不完整: %w", errors.Join(errs...))
	}
	return cfg, cfg.validate()
}

func (c *Config) applyDefaults() {
	if c.Gateway == "" {
		c.Gateway = DefaultGateway
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxRetries == 0 {
		c.MaxRetries = DefaultMaxRetries
	} else if c.MaxRetries < 0 {
		c.MaxRetries = 0
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.backoff == nil {
		c.backoff = defaultBackoff
	}
}

func (c *Config) validate() error {
	if c.AppID == "" || c.SellerID == "" {
		return errors.New("alipay: AppID、SellerID 不能为空")
	}
	if !strings.HasPrefix(c.SellerID, "2088") {
		return fmt.Errorf("alipay: SellerID 应为 2088 开头的商户 PID，得到 %q", c.SellerID)
	}
	if len(c.PrivateKeyPEM) == 0 || len(c.AppCertPEM) == 0 || len(c.PublicCertPEM) == 0 || len(c.RootCertPEM) == 0 {
		return errors.New("alipay: 应用私钥、应用公钥证书、支付宝公钥证书、根证书都必须配置（公钥证书模式）")
	}
	if err := checkCallbackURL("NotifyURL", c.NotifyURL, true); err != nil {
		return err
	}
	if err := checkCallbackURL("ReturnURL", c.ReturnURL, false); err != nil {
		return err
	}
	if c.Gateway != "" {
		u, err := url.Parse(c.Gateway)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("alipay: Gateway 必须是 https 地址，得到 %q", c.Gateway)
		}
	}
	if c.Proxy != "" {
		u, err := url.Parse(c.Proxy)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			// 不带出原值：代理地址可能含账号密码（user:pass@host）。
			return errors.New("alipay: 出站代理地址（ST_EGRESS_BIZ_PROXY）不合法，应为 http(s)://host:port")
		}
	}
	return nil
}

// checkCallbackURL：HTTPS；notify_url 不带查询参数；长度 ≤ 256（支付宝参数上限）。
func checkCallbackURL(name, s string, noQuery bool) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("alipay: %s 必须是 https 地址，得到 %q", name, s)
	}
	if noQuery && (u.RawQuery != "" || u.Fragment != "") {
		return fmt.Errorf("alipay: %s 不能带查询参数", name)
	}
	if len(s) > 256 {
		return fmt.Errorf("alipay: %s 超过 256 字符", name)
	}
	return nil
}
