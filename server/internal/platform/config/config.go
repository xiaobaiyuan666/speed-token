// Package config 从环境变量读取全部进程配置。
//
// ST_ENV 只接受 dev、test、prod（去首尾空白、不区分大小写；未设置视为 dev），其他值 Load 直接报错，
// 避免 production、staging、"prod " 之类的写法被当成开发环境而放开固定验证码、mockpay、本地 KMS 等替身。
//
// 开发环境（ST_ENV 为 dev 或 test）启动时先加载 .env 文件（默认 server/.env，可用 ST_ENV_FILE 指定），
// 已存在的环境变量不会被 .env 覆盖。生产环境不读 .env，全部由部署注入。
//
// 本地开发可用的主要配置项见 server/.env.example。
package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config 是全部进程共享的配置。不同进程只取自己需要的部分；
// 密钥类字段按进程权限分配，由 cmd 在启动时对不该持有的进程清空。
type Config struct {
	Env      string // dev | test | prod
	NodeID   int    // ID 生成器的节点号，0–1023；未设置时随机
	LogLevel string

	HTTPAddr     string // api 进程监听地址，业务与推理接口
	InternalAddr string // /internal/* 的独立监听地址；为空时挂在 HTTPAddr 上（仅开发环境）
	HealthAddr   string // ST_HEALTH_ADDR worker / probe / egress 的 /healthz 与 /metrics，默认只绑回环 127.0.0.1:8090，设为空串则不开
	MetricsAddr  string // ST_METRICS_ADDR worker / probe / egress 只出 /metrics 的第二个监听（生产绑 engine 网段固定 IP 给 Prometheus），默认不开

	DBURL    string // ST_DB_URL 业务库
	RedisURL string // ST_REDIS_URL 业务缓存

	EngineBaseURL        string // ST_ENGINE_BASE_URL LiteLLM 地址
	EngineMasterKey      string // ST_ENGINE_MASTER_KEY 只给 worker
	EngineCallbackToken  string // ST_ENGINE_CALLBACK_TOKEN 用量回调共享密钥
	EngineCallbackHeader string // ST_ENGINE_CALLBACK_HEADER 回调密钥所在请求头（小写），默认 x-st-callback-secret
	EngineSpendLogDSN    string // ST_ENGINE_SPENDLOG_DSN LiteLLM 库只读连接串
	VerifyInternalKey    string // ST_VERIFY_INTERNAL_KEY 内部验真 Key，只给 probe

	MasterKey         string // ST_MASTER_KEY 开发环境本地主密钥（base64，32 字节）；生产用 KMS
	MasterKeyVersion  string // ST_MASTER_KEY_VERSION 当前主密钥版本
	MasterKeyPrevious string // ST_MASTER_KEY_PREVIOUS 旧版本主密钥，格式 ver:base64[,ver:base64]
	HashPepper        string // ST_HASH_PEPPER 证件号、账户号查重哈希用的 HMAC 密钥

	EgressUpstreamProxy string // ST_EGRESS_UPSTREAM_PROXY
	EgressBizProxy      string // ST_EGRESS_BIZ_PROXY
	EgressPublicIPs     string // ST_EGRESS_PUBLIC_IPS

	// 卖家出站代理（egress 反向代理模式）
	EgressSealPublic        string // ST_EGRESS_SEAL_PUBLIC egress 封装公钥 kid:base64（api 封装代理配置用；私钥只在 egress）
	EgressReverseBaseEngine string // ST_EGRESS_REVERSE_BASE_ENGINE LiteLLM 访问 egress 反代的地址（写进 deployment 的 api_base），开发 http://egress:4751
	EgressReverseBaseLocal  string // ST_EGRESS_REVERSE_BASE_LOCAL probe / worker 的 Go 客户端访问 egress 反代的地址，开发 http://127.0.0.1:14751
	PlatformIngressIPs      string // ST_PLATFORM_INGRESS_IPS 平台入口 / 负载均衡 IP（逗号分隔，可空），代理地址、上游地址都不能指向它们
	PlatformHostnamesRaw    string // ST_PLATFORM_HOSTNAMES 平台自己的其他域名（逗号分隔，可空），上游地址不能用
	DevProxyHosts           string // ST_DEV_PROXY_HOSTS 开发假代理主机（如 devproxy），只在非生产生效

	GatewayTMax         time.Duration // ST_GATEWAY_T_MAX_SECONDS，默认 600
	GatewayMaxBodyMB    int           // ST_GATEWAY_MAX_BODY_MB，默认 4
	BudgetSyncThreshold int64         // ST_BUDGET_SYNC_THRESHOLD 微元，默认 10,000
	MeterSamplePPM      int           // ST_METER_SAMPLE_PPM，默认 20,000
	MeterMaxOutputBytes int           // ST_METER_MAX_OUTPUT_BYTES，默认 1MB
	MarketRefresh       time.Duration // ST_MARKET_REFRESH_SECONDS，默认 60
	// RegisterEngineWait 是 ST_REGISTER_ENGINE_WAIT_MS：注册接口提交后最多等 worker 把引擎开户（user.create）做完多久，默认 3000，上限 10000；
	// 0 不等。api 没有引擎 master key，开户仍由 worker 执行，超时照旧异步（避免新买家首调撞上「引擎 Key 未就绪」503）。
	RegisterEngineWait time.Duration
	// TrustedProxies 是 ST_TRUSTED_PROXIES：可信反向代理（边界层 Nginx）的 IP 或 CIDR，逗号分隔。
	// 只有直连方在其中时才读 X-Real-IP 作为客户端 IP（X-Forwarded-For 一律不读）；留空 = 本机与内网地址（原默认）。
	TrustedProxies string
	// ModulesOff 是 ST_MODULES_OFF：启动级模块开关，逗号分隔的业务模块名（如 procurement,bankfile,accounting；名字同 wiring 的 modules）。
	// 只让 worker / probe 启动时不注册这些模块的定时任务（并打日志）；接口、菜单（系统设置 admin_modules）、引擎同步任务都不受影响。
	// Load 时已去空白、转小写、去重；空 = 全部照常。
	ModulesOff    []string
	PublicAPIBase string // ST_PUBLIC_API_BASE 对外推理接入地址（如 https://api.example.com，不带 /v1）；空则按请求 Host 推出

	CookieSecure     bool          // ST_COOKIE_SECURE，生产默认 true
	UserSessionTTL   time.Duration // ST_USER_SESSION_TTL_HOURS，默认 720（30 天，绝对时长）
	UserSessionIdle  time.Duration // ST_USER_SESSION_IDLE_HOURS，默认 168（7 天）
	StaffSessionTTL  time.Duration // ST_STAFF_SESSION_TTL_HOURS，默认 12
	StaffSessionIdle time.Duration // ST_STAFF_SESSION_IDLE_MINUTES，默认 30
	DevSMSCode       string        // ST_DEV_SMS_CODE 开发环境固定验证码，默认 000000；生产忽略
	// SMSGlobalDailyMax 是全平台验证码短信每日总条数上限（ST_SMS_GLOBAL_DAILY_MAX，默认 20000，0 不限；开发环境不生效）。
	// 防换 IP 刷随机号码造成的短信费用与发送信誉损失。
	SMSGlobalDailyMax int64

	SeedAdminPassword string // ST_SEED_ADMIN_PASSWORD seed 子命令建超管账号用

	FileDir string // ST_FILE_DIR 开发环境对象存储替身的本地目录，默认 server/var/files（生产用阿里云 OSS，不读它）
}

// 合法的 ST_ENV 取值。
const (
	EnvDev  = "dev"
	EnvTest = "test"
	EnvProd = "prod"
)

// IsDev 表示开发或测试环境。白名单判断：Env 为空或任何未知值都按生产处理（失败即关闭）。
func (c *Config) IsDev() bool { return c.Env == EnvDev || c.Env == EnvTest }

// PlatformIPList 是「平台自己」的公网 IP（逗号分隔）：出口 ST_EGRESS_PUBLIC_IPS 加入口 / 负载均衡 ST_PLATFORM_INGRESS_IPS。
// 上游地址、验真直连、egress CONNECT 都按这一份判「指向平台自己」，
// 不能只看出口 IP（入口走 SLB / EIP 时与出口不同，卖家可把平台自己的 API 当上游、形成回环转卖）。
func (c *Config) PlatformIPList() string {
	return strings.Trim(strings.TrimSpace(c.EgressPublicIPs)+","+strings.TrimSpace(c.PlatformIngressIPs), ",")
}

// PlatformHostnames 是平台自己的域名（小写）：ST_PUBLIC_API_BASE 的主机名（生产 = ST_DOMAIN_API）加 ST_PLATFORM_HOSTNAMES
// （逗号分隔，可填主站、管理端域名）。上游地址按名字拒绝它们，入口 IP 没配也挡得住回环。
func (c *Config) PlatformHostnames() []string {
	var out []string
	add := func(h string) {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	if u, err := url.Parse(c.PublicAPIBase); err == nil && c.PublicAPIBase != "" {
		add(u.Hostname())
	}
	for _, h := range strings.Split(c.PlatformHostnamesRaw, ",") {
		add(h)
	}
	return out
}

// DevFlag 读一个开发开关（如 ST_DEV_SKIP_TOTP）：只有在开发 / 测试环境且变量值为 "1" 时才为 true；
// 生产环境一律 false。各模块的开发放宽项应经它读取，而不是自己判断环境。
func (c *Config) DevFlag(name string) bool {
	return c.IsDev() && strings.TrimSpace(os.Getenv(name)) == "1"
}

// DevRelaxations 列出当前生效的开发放宽项，供启动日志醒目打出；生产环境返回 nil。
func (c *Config) DevRelaxations() []string {
	if !c.IsDev() {
		return nil
	}
	out := []string{
		"ST_ENV=" + c.Env + "：本地主密钥 LocalKMS、已加载 .env",
		"固定手机验证码（ST_DEV_SMS_CODE），任何手机号可用该码登录或重置密码",
		"mockpay 支付页与回调已注册",
		"上架地址开发白名单生效（ST_DEV_UPSTREAM_HOSTS，未设置时默认放行 mockupstream:9100）",
	}
	if c.DevFlag("ST_DEV_SKIP_TOTP") {
		out = append(out, "ST_DEV_SKIP_TOTP=1：后台登录跳过两步验证")
	}
	if c.DevFlag("ST_DEV_ALLOW_FAKE_IP") {
		out = append(out, "ST_DEV_ALLOW_FAKE_IP=1：上游地址允许解析到 198.18.0.0/15（开发机代理工具的 fake-IP DNS）")
	}
	if strings.TrimSpace(c.DevProxyHosts) != "" {
		out = append(out, "ST_DEV_PROXY_HOSTS="+c.DevProxyHosts+"：这些卖家出站代理主机跳过域名与网段检查（开发假代理）")
	}
	return out
}

// normalizeEnv 规范化并校验 ST_ENV；空串视为 dev。
func normalizeEnv(v string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(v))
	switch e {
	case "":
		return EnvDev, nil
	case EnvDev, EnvTest, EnvProd:
		return e, nil
	}
	return "", fmt.Errorf("ST_ENV=%q 不合法，只接受 dev、test、prod", v)
}

// Load 读取配置。开发环境会先加载 .env。
func Load() (*Config, error) {
	env, err := normalizeEnv(os.Getenv("ST_ENV"))
	if err != nil {
		return nil, err
	}
	serverDir := ""
	if found := findDotEnv(); found != "" {
		serverDir = found[:strings.LastIndex(found, "/")]
	}
	if env != EnvProd {
		path := os.Getenv("ST_ENV_FILE")
		if path == "" {
			path = findDotEnv()
		}
		if path != "" {
			if err := LoadDotEnv(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		// .env 里可能写了 ST_ENV
		if env, err = normalizeEnv(os.Getenv("ST_ENV")); err != nil {
			return nil, err
		}
	}

	g := getter{}
	c := &Config{
		Env:      env,
		NodeID:   g.int("ST_NODE_ID", -1),
		LogLevel: g.str("ST_LOG_LEVEL", "info"),

		HTTPAddr:     g.str("ST_HTTP_ADDR", "127.0.0.1:18080"),
		InternalAddr: g.str("ST_INTERNAL_ADDR", ""),
		HealthAddr:   g.str("ST_HEALTH_ADDR", "127.0.0.1:8090"),
		MetricsAddr:  g.str("ST_METRICS_ADDR", ""),

		DBURL:    g.str("ST_DB_URL", ""),
		RedisURL: g.str("ST_REDIS_URL", "redis://127.0.0.1:16379/0"),

		EngineBaseURL:        strings.TrimRight(g.str("ST_ENGINE_BASE_URL", "http://127.0.0.1:14000"), "/"),
		EngineMasterKey:      g.str("ST_ENGINE_MASTER_KEY", ""),
		EngineCallbackToken:  g.str("ST_ENGINE_CALLBACK_TOKEN", ""),
		EngineCallbackHeader: strings.ToLower(g.str("ST_ENGINE_CALLBACK_HEADER", "x-st-callback-secret")),
		EngineSpendLogDSN:    g.str("ST_ENGINE_SPENDLOG_DSN", ""),
		VerifyInternalKey:    g.str("ST_VERIFY_INTERNAL_KEY", ""),

		MasterKey:         g.str("ST_MASTER_KEY", ""),
		MasterKeyVersion:  g.str("ST_MASTER_KEY_VERSION", "local-1"),
		MasterKeyPrevious: g.str("ST_MASTER_KEY_PREVIOUS", ""),
		HashPepper:        g.str("ST_HASH_PEPPER", ""),

		EgressUpstreamProxy: g.str("ST_EGRESS_UPSTREAM_PROXY", ""),
		EgressBizProxy:      g.str("ST_EGRESS_BIZ_PROXY", ""),
		EgressPublicIPs:     g.str("ST_EGRESS_PUBLIC_IPS", ""),

		EgressSealPublic:        g.str("ST_EGRESS_SEAL_PUBLIC", ""),
		EgressReverseBaseEngine: strings.TrimRight(g.str("ST_EGRESS_REVERSE_BASE_ENGINE", ""), "/"),
		EgressReverseBaseLocal:  strings.TrimRight(g.str("ST_EGRESS_REVERSE_BASE_LOCAL", ""), "/"),
		PlatformIngressIPs:      g.str("ST_PLATFORM_INGRESS_IPS", ""),
		PlatformHostnamesRaw:    g.str("ST_PLATFORM_HOSTNAMES", ""),
		DevProxyHosts:           g.str("ST_DEV_PROXY_HOSTS", ""),

		GatewayTMax:         time.Duration(g.int("ST_GATEWAY_T_MAX_SECONDS", 600)) * time.Second,
		GatewayMaxBodyMB:    g.int("ST_GATEWAY_MAX_BODY_MB", 4),
		BudgetSyncThreshold: int64(g.int("ST_BUDGET_SYNC_THRESHOLD", 10_000)),
		MeterSamplePPM:      g.int("ST_METER_SAMPLE_PPM", 20_000),
		MeterMaxOutputBytes: g.int("ST_METER_MAX_OUTPUT_BYTES", 1<<20),
		MarketRefresh:       time.Duration(g.int("ST_MARKET_REFRESH_SECONDS", 60)) * time.Second,
		RegisterEngineWait:  time.Duration(min(max(g.int("ST_REGISTER_ENGINE_WAIT_MS", 3000), 0), 10_000)) * time.Millisecond,
		PublicAPIBase:       strings.TrimRight(g.str("ST_PUBLIC_API_BASE", ""), "/"),
		TrustedProxies:      g.str("ST_TRUSTED_PROXIES", ""),
		ModulesOff:          splitModules(g.str("ST_MODULES_OFF", "")),

		CookieSecure:      g.bool("ST_COOKIE_SECURE", env == EnvProd),
		UserSessionTTL:    time.Duration(g.int("ST_USER_SESSION_TTL_HOURS", 720)) * time.Hour,
		UserSessionIdle:   time.Duration(g.int("ST_USER_SESSION_IDLE_HOURS", 168)) * time.Hour,
		StaffSessionTTL:   time.Duration(g.int("ST_STAFF_SESSION_TTL_HOURS", 12)) * time.Hour,
		StaffSessionIdle:  time.Duration(g.int("ST_STAFF_SESSION_IDLE_MINUTES", 30)) * time.Minute,
		DevSMSCode:        g.str("ST_DEV_SMS_CODE", "000000"),
		SMSGlobalDailyMax: int64(g.int("ST_SMS_GLOBAL_DAILY_MAX", 20000)),

		SeedAdminPassword: g.str("ST_SEED_ADMIN_PASSWORD", ""),

		FileDir: g.str("ST_FILE_DIR", defaultFileDir(serverDir)),
	}
	if _, err := c.TrustedProxyPrefixes(); err != nil {
		g.errs = append(g.errs, err)
	}
	for _, m := range c.ModulesOff {
		if !validModuleName(m) {
			g.errs = append(g.errs, fmt.Errorf("ST_MODULES_OFF 里的 %q 不是合法的模块名（小写字母、数字、下划线）", m))
		}
	}
	if len(g.errs) > 0 {
		return nil, errors.Join(g.errs...)
	}
	if !c.IsDev() {
		c.DevSMSCode = ""    // 生产不使用固定验证码
		c.DevProxyHosts = "" // 开发假代理白名单只在非生产生效
	}
	return c, nil
}

// splitModules 解析 ST_MODULES_OFF：逗号分隔，去空白、转小写、去重，保持原顺序。
func splitModules(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" || seen[part] {
			continue
		}
		seen[part] = true
		out = append(out, part)
	}
	return out
}

func validModuleName(s string) bool {
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return s != ""
}

func defaultFileDir(serverDir string) string {
	if serverDir == "" {
		return "var/files"
	}
	return serverDir + "/var/files"
}

// TrustedProxyPrefixes 解析 ST_TRUSTED_PROXIES（IP 或 CIDR，逗号分隔；主机位清零，IPv4 映射的 IPv6 折回 IPv4）。空串返回 nil。
func (c *Config) TrustedProxyPrefixes() ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(c.TrustedProxies, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(part, "/") {
			pp, err := netip.ParsePrefix(part)
			if err != nil {
				return nil, fmt.Errorf("ST_TRUSTED_PROXIES 里的 %q 不是合法的 CIDR", part)
			}
			p = pp
		} else {
			a, err := netip.ParseAddr(part)
			if err != nil {
				return nil, fmt.Errorf("ST_TRUSTED_PROXIES 里的 %q 不是合法的 IP", part)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("ST_TRUSTED_PROXIES 不能包含 %q（等于信任所有来源，X-Real-IP 可被任意伪造）", part)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// Require 检查给定字段非空，用于各子命令声明自己的硬依赖。
func (c *Config) Require(pairs ...string) error {
	var errs []error
	for i := 0; i+1 < len(pairs); i += 2 {
		if strings.TrimSpace(pairs[i+1]) == "" {
			errs = append(errs, fmt.Errorf("缺少环境变量 %s", pairs[i]))
		}
	}
	return errors.Join(errs...)
}

type getter struct{ errs []error }

func (g *getter) str(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func (g *getter) int(k string, def int) int {
	v, ok := os.LookupEnv(k)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		g.errs = append(g.errs, fmt.Errorf("%s 不是整数: %q", k, v))
		return def
	}
	return n
}

func (g *getter) bool(k string, def bool) bool {
	v, ok := os.LookupEnv(k)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		g.errs = append(g.errs, fmt.Errorf("%s 不是布尔值: %q", k, v))
		return def
	}
	return b
}

// findDotEnv 从当前目录向上找 .env，最多 3 层（兼容在 server/ 或 server/cmd/... 下运行）。
func findDotEnv() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for i := 0; i < 4; i++ {
		// 只认带 go.mod 的 server 目录里的 .env，避免误读别的项目的 .env
		if fileExists(dir+"/go.mod") && fileExists(dir+"/.env") {
			return dir + "/.env"
		}
		parent := dir[:max(strings.LastIndex(dir, "/"), 0)]
		if parent == "" || parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// LoadDotEnv 解析 KEY=VALUE 文件写入进程环境；已存在的变量不覆盖。
// 支持 # 注释、export 前缀、成对的单双引号。
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		s = strings.TrimPrefix(s, "export ")
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return fmt.Errorf("%s:%d: 缺少 =", path, line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			if err := os.Setenv(k, v); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}
