package notify

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/platform/chancfg"
)

// 邮件推送也能在后台配置（「系统设置 › 渠道与站点 › 邮件推送」）。后台打开且配置完整时用后台的，
// 否则沿用 ST_EMAIL_*（EmailSenderFromEnv）。worker 发每封邮件时现取（30 秒缓存），改了不用重启。

var emailEnvLabels = strings.NewReplacer("ST_EMAIL_ACCOUNT_NAME", "「发信地址」", "ST_EMAIL_ACCESS_KEY_ID", "「AccessKey ID」",
	"ST_EMAIL_ACCESS_KEY_SECRET", "「AccessKey Secret」", "ST_EMAIL_ENDPOINT", "「接口地址」", "ST_EMAIL_FROM_ALIAS", "「发信人昵称」")

// EmailFromChannel 按后台配置构造邮件推送适配器（不发请求）：发送方式为 SMTP 时用 SMTPEmail（465 SSL），否则用 API 接口（AliyunDM）。
// proxy 是 ST_EGRESS_BIZ_PROXY。
func EmailFromChannel(c chancfg.Config, proxy string) (EmailSender, error) {
	if c.Get("mode") == chancfg.EmailModeSMTP {
		return NewSMTPEmail(SMTPConfig{Host: c.Get("smtp_host"), User: c.Get("account_name"), Password: c.Get("smtp_password"),
			FromAlias: c.Get("from_alias"), Proxy: proxy})
	}
	return aliyunDMFromChannel(c, proxy)
}

func aliyunDMFromChannel(c chancfg.Config, proxy string) (*AliyunDM, error) {
	m := map[string]string{"ST_EMAIL_ENDPOINT": c.Get("endpoint"), "ST_EMAIL_ACCOUNT_NAME": c.Get("account_name"),
		"ST_EMAIL_FROM_ALIAS": c.Get("from_alias"), "ST_EMAIL_ACCESS_KEY_ID": c.Get("access_key_id"),
		"ST_EMAIL_ACCESS_KEY_SECRET": c.Get("access_key_secret"), "ST_EGRESS_BIZ_PROXY": proxy}
	cfg, err := AliyunDMConfigFromEnv(func(k string) string { return m[k] })
	if err == nil {
		var dm *AliyunDM
		if dm, err = NewAliyunDM(cfg); err == nil {
			return dm, nil
		}
	}
	return nil, errors.New(emailEnvLabels.Replace(err.Error()))
}

// dynEmail 是后台配置优先、环境变量兜底的发件适配器。
type dynEmail struct {
	live *chancfg.Live[EmailSender]
	env  EmailSender
}

func (e *dynEmail) cur(ctx context.Context) EmailSender {
	if v, ok := e.live.Get(ctx); ok {
		return v
	}
	return e.env
}

func (e *dynEmail) Name() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return e.cur(ctx).Name()
}

func (e *dynEmail) SendEmail(ctx context.Context, m EmailMsg) (string, error) {
	return e.cur(ctx).SendEmail(ctx, m)
}

// withChannel 把环境变量的发件适配器包成后台配置优先（st 为 nil 时原样返回）。
func withChannel(st *chancfg.Store, env EmailSender) EmailSender {
	if st == nil {
		return env
	}
	proxy := strings.TrimSpace(os.Getenv("ST_EGRESS_BIZ_PROXY"))
	live := chancfg.NewLive(st, chancfg.Email, func(c chancfg.Config) (EmailSender, error) {
		return EmailFromChannel(c, proxy)
	}, nil)
	return &dynEmail{live: live, env: env}
}
