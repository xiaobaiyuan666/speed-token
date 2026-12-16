package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/redisx"
)

// CodePurpose 是验证码用途，不同用途互不通用。
type CodePurpose string

const (
	PurposeRegister    CodePurpose = "register"
	PurposeLogin       CodePurpose = "login"
	PurposeReset       CodePurpose = "reset"
	PurposeBind        CodePurpose = "bind"
	PurposeKeyCreate   CodePurpose = "verify_key"
	PurposeNotifyEmail CodePurpose = "verify_email"
)

// SMSSender 发送短信验证码。生产环境是阿里云短信（auth/alisms，经业务出站代理）。
// 返回的错误能 errors.As 成 *httpx.Error 时，Codes 原样透出（如 429「发送太频繁」、400「手机号不对」），否则一律 503。
type SMSSender interface {
	SendCode(ctx context.Context, phone, code string, purpose CodePurpose) error
}

// Codes 管理手机验证码：限频、5 分钟有效、最多试 5 次、用后即焚。
// 限频：同一号码同一用途 60 秒冷却，每个号码每天 10 条；生产另按自然小时每个号码 5 条（与阿里云验证码短信默认的
// 1/5/10 规则对齐），超了在本地就拒绝，不再白发一次请求被平台拒。
// 开发环境（dev=true）不发短信，固定验证码（默认 000000）并打印日志，不做小时限制（行为与接入前相同）。
type Codes struct {
	rdb     *redis.Client
	dev     bool
	devCode string
	sender  SMSSender
	log     *slog.Logger

	TTL         time.Duration
	Cooldown    time.Duration
	DailyMax    int64
	HourlyMax   int64 // 生产每个号码每自然小时（东八区）最多发几条；<=0 不限。开发环境不生效
	MaxAttempts int64
	// GlobalDailyMax 是全平台每自然日（东八区）验证码短信总条数上限（ST_SMS_GLOBAL_DAILY_MAX，<=0 不限；开发环境不生效）。
	// 发码接口公开、没有人机验证，按号码、按 IP 的限频挡不住换 IP 刷随机号码（短信轰炸 / 刷量），
	// 到量即拒绝并计 st_sms_code_budget_total{result="rejected"}，到 80% 起每次打错误日志，供告警。
	GlobalDailyMax int64
}

// st_sms_code_budget_total：全平台验证码短信日预算。
// result = warn（已用到 80% 以上仍放行）、rejected（超过上限被拒）。
var codeBudgetTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "st_sms_code_budget_total",
	Help: "全平台验证码短信日预算：warn 为已用到 80% 以上仍放行的次数，rejected 为超过上限被拒的次数。",
}, []string{"result"})

// CodeCollectors 返回验证码相关指标（api 注册）。
func CodeCollectors() []prometheus.Collector { return []prometheus.Collector{codeBudgetTotal} }

// NewCodes 创建验证码服务。
func NewCodes(rdb *redis.Client, dev bool, devCode string, sender SMSSender, log *slog.Logger) *Codes {
	if devCode == "" {
		devCode = "000000"
	}
	return &Codes{rdb: rdb, dev: dev, devCode: devCode, sender: sender, log: log,
		TTL: 5 * time.Minute, Cooldown: 60 * time.Second, DailyMax: 10, HourlyMax: 5, MaxAttempts: 5}
}

func codeKey(p CodePurpose, phone string) string { return redisx.Key("auth", "code", string(p), phone) }

// 敏感操作的短信验证码只对当前登录会话和本次用途有效，手机号限频仍跨会话共享。
func scopedCodeKey(ctx context.Context, p CodePurpose, phone string) string {
	k := codeKey(p, phone)
	if p == PurposeKeyCreate || p == PurposeNotifyEmail {
		if session := UserSession(ctx); session != nil {
			return k + ":" + session.hash
		}
	}
	return k
}

// SMSUnavailableMessage 是没接短信时发码的提示（web errors.ts 的 sms_unavailable 同文）。
const SMSUnavailableMessage = "短信服务暂不可用，无法注册或使用验证码登录"

// ErrSMSUnavailable 是没接短信时 Send 返回的错误（503 sms_unavailable）。
var ErrSMSUnavailable = httpx.E(httpx.CodeSMSUnavailable, SMSUnavailableMessage)

// Available 表示能发验证码：开发环境（固定验证码）或生产配了短信发送器。生产没接短信时为 false，
// 注册页、登录页据此（GET /api/auth/sms-status）直接提示，不用等点了「获取验证码」才报错。
// 发送器实现了 Available() bool（后台配置的短信，随时可能打开或关闭）时以它为准。
func (c *Codes) Available() bool {
	if c == nil {
		return false
	}
	if c.dev {
		return true
	}
	if c.sender == nil {
		return false
	}
	if a, ok := c.sender.(interface{ Available() bool }); ok {
		return a.Available()
	}
	return true
}

// Send 生成并发送验证码。phone 应已经过 NormalizePhone。
// 生产没接短信时在占冷却、计次数之前就返回 ErrSMSUnavailable（不白占用户的发送次数）。
func (c *Codes) Send(ctx context.Context, phone string, purpose CodePurpose) error {
	if !c.Available() {
		return ErrSMSUnavailable
	}
	ok, err := c.rdb.SetNX(ctx, redisx.Key("auth", "code_cd", string(purpose), phone), 1, c.Cooldown).Result()
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
	}
	if !ok {
		return httpx.E(httpx.CodeTooManyRequests, "发送太频繁，请稍后再试")
	}
	cst := time.Now().In(time.FixedZone("CST", 8*3600))
	day := cst.Format("20060102")
	n, err := redisx.CountWindow(ctx, c.rdb, redisx.Key("auth", "code_day", day, phone), 25*time.Hour)
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
	}
	if n > c.DailyMax {
		return httpx.E(httpx.CodeTooManyRequests, "今日验证码次数已用完")
	}
	if !c.dev && c.HourlyMax > 0 {
		h, err := redisx.CountWindow(ctx, c.rdb, redisx.Key("auth", "code_hour", cst.Format("2006010215"), phone), 65*time.Minute)
		if err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
		}
		if h > c.HourlyMax {
			return httpx.E(httpx.CodeTooManyRequests, "发送太频繁，请稍后再试")
		}
	}

	if !c.dev && c.GlobalDailyMax > 0 {
		g, err := redisx.CountWindow(ctx, c.rdb, redisx.Key("auth", "code_global_day", day), 25*time.Hour)
		if err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
		}
		if g > c.GlobalDailyMax {
			codeBudgetTotal.WithLabelValues("rejected").Inc()
			if c.log != nil {
				c.log.Error("验证码短信已达全平台当日上限，拒绝发送", "limit", c.GlobalDailyMax, "count", g)
			}
			return httpx.E(httpx.CodeUnavailable, "短信验证码发送量已达今日上限，请稍后再试或联系客服")
		}
		if g*5 >= c.GlobalDailyMax*4 {
			codeBudgetTotal.WithLabelValues("warn").Inc()
			if c.log != nil {
				c.log.Error("验证码短信用量已超过全平台当日上限的 80%", "limit", c.GlobalDailyMax, "count", g)
			}
		}
	}

	code := c.devCode
	if !c.dev {
		code, err = randomDigits(6)
		if err != nil {
			return err
		}
	}
	k := scopedCodeKey(ctx, purpose, phone)
	pipe := c.rdb.TxPipeline()
	pipe.HSet(ctx, k, "h", tokenHash(phone+":"+code), "n", 0)
	pipe.Expire(ctx, k, c.TTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
	}

	if c.dev {
		c.log.Warn("开发环境验证码（未发送短信）", "phone", phone, "purpose", purpose, "code", code)
		return nil
	}
	if err := c.sender.SendCode(ctx, phone, code, purpose); err != nil {
		// 已存下的验证码不作废：超时等情况下短信可能已经送达（alisms MaybeSent），作废了用户收到的码反而不能用
		var he *httpx.Error
		if errors.As(err, &he) {
			// 发送器给的用户可见错误（如短信平台限频 → 429「发送太频繁」、号码无效 → 400）原样透出，内部原因保留给日志
			return &httpx.Error{Status: he.Status, Code: he.Code, Message: he.Message, Cause: err}
		}
		return httpx.Wrap(httpx.CodeUnavailable, "短信发送失败", err)
	}
	return nil
}

// ErrCodeInvalid 表示验证码错误或已失效。
var ErrCodeInvalid = httpx.E(httpx.CodeInvalidRequest, "验证码错误或已失效")

// Verify 校验验证码，成功后作废；错误超过 MaxAttempts 次作废。
func (c *Codes) Verify(ctx context.Context, phone string, purpose CodePurpose, code string) error {
	return c.verify(ctx, phone, purpose, code, true)
}

// Check 校验验证码但对了不作废（计入尝试次数，错误超过 MaxAttempts 次照样作废）。
// 用于验证码登录遇到未注册手机号：先核对验证码再提示当场注册，注册时用同一个验证码再 Verify 一次。
func (c *Codes) Check(ctx context.Context, phone string, purpose CodePurpose, code string) error {
	return c.verify(ctx, phone, purpose, code, false)
}

func (c *Codes) verify(ctx context.Context, phone string, purpose CodePurpose, code string, consume bool) error {
	k := scopedCodeKey(ctx, purpose, phone)
	vals, err := c.rdb.HMGet(ctx, k, "h", "n").Result()
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
	}
	h, _ := vals[0].(string)
	if h == "" {
		return ErrCodeInvalid
	}
	n, err := c.rdb.HIncrBy(ctx, k, "n", 1).Result()
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "验证码服务不可用", err)
	}
	if n > c.MaxAttempts {
		c.rdb.Del(ctx, k)
		return ErrCodeInvalid
	}
	if subtle.ConstantTimeCompare([]byte(h), []byte(tokenHash(phone+":"+code))) != 1 {
		return ErrCodeInvalid
	}
	if consume {
		c.rdb.Del(ctx, k)
	}
	return nil
}

func randomDigits(n int) (string, error) {
	max := big.NewInt(1)
	for i := 0; i < n; i++ {
		max.Mul(max, big.NewInt(10))
	}
	v, err := rand.Int(rand.Reader, max)
	if err != nil {
		return "", errors.New("auth: 随机数失败")
	}
	return fmt.Sprintf("%0*d", n, v), nil
}
