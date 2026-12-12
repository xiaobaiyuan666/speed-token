// Package alioss 是阿里云 OSS 上的 storage.Store 实现（docs/07 第 2.2 节）。
//
// 只用 PutObject、GetObject、DeleteObject 三个对象级接口；桶级设置（私有、默认加密、
// 版本控制、生命周期、桶策略）由运维在控制台配好，程序不调任何 PutBucket*。
// 下载一律由服务端读出后经 file 模块鉴权返回，不签发直链，所以这里不提供签名 URL。
package alioss

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/storage"
)

// Env 读环境变量，装配层传 os.Getenv，测试传 map。
// 与 internal/platform/aliyun.Env 底层类型相同，可以直接互传。
type Env = func(key string) string

// 服务端加密方式，对应请求头 x-oss-server-side-encryption。
const (
	SSEAES256 = "AES256" // SSE-OSS：OSS 完全托管的 AES-256（默认，不需要 KMS 实例）
	SSEKMS    = "KMS"    // SSE-KMS：用 KMS 默认托管密钥（不指定 key-id）；以后接了云 KMS 可改用
)

// 默认值。
const (
	DefaultTimeout       = 30 * time.Second
	DefaultSpillBytes    = 8 << 20 // 超过 8 MB 的上传缓冲落临时文件
	DefaultMaxObject     = 1 << 30 // maxBytes<=0 时的兜底上限（1 GiB），远小于 PutObject 的 5 GB
	DefaultRetryAttempts = 3       // SDK 默认重试器的总尝试次数
)

// Config 是适配器配置。
type Config struct {
	Region   string // 例如 cn-hangzhou；V4 签名必填
	Endpoint string // 默认 oss-<Region>-internal.aliyuncs.com（内网，https）
	Bucket   string
	Prefix   string // 实际键 = Prefix + 业务键；可空，非空时必须以 / 结尾，例如 prod/
	SSE      string // AES256（默认）或 KMS

	AccessKeyID     string
	AccessKeySecret string

	// Proxy 是出站代理（ST_EGRESS_BIZ_PROXY）。显式设置，不读进程的 HTTPS_PROXY。
	Proxy string
	// Timeout 是单次操作（含 SDK 重试）的总时限；Open 时是拿到响应头的时限，读正文时作为空闲超时。
	Timeout time.Duration

	SpillBytes     int64  // 上传缓冲超过此值落临时文件
	TempDir        string // 临时文件目录，空为 os.TempDir()
	MaxObjectBytes int64  // maxBytes<=0 时的上限
	RetryAttempts  int    // SDK 重试的总尝试次数（含首次）

	// HTTPClient 非空时直接使用（测试或装配层统一构造的客户端），此时 Proxy 不生效。
	HTTPClient *http.Client

	retryBaseDelay time.Duration // 仅测试用，缩短重试退避
}

// ConfigFromEnv 从 ST_OSS_* 读配置：
// ST_OSS_REGION、ST_OSS_ENDPOINT、ST_OSS_BUCKET、ST_OSS_PREFIX、ST_OSS_SSE、ST_OSS_TIMEOUT_MS、
// ST_OSS_ACCESS_KEY_ID、ST_OSS_ACCESS_KEY_SECRET / ST_OSS_ACCESS_KEY_SECRET_FILE（两个都设时以文件为准）、
// ST_EGRESS_BIZ_PROXY。
func ConfigFromEnv(env Env) (Config, error) {
	if env == nil {
		return Config{}, errors.New("alioss: env 为空")
	}
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	cfg := Config{
		Region:      get("ST_OSS_REGION"),
		Endpoint:    get("ST_OSS_ENDPOINT"),
		Bucket:      get("ST_OSS_BUCKET"),
		Prefix:      get("ST_OSS_PREFIX"),
		SSE:         get("ST_OSS_SSE"),
		AccessKeyID: get("ST_OSS_ACCESS_KEY_ID"),
		Proxy:       get("ST_EGRESS_BIZ_PROXY"),
	}
	// 缺的、读不了的一次列全（读文件失败不提前返回）；都齐了再交给 normalize 做格式校验
	var errs []error
	var missing []string
	for _, kv := range [][2]string{{"ST_OSS_REGION", cfg.Region}, {"ST_OSS_BUCKET", cfg.Bucket}, {"ST_OSS_ACCESS_KEY_ID", cfg.AccessKeyID}} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if v := get("ST_OSS_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			errs = append(errs, fmt.Errorf("alioss: ST_OSS_TIMEOUT_MS 不是正整数: %q", v))
		} else {
			cfg.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	secret, err := readSecret(env, "ST_OSS_ACCESS_KEY_SECRET")
	if err != nil {
		errs = append(errs, err)
	} else if secret == "" {
		missing = append(missing, "ST_OSS_ACCESS_KEY_SECRET[_FILE]")
	}
	cfg.AccessKeySecret = secret
	if len(missing) > 0 {
		errs = append([]error{errors.New("alioss: 缺少 " + strings.Join(missing, "、"))}, errs...)
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, cfg.normalize()
}

// readSecret 读 NAME_FILE（优先）或 NAME。错误信息不含任何密钥内容。
func readSecret(env Env, name string) (string, error) {
	if p := strings.TrimSpace(env(name + "_FILE")); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("alioss: 读取 %s_FILE 失败: %w", name, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(env(name)), nil
}

// normalize 补默认值并校验。
func (c *Config) normalize() error {
	if c.Region == "" {
		return errors.New("alioss: 缺少 Region（ST_OSS_REGION）")
	}
	if c.Bucket == "" {
		return errors.New("alioss: 缺少 Bucket（ST_OSS_BUCKET）")
	}
	if c.Endpoint == "" {
		c.Endpoint = "oss-" + c.Region + "-internal.aliyuncs.com"
	}
	if c.AccessKeyID == "" || c.AccessKeySecret == "" {
		return errors.New("alioss: 缺少 AccessKey（ST_OSS_ACCESS_KEY_ID / ST_OSS_ACCESS_KEY_SECRET[_FILE]）")
	}
	if c.Prefix != "" {
		if !strings.HasSuffix(c.Prefix, "/") {
			return fmt.Errorf("alioss: 前缀必须以 / 结尾: %q", c.Prefix)
		}
		if err := storage.ValidKey(strings.TrimSuffix(c.Prefix, "/")); err != nil {
			return fmt.Errorf("alioss: 非法前缀 %q", c.Prefix)
		}
	}
	switch strings.ToUpper(c.SSE) {
	case "", SSEAES256:
		c.SSE = SSEAES256
	case SSEKMS:
		c.SSE = SSEKMS
	default:
		return fmt.Errorf("alioss: ST_OSS_SSE 只能是 AES256 或 KMS: %q", c.SSE)
	}
	if c.Proxy != "" {
		u, err := url.Parse(c.Proxy)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("alioss: 出站代理地址无效（ST_EGRESS_BIZ_PROXY）")
		}
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.SpillBytes <= 0 {
		c.SpillBytes = DefaultSpillBytes
	}
	if c.MaxObjectBytes <= 0 {
		c.MaxObjectBytes = DefaultMaxObject
	}
	if c.RetryAttempts <= 0 {
		c.RetryAttempts = DefaultRetryAttempts
	}
	return nil
}
