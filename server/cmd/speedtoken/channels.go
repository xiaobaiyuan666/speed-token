package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/auth/alisms"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/chancfg/chanbuild"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/paychan/alipay"
	"speedtoken/server/internal/platform/paychan/wechatpay"
)

// 渠道与告警在后台配置：短信、在线支付、AI 安全护栏按后台「系统设置 › 渠道与站点」的配置动态构造。
//
// 优先级：后台里打开了该渠道且配置能构造出客户端 → 用后台的；否则沿用启动时按环境变量构造的（向后兼容）；
// 都没有 → 未接入（短信 503 sms_unavailable、支付方式不显示、护栏只能关闭）。后台改了配置不用重启：
// 每次用时读配置（30 秒缓存，管理端保存后本进程立即失效），配置指纹变了就重建客户端（chancfg.Live）。
// 邮件（notify.EmailSenderFromEnv）、机器人（report）在各自模块里按同一口径读 Deps.Channels。

// channelLookupTimeout 是在没有请求上下文的地方（Registry.Has / ForChannel、Codes.Available）读后台配置的超时。
const channelLookupTimeout = 3 * time.Second

func lookupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), channelLookupTimeout)
}

// dynSMS 是短信发送器：后台配置优先，其次环境变量。
type dynSMS struct {
	live *chancfg.Live[*alisms.Sender]
	env  auth.SMSSender // nil = 环境变量没配短信
}

func (s *dynSMS) pick(ctx context.Context) auth.SMSSender {
	if s.live != nil {
		if v, ok := s.live.Get(ctx); ok {
			return v
		}
	}
	return s.env
}

// Available 实现 Codes 的可用性判断（注册页、登录页据此提示）。
func (s *dynSMS) Available() bool {
	ctx, cancel := lookupCtx()
	defer cancel()
	return s.pick(ctx) != nil
}

// SendCode 实现 auth.SMSSender。
func (s *dynSMS) SendCode(ctx context.Context, phone, code string, purpose auth.CodePurpose) error {
	p := s.pick(ctx)
	if p == nil {
		return auth.ErrSMSUnavailable
	}
	return p.SendCode(ctx, phone, code, purpose)
}

// dynGuard 是 AI 安全护栏：后台配置优先，其次环境变量（env 为 nil 表示环境变量没配）。
type dynGuard struct {
	live *chancfg.Live[moderation.Checker]
	env  moderation.Checker
}

func (g *dynGuard) cur(ctx context.Context) moderation.Checker {
	if g.live != nil {
		if v, ok := g.live.Get(ctx); ok {
			return v
		}
	}
	return g.env
}

// Ready 报告护栏可用（Deps.GuardReady）。
func (g *dynGuard) Ready() bool {
	ctx, cancel := lookupCtx()
	defer cancel()
	return g.cur(ctx) != nil
}

// Name 实现 moderation.Checker。
func (g *dynGuard) Name() string {
	ctx, cancel := lookupCtx()
	defer cancel()
	if c := g.cur(ctx); c != nil {
		return c.Name()
	}
	return moderation.Unconfigured{}.Name()
}

// Check 实现 moderation.Checker。
func (g *dynGuard) Check(ctx context.Context, req moderation.Req) (moderation.Verdict, error) {
	if c := g.cur(ctx); c != nil {
		return c.Check(ctx, req)
	}
	return moderation.Unconfigured{}.Check(ctx, req)
}

// dynFace 是个人实名的支付宝刷脸核验：后台「支付宝身份验证」打开、且「支付宝」能构造出客户端时可用（复用同一应用与证书）。
type dynFace struct {
	st         *chancfg.Store
	pay        *chancfg.Live[*alipay.Channel]
	publicBase string
}

var _ kycprovider.FaceVerifier = (*dynFace)(nil)

func (f *dynFace) cur(ctx context.Context) (*alipay.Channel, chancfg.Config, bool) {
	if f == nil || f.st == nil || f.pay == nil {
		return nil, chancfg.Config{}, false
	}
	c, err := f.st.Load(ctx, chancfg.AlipayCertify)
	if err != nil || !c.Enabled {
		return nil, c, false
	}
	ch, ok := f.pay.Get(ctx)
	return ch, c, ok
}

// Name 实现 kycprovider.FaceVerifier。
func (f *dynFace) Name() string { return "alipay_face" }

// Live 实现 kycprovider.FaceVerifier。
func (f *dynFace) Live(ctx context.Context) bool {
	_, _, ok := f.cur(ctx)
	return ok
}

// StartFace 实现 kycprovider.FaceVerifier。
func (f *dynFace) StartFace(ctx context.Context, req kycprovider.FaceRequest) (kycprovider.FaceStart, error) {
	ch, c, ok := f.cur(ctx)
	if !ok {
		return kycprovider.FaceStart{}, kycprovider.ErrFaceUnavailable
	}
	ret := c.Get("return_url")
	if ret == "" {
		ret = req.ReturnURL
	}
	if ret == "" && f.publicBase != "" {
		ret = strings.TrimRight(f.publicBase, "/") + "/account?tab=kyc"
	}
	id, err := ch.CertifyStart(ctx, alipay.CertifyOuterNo(req.Now), req.RealName, req.IDNo, ret)
	if err != nil {
		return kycprovider.FaceStart{}, err
	}
	u, err := ch.CertifyURL(id)
	if err != nil {
		return kycprovider.FaceStart{}, err
	}
	return kycprovider.FaceStart{CertifyID: id, URL: u}, nil
}

// FaceURL 实现 kycprovider.FaceVerifier。
func (f *dynFace) FaceURL(ctx context.Context, certifyID string) (string, error) {
	ch, _, ok := f.cur(ctx)
	if !ok {
		return "", kycprovider.ErrFaceUnavailable
	}
	return ch.CertifyURL(certifyID)
}

// QueryFace 实现 kycprovider.FaceVerifier。
func (f *dynFace) QueryFace(ctx context.Context, certifyID string) (bool, error) {
	ch, _, ok := f.cur(ctx)
	if !ok {
		return false, kycprovider.ErrFaceUnavailable
	}
	return ch.CertifyQuery(ctx, certifyID)
}

// channelWiring 是按进程装好的后台渠道（测试直接构造它验证优先级与热更新）。
type channelWiring struct {
	sms   *dynSMS
	guard *dynGuard
}

// wireChannels 给生产进程接上后台配置的渠道。st 为 nil（probe）时什么都不做。
//   - api：短信（dynSMS 换掉 Codes 的发送器）、支付（Registry.SetResolver）、护栏（dynGuard）
//   - worker：支付（查单、关单、退款、查退款）
func wireChannels(d *app.Deps, st *chancfg.Store, sms *dynSMS, envGuard moderation.Checker, getenv func(string) string, log *slog.Logger) channelWiring {
	var w channelWiring
	if st == nil {
		return w
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	env := chanbuild.EnvFrom(getenv, log)
	// 登记哪些渠道有环境变量版本的客户端（后台关闭或不可用时回落到它），管理端渠道卡片据此显示「当前生效来源」。
	// 邮件：api 的告警兜底邮件在后台没打开时用 ST_EMAIL_PROVIDER=aliyun（report.mailByChannel）；worker 的通知邮件同一口径
	st.SetEnvFallback(map[string]bool{
		chancfg.SMS:    sms != nil && sms.env != nil,
		chancfg.Wechat: d.Pay.HasStatic(enum.ChannelWechat),
		chancfg.Alipay: d.Pay.HasStatic(enum.ChannelAlipay),
		chancfg.Guard:  envGuard != nil,
		chancfg.Email:  strings.TrimSpace(getenv("ST_EMAIL_PROVIDER")) == "aliyun",
	})
	if d.Process == app.ProcAPI || d.Process == app.ProcWorker {
		wl := chancfg.NewLive(st, chancfg.Wechat, func(c chancfg.Config) (*wechatpay.Channel, error) { return chanbuild.Wechat(c, env) }, log)
		al := chancfg.NewLive(st, chancfg.Alipay, func(c chancfg.Config) (*alipay.Channel, error) { return chanbuild.Alipay(c, env) }, log)
		if d.Pay == nil {
			d.Pay = paychan.NewRegistry()
		}
		// 个人实名刷脸复用支付宝支付的应用（api 发起与查询、worker 定时补查）
		d.KYCFace = &dynFace{st: st, pay: al, publicBase: strings.TrimSpace(getenv("ST_PUBLIC_WEB_BASE"))}
		d.Pay.SetResolver(map[string]int16{wechatpay.Name: enum.ChannelWechat, alipay.Name: enum.ChannelAlipay}, func(ch int16) (paychan.Channel, bool) {
			ctx, cancel := lookupCtx()
			defer cancel()
			switch ch {
			case enum.ChannelWechat:
				if v, ok := wl.Get(ctx); ok {
					return v, true
				}
			case enum.ChannelAlipay:
				if v, ok := al.Get(ctx); ok {
					return v, true
				}
			}
			return nil, false
		})
	}
	if d.Process != app.ProcAPI {
		return w
	}
	if sms != nil {
		sms.live = chancfg.NewLive(st, chancfg.SMS, func(c chancfg.Config) (*alisms.Sender, error) { return chanbuild.SMS(c, env) }, log)
		w.sms = sms
	}
	w.guard = &dynGuard{env: envGuard, live: chancfg.NewLive(st, chancfg.Guard, func(c chancfg.Config) (moderation.Checker, error) {
		g, err := chanbuild.Guard(c, env)
		if err != nil {
			return nil, err
		}
		return g, nil
	}, log)}
	d.Guard = moderation.WithCallCounter(w.guard, d.Redis)
	d.GuardReady = w.guard.Ready
	return w
}
