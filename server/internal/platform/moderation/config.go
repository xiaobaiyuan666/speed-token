package moderation

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 服务商取值（ST_MODERATION_PROVIDER）。
const (
	ProviderAliyun = "aliyun" // 阿里云 AI 安全护栏 MultiModalGuard（生产可选，配上才能在管理端开启）
	ProviderFake   = "fake"   // 开发假实现（生产 preflight 不允许）
	ProviderNone   = "none"   // 不接（一律 ErrNotConfigured；生产不配护栏即此值，照常启动、护栏只能关闭，preflight WARN）
)

// 默认服务名（MultiModalGuard Service）。
const (
	DefaultServiceInput  = "query_security_check"
	DefaultServiceOutput = "response_security_check"
)

// DefaultTimeout 是适配器单次请求的超时上限；实际每次检查的超时由调用方的 ctx 决定
// （content_safety_input_timeout_ms、content_safety_final_timeout_ms 设置项）。
const DefaultTimeout = 3 * time.Second

// Config 是审核服务配置（ST_MODERATION_*；部署见 docs/07）。AccessKey 复用 api 进程那一对（RAM 用户加内容安全权限）。
type Config struct {
	Provider        string        // ST_MODERATION_PROVIDER：aliyun / fake / none；空 = none
	Region          string        // ST_MODERATION_REGION，如 cn-shanghai
	Endpoint        string        // ST_MODERATION_ENDPOINT，只写主机名；空 = VPC 内网地址 green-cip-vpc.<地域>.aliyuncs.com
	ServiceInput    string        // ST_MODERATION_SERVICE_INPUT，默认 query_security_check
	ServiceOutput   string        // ST_MODERATION_SERVICE_OUTPUT，默认 response_security_check
	AccessKeyID     string        // ST_MODERATION_ACCESS_KEY_ID
	AccessKeySecret string        // ST_MODERATION_ACCESS_KEY_SECRET 或 ST_MODERATION_ACCESS_KEY_SECRET_FILE（文件优先）
	Timeout         time.Duration // ST_MODERATION_TIMEOUT_MS（200～10000），默认 3 秒
	Proxy           string        // ST_EGRESS_BIZ_PROXY（出站代理，与其他第三方一致）
}

// LogValue 让 Config 打日志时不带密钥。
func (c Config) LogValue() slog.Value {
	secret := ""
	if c.AccessKeySecret != "" {
		secret = "[REDACTED]"
	}
	return slog.GroupValue(slog.String("provider", c.Provider), slog.String("region", c.Region), slog.String("endpoint", c.Host()),
		slog.String("service_input", c.ServiceInput), slog.String("service_output", c.ServiceOutput),
		slog.String("access_key_id", c.AccessKeyID), slog.String("access_key_secret", secret),
		slog.Duration("timeout", c.Timeout), slog.Bool("proxy", c.Proxy != ""))
}

// String 同样不带密钥。
func (c Config) String() string { return c.LogValue().String() }

// Host 返回实际请求的主机名：配了 Endpoint 用它，否则用地域的 VPC 内网地址。
func (c Config) Host() string {
	if c.Endpoint != "" {
		return c.Endpoint
	}
	if c.Region == "" {
		return ""
	}
	return "green-cip-vpc." + c.Region + ".aliyuncs.com"
}

// Service 返回方向对应的服务名。
func (c Config) Service(d Direction) string {
	if d == DirOutput {
		return c.ServiceOutput
	}
	return c.ServiceInput
}

var (
	hostRe   = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)
	regionRe = regexp.MustCompile(`^[a-z]{2}-[a-z0-9-]+$`)
	svcRe    = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

// ConfigFromEnv 读 ST_MODERATION_*；缺的、错的一次列全（不发请求）。env 一般传 os.Getenv，测试传 map。
// Provider 为空按 none。是否允许 fake / none 由装配层按环境判断（生产只允许 aliyun 或不配，不允许 fake）。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	c := Config{
		Provider: strings.ToLower(get("ST_MODERATION_PROVIDER")), Region: get("ST_MODERATION_REGION"), Endpoint: get("ST_MODERATION_ENDPOINT"),
		ServiceInput: get("ST_MODERATION_SERVICE_INPUT"), ServiceOutput: get("ST_MODERATION_SERVICE_OUTPUT"),
		AccessKeyID: get("ST_MODERATION_ACCESS_KEY_ID"), AccessKeySecret: get("ST_MODERATION_ACCESS_KEY_SECRET"),
		Timeout: DefaultTimeout, Proxy: get("ST_EGRESS_BIZ_PROXY"),
	}
	if c.Provider == "" {
		c.Provider = ProviderNone
	}
	if c.ServiceInput == "" {
		c.ServiceInput = DefaultServiceInput
	}
	if c.ServiceOutput == "" {
		c.ServiceOutput = DefaultServiceOutput
	}
	var errs []error
	switch c.Provider {
	case ProviderNone, ProviderFake:
		return c, nil
	case ProviderAliyun:
	default:
		return c, fmt.Errorf("ST_MODERATION_PROVIDER=%q 不对，只能是 aliyun、fake 或 none", c.Provider)
	}
	if f := get("ST_MODERATION_ACCESS_KEY_SECRET_FILE"); f != "" {
		if b, err := os.ReadFile(f); err != nil {
			errs = append(errs, fmt.Errorf("读 ST_MODERATION_ACCESS_KEY_SECRET_FILE 失败：%w", err))
		} else if c.AccessKeySecret = strings.TrimSpace(string(b)); c.AccessKeySecret == "" {
			errs = append(errs, errors.New("ST_MODERATION_ACCESS_KEY_SECRET_FILE 指向的文件是空的"))
		}
	} else if c.AccessKeySecret == "" {
		errs = append(errs, errors.New("缺少 ST_MODERATION_ACCESS_KEY_SECRET（或 _FILE）"))
	}
	if c.AccessKeyID == "" {
		errs = append(errs, errors.New("缺少 ST_MODERATION_ACCESS_KEY_ID"))
	}
	if !regionRe.MatchString(c.Region) {
		errs = append(errs, errors.New("ST_MODERATION_REGION 必填，如 cn-shanghai"))
	}
	if c.Endpoint != "" && !hostRe.MatchString(c.Endpoint) {
		errs = append(errs, errors.New("ST_MODERATION_ENDPOINT 只写主机名（如 green-cip-vpc.cn-shanghai.aliyuncs.com），不带 https://；留空用 VPC 内网地址"))
	}
	if !svcRe.MatchString(c.ServiceInput) || !svcRe.MatchString(c.ServiceOutput) {
		errs = append(errs, errors.New("ST_MODERATION_SERVICE_INPUT / _OUTPUT 只能是小写字母、数字、下划线"))
	}
	if ms := get("ST_MODERATION_TIMEOUT_MS"); ms != "" {
		if v, err := strconv.Atoi(ms); err != nil || v < 200 || v > 10000 {
			errs = append(errs, errors.New("ST_MODERATION_TIMEOUT_MS 取 200～10000"))
		} else {
			c.Timeout = time.Duration(v) * time.Millisecond
		}
	}
	return c, errors.Join(errs...)
}

// ---- 构造 ----

// Factory 按配置构造某个服务商的适配器。
type Factory func(Config) (Checker, error)

var (
	regMu     sync.Mutex
	factories = map[string]Factory{}
)

// Register 登记服务商适配器（适配器子包在 init 里调用，如 aliguard：Register(ProviderAliyun, New)）。重复登记 panic。
func Register(provider string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := factories[provider]; dup {
		panic("moderation: 重复登记服务商 " + provider)
	}
	factories[provider] = f
}

// ErrProviderNotLinked 表示配置了服务商，但它的适配器没有编进程序（装配层少了 import _ ".../moderation/<适配器>"）。
var ErrProviderNotLinked = errors.New("moderation: 服务商适配器没有编进程序")

// New 按配置构造 Checker：none → Unconfigured；fake → 新的 Fake；其余按 Register 登记的适配器构造。
// 适配器没登记时返回 Unconfigured 与 ErrProviderNotLinked（装配层据此启动失败或告警）。
func New(c Config) (Checker, error) {
	switch c.Provider {
	case "", ProviderNone:
		return Unconfigured{}, nil
	case ProviderFake:
		return NewFake(), nil
	}
	regMu.Lock()
	f := factories[c.Provider]
	regMu.Unlock()
	if f == nil {
		return Unconfigured{}, fmt.Errorf("%w：%s", ErrProviderNotLinked, c.Provider)
	}
	return f(c)
}
