package main

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/chancfg/chanbuild"
	stcrypto "speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/paychan/wechatpay"
	"speedtoken/server/internal/platform/settings"
)

// 后台配置的渠道优先于环境变量、改了不用重启；支付回调用改后的密钥验签。

type chanFixture struct {
	t   *testing.T
	st  *chancfg.Store
	d   *app.Deps
	mch *rsa.PrivateKey
}

func newChanFixture(t *testing.T) *chanFixture {
	t.Helper()
	pool := dbtest.New(t)
	k, err := stcrypto.NewLocalKMS("v1", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), "")
	if err != nil {
		t.Fatal(err)
	}
	env := stcrypto.NewEnvelope(k)
	set := settings.New(pool)
	st := chancfg.New(set, pool, env, env)
	d := &app.Deps{Process: app.ProcAPI, Settings: set, DB: pool, Pay: paychan.NewRegistry(), Log: quietLog(), Channels: st}
	return &chanFixture{t: t, st: st, d: d, mch: genKey(t)}
}

var chanTestEnv = map[string]string{"ST_PAY_NOTIFY_BASE": "https://www.example.test"}

func (f *chanFixture) wechatConfig(wx *rsa.PrivateKey) chancfg.Change {
	return chancfg.Change{Enabled: true,
		Values: map[string]string{"mch_id": wxMchID, "app_id": wxAppID, "cert_serial": wxSerial, "public_key_id": wxPubID},
		SetSecrets: map[string]string{"private_key": string(pkcs8PEM(f.t, f.mch)), "api_v3_key": wxV3Key,
			"public_key": string(pubPEM(f.t, &wx.PublicKey))}}
}

func (f *chanFixture) save(code string, ch chancfg.Change) {
	f.t.Helper()
	sp, _ := chancfg.SpecOf(code)
	cur, err := f.st.Load(context.Background(), code)
	if err != nil {
		f.t.Fatal(err)
	}
	norm, err := chancfg.Normalize(sp, ch)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := chancfg.Candidate(sp, cur, norm); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Save(context.Background(), f.d.DB, sp, norm, 0); err != nil {
		f.t.Fatal(err)
	}
	f.st.Invalidate()
}

func parseWX(t *testing.T, reg *paychan.Registry, signer *rsa.PrivateKey) error {
	t.Helper()
	ch, ok := reg.ByName(wechatpay.Name)
	if !ok {
		return errors.New("没有微信渠道")
	}
	plain := map[string]any{"appid": wxAppID, "mchid": wxMchID, "out_trade_no": "R2026112100000001", "transaction_id": "4200000000202611210000000001",
		"trade_type": "NATIVE", "trade_state": "SUCCESS", "success_time": time.Now().Format(time.RFC3339), "payer": map[string]any{"openid": "o-test"},
		"amount": map[string]any{"total": 100, "payer_total": 100, "currency": "CNY", "payer_currency": "CNY"}}
	r := wxNotify(t, signer, wechatpay.PayCallbackPath, "TRANSACTION.SUCCESS", "transaction", plain)
	body, _ := io.ReadAll(r.Body)
	_, err := ch.ParseNotify(r, body)
	return err
}

func TestChannelsPaymentPrecedenceAndHotReload(t *testing.T) {
	f := newChanFixture(t)
	envKey, dbKey1, dbKey2 := genKey(t), genKey(t), genKey(t)
	// 环境变量方式登记的微信渠道
	envCh, err := chanbuild.Wechat(chancfg.Config{Code: chancfg.Wechat, Enabled: true,
		Values:  map[string]string{"mch_id": wxMchID, "app_id": wxAppID, "cert_serial": wxSerial, "public_key_id": wxPubID},
		Secrets: map[string]string{"private_key": string(pkcs8PEM(t, f.mch)), "api_v3_key": wxV3Key, "public_key": string(pubPEM(t, &envKey.PublicKey))}},
		chanbuild.EnvFrom(func(k string) string { return chanTestEnv[k] }, quietLog()))
	if err != nil {
		t.Fatal(err)
	}
	f.d.Pay.Register(enum.ChannelWechat, envCh)
	wireChannels(f.d, f.st, nil, nil, func(k string) string { return chanTestEnv[k] }, quietLog())

	// 后台没打开：用环境变量的（环境变量的密钥验签通过）
	if err := parseWX(t, f.d.Pay, envKey); err != nil {
		t.Fatalf("后台没打开时应沿用环境变量的渠道: %v", err)
	}
	if f.d.Pay.Has(enum.ChannelAlipay) {
		t.Fatal("支付宝两处都没配，不应可用")
	}
	// 后台打开：优先用后台的（只认后台配置的微信支付公钥）
	f.save(chancfg.Wechat, f.wechatConfig(dbKey1))
	if err := parseWX(t, f.d.Pay, dbKey1); err != nil {
		t.Fatalf("后台配置的公钥应验签通过: %v", err)
	}
	if err := parseWX(t, f.d.Pay, envKey); !errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("后台打开后环境变量的公钥不应再被接受: %v", err)
	}
	// 换公钥：不重启，回调立即按新公钥验签
	f.save(chancfg.Wechat, chancfg.Change{Enabled: true, Values: f.wechatConfig(dbKey2).Values,
		SetSecrets: map[string]string{"public_key": string(pubPEM(t, &dbKey2.PublicKey))}})
	if err := parseWX(t, f.d.Pay, dbKey2); err != nil {
		t.Fatalf("换公钥后应按新公钥验签: %v", err)
	}
	if err := parseWX(t, f.d.Pay, dbKey1); !errors.Is(err, paychan.ErrBadSignature) {
		t.Fatalf("换公钥后旧公钥签的回调应被拒: %v", err)
	}
	// 关掉：回落到环境变量
	f.save(chancfg.Wechat, chancfg.Change{Enabled: false, Values: f.wechatConfig(dbKey2).Values})
	if err := parseWX(t, f.d.Pay, envKey); err != nil {
		t.Fatalf("关掉后台配置后应回落到环境变量: %v", err)
	}
}

func TestChannelsGuardAndSMSFollowAdminConfig(t *testing.T) {
	f := newChanFixture(t)
	sms := &dynSMS{}
	w := wireChannels(f.d, f.st, sms, nil, func(k string) string { return chanTestEnv[k] }, quietLog())
	if sms.Available() || f.d.GuardOK() {
		t.Fatal("两处都没配：短信与护栏都不可用")
	}
	if err := sms.SendCode(context.Background(), "+8613800000000", "123456", "login"); err == nil {
		t.Fatal("没接短信时发码应失败")
	}
	if _, err := f.d.Guard.Check(context.Background(), moderation.Req{Direction: moderation.DirInput, Text: "x"}); !errors.Is(err, moderation.ErrNotConfigured) &&
		!errors.Is(err, moderation.ErrUnavailable) {
		t.Fatalf("没配护栏时 Check 应返回未配置: %v", err)
	}
	f.save(chancfg.SMS, chancfg.Change{Enabled: true, Values: map[string]string{"sign_name": "速通测试", "template_code": "SMS_000000001",
		"access_key_id": "LTAI-test"}, SetSecrets: map[string]string{"access_key_secret": "secret-0123456789"}})
	f.save(chancfg.Guard, chancfg.Change{Enabled: true, Values: map[string]string{"region": "cn-shanghai", "access_key_id": "LTAI-test"},
		SetSecrets: map[string]string{"access_key_secret": "secret-0123456789"}})
	if !sms.Available() {
		t.Fatal("后台打开短信后应可用（不用重启）")
	}
	if !f.d.GuardOK() || w.guard.Name() != "aliyun" {
		t.Fatalf("后台打开护栏后应可用: ok=%v name=%s", f.d.GuardOK(), w.guard.Name())
	}
	// 关掉护栏：立即不可用（护栏模式只能是 off）
	f.save(chancfg.Guard, chancfg.Change{Enabled: false, Values: map[string]string{"region": "cn-shanghai", "access_key_id": "LTAI-test"}})
	if f.d.GuardOK() {
		t.Fatal("关掉后护栏应不可用")
	}
}

// probe 不接后台渠道；worker 只接支付（查单、关单、退款）
func TestWireChannelsByProcess(t *testing.T) {
	f := newChanFixture(t)
	f.d.Process = app.ProcWorker
	w := wireChannels(f.d, f.st, &dynSMS{}, nil, func(k string) string { return chanTestEnv[k] }, quietLog())
	if w.sms != nil || w.guard != nil || f.d.GuardReady != nil {
		t.Fatal("worker 不接短信与护栏")
	}
	f.save(chancfg.Wechat, f.wechatConfig(genKey(t)))
	if !f.d.Pay.Has(enum.ChannelWechat) {
		t.Fatal("worker 也要能用后台配置的微信支付（查单、关单、退款）")
	}
	if w := wireChannels(&app.Deps{Process: app.ProcProbe}, nil, nil, nil, nil, quietLog()); w.sms != nil || w.guard != nil {
		t.Fatal("probe 不接")
	}
}

// 装配层登记哪些渠道有环境变量版本的客户端（管理端「当前生效来源」据此判断）
func TestWireChannelsEnvFallback(t *testing.T) {
	f := newChanFixture(t)
	f.d.Pay = paychan.NewRegistry()
	f.d.Pay.Register(enum.ChannelAlipay, paychan.NewMock([]byte("k"), nil))
	env := func(k string) string {
		if k == "ST_EMAIL_PROVIDER" {
			return "aliyun"
		}
		return chanTestEnv[k]
	}
	wireChannels(f.d, f.st, &dynSMS{env: stubSMS{}}, nil, env, quietLog())
	for code, want := range map[string]bool{chancfg.SMS: true, chancfg.Alipay: true, chancfg.Wechat: false, chancfg.Guard: false, chancfg.Email: true, chancfg.Robots: false} {
		if on, known := f.st.EnvFallback(code); !known || on != want {
			t.Fatalf("%s: on=%v known=%v，期望 %v", code, on, known, want)
		}
	}
}

type stubSMS struct{}

func (stubSMS) SendCode(context.Context, string, string, auth.CodePurpose) error { return nil }
