// Package chanbuild 按后台配置（chancfg.Config）构造各渠道的客户端：短信、微信支付、支付宝、AI 安全护栏。
// 都只做本地校验与初始化（加载私钥、证书、核对格式），不发网络请求；管理端保存前也用它们试构造（填错了保存不上）。
// 邮件推送的构造在 notify（EmailFromChannel），机器人在 report（告警转发、员工通知）。
//
// 出站代理（ST_EGRESS_BIZ_PROXY）、超时这些是服务器基础设施，仍读环境变量（Env），不进后台。
package chanbuild

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/utils"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/auth/alisms"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/aliguard"
	"speedtoken/server/internal/platform/paychan/alipay"
	"speedtoken/server/internal/platform/paychan/wechatpay"
)

// Env 是构造客户端用到的服务器侧参数（环境变量）。
type Env struct {
	Proxy      string // ST_EGRESS_BIZ_PROXY
	NotifyBase string // ST_PAY_NOTIFY_BASE，没设时用 ST_PUBLIC_WEB_BASE（后台没填回调地址前缀时用它）
	Log        *slog.Logger
	Now        func() time.Time
	// SMSTest 只给测试：非空时短信发到它的 Endpoint、用它的 HTTPClient（假服务端）
	SMSTest *alisms.Config
}

// EnvFrom 从环境变量读 Env。
func EnvFrom(get func(string) string, log *slog.Logger) Env {
	g := func(k string) string { return strings.TrimSpace(get(k)) }
	nb := g("ST_PAY_NOTIFY_BASE")
	if nb == "" {
		nb = g("ST_PUBLIC_WEB_BASE")
	}
	return Env{Proxy: g("ST_EGRESS_BIZ_PROXY"), NotifyBase: nb, Log: log, Now: time.Now}
}

func (e Env) log() *slog.Logger {
	if e.Log == nil {
		return slog.Default()
	}
	return e.Log
}

// labelErr 把适配器错误里的环境变量名换成后台的字段名（管理端提示用）。
func labelErr(code string, err error) error {
	if err == nil {
		return nil
	}
	sp, _ := chancfg.SpecOf(code)
	msg := err.Error()
	for env, field := range envNames[code] {
		if f, ok := sp.Field(field); ok {
			msg = strings.ReplaceAll(msg, env, "「"+f.Label+"」")
		}
	}
	return errors.New(msg)
}

var envNames = map[string]map[string]string{
	chancfg.SMS: {"ST_SMS_SIGN_NAME": "sign_name", "ST_SMS_TEMPLATE_CODE_REGISTER": "template_code_register", "ST_SMS_TEMPLATE_CODE_LOGIN": "template_code_login",
		"ST_SMS_TEMPLATE_CODE_RESET": "template_code_reset", "ST_SMS_TEMPLATE_CODE_BIND": "template_code_bind", "ST_SMS_TEMPLATE_CODE": "template_code",
		"ST_SMS_ACCESS_KEY_SECRET": "access_key_secret", "ST_SMS_ACCESS_KEY_ID": "access_key_id", "ST_SMS_ENDPOINT": "endpoint"},
	chancfg.Guard: {"ST_MODERATION_REGION": "region", "ST_MODERATION_ENDPOINT": "endpoint", "ST_MODERATION_SERVICE_INPUT": "service_input",
		"ST_MODERATION_SERVICE_OUTPUT": "service_output", "ST_MODERATION_ACCESS_KEY_ID": "access_key_id", "ST_MODERATION_ACCESS_KEY_SECRET": "access_key_secret"},
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// SMSConfig 由后台配置得到短信适配器配置。
func SMSConfig(c chancfg.Config, e Env) (alisms.Config, error) {
	m := map[string]string{"ST_SMS_PROVIDER": "aliyun", "ST_SMS_ENDPOINT": c.Get("endpoint"), "ST_SMS_SIGN_NAME": c.Get("sign_name"),
		"ST_SMS_TEMPLATE_CODE": c.Get("template_code"), "ST_SMS_ACCESS_KEY_ID": c.Get("access_key_id"),
		"ST_SMS_ACCESS_KEY_SECRET": c.Get("access_key_secret"), "ST_EGRESS_BIZ_PROXY": e.Proxy}
	for _, p := range alisms.Purposes {
		m["ST_SMS_TEMPLATE_CODE_"+strings.ToUpper(string(p))] = c.Get("template_code_" + string(p))
	}
	cfg, err := alisms.ConfigFromEnv(envOf(m))
	if err != nil {
		return cfg, labelErr(chancfg.SMS, err)
	}
	for _, key := range []string{"notice_balance", "notice_quota", "notice_statement"} {
		if t := c.Get(key); t != "" {
			if err := cfg.CheckNoticeTemplate(t); err != nil {
				return cfg, err
			}
		}
	}
	cfg.Logger = e.log()
	return cfg, nil
}

// SMS 构造短信发送器。
func SMS(c chancfg.Config, e Env) (*alisms.Sender, error) {
	cfg, err := SMSConfig(c, e)
	if err != nil {
		return nil, err
	}
	if e.SMSTest != nil {
		cfg.Endpoint, cfg.HTTPClient = e.SMSTest.Endpoint, e.SMSTest.HTTPClient
	}
	s, err := alisms.New(cfg)
	return s, labelErr(chancfg.SMS, err)
}

var _ auth.SMSSender = (*alisms.Sender)(nil)

func notifyBase(c chancfg.Config, e Env) string {
	if v := c.Get("notify_base"); v != "" {
		return v
	}
	return e.NotifyBase
}

// WechatConfig 由后台配置得到微信支付配置（解析 PEM，不发请求）。
func WechatConfig(c chancfg.Config, e Env) (wechatpay.Config, error) {
	cfg := wechatpay.Config{MchID: c.Get("mch_id"), AppID: c.Get("app_id"), CertSerial: c.Get("cert_serial"), PublicKeyID: c.Get("public_key_id"),
		NotifyBase: notifyBase(c, e), Proxy: e.Proxy, Log: e.log(), Now: e.Now}
	var errs []error
	if cfg.NotifyBase == "" {
		errs = append(errs, errors.New("请填写「回调地址前缀」"))
	}
	if v := c.Get("private_key"); v != "" {
		k, err := utils.LoadPrivateKey(v)
		if err != nil {
			errs = append(errs, errors.New("「商户 API 私钥」不是 PKCS#8 PEM（apiclient_key.pem 的完整内容）"))
		} else {
			cfg.PrivateKey = k
		}
	}
	if v := c.Get("api_v3_key"); v != "" {
		cfg.APIv3Key = []byte(v)
	}
	if v := c.Get("public_key"); v != "" {
		k, err := utils.LoadPublicKey(v)
		if err != nil {
			errs = append(errs, errors.New("「微信支付公钥」不是 PEM 公钥（pub_key.pem 的完整内容）"))
		} else {
			cfg.PublicKey = k
		}
	}
	if v := c.Get("platform_certs"); v != "" {
		certs, err := parseCerts(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("「平台证书」%v", err))
		}
		cfg.PlatformCerts = certs
	}
	if len(errs) > 0 {
		return cfg, errors.Join(errs...)
	}
	return cfg, nil
}

// Wechat 构造微信支付渠道（回调验签用的就是这里加载的公钥 / 平台证书）。
func Wechat(c chancfg.Config, e Env) (*wechatpay.Channel, error) {
	cfg, err := WechatConfig(c, e)
	if err != nil {
		return nil, err
	}
	ch, err := wechatpay.New(cfg)
	if err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "ST_PAY_NOTIFY_BASE", "「回调地址前缀」"))
	}
	return ch, nil
}

func parseCerts(s string) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	rest := []byte(s)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, errors.New("里有无法解析的证书")
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("里没有 PEM 证书")
	}
	return out, nil
}

// AlipayConfig 由后台配置得到支付宝配置。
func AlipayConfig(c chancfg.Config, e Env) (alipay.Config, error) {
	cfg := alipay.Config{AppID: c.Get("app_id"), SellerID: c.Get("seller_id"), PrivateKeyPEM: []byte(c.Get("private_key")),
		AppCertPEM: []byte(c.Get("app_cert")), PublicCertPEM: []byte(c.Get("public_cert")), RootCertPEM: []byte(c.Get("root_cert")),
		ReturnURL: c.Get("return_url"), Gateway: c.Get("gateway"), Proxy: e.Proxy}
	nb := notifyBase(c, e)
	if nb == "" {
		return cfg, errors.New("请填写「回调地址前缀」")
	}
	cfg.NotifyURL = strings.TrimRight(nb, "/") + alipay.CallbackPath
	return cfg, nil
}

// Alipay 构造支付宝渠道（证书链、私钥在这里核对）。
func Alipay(c chancfg.Config, e Env) (*alipay.Channel, error) {
	cfg, err := AlipayConfig(c, e)
	if err != nil {
		return nil, err
	}
	return alipay.New(cfg)
}

// GuardConfig 由后台配置得到护栏配置。
func GuardConfig(c chancfg.Config, e Env) (moderation.Config, error) {
	m := map[string]string{"ST_MODERATION_PROVIDER": moderation.ProviderAliyun, "ST_MODERATION_REGION": c.Get("region"),
		"ST_MODERATION_ENDPOINT": c.Get("endpoint"), "ST_MODERATION_SERVICE_INPUT": c.Get("service_input"),
		"ST_MODERATION_SERVICE_OUTPUT": c.Get("service_output"), "ST_MODERATION_ACCESS_KEY_ID": c.Get("access_key_id"),
		"ST_MODERATION_ACCESS_KEY_SECRET": c.Get("access_key_secret"), "ST_EGRESS_BIZ_PROXY": e.Proxy}
	cfg, err := moderation.ConfigFromEnv(envOf(m))
	return cfg, labelErr(chancfg.Guard, err)
}

// Guard 构造阿里云 AI 安全护栏。
func Guard(c chancfg.Config, e Env) (*aliguard.Guard, error) {
	cfg, err := GuardConfig(c, e)
	if err != nil {
		return nil, err
	}
	g, err := aliguard.NewWith(cfg, aliguard.Options{Logger: e.log()})
	return g, labelErr(chancfg.Guard, err)
}
