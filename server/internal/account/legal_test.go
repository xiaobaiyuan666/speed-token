package account

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/signing"
)

// 协议正文的运营主体、补充条款占位渲染（纯函数）。
func TestRenderAgreement(t *testing.T) {
	op := settings.OperatorEntity{Name: "示例网络科技有限公司", USCC: "91320000MA00000000"}
	clauses := map[string]string{"tax_reporting": "{{operator.name}}将依法报送涉税信息。", "loop": "{{clause.loop}}"}
	got := RenderAgreement("签约方 {{ operator.name }}（{{operator.uscc}}），住所 {{operator.address}}。\n{{clause.tax_reporting}}\n{{clause.none}}{{clause.loop}}{{operator.x}}", op, clauses)
	want := "签约方 示例网络科技有限公司（91320000MA00000000），住所 （以平台公示为准）。\n示例网络科技有限公司将依法报送涉税信息。\n{{clause.none}}{{clause.loop}}{{operator.x}}"
	if got != want {
		t.Fatalf("render\n got %q\nwant %q", got, want)
	}
}

// 运营主体未填的项不渲染「（待填）」：「标签：占位」段整段省略，全部未填时括号一并去掉。
func TestRenderAgreementOmitsEmptyOperatorFields(t *testing.T) {
	tpl := "签约方为 {{operator.name}}（统一社会信用代码：{{operator.uscc}}；住所：{{operator.address}}；联系电话：{{operator.phone}}；电子邮箱：{{operator.email}}），下称「平台」。"
	op := settings.OperatorEntity{Name: "示例网络科技有限公司", USCC: "91320000MA00000000", Phone: "025-00000000"}
	got := RenderAgreement(tpl, op, nil)
	want := "签约方为 示例网络科技有限公司（统一社会信用代码：91320000MA00000000；联系电话：025-00000000），下称「平台」。"
	if got != want {
		t.Fatalf("partial\n got %q\nwant %q", got, want)
	}
	got = RenderAgreement(tpl, settings.OperatorEntity{Name: "示例网络科技有限公司"}, nil)
	if want := "签约方为 示例网络科技有限公司，下称「平台」。"; got != want {
		t.Fatalf("all empty\n got %q\nwant %q", got, want)
	}
	if strings.Contains(got, "待填") {
		t.Fatal(got)
	}
}

// 快照里为空的运营主体项取当前设置，快照里有值的照旧冻结。
func TestWithCurrentOperator(t *testing.T) {
	snap := settings.OperatorEntity{Name: "示例网络科技有限公司", Phone: "025-11111111"}
	cur := settings.OperatorEntity{Name: "改过的全称", USCC: "91320000MA00000000", Address: "南京市", Phone: "025-22222222", Email: "a@b.cn"}
	got := withCurrentOperator(snap, cur)
	want := settings.OperatorEntity{Name: "示例网络科技有限公司", USCC: "91320000MA00000000", Address: "南京市", Phone: "025-11111111", Email: "a@b.cn"}
	if got != want {
		t.Fatalf("got %+v", got)
	}
}

// 运营主体公示接口、正文渲染、签署记录存版本哈希与摘要版本、敏感个人信息单独同意记录。
func TestLegalD71(t *testing.T) {
	e := newEnv(t)
	e.d.Settings = settings.New(e.d.DB)

	var op settings.OperatorEntity
	if r := e.do(nil, "GET", "/api/agreements/operator", nil, &op); r.code != 200 || op.Name != settings.DefaultOperatorName || op.USCC != "" {
		t.Fatalf("operator %d %s", r.code, r.body)
	}
	// 对公收款账户公开；没配全为 null，配全后游客也能看到
	var pub struct {
		OfflinePayee *settings.OfflinePayee `json:"offline_payee"`
	}
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO system_settings (key, value) VALUES ('offline_payee', '{"name":"甲公司","bank":"","account":"1"}')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings = settings.New(e.d.DB)
	if r := e.do(nil, "GET", "/api/agreements/operator", nil, &pub); r.code != 200 || pub.OfflinePayee != nil {
		t.Fatalf("payee incomplete must be null: %s", r.body)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = '{"name":"甲公司","bank":"某银行某支行","account":"6222"}' WHERE key = 'offline_payee'`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings = settings.New(e.d.DB)
	if r := e.do(nil, "GET", "/api/agreements/operator", nil, &pub); r.code != 200 || pub.OfflinePayee == nil || pub.OfflinePayee.Bank != "某银行某支行" {
		t.Fatalf("payee public: %s", r.body)
	}

	// 运营登记含占位的新版本：正文渲染运营主体与条款；版本带正文哈希
	rec := httptest.NewRecorder()
	sid := ids.New()
	if _, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.Staff, sid, enum.RoleOperator); err != nil {
		t.Fatal(err)
	}
	opj := newJar()
	for _, c := range rec.Result().Cookies() {
		opj.cookies[c.Name] = c
	}
	opj.cookies["st_csrf"] = &http.Cookie{Name: "x-ignore", Value: opj.cookies["st_admin_csrf"].Value}
	var ad adminAgreementDTO
	body := map[string]any{"kind": "user_service", "version": "v2", "content": "# 用户服务协议\n\n签约方：{{operator.name}}\n\n{{clause.ai_content_label}}"}
	if r := e.do(opj, "POST", "/api/admin/agreements", body, &ad); r.code != 201 {
		t.Fatalf("create %d %s", r.code, r.body)
	}
	r := e.do(nil, "GET", ad.ContentURL, nil, nil)
	if r.code != 200 || !strings.Contains(string(r.body), "签约方："+settings.DefaultOperatorName) || !strings.Contains(string(r.body), "内容由 AI 生成") ||
		strings.Contains(string(r.body), "{{") {
		t.Fatalf("rendered %d %s", r.code, r.body)
	}
	// 改补充条款设置不改变已登记版本的文字（版本按登记时的快照渲染，改动须登记新版本并公示）
	var oldClauses []byte
	if err := e.d.DB.QueryRow(e.ctx, `SELECT value FROM system_settings WHERE key = 'agreement_clauses'`).Scan(&oldClauses); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = jsonb_set(value, '{ai_content_label}', '"改过的条款"') WHERE key = 'agreement_clauses'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = $1 WHERE key = 'agreement_clauses'`, oldClauses)
	})
	if r := e.do(nil, "GET", ad.ContentURL, nil, nil); r.code != 200 || strings.Contains(string(r.body), "改过的条款") || !strings.Contains(string(r.body), "内容由 AI 生成") {
		t.Fatalf("existing version text changed with settings %d %s", r.code, r.body)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE agreements SET render_params_sha256 = NULL WHERE content_key = (SELECT content_key FROM agreements WHERE render_params_sha256 IS NOT NULL LIMIT 1)`); err == nil {
		t.Fatal("render params snapshot of a registered version must be frozen")
	}
	var cur []agreementDTO
	e.do(nil, "GET", "/api/agreements/current", nil, &cur)
	var us agreementDTO
	for _, c := range cur {
		if c.ID == ad.ID {
			us = c
		}
	}
	if us.ContentSHA256 == nil || len(*us.ContentSHA256) != 64 {
		t.Fatalf("content sha %+v", us)
	}

	// 注册：摘要版本格式不对 400；正常时签署记录存正文哈希（触发器）与摘要版本、IP
	phone := randPhone()
	j := newJar()
	e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil)
	reg := map[string]any{"phone": phone, "code": "000000", "agreement_ids": []string{ad.ID, e.pv}, "summary_version": "bad version"}
	if r := e.do(j, "POST", "/api/auth/register", reg, nil); r.code != 400 {
		t.Fatalf("bad summary %d %s", r.code, r.body)
	}
	reg["summary_version"] = "reg-sum-1"
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/register", reg, &lr); r.code != 201 {
		t.Fatalf("register %d %s", r.code, r.body)
	}
	uid, _ := ids.Parse(ids.User, lr.UserID)
	aid, _ := ids.Parse(ids.Agreement, ad.ID)
	var sha, sum, ip *string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT content_sha256, summary_version, host(ip) FROM agreement_signatures WHERE agreement_id = $1 AND user_id = $2`,
		aid, uid).Scan(&sha, &sum, &ip); err != nil {
		t.Fatal(err)
	}
	if sha == nil || *sha != *us.ContentSHA256 || sum == nil || *sum != "reg-sum-1" || ip == nil || *ip == "" {
		t.Fatalf("signature sha=%v sum=%v ip=%v", sha, sum, ip)
	}
	// 签署时的渲染参数（运营主体 + 补充条款）有快照：模板 + 快照可以复现签署人看到的正文
	var tpl []byte
	if err := e.d.DB.QueryRow(e.ctx, `SELECT p.params FROM agreement_signatures s JOIN agreement_render_params p ON p.sha256 = s.render_params_sha256
		WHERE s.agreement_id = $1 AND s.user_id = $2`, aid, uid).Scan(&tpl); err != nil {
		t.Fatalf("render params snapshot: %v", err)
	}
	if !strings.Contains(string(tpl), settings.DefaultOperatorName) || !strings.Contains(string(tpl), "ai_content_label") {
		t.Fatalf("render params %s", tpl)
	}

	// 敏感个人信息单独同意
	for _, bad := range []map[string]any{{"scene": "x", "version": "kyc-1"}, {"scene": "kyc"}, {"scene": "payout", "version": "a b"}} {
		if r := e.do(j, "POST", "/api/console/account/sensitive-consents", bad, nil); r.code != 400 {
			t.Fatalf("bad consent %v %d %s", bad, r.code, r.body)
		}
	}
	if r := e.do(nil, "POST", "/api/console/account/sensitive-consents", map[string]any{"scene": "kyc", "version": "kyc-1"}, nil); r.code != 401 {
		t.Fatalf("anon consent %d", r.code)
	}
	// 版本须是服务端当前版本（signing.ConsentVersions）：旧页面缓存的版本返回 409
	if r := e.do(j, "POST", "/api/console/account/sensitive-consents", map[string]any{"scene": "kyc", "version": "kyc-1"}, nil); r.code != 409 {
		t.Fatalf("stale consent version %d %s", r.code, r.body)
	}
	for _, sc := range []string{"kyc", "payout"} {
		ver := signing.ConsentVersions[ConsentSceneKYC]
		if sc == "payout" {
			ver = signing.ConsentVersions[ConsentScenePayout]
		}
		if r := e.do(j, "POST", "/api/console/account/sensitive-consents", map[string]any{"scene": sc, "version": ver}, nil); r.code != 201 ||
			!strings.Contains(string(r.body), `"id":"spi_`) {
			t.Fatalf("consent %s %d %s", sc, r.code, r.body)
		}
	}
	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM sensitive_pi_consents WHERE user_id = $1 AND ip IS NOT NULL AND user_agent = 'st-test/1.0'
		AND ((scene = 1 AND version = $2) OR (scene = 2 AND version = $3))`, uid, signing.ConsentVersions[ConsentSceneKYC], signing.ConsentVersions[ConsentScenePayout]).Scan(&n); err != nil || n != 2 {
		t.Fatalf("consent rows %d %v", n, err)
	}
	// 登记时运营主体未填的项（快照为空）显示时取当前设置；登记时已有的值冻结；都没有时省略该段，不出现「（待填）」
	opBody := map[string]any{"kind": "user_service", "version": "v3", "content": "签约方 {{operator.name}}（统一社会信用代码：{{operator.uscc}}；联系电话：{{operator.phone}}）\n\n{{clause.ai_content_label}}"}
	var ad3 adminAgreementDTO
	if r := e.do(opj, "POST", "/api/admin/agreements", opBody, &ad3); r.code != 201 {
		t.Fatalf("create v3 %d %s", r.code, r.body)
	}
	if r := e.do(nil, "GET", ad3.ContentURL, nil, nil); r.code != 200 || !strings.Contains(string(r.body), "签约方 "+settings.DefaultOperatorName+"\n") ||
		strings.Contains(string(r.body), "待填") || strings.Contains(string(r.body), "统一社会信用代码") {
		t.Fatalf("empty operator fields %d %q", r.code, r.body)
	}
	var oldOp []byte
	if err := e.d.DB.QueryRow(e.ctx, `SELECT value FROM system_settings WHERE key = 'operator_entity'`).Scan(&oldOp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = $1 WHERE key = 'operator_entity'`, oldOp)
	})
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = value || '{"uscc": "91320000MA00000000", "phone": "025-12345678"}' WHERE key = 'operator_entity'`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings.Invalidate()
	if r := e.do(nil, "GET", ad3.ContentURL, nil, nil); r.code != 200 ||
		!strings.Contains(string(r.body), "（统一社会信用代码：91320000MA00000000；联系电话：025-12345678）") {
		t.Fatalf("fallback to current operator %d %q", r.code, r.body)
	}
	// 新登记的版本快照里已有电话：之后再改电话，这一版仍显示登记时的电话
	opBody["version"] = "v4"
	var ad4 adminAgreementDTO
	if r := e.do(opj, "POST", "/api/admin/agreements", opBody, &ad4); r.code != 201 {
		t.Fatalf("create v4 %d %s", r.code, r.body)
	}
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = value || '{"phone": "025-99999999"}' WHERE key = 'operator_entity'`); err != nil {
		t.Fatal(err)
	}
	e.d.Settings.Invalidate()
	if r := e.do(nil, "GET", ad4.ContentURL, nil, nil); r.code != 200 || !strings.Contains(string(r.body), "联系电话：025-12345678") {
		t.Fatalf("snapshot value must stay frozen %d %q", r.code, r.body)
	}
}
