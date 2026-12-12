package chancfg

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/settings"
)

type countingOpener struct {
	inner crypto.PurposeOpener
	n     atomic.Int64
}

func (c *countingOpener) OpenFor(ctx context.Context, p crypto.Purpose, s crypto.Sealed, aad string) ([]byte, error) {
	c.n.Add(1)
	return c.inner.OpenFor(ctx, p, s, aad)
}

func localKMS(t *testing.T) *crypto.LocalKMS {
	t.Helper()
	k, err := crypto.NewLocalKMS("v1", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSpecsConsistent(t *testing.T) {
	seen := map[string]bool{}
	for _, sp := range Specs {
		if seen[sp.Code] || seen[sp.SettingsKey] {
			t.Fatalf("重复的渠道 %s", sp.Code)
		}
		seen[sp.Code], seen[sp.SettingsKey] = true, true
		names := map[string]bool{}
		for _, f := range sp.Fields {
			if names[f.Name] || f.Name == "enabled" || f.Label == "" {
				t.Fatalf("%s.%s 重名、用了保留名或没有中文名", sp.Code, f.Name)
			}
			names[f.Name] = true
			if f.PEM && !f.Secret {
				t.Fatalf("%s.%s：PEM 字段一律按密钥保存", sp.Code, f.Name)
			}
		}
		if !IsSettingsKey(sp.SettingsKey) {
			t.Fatal(sp.SettingsKey)
		}
	}
}

func TestNormalizeAndCandidate(t *testing.T) {
	sp, _ := SpecOf(SMS)
	if _, err := Normalize(sp, Change{Values: map[string]string{"nope": "x"}}); err == nil {
		t.Fatal("未知字段应拒绝")
	}
	if _, err := Normalize(sp, Change{Values: map[string]string{"access_key_secret": "x"}}); err == nil {
		t.Fatal("密钥字段不能当普通值传（会进 system_settings 明文）")
	}
	if _, err := Normalize(sp, Change{SetSecrets: map[string]string{"sign_name": "x"}}); err == nil {
		t.Fatal("普通字段不能当密钥传")
	}
	if _, err := Normalize(sp, Change{SetSecrets: map[string]string{"access_key_secret": "  "}}); err == nil {
		t.Fatal("空密钥应提示用清除")
	}
	if _, err := Normalize(sp, Change{SetSecrets: map[string]string{"access_key_secret": "a"}, ClearSecrets: []string{"access_key_secret"}}); err == nil {
		t.Fatal("同时替换与清除应拒绝")
	}
	rb, _ := SpecOf(Robots)
	if _, err := Normalize(rb, Change{Values: map[string]string{"alert_kind": "slack"}}); err == nil {
		t.Fatal("机器人种类只能取 wecom / dingtalk / feishu")
	}
	em, _ := SpecOf(Email)
	for _, v := range []string{"ops", "ops@localhost", "运维 <ops@example.com>"} {
		if _, err := Normalize(em, Change{Values: map[string]string{"alert_to": v}}); err == nil {
			t.Fatalf("运行告警接收邮箱 %q 格式错误应拒绝", v)
		}
	}
	for _, v := range []string{"", "ops@example.com"} {
		if _, err := Normalize(em, Change{Values: map[string]string{"alert_to": v}}); err != nil {
			t.Fatalf("运行告警接收邮箱 %q 应通过：%v", v, err)
		}
	}
	n, err := Normalize(sp, Change{Enabled: true, Values: map[string]string{"sign_name": " 速通 "}})
	if err != nil || n.Values["sign_name"] != "速通" || n.Values["template_code"] != "" {
		t.Fatalf("应去空白并补齐全部非密钥字段: %+v %v", n, err)
	}
	// 打开时必填（密钥算已有的）
	_, err = Candidate(sp, Config{Secrets: map[string]string{}}, n)
	var ve *ValidationError
	if !errors.As(err, &ve) || !strings.Contains(ve.Msg, "AccessKey Secret") || !strings.Contains(ve.Msg, "验证码模板 CODE") {
		t.Fatalf("应列出缺的必填项: %v", err)
	}
	n.Values["template_code"], n.Values["access_key_id"] = "SMS_1", "LTAI"
	c, err := Candidate(sp, Config{Secrets: map[string]string{"access_key_secret": "old"}}, n)
	if err != nil || c.Get("access_key_secret") != "old" {
		t.Fatalf("没替换的密钥沿用旧值: %v", err)
	}
	// 旧密钥解不开、这次又没重填：打开时不让保存
	if _, err := Candidate(sp, Config{Problems: []string{"access_key_secret 解密失败"}}, n); err == nil {
		t.Fatal("旧密钥解不开时要求重填")
	}
	n.SetSecrets = map[string]string{"access_key_secret": "new"}
	if c, err := Candidate(sp, Config{Problems: []string{"access_key_secret 解密失败"}}, n); err != nil || c.Get("access_key_secret") != "new" {
		t.Fatalf("重填了就可以: %v", err)
	}
	// 关着时不检查必填（可以先存一半）
	if _, err := Candidate(sp, Config{}, Change{Values: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRoundTripSecretsNeverInSettings(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	k := localKMS(t)
	env := crypto.NewEnvelope(k)
	op := &countingOpener{inner: env}
	set := settings.New(pool)
	st := New(set, pool, op, crypto.NewEncryptOnly(k))
	sp, _ := SpecOf(Email)

	c, err := st.Load(ctx, Email)
	if err != nil || c.Enabled || len(c.Secrets) != 0 {
		t.Fatalf("迁移默认值：未开通、没有密钥: %+v %v", c, err)
	}
	const secret = "dm-secret-ABCDEFGHIJKLMNOP"
	ch, err := Normalize(sp, Change{Enabled: true, Values: map[string]string{"account_name": "notice@mail.example.com", "access_key_id": "LTAI-x"},
		SetSecrets: map[string]string{"access_key_secret": secret}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(ctx, pool, sp, ch, 7); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	c, err = st.Load(ctx, Email)
	if err != nil || !c.Ready() || c.Get("access_key_secret") != secret || c.Get("account_name") != "notice@mail.example.com" {
		t.Fatalf("读回: %+v %v", c, err)
	}
	// 明文不在任何表里：system_settings 的对象没有密钥字段，channel_secrets 只有密文
	var leaks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM system_settings WHERE value::text LIKE '%' || $1 || '%'`, secret).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("system_settings 里出现了密钥明文: %d %v", leaks, err)
	}
	var cipher []byte
	if err := pool.QueryRow(ctx, `SELECT cipher FROM channel_secrets WHERE channel = 'email' AND field = 'access_key_secret'`).Scan(&cipher); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cipher, []byte(secret)) {
		t.Fatal("channel_secrets 存的不是密文")
	}
	// 密文挪到别的字段解不开（AAD 绑定渠道 + 字段）
	if _, err := pool.Exec(ctx, `INSERT INTO channel_secrets (channel, field, cipher) VALUES ('sms', 'access_key_secret', $1)`, cipher); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	if sms, err := st.Load(ctx, SMS); err != nil || len(sms.Problems) != 1 || sms.Get("access_key_secret") != "" {
		t.Fatalf("挪用的密文应解不开: %+v %v", sms, err)
	}
	// 状态只有「已设置」与时间
	stt, err := st.SecretStates(ctx, pool, Email)
	if err != nil || !stt["access_key_secret"].Set || stt["access_key_secret"].UpdatedAt == nil {
		t.Fatalf("%+v %v", stt, err)
	}
	// 密文没变不重复解密（解不开的会每次重试，先删掉那一行）
	if _, err := pool.Exec(ctx, `DELETE FROM channel_secrets WHERE channel = 'sms'`); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	_, _ = st.Load(ctx, Email)
	before := op.n.Load()
	for i := 0; i < 3; i++ {
		st.Invalidate()
		if _, err := st.Load(ctx, Email); err != nil {
			t.Fatal(err)
		}
	}
	if op.n.Load() != before {
		t.Fatalf("密文没变不应重复解密：%d → %d", before, op.n.Load())
	}
	// 清除
	if err := st.Save(ctx, pool, sp, Change{Enabled: false, Values: ch.Values, ClearSecrets: []string{"access_key_secret"}}, 7); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	if c, _ := st.Load(ctx, Email); c.Enabled || c.Get("access_key_secret") != "" {
		t.Fatalf("清除后: %+v", c)
	}
	// 本进程不能解（probe）：Problems 里点出字段，不带明文
	smsSp, _ := SpecOf(SMS)
	if err := st.Save(ctx, pool, smsSp, Change{Values: map[string]string{}, SetSecrets: map[string]string{"access_key_secret": "x0123456789"}}, 7); err != nil {
		t.Fatal(err)
	}
	ro := New(set, pool, crypto.NewScoped(k), nil)
	if c, _ := ro.Load(ctx, SMS); len(c.Problems) != 1 || !strings.Contains(c.Problems[0], "解不开") {
		t.Fatalf("没有解密权限: %+v", c.Problems)
	}
	// 没有加密能力（encrypter 为 nil）时保存密钥给出运维指引
	if err := ro.Save(ctx, pool, sp, Change{Values: ch.Values, SetSecrets: map[string]string{"access_key_secret": "x"}}, 7); !errors.Is(err, ErrNoChannelKey) {
		t.Fatalf("应返回 ErrNoChannelKey: %v", err)
	}
}

func TestLiveRebuildsOnlyOnChange(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	k := localKMS(t)
	env := crypto.NewEnvelope(k)
	st := New(settings.New(pool), pool, env, env)
	sp, _ := SpecOf(SMS)
	var builds atomic.Int64
	live := NewLive(st, SMS, func(c Config) (string, error) {
		builds.Add(1)
		if c.Get("sign_name") == "坏" {
			return "", errors.New("签名不对")
		}
		return c.Get("sign_name") + "/" + c.Get("access_key_secret"), nil
	}, nil)
	if _, ok := live.Get(ctx); ok || builds.Load() != 0 {
		t.Fatal("没打开时不构造")
	}
	save := func(sign, secret string) {
		ch := Change{Enabled: true, Values: map[string]string{"sign_name": sign}, SetSecrets: map[string]string{}}
		if secret != "" {
			ch.SetSecrets["access_key_secret"] = secret
		}
		n, err := Normalize(sp, ch)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Save(ctx, pool, sp, n, 1); err != nil {
			t.Fatal(err)
		}
		st.Invalidate()
	}
	save("速通", "s1")
	for i := 0; i < 3; i++ {
		if v, ok := live.Get(ctx); !ok || v != "速通/s1" {
			t.Fatalf("%q %v", v, ok)
		}
	}
	if builds.Load() != 1 {
		t.Fatalf("配置没变只构造一次: %d", builds.Load())
	}
	save("速通", "s2") // 只换密钥也要重建
	if v, _ := live.Get(ctx); v != "速通/s2" || builds.Load() != 2 {
		t.Fatalf("换密钥后应重建: %q %d", v, builds.Load())
	}
	save("坏", "")
	if _, ok := live.Get(ctx); ok {
		t.Fatal("构造失败时不可用")
	}
	if st := live.Status(ctx); !st.Enabled || st.Ready || st.Error == "" {
		t.Fatalf("状态应说明原因: %+v", st)
	}
	// 其他进程最长 TTL 后读到新配置（这里把 TTL 缩短模拟）
	st.ttl = 10 * time.Millisecond
	save("速通", "s3")
	time.Sleep(20 * time.Millisecond)
	if v, _ := live.Get(ctx); v != "速通/s3" {
		t.Fatalf("TTL 过后应读到新配置: %q", v)
	}
}

// 访问凭证库——渠道选了凭证就用凭证的 AccessKey（覆盖渠道里单独填写的），凭证删了报错；没选时照旧要求单独填写；SMTP 方式不要 AccessKey。
func TestCredentialAndWhen(t *testing.T) {
	sms, _ := SpecOf(SMS)
	cr := Credential{ID: 7, Provider: ProviderAliyun, Name: "短信专用", AccessKeyID: "LTAI5tCredSms000001", Secret: "cred-secret"}
	ref := cr.Ref()
	look := func(id string) (Credential, bool) { return cr, id == ref }
	base := map[string]string{"sign_name": "签名", "template_code": "SMS_1"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	if _, err := Candidate(sms, Config{Secrets: map[string]string{}}, Change{Enabled: true, Values: with(nil)}); err == nil || !strings.Contains(err.Error(), "AccessKey") {
		t.Fatalf("没选凭证也没单独填写应报缺项: %v", err)
	}
	c, err := Candidate(sms, Config{Secrets: map[string]string{"access_key_secret": "old-own"}}, Change{Enabled: true, Values: with(map[string]string{CredentialIDField: ref})}, look)
	if err != nil || c.Get("access_key_id") != "LTAI5tCredSms000001" || c.Get("access_key_secret") != "cred-secret" {
		t.Fatalf("应用凭证: %v %v", err, c.Values)
	}
	if _, err := Candidate(sms, Config{Secrets: map[string]string{}}, Change{Enabled: true, Values: with(map[string]string{CredentialIDField: "akc_gone"})}, look); err == nil || !strings.Contains(err.Error(), "已删除") {
		t.Fatalf("凭证不存在应报错: %v", err)
	}
	own := Change{Enabled: true, Values: with(map[string]string{"access_key_id": "LTAIown000000000"}), SetSecrets: map[string]string{"access_key_secret": "own"}}
	if c, err := Candidate(sms, Config{Secrets: map[string]string{}}, own, look); err != nil || c.Get("access_key_secret") != "own" {
		t.Fatalf("单独填写: %v", err)
	}
	bad := cr
	bad.err = errors.New("x")
	if _, err := Candidate(sms, Config{Secrets: map[string]string{}}, Change{Enabled: true, Values: with(map[string]string{CredentialIDField: ref})},
		func(string) (Credential, bool) { return bad, true }); err == nil {
		t.Fatal("凭证解不开应报错")
	}

	em, _ := SpecOf(Email)
	smtp := Change{Enabled: true, Values: map[string]string{"mode": EmailModeSMTP, "account_name": "n@mail.example.com"}}
	if _, err := Candidate(em, Config{Secrets: map[string]string{}}, smtp); err == nil || !strings.Contains(err.Error(), "SMTP 密码") || strings.Contains(err.Error(), "AccessKey") {
		t.Fatalf("SMTP 方式只要 SMTP 密码: %v", err)
	}
	smtp.SetSecrets = map[string]string{"smtp_password": "pw"}
	if _, err := Candidate(em, Config{Secrets: map[string]string{}}, smtp); err != nil {
		t.Fatalf("%v", err)
	}
	api := Change{Enabled: true, Values: map[string]string{"account_name": "n@mail.example.com"}}
	if _, err := Candidate(em, Config{Secrets: map[string]string{}}, api); err == nil || strings.Contains(err.Error(), "SMTP") {
		t.Fatalf("API 方式要 AccessKey、不要 SMTP 密码: %v", err)
	}
	f, _ := em.Field("access_key_id")
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if !f.Active(get(nil)) || f.Active(get(map[string]string{"mode": "smtp"})) || f.Active(get(map[string]string{CredentialIDField: ref})) {
		t.Fatal("多条件 When")
	}
	in := CredentialInput{Name: " ", AccessKeyID: "LTAI5tCredSms000001", Secret: "s"}
	if err := in.normalize(true); err == nil {
		t.Fatal("备注必填")
	}
	in = CredentialInput{Name: "邮件专用", AccessKeyID: "bad id", Secret: "s"}
	if err := in.normalize(true); err == nil {
		t.Fatal("ID 格式")
	}
}
