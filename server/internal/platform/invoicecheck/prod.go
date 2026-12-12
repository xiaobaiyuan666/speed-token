package invoicecheck

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// 生产配置位。两种渠道选一个，ST_INVOICE_VERIFY_PROVIDER 取：
//
//	chinatax  国家税务总局全国增值税发票查验平台（经税务机关或其授权服务单位开通的接口通道）
//	vendor    第三方发票查验服务商（按次计费的 API）
//	（空）    不接：Unconfigured，一律服务不可用、财务人工查验
//
// **渠道选定、签约、拿到凭据与出口 IP 白名单之前，两者的 Verify 都不建任何网络连接**，返回 ErrUnavailable；
// 接入时只改 Verify 的实现（请求走 ST_EGRESS_BIZ_PROXY，与其他第三方一致）。

// DefaultTimeout 是单次查验的超时。
const DefaultTimeout = 8 * time.Second

// Config 是查验渠道配置（凭据文件优先于明文变量，与 docs/07 其他渠道同约定）。
type Config struct {
	Provider  string        // ST_INVOICE_VERIFY_PROVIDER
	Endpoint  string        // ST_INVOICE_VERIFY_ENDPOINT 接口地址（https://…）
	AppID     string        // ST_INVOICE_VERIFY_APP_ID 应用 ID / 账号
	AppSecret string        // ST_INVOICE_VERIFY_APP_SECRET 或 ST_INVOICE_VERIFY_APP_SECRET_FILE（文件优先）
	TaxID     string        // ST_INVOICE_VERIFY_TAX_ID 平台纳税人识别号（税务通道按查验方身份开通时要）
	Timeout   time.Duration // ST_INVOICE_VERIFY_TIMEOUT_MS，默认 8 秒
	Proxy     string        // ST_EGRESS_BIZ_PROXY
}

// LogValue 让 Config 打日志时不带密钥。
func (c Config) LogValue() slog.Value {
	secret := ""
	if c.AppSecret != "" {
		secret = "[已设置]"
	}
	return slog.GroupValue(slog.String("provider", c.Provider), slog.String("endpoint", c.Endpoint), slog.String("app_id", c.AppID),
		slog.String("app_secret", secret), slog.Duration("timeout", c.Timeout), slog.Bool("proxy", c.Proxy != ""))
}

// String 同样不带密钥。
func (c Config) String() string { return c.LogValue().String() }

// ConfigFromEnv 读配置；缺的、错的一次列全（不发请求）。Provider 为空时返回空配置、nil 错误（表示不接）。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	c := Config{Provider: strings.ToLower(get("ST_INVOICE_VERIFY_PROVIDER")), Endpoint: get("ST_INVOICE_VERIFY_ENDPOINT"),
		AppID: get("ST_INVOICE_VERIFY_APP_ID"), AppSecret: get("ST_INVOICE_VERIFY_APP_SECRET"), TaxID: get("ST_INVOICE_VERIFY_TAX_ID"),
		Proxy: get("ST_EGRESS_BIZ_PROXY"), Timeout: DefaultTimeout}
	if c.Provider == "" {
		return c, nil
	}
	var errs []error
	if c.Provider != "chinatax" && c.Provider != "vendor" {
		return c, fmt.Errorf("ST_INVOICE_VERIFY_PROVIDER=%q 不对，只能是 chinatax、vendor 或留空（不接）", c.Provider)
	}
	if f := get("ST_INVOICE_VERIFY_APP_SECRET_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("读 ST_INVOICE_VERIFY_APP_SECRET_FILE 失败：%w", err))
		} else {
			c.AppSecret = strings.TrimSpace(string(b))
		}
	}
	if !strings.HasPrefix(c.Endpoint, "https://") {
		errs = append(errs, errors.New("ST_INVOICE_VERIFY_ENDPOINT 必填，且必须是 https:// 地址"))
	}
	if c.AppID == "" {
		errs = append(errs, errors.New("缺少 ST_INVOICE_VERIFY_APP_ID"))
	}
	if c.AppSecret == "" {
		errs = append(errs, errors.New("缺少 ST_INVOICE_VERIFY_APP_SECRET（或 _FILE）"))
	}
	if c.Provider == "chinatax" && c.TaxID == "" {
		errs = append(errs, errors.New("chinatax 渠道缺少 ST_INVOICE_VERIFY_TAX_ID（平台纳税人识别号）"))
	}
	if ms := get("ST_INVOICE_VERIFY_TIMEOUT_MS"); ms != "" {
		var v int
		if _, err := fmt.Sscanf(ms, "%d", &v); err != nil || v < 1000 || v > 60000 {
			errs = append(errs, errors.New("ST_INVOICE_VERIFY_TIMEOUT_MS 取 1000～60000"))
		} else {
			c.Timeout = time.Duration(v) * time.Millisecond
		}
	}
	return c, errors.Join(errs...)
}

// New 按配置构造适配器；Provider 为空返回 Unconfigured。
func New(c Config) Verifier {
	switch c.Provider {
	case "chinatax":
		return &ChinaTax{cfg: c}
	case "vendor":
		return &Vendor{cfg: c}
	}
	return Unconfigured{}
}

// ChinaTax 是国家税务总局查验平台通道的配置位（未接入：不发请求）。
type ChinaTax struct{ cfg Config }

// Name 实现 Verifier。
func (*ChinaTax) Name() string { return "chinatax" }

// Verify 实现 Verifier：接入前一律服务不可用。
func (*ChinaTax) Verify(context.Context, Query) (Result, error) {
	return Result{Provider: "chinatax"}, Unavailable("税务查验通道尚未开通")
}

// Vendor 是第三方查验服务商的配置位（未接入：不发请求）。
type Vendor struct{ cfg Config }

// Name 实现 Verifier。
func (*Vendor) Name() string { return "vendor" }

// Verify 实现 Verifier：接入前一律服务不可用。
func (*Vendor) Verify(context.Context, Query) (Result, error) {
	return Result{Provider: "vendor"}, Unavailable("第三方发票查验服务尚未开通")
}
