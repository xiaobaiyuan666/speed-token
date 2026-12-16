// Package alisms 是阿里云短信服务（dysmsapi 2017-05-25 SendSms）的验证码发送适配器，实现 auth.SMSSender。
//
// 设计见 docs/07 第 2.3 节。要点：
//   - 只调 SendSms，不自动重试（SendSms 没有幂等键，超时后可能已经发出）；
//   - 按 auth.CodePurpose 选模板，签名名称全局一个；
//   - 阿里云返回的业务码映射成 ErrRateLimited / ErrInvalidPhone / ErrConfig / ErrUnavailable；
//   - 手机号与验证码不进日志、不进错误文本（SDK 把它们放在 URL 查询串里，网络错误的 *url.Error 会带上整条 URL，这里一律去掉）。
package alisms

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/auth"
)

// DefaultEndpoint 是短信服务的公网接入点（短信没有 VPC 接入点，经 egress-biz 出公网）。
const DefaultEndpoint = "dysmsapi.aliyuncs.com"

// DefaultTimeout 是单次 SendSms 的总超时。
const DefaultTimeout = 5 * time.Second

// maxTimeout 防止配置写错（比如把毫秒当秒）让请求线程长时间挂住。
const maxTimeout = 30 * time.Second

// Purposes 是需要配模板的全部验证码用途。
var Purposes = []auth.CodePurpose{auth.PurposeRegister, auth.PurposeLogin, auth.PurposeReset, auth.PurposeBind}

// Config 是短信适配器配置。前半部分由 ConfigFromEnv 从 ST_* 变量读，后半部分只能由代码设置。
type Config struct {
	Endpoint        string                      // ST_SMS_ENDPOINT，host[:port]，默认 dysmsapi.aliyuncs.com
	SignName        string                      // ST_SMS_SIGN_NAME，审核通过的签名名称
	TemplateCode    string                      // ST_SMS_TEMPLATE_CODE，所有用途共用的模板
	TemplateCodes   map[auth.CodePurpose]string // ST_SMS_TEMPLATE_CODE_<PURPOSE>，按用途覆盖
	AccessKeyID     string                      // ST_SMS_ACCESS_KEY_ID
	AccessKeySecret string                      // ST_SMS_ACCESS_KEY_SECRET 或 ST_SMS_ACCESS_KEY_SECRET_FILE（文件优先）
	Timeout         time.Duration               // ST_SMS_TIMEOUT_MS，默认 5 秒
	Proxy           string                      // ST_EGRESS_BIZ_PROXY，出站代理（http://host:port），空表示直连

	// HTTPClient 非空时直接使用（测试注入 httptest 的客户端），忽略 Proxy。
	HTTPClient *http.Client
	// Logger 为空时用 slog.Default()。
	Logger *slog.Logger
}

// LogValue 让 Config 打日志时不带密钥。
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("endpoint", c.Endpoint),
		slog.String("sign_name", c.SignName),
		slog.String("access_key_id", c.AccessKeyID),
		slog.String("access_key_secret", redactedIfSet(c.AccessKeySecret)),
		slog.Duration("timeout", c.Timeout),
		slog.Bool("proxy", c.Proxy != ""),
	)
}

// String 同样不带密钥，防止 %v 打出来。
func (c Config) String() string {
	return fmt.Sprintf("alisms.Config{Endpoint:%s SignName:%s AccessKeyID:%s AccessKeySecret:%s Timeout:%s}",
		c.Endpoint, c.SignName, c.AccessKeyID, redactedIfSet(c.AccessKeySecret), c.Timeout)
}

func redactedIfSet(s string) string {
	if s == "" {
		return ""
	}
	return "[REDACTED]"
}

// ConfigFromEnv 从环境读取配置。env 一般是 os.Getenv；参数类型与 aliyun.Env 底层类型一致，可直接传 aliyun.Env。
// ST_SMS_PROVIDER 不为空且不是 aliyun 时返回错误（装配层应先按 provider 选适配器）。
func ConfigFromEnv(env func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	if p := get("ST_SMS_PROVIDER"); p != "" && p != "aliyun" {
		return Config{}, fmt.Errorf("alisms: ST_SMS_PROVIDER=%q 不是 aliyun", p)
	}
	cfg := Config{
		Endpoint:      get("ST_SMS_ENDPOINT"),
		SignName:      get("ST_SMS_SIGN_NAME"),
		TemplateCode:  get("ST_SMS_TEMPLATE_CODE"),
		TemplateCodes: map[auth.CodePurpose]string{},
		AccessKeyID:   get("ST_SMS_ACCESS_KEY_ID"),
		Proxy:         get("ST_EGRESS_BIZ_PROXY"),
		Timeout:       DefaultTimeout,
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	for _, p := range Purposes {
		if v := get("ST_SMS_TEMPLATE_CODE_" + strings.ToUpper(string(p))); v != "" {
			cfg.TemplateCodes[p] = v
		}
	}
	// 读文件、解析失败不提前返回：和 validate 的缺项一起报，运维一轮补齐
	var errs []error
	if v := get("ST_SMS_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			errs = append(errs, fmt.Errorf("alisms: ST_SMS_TIMEOUT_MS=%q 不是正整数", v))
		} else {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	// Secret：文件优先（docker secret），和 ST_EGRESS_SEAL_KEYS_FILE 同一口径。
	secretFileErr := false
	if f := get("ST_SMS_ACCESS_KEY_SECRET_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			// 只报文件路径，不带内容。
			errs = append(errs, fmt.Errorf("alisms: 读取 ST_SMS_ACCESS_KEY_SECRET_FILE 失败: %w", err))
			secretFileErr = true
		}
		cfg.AccessKeySecret = strings.TrimSpace(string(b))
	} else {
		cfg.AccessKeySecret = get("ST_SMS_ACCESS_KEY_SECRET")
	}
	if secretFileErr {
		// 已经单独报了读文件失败，validate 不再因 Secret 为空重复报「必填」（AccessKey ID 缺失照样报）。
		// 这个占位值不会流出去：errs 非空，下面一定返回空 Config。
		cfg.AccessKeySecret = "unreadable"
	}
	if err := cfg.validate(); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

var (
	templateCodeRe = regexp.MustCompile(`^SMS_[0-9]{1,20}$`)
	hostRe         = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)
)

// templateFor 返回某用途的模板 CODE。
func (c Config) templateFor(p auth.CodePurpose) string {
	if t := c.TemplateCodes[p]; t != "" {
		return t
	}
	// 复用通用验证码模板。只有分用途模板的部署沿用已配置的绑定验证模板。
	if c.TemplateCode == "" && (p == auth.PurposeKeyCreate || p == auth.PurposeNotifyEmail) {
		return c.TemplateCodes[auth.PurposeBind]
	}
	return c.TemplateCode
}

func (c Config) validate() error {
	var errs []error
	if !hostRe.MatchString(c.Endpoint) {
		errs = append(errs, fmt.Errorf("Endpoint %q 必须是 host[:port]，不带协议和路径", c.Endpoint))
	}
	if c.SignName == "" || len([]rune(c.SignName)) > 64 {
		errs = append(errs, errors.New("SignName 必填（审核通过的短信签名名称）"))
	}
	for _, p := range Purposes {
		t := c.templateFor(p)
		if t == "" {
			errs = append(errs, fmt.Errorf("用途 %s 没有模板（ST_SMS_TEMPLATE_CODE 或 ST_SMS_TEMPLATE_CODE_%s）", p, strings.ToUpper(string(p))))
		} else if !templateCodeRe.MatchString(t) {
			errs = append(errs, fmt.Errorf("用途 %s 的模板 CODE %q 格式不对（应为 SMS_ 加数字）", p, t))
		}
	}
	for p := range c.TemplateCodes {
		if !knownPurpose(p) {
			errs = append(errs, fmt.Errorf("未知用途 %q", p))
		}
	}
	if c.AccessKeyID == "" || c.AccessKeySecret == "" {
		errs = append(errs, errors.New("ST_SMS_ACCESS_KEY_ID 与 ST_SMS_ACCESS_KEY_SECRET[_FILE] 必填"))
	}
	if c.Timeout <= 0 || c.Timeout > maxTimeout {
		errs = append(errs, fmt.Errorf("Timeout %s 超出 (0, %s]", c.Timeout, maxTimeout))
	}
	if c.Proxy != "" && c.HTTPClient == nil {
		u, err := url.Parse(c.Proxy)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, errors.New("出站代理地址必须是 http(s)://host:port"))
		} else if _, _, err := net.SplitHostPort(u.Host); err != nil {
			errs = append(errs, errors.New("出站代理地址必须带端口"))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("alisms: 配置不完整: %w", errors.Join(errs...))
	}
	return nil
}

func knownPurpose(p auth.CodePurpose) bool {
	if p == auth.PurposeKeyCreate || p == auth.PurposeNotifyEmail {
		return true
	}
	for _, q := range Purposes {
		if q == p {
			return true
		}
	}
	return false
}

// CheckNoticeTemplate 拒绝把验证码模板误作通知模板。
func (c Config) CheckNoticeTemplate(t string) error {
	if !templateCodeRe.MatchString(t) {
		return fmt.Errorf("通知模板 CODE 应为 SMS_ 加数字")
	}
	if t == c.TemplateCode {
		return fmt.Errorf("通知模板不能与验证码模板相同")
	}
	for _, v := range c.TemplateCodes {
		if v == t {
			return fmt.Errorf("通知模板不能与验证码模板相同")
		}
	}
	return nil
}
