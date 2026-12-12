package kyc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/kycprovider"
)

// 实名自动核验。

// countingProvider 包一层，数调用次数（验证开关关着时不发请求）。
type countingProvider struct {
	inner kycprovider.Verifier
	n     atomic.Int32
}

func (c *countingProvider) Name() string { return c.inner.Name() }
func (c *countingProvider) Verify(ctx context.Context, r kycprovider.Request) (kycprovider.Result, error) {
	c.n.Add(1)
	return c.inner.Verify(ctx, r)
}

var codeSeq atomic.Int64

// idWithCode 生成第 15～17 位为 code 的身份证号（Fake 按它模拟结果）。
func idWithCode(code string) string {
	n := codeSeq.Add(1)
	first := fmt.Sprintf("110105199003%02d%s", 1+n%28, code)
	return first + string(ResidentIDCheck(first))
}

// usccWithCode 生成第 15～17 位为 code 的统一社会信用代码。
func usccWithCode(code string) string {
	n := codeSeq.Add(1)
	first := fmt.Sprintf("91110000MA%04d%s", n%10000, code)
	return first + string(USCCCheck(first))
}

func (e *env) kycRow(uid int64) (status int16, manual *string, detail providerDetail) {
	e.t.Helper()
	var raw []byte
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, manual_reason, provider_detail FROM identity_verifications WHERE user_id = $1
		ORDER BY submitted_at DESC, id DESC LIMIT 1`, uid).Scan(&status, &manual, &raw); err != nil {
		e.t.Fatal(err)
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &detail); err != nil {
			e.t.Fatal(err)
		}
	}
	return
}

func reasonOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func failedItems(d providerDetail) []string {
	out := []string{}
	for _, c := range d.Checks {
		if !c.Match {
			out = append(out, c.Item)
		}
	}
	return out
}

// 没有开关；没接核验渠道（未配置、开发替身 ManualOnly、服务商只配了未接入）时不调渠道，个人、企业都按「未调用核验渠道」转人工，人工只点一次。
func TestKYCNoProviderManual(t *testing.T) {
	for _, p := range []kycprovider.Verifier{kycprovider.Unconfigured{}, kycprovider.New(kycprovider.Config{Provider: "vendor"})} {
		e := newEnv(t, p)
		u := e.user("13800006001")
		var ks stateDTO
		if c, ec := e.do(u, "GET", "/api/console/account/kyc", nil, &ks); c != 200 || ks.IndividualAuto {
			t.Fatalf("individual_auto off %d %s %+v", c, ec, ks)
		}
		var rec recordDTO
		if c, ec := e.do(u, "POST", "/api/console/account/kyc", individual(idWithCode("123")), &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
			t.Fatalf("submit %d %s %+v", c, ec, rec)
		}
		st, mr, d := e.kycRow(u.uid)
		if st != enum.KYCPending || reasonOf(mr) != ManualNotCalled || d.Called || d.Unavailable {
			t.Fatalf("no provider: %d %s %+v", st, reasonOf(mr), d)
		}
		b := e.user("13800006002")
		ent := map[string]any{"kind": "enterprise", "real_name": "青禾智能科技有限公司", "id_no": usccWithCode("123"), "legal_person_name": "张三",
			"operator_name": "张三", "operator_phone": "13900000002", "operator_email": "a@b.cn", "materials": []string{e.file(b, "kyc/2026/11/d1.png")}}
		if c, ec := e.do(b, "POST", "/api/console/account/kyc", ent, &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
			t.Fatalf("enterprise %d %s", c, ec)
		}
		if _, mr, d := e.kycRow(b.uid); reasonOf(mr) != ManualNotCalled || d.Called {
			t.Fatalf("enterprise no provider %s %+v", reasonOf(mr), d)
		}
		// 人工一次通过即生效，不进事后抽查
		op := e.staff(enum.RoleOperator)
		if c, ec := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": "材料齐全"}, nil); c != 200 {
			t.Fatalf("approve %d %s", c, ec)
		}
		if st, _, _ := e.kycRow(b.uid); st != enum.KYCApproved {
			t.Fatalf("approved %d", st)
		}
		var n int
		if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM kyc_audits`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("no audits %d %v", n, err)
		}
	}
}

// 个人：一致的自动通过（不进抽查）；不一致、服务不可用进人工并显示差异；生产没配渠道时不发请求、按未调用转人工。
func TestKYCIndividualAutoVerify(t *testing.T) {
	e := newEnv(t, kycprovider.Fake{})
	op := e.staff(enum.RoleOperator)

	u := e.user("13800006011")
	var ks stateDTO
	if c, ec := e.do(u, "GET", "/api/console/account/kyc", nil, &ks); c != 200 || !ks.IndividualAuto {
		t.Fatalf("individual_auto on %d %s %+v", c, ec, ks)
	}
	var rec recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", individual(idWithCode("123")), &rec); c != 201 || int16(rec.Status) != enum.KYCApproved || !rec.AutoApproved {
		t.Fatalf("auto %d %s %+v", c, ec, rec)
	}
	_, _, d := e.kycRow(u.uid)
	if d.Route != "auto" || !d.Called || len(d.Checks) != 2 || len(failedItems(d)) != 0 || d.Rule != ruleIndividual.Name {
		t.Fatalf("detail %+v", d)
	}
	var n int64
	var rule string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*), max(auto_rule) FROM audit_logs WHERE action = 'kyc.auto_approve' AND object_id = $1 AND actor_type = $2`,
		rec.ID, enum.ActorSystem).Scan(&n, &rule); err != nil || n != 1 || rule != ruleIndividual.Name {
		t.Fatalf("audit %d %s %v", n, rule, err)
	}
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM auto_actions WHERE rule = $1 AND object_id = $2`, ruleIndividual.Name, rec.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("auto_actions %d", n)
	}
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM kyc_audits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("no audit sample %d %v", n, err)
	}

	// 不一致 → 人工，显示差异
	f := e.user("13800006012")
	if c, _ := e.do(f, "POST", "/api/console/account/kyc", individual(idWithCode("000")), &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
		t.Fatalf("mismatch %+v", rec)
	}
	_, mr, d := e.kycRow(f.uid)
	if reasonOf(mr) != ManualFailed || d.Route != "manual" || fmt.Sprint(failedItems(d)) != "[name]" {
		t.Fatalf("mismatch %s %+v", reasonOf(mr), d)
	}
	var det adminDetailDTO
	if c, _ := e.do(op, "GET", "/api/admin/kyc/"+rec.ID, nil, &det); c != 200 || len(det.VerifyDetail) == 0 {
		t.Fatalf("admin detail diff %d %s", c, det.VerifyDetail)
	}
	// 服务不可用 → 人工
	g := e.user("13800006013")
	e.do(g, "POST", "/api/console/account/kyc", individual(idWithCode("555")), &rec)
	if st, mr, d := e.kycRow(g.uid); st != enum.KYCPending || reasonOf(mr) != ManualUnavailable || !d.Unavailable {
		t.Fatalf("unavailable %d %s %+v", st, reasonOf(mr), d)
	}
	// 生产没配渠道（Unconfigured）：不调、按未调用转人工
	e.d.KYC = kycprovider.Unconfigured{}
	h := e.user("13800006014")
	if e.do(h, "GET", "/api/console/account/kyc", nil, &ks); ks.IndividualAuto {
		t.Fatal("unconfigured provider should not report individual_auto")
	}
	e.do(h, "POST", "/api/console/account/kyc", individual(idWithCode("123")), &rec)
	if st, mr, _ := e.kycRow(h.uid); st != enum.KYCPending || reasonOf(mr) != ManualNotCalled {
		t.Fatalf("unconfigured %d %s", st, reasonOf(mr))
	}

	// 人工队列按原因分组
	var list adminList
	if c, _ := e.do(op, "GET", "/api/admin/kyc?reason="+ManualUnavailable, nil, &list); c != 200 || list.Total != 1 ||
		list.ReasonCounts[ManualUnavailable] != 1 || list.ReasonCounts[ManualFailed] != 1 || list.ReasonCounts[ManualNotCalled] != 1 {
		t.Fatalf("grouped list %d %+v", list.Total, list.ReasonCounts)
	}
	if c, _ := e.do(op, "GET", "/api/admin/kyc?reason=bogus", nil, nil); c != 400 {
		t.Fatalf("bad reason %d", c)
	}
}

func (e *env) enterprise(c client, uscc, legal, legalID, operator string) map[string]any {
	return map[string]any{"kind": "enterprise", "real_name": "青禾智能科技有限公司" + uscc[10:14], "id_no": uscc, "legal_person_name": legal,
		"legal_person_id_no": legalID, "operator_name": operator, "operator_phone": "13900000002", "operator_email": "a@b.cn",
		"materials": []string{e.file(c, "kyc/2026/11/"+uscc+".png")}}
}

// 企业：四项一致 + 经办人是已实名的法定代表人本人 → 自动通过；经办人不是法定代表人 → 人工一次通过（不再进抽查）；
// 各项不一致与服务不可用 → 人工并显示差异。
func TestKYCEnterpriseAutoVerify(t *testing.T) {
	e := newEnv(t, kycprovider.Fake{})
	op := e.staff(enum.RoleOperator)

	// 先通过个人实名（张三），再以法定代表人本人身份提交企业实名
	u := e.user("13800006021")
	legalID := idWithCode("123")
	var rec recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", individual(legalID), &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatalf("individual %+v", rec)
	}
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", e.enterprise(u, usccWithCode("123"), "张三", legalID, "张三"), &rec); c != 201 ||
		int16(rec.Status) != enum.KYCApproved || !rec.AutoApproved {
		t.Fatalf("enterprise auto %d %s %+v", c, ec, rec)
	}
	_, _, d := e.kycRow(u.uid)
	if d.Operator == nil || !d.Operator.Match || len(failedItems(d)) != 0 || d.Rule != ruleEnterprise.Name {
		t.Fatalf("enterprise detail %+v", d)
	}
	if kt, _, _ := e.userRow(u.uid); kt != enum.KYCEnterprise {
		t.Fatalf("kyc type %d", kt)
	}

	// 只看名字不算：经办人、法定代表人同名，但本账号没有个人实名 → 人工
	v := e.user("13800006022")
	e.do(v, "POST", "/api/console/account/kyc", e.enterprise(v, usccWithCode("123"), "李四", idWithCode("123"), "李四"), &rec)
	if st, mr, d := e.kycRow(v.uid); st != enum.KYCPending || reasonOf(mr) != ManualOperatorNotLegal || d.Operator == nil || d.Operator.Match {
		t.Fatalf("name only %d %s %+v", st, reasonOf(mr), d.Operator)
	}
	// 经办人不是法定代表人 → 人工；人工一次通过即生效
	w := e.user("13800006023")
	e.do(w, "POST", "/api/console/account/kyc", e.enterprise(w, usccWithCode("123"), "王五", "", "赵六"), &rec)
	if _, mr, _ := e.kycRow(w.uid); reasonOf(mr) != ManualOperatorNotLegal {
		t.Fatalf("operator %s", reasonOf(mr))
	}
	if c, ec := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": "授权书盖章齐全"}, nil); c != 200 {
		t.Fatalf("approve %d %s", c, ec)
	}
	if st, _, _ := e.kycRow(w.uid); st != enum.KYCApproved {
		t.Fatalf("manual approve %d", st)
	}

	// 四项各自不一致、服务不可用 → 人工并显示差异
	for i, x := range []struct{ code, reason, item string }{{"000", ManualFailed, "name"}, {"111", ManualFailed, "legal_person"},
		{"222", ManualFailed, "reg_status"}, {"555", ManualUnavailable, ""}} {
		c := e.user(fmt.Sprintf("1380000603%d", i))
		e.do(c, "POST", "/api/console/account/kyc", e.enterprise(c, usccWithCode(x.code), "孙七", "", "孙七"), &rec)
		st, mr, d := e.kycRow(c.uid)
		if st != enum.KYCPending || reasonOf(mr) != x.reason || (x.item != "" && fmt.Sprint(failedItems(d)) != "["+x.item+"]") {
			t.Fatalf("%s: %d %s %v", x.code, st, reasonOf(mr), failedItems(d))
		}
	}

	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM kyc_audits`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("no audits %d %v", n, err)
	}
}

// 回调路径（异步渠道）走同一套判断：企业经办人不是法定代表人 → 人工。
func TestKYCCallbackEnterpriseRoute(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderNotCalled})
	u := e.user("13800006041")
	var rec recordDTO
	e.do(u, "POST", "/api/console/account/kyc", e.enterprise(u, usccWithCode("123"), "王五", "", "赵六"), &rec)
	if _, mr, _ := e.kycRow(u.uid); reasonOf(mr) != ManualNotCalled {
		t.Fatalf("waiting callback %s", reasonOf(mr))
	}
	b, _ := json.Marshal(map[string]any{"ref": rec.ID, "outcome": enum.ProviderPassed})
	r := httptest.NewRequest("POST", "/api/callback/kyc/fake", bytes.NewReader(b))
	r.Header.Set("X-Fake-Sign", "ok")
	wr := httptest.NewRecorder()
	e.h.ServeHTTP(wr, r)
	if st, mr, d := e.kycRow(u.uid); wr.Code != 200 || st != enum.KYCPending || reasonOf(mr) != ManualFailed || d.Route != "manual" {
		t.Fatalf("callback %d %d %s", wr.Code, st, reasonOf(mr))
	}
	// 渠道回调说「一致」但没给四项比对 → 按不一致，人工
	if r := normalizeResult(enum.IdentityEnterprise, kycprovider.Result{Outcome: enum.ProviderPassed}); r.Outcome != enum.ProviderFailed {
		t.Fatalf("enterprise without checks %+v", r)
	}
	if r := normalizeResult(enum.IdentityIndividual, kycprovider.Result{Outcome: enum.ProviderPassed}); r.Outcome != enum.ProviderPassed {
		t.Fatalf("individual without checks %+v", r)
	}
}

// 审查修正：之后提交过别人的个人实名（哪怕被驳回），旧的那条不再算经办人本人。
func TestKYCOperatorIgnoresSwitchedIdentity(t *testing.T) {
	e := newEnv(t, kycprovider.Fake{})
	op := e.staff(enum.RoleOperator)
	u := e.user("13800006061")
	legalID := idWithCode("123")
	var rec recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", individual(legalID), &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatalf("individual %+v", rec)
	}
	e.clk.Advance(time.Minute)
	other := individual(idWithCode("000")) // 核验不一致 → 人工
	other["real_name"] = "李四"
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", other, &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
		t.Fatalf("switch %+v", rec)
	}
	if c, ec := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/reject", map[string]any{"opinion": "证件与本人不符"}, nil); c != 200 {
		t.Fatalf("reject %d %s", c, ec)
	}
	e.clk.Advance(time.Minute)
	e.do(u, "POST", "/api/console/account/kyc", e.enterprise(u, usccWithCode("123"), "张三", legalID, "张三"), &rec)
	st, mr, d := e.kycRow(u.uid)
	if st != enum.KYCPending || reasonOf(mr) != ManualOperatorNotLegal || d.Operator == nil || d.Operator.Match {
		t.Fatalf("switched identity %d %s %+v", st, reasonOf(mr), d.Operator)
	}
	// 同一主体换证被驳回的不影响：原实名仍生效，照样算经办人本人
	v := e.user("13800006062")
	vid := idWithCode("123")
	e.do(v, "POST", "/api/console/account/kyc", individual(vid), &rec)
	if st, _, _ := e.kycRow(v.uid); st != enum.KYCApproved {
		t.Fatalf("v individual %d", st)
	}
	oc, err := operatorIsLegal(e.ctx, e.d.DB, v.uid, e.clk.Now(), "张三", "张三", ptrStr(e.d.Hasher.Hash("id_no", vid)))
	if err != nil || !oc.Match {
		t.Fatalf("same subject %+v %v", oc, err)
	}
}

func ptrStr(s string) *string { return &s }
