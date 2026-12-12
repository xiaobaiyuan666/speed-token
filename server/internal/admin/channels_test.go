package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/redisx"
)

// 渠道与站点在后台配置。密钥只写不读、审计不记值；打开时保存前试构造，配错保存不上；测试按钮发真实消息。

func withChannels(d *app.Deps) {
	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		panic(err)
	}
	sc := crypto.NewScoped(kms, crypto.PurposeEngineUserKey, crypto.PurposeTOTPSecret, crypto.PurposeChannelSecret)
	d.Encrypter, d.Opener = sc, sc
	d.Channels = chancfg.New(d.Settings, d.DB, sc, sc)
}

type fakeRobot struct {
	srv  *httptest.Server
	mu   sync.Mutex
	msgs []string
}

func newFakeRobot(t *testing.T) *fakeRobot {
	f := &fakeRobot{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.msgs = append(f.msgs, string(b))
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRobot) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.msgs, "\n")
}

func TestAdminChannelsSecretsWriteOnly(t *testing.T) {
	e := newEnv(t, withChannels)
	// 测试按次数限流（每渠道每天 20 次，计数在 Redis、不随测试库清空）：先清掉当天计数，同一天反复跑也不触发限流
	for _, sp := range chancfg.Specs {
		_ = e.rdb.Del(context.Background(), redisx.Key("admin", "chantest", sp.Code, time.Now().UTC().Format("20060102"))).Err()
	}
	me, c := e.as(enum.RoleSuper)
	robot := newFakeRobot(t)
	robotURL := robot.srv.URL + "/cgi-bin/webhook/send?key=TOPSECRET-ROBOT-KEY"

	r := c.expect("GET", "/api/admin/channels", nil, 200)
	var list struct {
		Items []struct {
			Code    string                      `json:"code"`
			Enabled bool                        `json:"enabled"`
			Source  string                      `json:"source"`
			Secrets map[string]channelSecretDTO `json:"secrets"`
			Values  map[string]string           `json:"values"`
		} `json:"items"`
	}
	r.decode(t, &list)
	if len(list.Items) != len(chancfg.Specs) {
		t.Fatalf("应列出全部渠道: %d", len(list.Items))
	}
	for _, it := range list.Items {
		if it.Enabled && it.Code != chancfg.SiteInfo {
			t.Fatalf("%s 默认应未开通", it.Code)
		}
		for f, s := range it.Secrets {
			if s.Set {
				t.Fatalf("%s.%s 默认应未设置", it.Code, f)
			}
		}
	}

	// 保存机器人：地址是密钥
	r = c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true,
		"values": map[string]string{"alert_kind": "wecom"}, "secrets": map[string]string{"alert_url": robotURL, "alert_secret": "SIGN-SECRET-1"},
		"reason": "接值班群"}, 200)
	if strings.Contains(string(r.Body), "TOPSECRET") || strings.Contains(string(r.Body), "SIGN-SECRET") {
		t.Fatalf("保存的应答不应带密钥: %s", r.Body)
	}
	var one struct {
		Source  string                      `json:"source"`
		Secrets map[string]channelSecretDTO `json:"secrets"`
	}
	r.decode(t, &one)
	if !one.Secrets["alert_url"].Set || !one.Secrets["alert_secret"].Set || one.Secrets["finance_url"].Set || one.Source != "db" {
		t.Fatalf("状态: %+v", one)
	}
	// GET 不返回密钥；通用设置也看不到
	for _, p := range []string{"/api/admin/channels", "/api/admin/settings"} {
		if b := c.expect("GET", p, nil, 200).Body; strings.Contains(string(b), "TOPSECRET") || strings.Contains(string(b), "SIGN-SECRET") {
			t.Fatalf("%s 泄露了密钥", p)
		}
	}
	// 审计只记字段名
	var after string
	if err := e.pool.QueryRow(context.Background(), `SELECT after::text FROM audit_logs WHERE action = 'settings.channel_update' ORDER BY id DESC LIMIT 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(after, "TOPSECRET") || strings.Contains(after, "SIGN-SECRET") || !strings.Contains(after, "alert_url") || !strings.Contains(after, "接值班群") {
		t.Fatalf("审计: %s", after)
	}
	// 测试按钮：真的发到机器人
	r = c.expect("POST", "/api/admin/channels/robots/test", map[string]string{"target": "alert"}, 200)
	if !strings.Contains(robot.all(), "机器人接入测试") {
		t.Fatalf("机器人没收到测试消息: %s", robot.all())
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.channel_test'`) != 1 {
		t.Fatal("测试要写审计")
	}
	c.expect("POST", "/api/admin/channels/robots/test", map[string]string{"target": "finance"}, 400) // 财务群没填
	// 只改非密钥字段：密钥保留
	c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true, "values": map[string]string{"alert_kind": "wecom", "finance_kind": ""}}, 200)
	cfg, err := e.d.Channels.Load(context.Background(), chancfg.Robots)
	if err != nil || cfg.Get("alert_url") != robotURL || cfg.Get("alert_secret") != "SIGN-SECRET-1" {
		t.Fatalf("没传的密钥应保留: %v", err)
	}
	// 查看密钥：要当场两步验证码；同一验证码不能用两次；非密钥字段、未设置的字段不能查；审计只记字段名
	_ = e.rdb.Del(context.Background(), redisx.Key("admin", "reveal_fail", me.Ref)).Err()
	c.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "alert_secret", "otp": "000000"}, 400)
	code := e.otp(me.Secret, 30*time.Second)
	r = c.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "alert_secret", "otp": code}, 200)
	if !strings.Contains(string(r.Body), "SIGN-SECRET-1") || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("查看: %s %v", r.Body, r.Header)
	}
	c.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "alert_secret", "otp": code}, 400) // 重放
	c.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "alert_kind", "otp": e.otp(me.Secret, 60*time.Second)}, 400)
	c.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "finance_url", "otp": "000000"}, 404) // 未设置：不消耗验证码
	if err := e.pool.QueryRow(context.Background(), `SELECT after::text FROM audit_logs WHERE action = 'settings.channel_secret_reveal' ORDER BY id DESC LIMIT 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(after, "SIGN-SECRET") || !strings.Contains(after, "alert_secret") {
		t.Fatalf("查看审计: %s", after)
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.channel_secret_reveal_denied'`) < 2 {
		t.Fatal("验证码不对要记审计")
	}
	_, ops := e.as(enum.RoleOperator)
	ops.expect("POST", "/api/admin/channels/robots/reveal", map[string]string{"field": "alert_secret", "otp": "123456"}, 403)

	// 访问凭证库：可以有多组（备注区分），渠道从下拉框选；选了的不能删；查看要两步验证
	r = c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": true, "values": map[string]string{"sign_name": "速通", "template_code": "SMS_1"}}, 400)
	if !strings.Contains(string(r.Body), "AccessKey") {
		t.Fatalf("没选凭证也没单独填写应报缺项: %s", r.Body)
	}
	c.expect("POST", "/api/admin/credentials", map[string]string{"name": "短信专用", "access_key_id": "bad", "access_key_secret": "x"}, 400)
	c.expect("POST", "/api/admin/credentials", map[string]string{"name": "短信专用", "access_key_id": "LTAI5tCredSms000001", "access_key_secret": "CRED-SMS-SECRET"}, 200)
	r = c.expect("POST", "/api/admin/credentials", map[string]string{"name": "邮件专用", "access_key_id": "LTAI5tCredMail00001", "access_key_secret": "CRED-MAIL-SECRET"}, 200)
	c.expect("POST", "/api/admin/credentials", map[string]string{"name": "短信专用", "access_key_id": "LTAI5tCredSms000002", "access_key_secret": "y"}, 400) // 重名
	if strings.Contains(string(r.Body), "CRED-") {
		t.Fatalf("列表不应带 Secret: %s", r.Body)
	}
	var creds struct {
		Items []struct {
			ID          string   `json:"id"`
			Name        string   `json:"name"`
			AccessKeyID string   `json:"access_key_id"`
			SecretSet   bool     `json:"secret_set"`
			UsedBy      []string `json:"used_by"`
		} `json:"items"`
	}
	r.decode(t, &creds)
	if len(creds.Items) != 2 || !creds.Items[0].SecretSet || creds.Items[0].AccessKeyID != "LTAI5tCredSms000001" {
		t.Fatalf("凭证列表: %+v", creds.Items)
	}
	smsCred := creds.Items[0].ID
	c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": true, "values": map[string]string{"sign_name": "速通", "template_code": "SMS_1", "credential_id": smsCred}}, 200)
	if cfg, err := e.d.Channels.Load(context.Background(), chancfg.SMS); err != nil || cfg.Get("access_key_secret") != "CRED-SMS-SECRET" || len(cfg.Problems) > 0 {
		t.Fatalf("短信应用所选凭证: %v %v", err, cfg.Problems)
	}
	r = c.expect("DELETE", "/api/admin/credentials/"+smsCred, nil, 400)
	if !strings.Contains(string(r.Body), "短信") {
		t.Fatalf("被选用的凭证不能删: %s", r.Body)
	}
	// 换 Secret 后渠道立即用新的
	c.expect("PUT", "/api/admin/credentials/"+smsCred, map[string]string{"name": "短信专用", "access_key_id": "LTAI5tCredSms000001", "access_key_secret": "CRED-SMS-SECRET-2"}, 200)
	if cfg, _ := e.d.Channels.Load(context.Background(), chancfg.SMS); cfg.Get("access_key_secret") != "CRED-SMS-SECRET-2" {
		t.Fatal("换 Secret 后应立即生效")
	}
	c.expect("POST", "/api/admin/credentials/"+smsCred+"/reveal", map[string]string{"otp": code}, 400) // 验证码已用过
	e.clock.Advance(time.Minute)
	r = c.expect("POST", "/api/admin/credentials/"+smsCred+"/reveal", map[string]string{"otp": e.otp(me.Secret, 0)}, 200)
	if !strings.Contains(string(r.Body), "CRED-SMS-SECRET-2") || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("查看凭证: %s", r.Body)
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.credential_reveal' AND after::text NOT LIKE '%CRED-%'`) != 1 ||
		e.count(`SELECT count(*) FROM audit_logs WHERE action LIKE 'settings.credential%' AND after::text LIKE '%CRED-%'`) != 0 {
		t.Fatal("凭证审计不应含 Secret")
	}
	// 改回单独填写后可删除
	c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": false, "values": map[string]string{"sign_name": "速通", "template_code": "SMS_1", "credential_id": ""}}, 200)
	c.expect("DELETE", "/api/admin/credentials/"+smsCred, nil, 200)
	if cfg, _ := e.d.Channels.Load(context.Background(), chancfg.SMS); cfg.Get("access_key_secret") != "" {
		t.Fatal("没选凭证时不应带凭证的 Secret")
	}

	// 清除
	c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true, "clear_secrets": []string{"alert_secret"}}, 200)
	if cfg, _ := e.d.Channels.Load(context.Background(), chancfg.Robots); cfg.Get("alert_secret") != "" || cfg.Get("alert_url") == "" {
		t.Fatal("清除只清那一项")
	}
	// 清掉必填的地址又开着：拒绝
	r = c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true, "clear_secrets": []string{"alert_url"}}, 400)
	if !strings.Contains(string(r.Body), "值班群机器人地址") {
		t.Fatalf("应点出缺的必填项: %s", r.Body)
	}
}

func TestAdminChannelsValidateBeforeSave(t *testing.T) {
	e := newEnv(t, withChannels)
	_, c := e.as(enum.RoleSuper)
	_, ops := e.as(enum.RoleOperator)
	ops.expect("GET", "/api/admin/channels", nil, 403)
	ops.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": false}, 403)

	before := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.channel_update'`)
	// 打开短信但缺密钥
	r := c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": true, "values": map[string]string{"sign_name": "速通", "template_code": "SMS_1", "access_key_id": "LTAI"}}, 400)
	if !strings.Contains(string(r.Body), "AccessKey Secret") {
		t.Fatalf("%s", r.Body)
	}
	// 模板 CODE 格式不对：保存前试构造就拒绝（字段名换成中文）
	r = c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": true,
		"values": map[string]string{"sign_name": "速通", "template_code": "bad", "access_key_id": "LTAI"}, "secrets": map[string]string{"access_key_secret": "x0123456789"}}, 400)
	if !strings.Contains(string(r.Body), "未保存") {
		t.Fatalf("%s", r.Body)
	}
	// 微信私钥不是 PEM
	r = c.expect("PUT", "/api/admin/channels/wechat_pay", map[string]any{"enabled": true,
		"values":  map[string]string{"mch_id": "1900000001", "app_id": "wx1", "cert_serial": "ABC", "public_key_id": "PUB_KEY_ID_1", "notify_base": "https://www.example.test"},
		"secrets": map[string]string{"private_key": "not a pem", "api_v3_key": strings.Repeat("a", 32), "public_key": "nope"}}, 400)
	if !strings.Contains(string(r.Body), "商户 API 私钥") {
		t.Fatalf("%s", r.Body)
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.channel_update'`) != before || e.count(`SELECT count(*) FROM channel_secrets`) != 0 {
		t.Fatal("校验失败时什么都不该写")
	}
	// 关着时可以先存一半（不试构造）
	c.expect("PUT", "/api/admin/channels/sms", map[string]any{"enabled": false, "values": map[string]string{"sign_name": "速通"},
		"secrets": map[string]string{"access_key_secret": "x0123456789"}}, 200)
	// 通用设置接口不能改渠道配置（绕过校验、把密钥写进 system_settings）
	c.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{{"key": "channel_sms", "value": map[string]any{"enabled": true}}}, "reason": "x"}, 400)
	// 未知渠道、未知字段
	c.expect("PUT", "/api/admin/channels/nope", map[string]any{}, 404)
	c.expect("PUT", "/api/admin/channels/sms", map[string]any{"values": map[string]string{"access_key_secret": "x"}}, 400)

	// 站点信息：链接只能是 http(s) 或站内路径；保存后公开读取得到
	c.expect("PUT", "/api/admin/channels/site", map[string]any{"values": map[string]string{"license_url": "javascript:alert(1)"}}, 400)
	c.expect("PUT", "/api/admin/channels/site", map[string]any{"values": map[string]string{"icp_no": "苏ICP备2026000001号-1", "vats_no": "苏B2-20260001",
		"license_url": "https://www.gsxt.gov.cn/x", "rules_url": "/rules"}}, 200)
	e.d.Settings.Invalidate()
	if s := e.d.Settings.Site(context.Background()); s.VATSNo != "苏B2-20260001" || s.RulesURL != "/rules" || s.ICPNo == "" {
		t.Fatalf("站点信息: %+v", s)
	}
	// 通用设置列表里渠道配置只读
	var all struct {
		Items []settingDTO `json:"items"`
	}
	c.expect("GET", "/api/admin/settings", nil, 200).decode(t, &all)
	n := 0
	for _, it := range all.Items {
		if chancfg.IsSettingsKey(it.Key) {
			n++
			if !it.ReadOnly || it.Group == "other" || it.Label == it.Key {
				t.Fatalf("%s 应只读、有分组和中文名: %+v", it.Key, it)
			}
			var m map[string]any
			_ = json.Unmarshal(it.Value, &m)
			for k := range m {
				if sp, _ := chancfg.SpecByKey(it.Key); func() bool { f, ok := sp.Field(k); return ok && f.Secret }() {
					t.Fatalf("%s 的设置对象里出现了密钥字段 %s", it.Key, k)
				}
			}
		}
	}
	if n != len(chancfg.Specs) {
		t.Fatalf("渠道配置项 %d 个", n)
	}
}

// 支付渠道「测试」提示里的真实验证金额跟随单笔充值下限设置，不写死 ¥10。
func TestChannelTestRechargeMinFollowsSetting(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if got := e.h.rechargeMin(ctx); got != 10_000_000 {
		t.Fatalf("默认单笔下限应为 ¥10，得到 %d", got)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE system_settings SET value = '20000000'::jsonb WHERE key = 'recharge_min'`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings.Invalidate()
	if got := e.h.rechargeMin(ctx); got != 20_000_000 {
		t.Fatalf("改成 ¥20 后应读到 20000000，得到 %d", got)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE system_settings SET value = '0'::jsonb WHERE key = 'recharge_min'`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings.Invalidate()
	if got := e.h.rechargeMin(ctx); got != 10_000_000 {
		t.Fatalf("不合法的值应回落到默认 ¥10，得到 %d", got)
	}
}

// 渠道卡片的「当前生效来源」——后台配置 / 环境变量 / 未配置；环境变量版本以装配层登记的为准，后台生效时也标出 env_configured。
func TestAdminChannelsSourceLabel(t *testing.T) {
	e := newEnv(t, withChannels)
	_, c := e.as(enum.RoleSuper)
	type item struct {
		Code          string `json:"code"`
		Source        string `json:"source"`
		SourceLabel   string `json:"source_label"`
		EnvConfigured bool   `json:"env_configured"`
	}
	list := func() map[string]item {
		var l struct {
			Items []item `json:"items"`
		}
		c.expect("GET", "/api/admin/channels", nil, 200).decode(t, &l)
		m := map[string]item{}
		for _, it := range l.Items {
			m[it.Code] = it
		}
		return m
	}
	m := list()
	if m[chancfg.SMS].Source != "none" || m[chancfg.SMS].SourceLabel != "未配置" || m[chancfg.SMS].EnvConfigured {
		t.Fatalf("默认未配置: %+v", m[chancfg.SMS])
	}
	if m[chancfg.SiteInfo].SourceLabel != "后台配置" {
		t.Fatalf("站点信息恒为后台配置: %+v", m[chancfg.SiteInfo])
	}
	// 装配层登记：短信、支付宝有环境变量版本的客户端
	e.d.Channels.SetEnvFallback(map[string]bool{chancfg.SMS: true, chancfg.Alipay: true})
	m = list()
	if m[chancfg.SMS].Source != "env" || m[chancfg.SMS].SourceLabel != "环境变量" || !m[chancfg.SMS].EnvConfigured {
		t.Fatalf("短信应显示环境变量: %+v", m[chancfg.SMS])
	}
	if m[chancfg.Wechat].SourceLabel != "未配置" {
		t.Fatalf("微信没登记: %+v", m[chancfg.Wechat])
	}
	// 后台打开机器人（构造时不发外部请求）：后台配置生效；没有环境变量版本
	robot := newFakeRobot(t)
	c.expect("PUT", "/api/admin/channels/robots", map[string]any{"enabled": true,
		"values": map[string]string{"alert_kind": "wecom"}, "secrets": map[string]string{"alert_url": robot.srv.URL + "/cgi-bin/webhook/send?key=K", "alert_secret": "S"},
		"reason": "接值班群"}, 200)
	m = list()
	if m[chancfg.Robots].Source != "db" || m[chancfg.Robots].SourceLabel != "后台配置" || m[chancfg.Robots].EnvConfigured {
		t.Fatalf("机器人应是后台配置: %+v", m[chancfg.Robots])
	}
}
