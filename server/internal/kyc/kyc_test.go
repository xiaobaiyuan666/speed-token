package kyc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/signing"
)

// ---- 校验函数 ----

var idSeq atomic.Int64

// newResidentID 生成一个校验位正确、互不相同的身份证号。
func newResidentID() string {
	n := idSeq.Add(1)
	first := fmt.Sprintf("110105199003%02d%03d", 1+n%28, n%1000)
	return first + string(ResidentIDCheck(first))
}

func newUSCC() string {
	n := idSeq.Add(1)
	first := fmt.Sprintf("91110000MA%07d", n%10000000)
	return first + string(USCCCheck(first))
}

func TestValidators(t *testing.T) {
	today := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	id := newResidentID()
	if err := ValidResidentID(id, today); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	bad := id[:17] + string("10X98765432"[(1+indexOf("10X98765432", id[17]))%11])
	for _, s := range []string{bad, id[:17], "11010519900230123X", "110105" + "20991231" + "1234"} {
		if ValidResidentID(s, today) == nil {
			t.Errorf("should reject %s", s)
		}
	}
	if err := ValidResidentID("11010519491231002X", today); err != nil { // 公开示例号
		t.Fatalf("sample: %v", err)
	}
	u := newUSCC()
	if err := ValidUSCC(u); err != nil {
		t.Fatalf("%s: %v", u, err)
	}
	if ValidUSCC(u[:17]+"I") == nil || ValidUSCC("91350100M000100Y4") == nil {
		t.Fatal("uscc should reject")
	}
	if err := ValidUSCC("91350100M000100Y43"); err != nil { // 公开示例代码
		t.Fatalf("sample uscc: %v", err)
	}
	// 境外主体判定
	for _, n := range []string{"北京远航数据科技有限公司", "南京香港路餐饮管理有限公司", "示例网络科技有限公司"} {
		if err := DomesticEntity(n, u); err != nil {
			t.Fatalf("domestic %s: %v", n, err)
		}
	}
	for _, n := range []string{"香港示例有限公司", "Example Limited", "示例（香港）有限公司", "示例科技 (HK)", "澳门某某有限公司", "Acme Inc."} {
		if DomesticEntity(n, "") == nil {
			t.Errorf("should reject %s", n)
		}
	}
	// 港澳台地名开头的境内「字号（行政区划）」式名称：代码有效且登记机关在内地才放行
	for _, n := range []string{"澳门豆捞（深圳）餐饮管理有限公司", "香港满记甜品（上海）餐饮管理有限公司", "台湾大哥大（厦门）有限公司", "深圳市Hongkong贸易有限公司"} {
		if err := DomesticEntity(n, u); err != nil {
			t.Errorf("domestic brand-first %s: %v", n, err)
		}
		if DomesticEntity(n, "") == nil {
			t.Errorf("brand-first without uscc should reject %s", n)
		}
	}
	if DomesticEntity("香港示例有限公司", u) == nil {
		t.Error("hk name without mainland region part should reject even with uscc")
	}
	if DomesticEntity("北京远航数据科技有限公司", "91810000MA00000017") == nil {
		t.Fatal("hk registration code should reject")
	}
	if MaskName("张三") != "张*" || MaskName("欧阳娜娜") != "欧***" {
		t.Fatal("mask")
	}
	if ValidPersonName("张") == nil || ValidPersonName("张三1") == nil || ValidPersonName("阿依古丽·买买提") != nil {
		t.Fatal("person name")
	}
	if ValidEmail("a@b.cn") != nil || ValidEmail("a@b") == nil || ValidEmail("x") == nil {
		t.Fatal("email")
	}
}

func indexOf(s string, b byte) int { return bytes.IndexByte([]byte(s), b) }

// ---- 测试环境 ----

type fakeProvider struct{ outcome int16 }

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Verify(_ context.Context, req kycprovider.Request) (kycprovider.Result, error) {
	if f.outcome < 0 {
		return kycprovider.Result{}, errors.New("provider down")
	}
	return kycprovider.Result{Provider: "fake", ProviderRef: "ref-" + req.Ref, Outcome: f.outcome}, nil
}
func (f *fakeProvider) ParseNotify(r *http.Request) (string, kycprovider.Result, error) {
	if r.Header.Get("X-Fake-Sign") != "ok" {
		return "", kycprovider.Result{}, errors.New("bad sign")
	}
	var b struct {
		Ref     string `json:"ref"`
		Outcome int16  `json:"outcome"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		return "", kycprovider.Result{}, err
	}
	return b.Ref, kycprovider.Result{Provider: "fake", ProviderRef: "cb-" + b.Ref, Outcome: b.Outcome}, nil
}

type env struct {
	t     *testing.T
	d     *app.Deps
	h     http.Handler
	ctx   context.Context
	clk   *clock.Fake
	agrID string
}

func newEnv(t *testing.T, provider kycprovider.Verifier) *env {
	t.Helper()
	pool := dbtest.New(t)
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	kms, _ := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	hasher, _ := crypto.NewHasher("test-pepper-0123456789")
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	clk := clock.NewFake(time.Now().UTC())
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB: pool, Redis: rdb, Sessions: auth.NewManager(rdb, ur, sr, false), Settings: settings.New(pool),
		Encrypter: crypto.NewScoped(kms, crypto.PurposeEngineUserKey), Hasher: hasher, KYC: provider, Clock: clk}
	mux := http.NewServeMux()
	Register(mux, d)
	e := &env{t: t, d: d, h: httpx.Chain(mux, httpx.RequestMeta), ctx: context.Background(), clk: clk}
	// 当前生效的卖家协议
	aid := ids.New()
	if _, err := pool.Exec(e.ctx, `INSERT INTO agreements (id, kind, version, content_key, effective_from) VALUES ($1, 2, 'v1', 'agreement/x.md', now() - interval '1 day')`, aid); err != nil {
		t.Fatal(err)
	}
	e.agrID = ids.Format(ids.Agreement, aid)
	return e
}

func (e *env) setSetting(key, val string) {
	e.t.Helper()
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO system_settings (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, val); err != nil {
		e.t.Fatal(err)
	}
	e.d.Settings.Invalidate()
}

type client struct {
	uid     int64
	cookies []*http.Cookie
	csrf    string
	idem    string
	// noConsent：提交实名前不自动记敏感个人信息单独同意（默认像前端一样先记一条当前版本的同意再提交）
	noConsent bool
}

func (e *env) user(phone string) client {
	e.t.Helper()
	id := ids.New()
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, phone); err != nil {
		e.t.Fatal(err)
	}
	if err := EnsureSellerProfile(e.ctx, e.d.DB, id); err != nil {
		e.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.User, id, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.User, id) })
	return client{uid: id, cookies: rec.Result().Cookies(), csrf: s.CSRF}
}

func (e *env) staff(role int16) client {
	id := ids.New()
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, e.d.Sessions.Staff, id, role)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), e.d.Sessions.Staff, id) })
	return client{uid: id, cookies: rec.Result().Cookies(), csrf: s.CSRF}
}

func (e *env) file(c client, key string) string {
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256, name)
		VALUES ($1, $2, 1, 1, $3, 'image/png', 10, 'x', 'license.png')`, ids.New(), key, c.uid); err != nil {
		e.t.Fatal(err)
	}
	return key
}

// consent 记一条实名场景的单独同意（当前版本、测试时钟的此刻），模拟前端弹窗点「同意」。
func (e *env) consent(uid int64) {
	e.t.Helper()
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), uid, signing.ConsentSceneKYC, signing.ConsentVersions[signing.ConsentSceneKYC], e.clk.Now()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) do(c client, method, path string, body any, out any) (int, string) {
	e.t.Helper()
	if method == "POST" && path == "/api/console/account/kyc" && c.uid != 0 && !c.noConsent {
		e.consent(c.uid)
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	if c.csrf != "" {
		r.Header.Set(auth.CSRFHeader, c.csrf)
	}
	if c.idem != "" {
		r.Header.Set("Idempotency-Key", c.idem)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	var eb struct {
		Error struct {
			Code string `json:"code"`
			Next string `json:"next"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("decode %s: %v (%s)", path, err, rec.Body.String())
		}
	}
	code := eb.Error.Code
	if eb.Error.Next != "" {
		code += ":" + eb.Error.Next
	}
	return rec.Code, code
}

func (e *env) userRow(uid int64) (kycType int16, canSell bool, sellStatus int16) {
	e.t.Helper()
	if err := e.d.DB.QueryRow(e.ctx, `SELECT u.kyc_type, u.can_sell, sp.status FROM users u JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, uid).
		Scan(&kycType, &canSell, &sellStatus); err != nil {
		e.t.Fatal(err)
	}
	return
}

func (e *env) messages(uid int64) []int16 {
	rows, err := e.d.DB.Query(e.ctx, `SELECT kind FROM messages WHERE user_id = $1 ORDER BY created_at, id`, uid)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []int16
	for rows.Next() {
		var k int16
		_ = rows.Scan(&k)
		out = append(out, k)
	}
	return out
}

func individual(id string) map[string]any {
	return map[string]any{"kind": "individual", "real_name": "张三", "id_no": id, "materials": []string{}}
}

// ---- 流程测试 ----

// 个人实名（开发替身：不调第三方 → 人工）：提交并签协议 → 要求补充 → 补交 → 通过 → can_sell。
func TestIndividualManualFlow(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003001")
	op := e.staff(enum.RoleOperator)
	fin := e.staff(enum.RoleFinance)

	var st stateDTO
	if code, _ := e.do(u, "GET", "/api/console/account/kyc", nil, &st); code != 200 || st.Status != "none" || !st.CanSubmit {
		t.Fatalf("initial %+v", st)
	}
	body := individual(newResidentID())
	body["sign_seller_agreement_id"] = e.agrID
	body["valid_until"] = "2040-01-01"
	var rec recordDTO
	if code, ec := e.do(u, "POST", "/api/console/account/kyc", body, &rec); code != 201 {
		t.Fatalf("submit %d %s", code, ec)
	}
	if int16(rec.Status) != enum.KYCPending || rec.IDNoTail == "" || rec.RealName != "张三" || *rec.ValidUntil != "2040-01-01" {
		t.Fatalf("rec %+v", rec)
	}
	if _, cs, ss := e.userRow(u.uid); cs || ss != enum.SellerReviewing {
		t.Fatalf("after submit can_sell=%v seller=%d", cs, ss)
	}
	// 再提交 → 409
	if code, _ := e.do(u, "POST", "/api/console/account/kyc", individual(newResidentID()), nil); code != 409 {
		t.Fatalf("dup open %d", code)
	}
	// 补交只允许 NEED_MORE
	if code, _ := e.do(u, "POST", "/api/console/account/kyc/"+rec.ID+"/supplement", map[string]any{"note": "x"}, nil); code != 409 {
		t.Fatalf("supplement on pending %d", code)
	}
	// 财务不能审核；意见必填
	if code, _ := e.do(fin, "GET", "/api/admin/kyc", nil, nil); code != 403 {
		t.Fatalf("finance list %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/request-info", map[string]any{"opinion": " "}, nil); code != 400 {
		t.Fatalf("empty opinion %d", code)
	}
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/reject", map[string]any{}, nil); code != 400 { // 驳回仍必填
		t.Fatalf("empty reject opinion %d", code)
	}
	var list adminList
	if code, _ := e.do(op, "GET", "/api/admin/kyc", nil, &list); code != 200 || list.Total != 1 || list.Counts["pending"] != 1 {
		t.Fatalf("admin list %+v", list)
	}
	it := list.Items[0]
	if it.RealName != "张*" || it.IDNoMasked[len(it.IDNoMasked)-4:] != rec.IDNoTail || it.ManualReason == nil || *it.ManualReason != ManualNotCalled ||
		int16(it.ProviderResult) != enum.ProviderNotCalled {
		t.Fatalf("admin item %+v", it)
	}
	var det adminDetailDTO
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/request-info", map[string]any{"opinion": "请上传身份证背面"}, &det); code != 200 ||
		int16(det.Status) != enum.KYCNeedMore {
		t.Fatalf("request-info %d %+v", code, det.Status)
	}
	// 要求补充后不能直接通过
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": "ok"}, nil); code != 409 {
		t.Fatalf("approve need_more %d", code)
	}
	if code, _ := e.do(u, "GET", "/api/console/account/kyc", nil, &st); code != 200 || st.Status != "need_more" || !st.CanSupplement || st.CanSubmit {
		t.Fatalf("need_more state %+v", st)
	}
	// 补交：材料必须是自己的 kyc 文件
	other := e.user("13800003002")
	otherKey := e.file(other, "kyc/2026/11/other.png")
	if code, _ := e.do(u, "POST", "/api/console/account/kyc/"+rec.ID+"/supplement", map[string]any{"materials": []string{otherKey}}, nil); code != 400 {
		t.Fatalf("foreign material %d", code)
	}
	key := e.file(u, "kyc/2026/11/back.png")
	if code, _ := e.do(u, "POST", "/api/console/account/kyc/"+rec.ID+"/supplement", map[string]any{"materials": []string{key}, "note": "已补"}, &rec); code != 200 ||
		int16(rec.Status) != enum.KYCPending || len(rec.Materials) != 1 || rec.Materials[0].Name != "license.png" {
		t.Fatalf("supplement %+v", rec)
	}
	// 通过意见选填，空时记「通过」
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": " "}, &det); code != 200 || int16(det.Status) != enum.KYCApproved {
		t.Fatalf("approve %d", code)
	}
	if len(det.Timeline) != 4 || det.Timeline[0].Action != "submit" || det.Timeline[3].Action != "approve" || det.RealName != "张三" ||
		det.Timeline[3].Opinion == nil || *det.Timeline[3].Opinion != "通过" || det.Opinion == nil || *det.Opinion != "通过" {
		t.Fatalf("timeline %+v", det.Timeline)
	}
	var auditOp string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT after->>'opinion' FROM audit_logs WHERE action = 'kyc.approve' ORDER BY created_at DESC LIMIT 1`).Scan(&auditOp); err != nil || auditOp != "通过" {
		t.Fatalf("audit opinion %q %v", auditOp, err)
	}
	// 重复审核 → 409
	if code, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/reject", map[string]any{"opinion": "x"}, nil); code != 409 {
		t.Fatalf("re-decide %d", code)
	}
	if kt, cs, ss := e.userRow(u.uid); kt != enum.KYCIndividual || !cs || ss != enum.SellerApproved {
		t.Fatalf("after approve kyc_type=%d can_sell=%v seller=%d", kt, cs, ss)
	}
	msgs := e.messages(u.uid)
	want := []int16{3, 1, 5} // need_more, approved, sell_opened
	if fmt.Sprint(msgs) != fmt.Sprint(want) {
		t.Fatalf("messages %v want %v", msgs, want)
	}
	var el eligibilityResp
	if code, _ := e.do(u, "GET", "/api/console/sell/eligibility", nil, &el); code != 200 || !el.CanSell || el.KYCStatus != "approved" ||
		!el.AgreementSigned || !el.CurrentAgreementSigned || el.Next != nil || el.ListingLimit != 5 {
		t.Fatalf("eligibility %+v", el)
	}
	// 前端合拢补的只读字段：签署时间与版本、结算参数（0002_defaults）；测试库没有平台默认费率时 service_fee_ppm 为 null
	if el.AgreementSignedAt == nil || el.AgreementSignedVersion == nil || el.SettleMinMicros != 100_000_000 || el.StatementDay != 10 ||
		el.IndividualSettlementEnabled || el.SelfOperated {
		t.Fatalf("eligibility extras %+v", el)
	}
	// 免审上架（默认开）：开通满 auto_approve_min_days（14）天后才可能免审，界面据此告诉新卖家哪天起能直接上架
	if !el.AutoApproveOn || el.AutoApproveDays != 14 || el.AutoApproveFrom == nil || el.AgreementSignedAt == nil ||
		el.AutoApproveFrom.Before(el.AgreementSignedAt.AddDate(0, 0, 14).Add(-time.Second)) {
		t.Fatalf("auto approve from %+v", el)
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'identity_verification'`).Scan(&n)
	if n != 4 { // submit, request_info, supplement, approve
		t.Fatalf("audit %d", n)
	}
	// 密文能用 worker 权限解开，AAD 绑定记录
	var enc []byte
	_ = e.d.DB.QueryRow(e.ctx, `SELECT id_no_enc FROM identity_verifications WHERE id = (SELECT id FROM identity_verifications WHERE user_id = $1)`, u.uid).Scan(&enc)
	if _, err := crypto.Unpack(enc); err != nil {
		t.Fatalf("unpack %v", err)
	}
}

// 企业实名：材料必填 → 驳回（卖出能力 REJECTED）→ 重新提交生成新记录（REVIEWING）。
func TestEnterpriseRejectResubmit(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003011")
	op := e.staff(enum.RoleSuper)
	code := newUSCC()
	body := map[string]any{"kind": "enterprise", "real_name": "北京远航数据科技有限公司", "id_no": code, "legal_person_name": "李四",
		"legal_person_id_no": newResidentID(), "operator_name": "王五", "operator_phone": "13900000001", "operator_email": "ops@example.com",
		"materials": []string{}, "sign_seller_agreement_id": e.agrID}
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 400 {
		t.Fatalf("enterprise w/o materials %d", c)
	}
	body["materials"] = []string{e.file(u, "kyc/2026/11/license.png")}
	body["operator_email"] = "bad"
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 400 {
		t.Fatalf("bad email %d", c)
	}
	body["operator_email"] = "ops@example.com"
	// 不接受境外主体（含关联的香港公司），也不接受港澳台登记机关的代码
	for _, name := range []string{"香港示例有限公司", "Example HK Limited", "示例科技（香港）有限公司"} {
		body["real_name"] = name
		if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 400 {
			t.Fatalf("foreign entity %s %d", name, c)
		}
	}
	body["real_name"] = "北京远航数据科技有限公司"
	hk := "91810000MA0000001"
	body["id_no"] = hk + string(USCCCheck(hk))
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 400 {
		t.Fatalf("hk uscc %d", c)
	}
	body["id_no"] = code
	var rec recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", body, &rec); c != 201 {
		t.Fatalf("submit %d %s", c, ec)
	}
	if rec.OperatorPhone == nil || *rec.OperatorPhone != "139****0001" {
		t.Fatalf("phone mask %+v", rec.OperatorPhone)
	}
	// 企业实名存统一社会信用代码明文（开票信息带出税号用）
	var org *string
	if err := e.d.DB.QueryRow(context.Background(), `SELECT org_code FROM identity_verifications WHERE user_id = $1`, u.uid).Scan(&org); err != nil || org == nil || *org != code {
		t.Fatalf("org_code %v %v", org, err)
	}
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/reject", map[string]any{"opinion": "营业执照不清晰"}, nil); c != 200 {
		t.Fatalf("reject %d", c)
	}
	if _, cs, ss := e.userRow(u.uid); cs || ss != enum.SellerRejected {
		t.Fatalf("after reject seller=%d", ss)
	}
	var st stateDTO
	e.do(u, "GET", "/api/console/account/kyc", nil, &st)
	if st.Status != "rejected" || !st.CanSubmit || st.Latest.Opinion == nil || *st.Latest.Opinion != "营业执照不清晰" {
		t.Fatalf("state %+v", st)
	}
	delete(body, "sign_seller_agreement_id") // 已签过，重新提交不必再签
	var rec2 recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, &rec2); c != 201 || rec2.ID == rec.ID {
		t.Fatalf("resubmit %d %s", c, rec2.ID)
	}
	if _, _, ss := e.userRow(u.uid); ss != enum.SellerReviewing {
		t.Fatalf("resubmit seller=%d", ss)
	}
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rec2.ID+"/approve", map[string]any{"opinion": "ok"}, nil); c != 200 {
		t.Fatalf("approve %d", c)
	}
	if kt, cs, _ := e.userRow(u.uid); kt != enum.KYCEnterprise || !cs {
		t.Fatalf("enterprise approved kt=%d cs=%v", kt, cs)
	}
}

// 第三方核验通过的个人实名自动 APPROVED；关联命中只记进详情、照样自动通过；渠道失败时转人工。
func TestAutoApproveAndRelated(t *testing.T) {
	fp := &fakeProvider{outcome: enum.ProviderPassed}
	e := newEnv(t, fp)
	a := e.user("13800003021")
	idA := newResidentID()
	var rec recordDTO
	if c, ec := e.do(a, "POST", "/api/console/account/kyc", individual(idA), &rec); c != 201 || int16(rec.Status) != enum.KYCApproved || !rec.AutoApproved {
		t.Fatalf("auto approve %d %s %+v", c, ec, rec)
	}
	if kt, cs, _ := e.userRow(a.uid); kt != enum.KYCIndividual || cs { // 未签协议，不能卖
		t.Fatalf("auto approved kt=%d cs=%v", kt, cs)
	}
	// 同一证件另一个账号 → 409（一个主体只绑一个账号）
	b := e.user("13800003022")
	if c, _ := e.do(b, "POST", "/api/console/account/kyc", individual(idA), nil); c != 409 {
		t.Fatalf("dup subject %d", c)
	}
	// 企业法人证件号 = A 的证件号 → 关联命中（企业本来就人工），审核列表里能看到命中
	ent := map[string]any{"kind": "enterprise", "real_name": "青禾智能科技有限公司", "id_no": newUSCC(), "legal_person_name": "张三",
		"legal_person_id_no": idA, "operator_name": "王五", "operator_phone": "13900000002", "operator_email": "a@b.cn",
		"materials": []string{e.file(b, "kyc/2026/11/b.png")}}
	if c, ec := e.do(b, "POST", "/api/console/account/kyc", ent, &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
		t.Fatalf("enterprise %d %s", c, ec)
	}
	op := e.staff(enum.RoleOperator)
	var det adminDetailDTO
	if c, _ := e.do(op, "GET", "/api/admin/kyc/"+rec.ID, nil, &det); c != 200 || len(det.RelatedHits) != 1 || det.RelatedHits[0].Kind != "legal_person" ||
		det.RelatedHits[0].UserID != ids.Format(ids.User, a.uid) {
		t.Fatalf("related %+v", det.RelatedHits)
	}
	// 个人：A 的身份证号被 B 企业用作法人 → C（另一个人）不受影响；但若 C 用 B 法人号（= idA）提交 → 409（A 已实名）
	// 关联命中不再单独转人工，命中写进详情供参考：D 的付款账户与 A 相同
	d := e.user("13800003023")
	for _, uid := range []int64{a.uid, d.uid} {
		if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 3, 'payhash')`, ids.New(), uid); err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := e.do(d, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatalf("related individual %d %+v", c, rec.Status)
	}
	var mr *string
	var hits int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT manual_reason, (provider_detail->>'related_hits')::int FROM identity_verifications WHERE user_id = $1`, d.uid).Scan(&mr, &hits)
	if mr != nil || hits == 0 {
		t.Fatalf("related hit kept as reference only: %v %d", mr, hits)
	}
	// 渠道出错 → 按未调用转人工，提交照常成功
	fp.outcome = -1
	g := e.user("13800003025")
	if c, _ := e.do(g, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec); c != 201 || int16(rec.ProviderResult) != enum.ProviderNotCalled {
		t.Fatalf("provider down %d %+v", c, rec)
	}
}

// 两个账号同一证件同时在审：先通过的生效，后一个通过时 409。
func TestApproveRaceSameSubject(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	id := newResidentID()
	a, b := e.user("13800003031"), e.user("13800003032")
	var ra, rb recordDTO
	e.do(a, "POST", "/api/console/account/kyc", individual(id), &ra)
	e.do(b, "POST", "/api/console/account/kyc", individual(id), &rb)
	if ra.ID == "" || rb.ID == "" {
		t.Fatal("both pending expected")
	}
	op := e.staff(enum.RoleOperator)
	var det adminDetailDTO
	e.do(op, "GET", "/api/admin/kyc/"+rb.ID, nil, &det)
	if len(det.RelatedHits) != 1 || det.RelatedHits[0].Kind != "identity" {
		t.Fatalf("identity hit %+v", det.RelatedHits)
	}
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+ra.ID+"/approve", map[string]any{"opinion": "ok"}, nil); c != 200 {
		t.Fatal("approve a")
	}
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rb.ID+"/approve", map[string]any{"opinion": "ok"}, nil); c != 409 {
		t.Fatalf("approve b %d", c)
	}
}

// 已实名后变更主体（个人升级企业）：原记录立即 EXPIRED、can_sell 置 false；新记录通过后恢复。
func TestInfoChangeExpiresOld(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003041")
	body := individual(newResidentID())
	body["sign_seller_agreement_id"] = e.agrID
	var rec recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatal("auto approve")
	}
	if _, cs, ss := e.userRow(u.uid); !cs || ss != enum.SellerApproved {
		t.Fatal("can_sell after auto approve")
	}
	ent := map[string]any{"kind": "enterprise", "real_name": "张三科技有限公司", "id_no": newUSCC(), "legal_person_name": "张三",
		"operator_name": "张三", "operator_phone": "13900000003", "operator_email": "z@s.cn", "materials": []string{e.file(u, "kyc/2026/11/z.png")}}
	var rec2 recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", ent, &rec2); c != 201 {
		t.Fatalf("change %d %s", c, ec)
	}
	var st1 int16
	var reason string
	_ = e.d.DB.QueryRow(e.ctx, `SELECT status, expire_reason FROM identity_verifications WHERE id = $1`, mustParse(t, rec.ID)).Scan(&st1, &reason)
	if st1 != enum.KYCExpired || reason != ExpireChanged {
		t.Fatalf("old %d %s", st1, reason)
	}
	if kt, cs, ss := e.userRow(u.uid); kt != 0 || cs || ss != enum.SellerApproved {
		t.Fatalf("during change kt=%d cs=%v ss=%d", kt, cs, ss)
	}
	// 闸门：卖出写接口被拦（kyc_required）
	var el Eligibility
	e.do(u, "GET", "/api/console/sell/eligibility", nil, &el)
	if el.CanSell || el.Next == nil || *el.Next != "kyc" {
		t.Fatalf("eligibility during change %+v", el)
	}
	op := e.staff(enum.RoleOperator)
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rec2.ID+"/approve", map[string]any{"opinion": "ok"}, nil); c != 200 {
		t.Fatal("approve change")
	}
	if kt, cs, _ := e.userRow(u.uid); kt != enum.KYCEnterprise || !cs {
		t.Fatalf("after change kt=%d cs=%v", kt, cs)
	}
}

func mustParse(t *testing.T, s string) int64 {
	id, err := ids.Parse(ids.IdentityVerify, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 单独签卖家协议：未实名 403 kyc_required；NEED_MORE 也不行；PENDING 可签（REVIEWING）；已实名签后立即开通。
func TestSignSellerAgreement(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003051")
	sign := map[string]any{"agreement_id": e.agrID}
	if c, ec := e.do(u, "POST", "/api/console/sell/agreements/sign", sign, nil); c != 403 || ec != "kyc_required:kyc" {
		t.Fatalf("no kyc %d %s", c, ec)
	}
	var rec recordDTO
	e.do(u, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec)
	op := e.staff(enum.RoleOperator)
	e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/request-info", map[string]any{"opinion": "补"}, nil)
	if c, ec := e.do(u, "POST", "/api/console/sell/agreements/sign", sign, nil); c != 403 || ec != "kyc_required:kyc" {
		t.Fatalf("need_more %d %s", c, ec)
	}
	e.do(u, "POST", "/api/console/account/kyc/"+rec.ID+"/supplement", map[string]any{"note": "补了"}, nil)
	// 旧版本协议 → 400
	if c, _ := e.do(u, "POST", "/api/console/sell/agreements/sign", map[string]any{"agreement_id": ids.Format(ids.Agreement, 12345)}, nil); c != 400 {
		t.Fatalf("stale version %d", c)
	}
	var el Eligibility
	if c, _ := e.do(u, "POST", "/api/console/sell/agreements/sign", sign, &el); c != 200 || el.SellStatus != enum.SellerStatus(enum.SellerReviewing) || el.CanSell {
		t.Fatalf("sign pending %d %+v", c, el)
	}
	// 重复签幂等
	if c, _ := e.do(u, "POST", "/api/console/sell/agreements/sign", sign, &el); c != 200 {
		t.Fatal("sign again")
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM agreement_signatures WHERE user_id = $1`, u.uid).Scan(&n)
	if n != 1 {
		t.Fatalf("signatures %d", n)
	}
	e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": "ok"}, nil)
	e.do(u, "GET", "/api/console/sell/eligibility", nil, &el)
	if !el.CanSell || el.SellStatus != enum.SellerStatus(enum.SellerApproved) {
		t.Fatalf("after approve %+v", el)
	}

	// 已实名、未签：签完立即开通
	v := e.user("13800003052")
	e.do(v, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec)
	e.do(op, "POST", "/api/admin/kyc/"+rec.ID+"/approve", map[string]any{"opinion": "ok"}, nil)
	e.do(v, "GET", "/api/console/sell/eligibility", nil, &el)
	if el.CanSell || el.Next == nil || *el.Next != "seller_agreement" || !el.CanSignAgreement {
		t.Fatalf("approved unsigned %+v", el)
	}
	if c, _ := e.do(v, "POST", "/api/console/sell/agreements/sign", sign, &el); c != 200 || !el.CanSell {
		t.Fatalf("sign approved %+v", el)
	}
	// 冻结后 RecomputeCanSell 为假（admin 冻结时调用）
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE seller_profiles SET status = 4 WHERE user_id = $1`, v.uid); err != nil {
		t.Fatal(err)
	}
	before, after, err := RecomputeCanSell(e.ctx, e.d.DB, v.uid)
	if err != nil || !before || after {
		t.Fatalf("recompute frozen %v %v %v", before, after, err)
	}
}

// 证件过期任务：APPROVED → EXPIRED，can_sell 置 false，站内信；未过期的不动；重复跑幂等。
func TestExpireCheck(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003061")
	w := e.user("13800003062")
	tomorrow := today(e.clk.Now()).AddDate(0, 0, 1).Format(time.DateOnly)
	for _, c := range []client{u, w} {
		b := individual(newResidentID())
		b["sign_seller_agreement_id"], b["valid_until"] = e.agrID, tomorrow
		if code, _ := e.do(c, "POST", "/api/console/account/kyc", b, nil); code != 201 {
			t.Fatal("submit")
		}
	}
	if n, err := ExpireCheck(e.ctx, e.d, e.clk.Now()); err != nil || n != 0 {
		t.Fatalf("nothing yet %d %v", n, err)
	}
	// w 的证件改成长期有效
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE identity_verifications SET valid_until = NULL WHERE user_id = $1`, w.uid); err != nil {
		t.Fatal(err)
	}
	// u 有一个在售挂牌：实名失效时在同一事务里被 asset 暂停（seller_frozen）
	lid := ids.New()
	for _, q := range []string{
		`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
			VALUES ('m-kyc', 'M', 'v', 1, 1, 1, 0, 0, 1) ON CONFLICT DO NOTHING`,
		`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint, source_tag, protocol)
			VALUES ($1, $2, 'a', 'https://relay.example.com/v1', 'relay.example.com', '\x00', '\x00', 'v1', 'fp-kyc', 2, 1)`,
		`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, version)
			VALUES ($1, $1, $2, 'm-kyc', 'up', 1, 2, '` + ids.ShortCode() + `', 4, 1)`,
	} {
		args := []any{lid, u.uid}
		if !strings.Contains(q, "$1") {
			args = nil
		}
		if _, err := e.d.DB.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	e.clk.Advance(72 * time.Hour)
	if n, err := ExpireCheck(e.ctx, e.d, e.clk.Now()); err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	var lst int16
	var pr *string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT status, pause_reason FROM listings WHERE id = $1`, lid).Scan(&lst, &pr); err != nil ||
		lst != enum.ListingPaused || pr == nil || *pr != enum.PauseSellerFrozen {
		t.Fatalf("listing after expire status=%d reason=%v err=%v", lst, pr, err)
	}
	if n, _ := ExpireCheck(e.ctx, e.d, e.clk.Now()); n != 0 {
		t.Fatal("idempotent")
	}
	if kt, cs, ss := e.userRow(u.uid); kt != 0 || cs || ss != enum.SellerApproved {
		t.Fatalf("expired kt=%d cs=%v ss=%d", kt, cs, ss)
	}
	if _, cs, _ := e.userRow(w.uid); !cs {
		t.Fatal("w unaffected")
	}
	msgs := e.messages(u.uid)
	if msgs[len(msgs)-1] != 4 {
		t.Fatalf("expired message %v", msgs)
	}
	var st stateDTO
	e.do(u, "GET", "/api/console/account/kyc", nil, &st)
	if st.Status != "expired" || !st.CanSubmit || *st.Latest.ExpireReason != ExpireIDExpired {
		t.Fatalf("state %+v", st)
	}
	// 提交时证件已过期 → 400
	b := individual(newResidentID())
	b["valid_until"] = "2020-01-01"
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", b, nil); c != 400 {
		t.Fatalf("expired doc %d", c)
	}
}

// Idempotency-Key：同键同体返回原记录；同键不同体 409。
func TestSubmitIdempotency(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003071")
	u.idem = "idem-1"
	body := individual(newResidentID())
	var r1, r2 recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, &r1); c != 201 {
		t.Fatal("first")
	}
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", body, &r2); c != 200 || r2.ID != r1.ID {
		t.Fatalf("replay %d %s %s", c, r1.ID, r2.ID)
	}
	body["real_name"] = "李四"
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 409 || ec != "idempotency_conflict" {
		t.Fatalf("conflict %d %s", c, ec)
	}
}

// 并发提交：同一用户只有一条成功，其余 409。
func TestConcurrentSubmit(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003081")
	var wg sync.WaitGroup
	var ok, conflict atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := e.do(u, "POST", "/api/console/account/kyc", individual(newResidentID()), nil)
			switch c {
			case 201:
				ok.Add(1)
			case 409:
				conflict.Add(1)
			default:
				t.Errorf("unexpected %d", c)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 5 {
		t.Fatalf("ok=%d conflict=%d", ok.Load(), conflict.Load())
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM identity_verifications WHERE user_id = $1`, u.uid).Scan(&n)
	if n != 1 {
		t.Fatalf("rows %d", n)
	}
}

// 异步回调：验签失败 401；通过 → 自动 APPROVED；重复回调幂等；未知渠道 404。
func TestProviderCallback(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderNotCalled})
	u := e.user("13800003091")
	var rec recordDTO
	e.do(u, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec)
	if int16(rec.Status) != enum.KYCPending {
		t.Fatal("pending expected")
	}
	cb := func(provider, sign string, outcome int16) int {
		b, _ := json.Marshal(map[string]any{"ref": rec.ID, "outcome": outcome})
		r := httptest.NewRequest("POST", "/api/callback/kyc/"+provider, bytes.NewReader(b))
		r.Header.Set("X-Fake-Sign", sign)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	if c := cb("other", "ok", 1); c != 404 {
		t.Fatalf("unknown provider %d", c)
	}
	if c := cb("fake", "bad", 1); c != 401 {
		t.Fatalf("bad sign %d", c)
	}
	if c := cb("fake", "ok", enum.ProviderPassed); c != 200 {
		t.Fatalf("callback %d", c)
	}
	if c := cb("fake", "ok", enum.ProviderFailed); c != 200 {
		t.Fatalf("replay %d", c)
	}
	var st int16
	var pr int16
	_ = e.d.DB.QueryRow(e.ctx, `SELECT status, provider_result FROM identity_verifications WHERE user_id = $1`, u.uid).Scan(&st, &pr)
	if st != enum.KYCApproved || pr != enum.ProviderPassed {
		t.Fatalf("after callback %d %d", st, pr)
	}
}

// 开发替身没有回调：一律 404。
func TestManualOnlyCallback404(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	r := httptest.NewRequest("POST", "/api/callback/kyc/manual", bytes.NewReader([]byte(`{}`)))
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("%d", w.Code)
	}
}

// 冻结 / 解冻卖出能力（admin 调用）：只能 APPROVED ↔ FROZEN；冻结后 can_sell=false、eligibility.frozen；解冻恢复；幂等。
func TestSetSellFrozen(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003101")
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, true, "x", time.Now()); err == nil {
		t.Fatal("freeze NONE should fail")
	}
	b := individual(newResidentID())
	b["sign_seller_agreement_id"] = e.agrID
	e.do(u, "POST", "/api/console/account/kyc", b, nil)
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, true, " ", time.Now()); err == nil {
		t.Fatal("reason required")
	}
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, true, "疑似关联交易", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, true, "疑似关联交易", time.Now()); err != nil {
		t.Fatal("idempotent freeze")
	}
	var el Eligibility
	e.do(u, "GET", "/api/console/sell/eligibility", nil, &el)
	if el.CanSell || !el.Frozen || el.FrozenReason == nil || *el.FrozenReason != "疑似关联交易" || el.Next != nil {
		t.Fatalf("frozen %+v", el)
	}
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, false, "复核无问题", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.do(u, "GET", "/api/console/sell/eligibility", nil, &el)
	if !el.CanSell || el.Frozen || el.FrozenReason != nil {
		t.Fatalf("unfrozen %+v", el)
	}
	msgs := e.messages(u.uid)
	if fmt.Sprint(msgs[len(msgs)-2:]) != "[6 7]" {
		t.Fatalf("messages %v", msgs)
	}
}

// 方案：证件到期前 30、7、1 天站内信（去重、只发最近一档）；同一主体换证在到期前通过的，实名与挂牌不中断。
func TestExpireRemindAndRenewal(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003071")
	idNo := newResidentID()
	b := individual(idNo)
	b["sign_seller_agreement_id"], b["valid_until"] = e.agrID, today(e.clk.Now()).AddDate(0, 0, 40).Format(time.DateOnly)
	var rec recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", b, &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatal("submit")
	}
	remindKeys := func() []string {
		rows, err := e.d.DB.Query(e.ctx, `SELECT dedupe_key FROM messages WHERE user_id = $1 AND kind = 10 ORDER BY created_at`, u.uid)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s[strings.LastIndex(s, ":")+1:])
		}
		return out
	}
	if n, err := ExpireRemind(e.ctx, e.d, e.clk.Now()); err != nil || n != 0 {
		t.Fatalf("40 days left %d %v", n, err)
	}
	e.clk.Advance(11 * 24 * time.Hour) // 剩 30 天
	if n, _ := ExpireRemind(e.ctx, e.d, e.clk.Now()); n != 1 {
		t.Fatalf("30 days %d", n)
	}
	if n, _ := ExpireRemind(e.ctx, e.d, e.clk.Now()); n != 0 {
		t.Fatal("dedupe")
	}
	var st stateDTO
	e.do(u, "GET", "/api/console/account/kyc", nil, &st)
	if st.ExpiringOn == nil || st.RenewWindowDays != RenewWindowDays {
		t.Fatalf("state expiring %+v", st)
	}
	e.clk.Advance(25 * 24 * time.Hour) // 剩 5 天：跳过的档不补发，只发 7 天那档
	ExpireRemind(e.ctx, e.d, e.clk.Now())
	if got := remindKeys(); len(got) != 2 || got[0] != "30" || got[1] != "7" {
		t.Fatalf("reminders %v", got)
	}
	// 换证：同一证件号，原实名不失效，卖出能力不中断；新证件审核通过后原记录才失效
	nb := individual(idNo)
	nb["valid_until"] = today(e.clk.Now()).AddDate(10, 0, 0).Format(time.DateOnly)
	e.d.KYC = kycprovider.ManualOnly{} // 走人工审核，看审核中的状态
	var rec2 recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", nb, &rec2); c != 201 {
		t.Fatalf("renew %d %s", c, ec)
	}
	if kt, cs, _ := e.userRow(u.uid); kt == 0 || !cs {
		t.Fatalf("renewal pending must keep kyc kt=%d cs=%v", kt, cs)
	}
	e.do(u, "GET", "/api/console/account/kyc", nil, &st)
	if st.Status != "pending" || st.Active == nil || st.Active.ID != rec.ID {
		t.Fatalf("state during renewal %+v", st)
	}
	if n, _ := ExpireRemind(e.ctx, e.d, e.clk.Now()); n != 0 {
		t.Fatal("no reminder while renewal pending")
	}
	op := e.staff(enum.RoleOperator)
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rec2.ID+"/approve", map[string]any{"opinion": "ok"}, nil); c != 200 {
		t.Fatal("approve renewal")
	}
	var oldSt int16
	_ = e.d.DB.QueryRow(e.ctx, `SELECT status FROM identity_verifications WHERE id = $1`, mustParse(t, rec.ID)).Scan(&oldSt)
	if kt, cs, _ := e.userRow(u.uid); oldSt != enum.KYCExpired || kt == 0 || !cs {
		t.Fatalf("after renewal old=%d kt=%d cs=%v", oldSt, kt, cs)
	}
	// 到期很远时提交同一主体（补材料、提前续期）：原实名同样保持有效，卖出能力不中断
	w := e.user("13800003072")
	e.d.KYC = &fakeProvider{outcome: enum.ProviderPassed}
	wid := newResidentID()
	wb := individual(wid)
	wb["sign_seller_agreement_id"], wb["valid_until"] = e.agrID, today(e.clk.Now()).AddDate(2, 0, 0).Format(time.DateOnly)
	var wrec recordDTO
	e.do(w, "POST", "/api/console/account/kyc", wb, &wrec)
	e.d.KYC = kycprovider.ManualOnly{}
	wb2 := individual(wid)
	wb2["valid_until"] = today(e.clk.Now()).AddDate(5, 0, 0).Format(time.DateOnly)
	var wrec2 recordDTO
	if c, ec := e.do(w, "POST", "/api/console/account/kyc", wb2, &wrec2); c != 201 {
		t.Fatalf("same subject far from expiry %d %s", c, ec)
	}
	if kt, cs, _ := e.userRow(w.uid); kt == 0 || !cs {
		t.Fatalf("same subject must keep old kt=%d cs=%v", kt, cs)
	}
	// 新记录被驳回：原记录保留（到原证件到期）
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+wrec2.ID+"/reject", map[string]any{"opinion": "材料不清晰"}, nil); c != 200 {
		t.Fatal("reject same-subject")
	}
	var wOld int16
	_ = e.d.DB.QueryRow(e.ctx, `SELECT status FROM identity_verifications WHERE id = $1`, mustParse(t, wrec.ID)).Scan(&wOld)
	if _, cs, _ := e.userRow(w.uid); wOld != enum.KYCApproved || !cs {
		t.Fatalf("rejected same-subject must keep old old=%d cs=%v", wOld, cs)
	}
}

// 同一主体换证被驳回后（审查修正）：原实名仍生效，资格页按已实名、能签卖家协议；之后提交别的主体，原实名按「信息变更」立即失效。
func TestRenewalRejectedThenChange(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003081")
	idNo := newResidentID()
	b := individual(idNo)
	b["sign_seller_agreement_id"], b["valid_until"] = e.agrID, today(e.clk.Now()).AddDate(0, 0, 20).Format(time.DateOnly)
	var rec recordDTO
	if c, _ := e.do(u, "POST", "/api/console/account/kyc", b, &rec); c != 201 || int16(rec.Status) != enum.KYCApproved {
		t.Fatal("submit")
	}
	e.d.KYC = kycprovider.ManualOnly{}
	nb := individual(idNo)
	nb["valid_until"] = today(e.clk.Now()).AddDate(10, 0, 0).Format(time.DateOnly)
	var rec2 recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", nb, &rec2); c != 201 {
		t.Fatalf("renew %d %s", c, ec)
	}
	op := e.staff(enum.RoleOperator)
	if c, _ := e.do(op, "POST", "/api/admin/kyc/"+rec2.ID+"/reject", map[string]any{"opinion": "不清晰"}, nil); c != 200 {
		t.Fatal("reject renewal")
	}
	var el Eligibility
	e.do(u, "GET", "/api/console/sell/eligibility", nil, &el)
	if !el.CanSell || el.KYCStatus != "approved" || !el.CanSignAgreement {
		t.Fatalf("eligibility after renewal rejected %+v", el)
	}
	if c, ec := e.do(u, "POST", "/api/console/sell/agreements/sign", map[string]any{"agreement_id": e.agrID}, nil); c != 200 {
		t.Fatalf("sign after renewal rejected %d %s", c, ec)
	}
	// 换成另一个主体：原实名立即失效
	var rec3 recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec3); c != 201 {
		t.Fatalf("change %d %s", c, ec)
	}
	var st1 int16
	var reason string
	_ = e.d.DB.QueryRow(e.ctx, `SELECT status, expire_reason FROM identity_verifications WHERE id = $1`, mustParse(t, rec.ID)).Scan(&st1, &reason)
	if st1 != enum.KYCExpired || reason != ExpireChanged {
		t.Fatalf("old must expire on change %d %s", st1, reason)
	}
	if kt, cs, _ := e.userRow(u.uid); kt != 0 || cs {
		t.Fatalf("after change kt=%d cs=%v", kt, cs)
	}
}

// 审查修正：证件到期提醒对没开通卖出的用户不写「卖出能力暂停、在售挂牌全部暂停」，卖家才写。
func TestExpireRemindBuyerWording(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	until := today(e.clk.Now()).AddDate(0, 0, 20).Format(time.DateOnly)
	buyer, seller := e.user("13800003091"), e.user("13800003092")
	bb := individual(newResidentID())
	bb["valid_until"] = until
	sb := individual(newResidentID())
	sb["valid_until"], sb["sign_seller_agreement_id"] = until, e.agrID
	for _, x := range []struct {
		c client
		b map[string]any
	}{{buyer, bb}, {seller, sb}} {
		if c, ec := e.do(x.c, "POST", "/api/console/account/kyc", x.b, nil); c != 201 {
			t.Fatalf("submit %d %s", c, ec)
		}
	}
	if n, err := ExpireRemind(e.ctx, e.d, e.clk.Now()); err != nil || n != 2 {
		t.Fatalf("remind %d %v", n, err)
	}
	body := func(uid int64) string {
		var s string
		_ = e.d.DB.QueryRow(e.ctx, `SELECT body FROM messages WHERE user_id = $1 AND kind = $2`, uid, notify.KindKYCExpiring).Scan(&s)
		return s
	}
	if b := body(buyer.uid); b == "" || strings.Contains(b, "挂牌") || strings.Contains(b, "卖出") {
		t.Fatalf("buyer body %q", b)
	}
	if b := body(seller.uid); !strings.Contains(b, "在售挂牌全部暂停") {
		t.Fatalf("seller body %q", b)
	}
}

// 实名提交须有敏感个人信息单独同意——没有、旧版本、超过 30 分钟、已撤回、别的场景都返回 403 sensitive_consent_required；
// 当前版本、30 分钟内的同意放行；同一 Idempotency-Key 的重放不再校验（已落库的那次提交有同意）。
func TestSubmitRequiresSensitiveConsent(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	u := e.user("13800003901")
	u.noConsent = true
	body := individual(newResidentID())
	ins := func(scene int16, ver string, at time.Time, withdrawn bool) {
		t.Helper()
		if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at, withdrawn) VALUES ($1, $2, $3, $4, $5, $6)`,
			ids.New(), u.uid, scene, ver, at, withdrawn); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(why string) {
		t.Helper()
		if c, ec := e.do(u, "POST", "/api/console/account/kyc", body, nil); c != 403 || ec != "sensitive_consent_required:sensitive_consent" {
			t.Fatalf("%s: %d %s", why, c, ec)
		}
	}
	cur := signing.ConsentVersions[signing.ConsentSceneKYC]
	reject("no consent")
	ins(signing.ConsentScenePayout, signing.ConsentVersions[signing.ConsentScenePayout], e.clk.Now(), false)
	reject("payout scene only")
	ins(signing.ConsentSceneKYC, "spi-kyc-old", e.clk.Now(), false)
	reject("stale version")
	ins(signing.ConsentSceneKYC, cur, e.clk.Now().Add(-signing.ConsentWindow-time.Second), false)
	reject("expired")
	ins(signing.ConsentSceneKYC, cur, e.clk.Now().Add(-time.Minute), false)
	ins(signing.ConsentSceneKYC, cur, e.clk.Now(), true) // 最新一条是撤回
	reject("withdrawn")
	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM identity_verifications WHERE user_id = $1`, u.uid).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rejected submits must not create records: %d %v", n, err)
	}
	e.clk.Advance(time.Second)
	ins(signing.ConsentSceneKYC, cur, e.clk.Now(), false)
	e.clk.Advance(signing.ConsentWindow - time.Minute) // 窗口内
	u.idem = "spi-consent-1"
	var rec recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", body, &rec); c != 201 || int16(rec.Status) != enum.KYCPending {
		t.Fatalf("with consent: %d %s %+v", c, ec, rec)
	}
	e.clk.Advance(time.Hour) // 同意已过期，但同 Key 重放返回原记录
	var again recordDTO
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", body, &again); c != 200 || again.ID != rec.ID {
		t.Fatalf("idempotent replay: %d %s", c, ec)
	}
}

// 解冻后恢复冻结期间由系统暂停的挂牌；冻结前卖家自己暂停的保持暂停。
func TestUnfreezeRestoresFrozenListings(t *testing.T) {
	e := newEnv(t, &fakeProvider{outcome: enum.ProviderPassed})
	u := e.user("13800003151")
	b := individual(newResidentID())
	b["sign_seller_agreement_id"] = e.agrID
	if c, ec := e.do(u, "POST", "/api/console/account/kyc", b, nil); c != 201 {
		t.Fatalf("submit %d %s", c, ec)
	}
	if _, canSell, st := e.userRow(u.uid); !canSell || st != enum.SellerApproved {
		t.Fatalf("seller not open can_sell=%v status=%d", canSell, st)
	}
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out,
			ref_price_cache_read, ref_price_cache_write, count_method) VALUES ('m-d84', 'M', 'v', 1, 1, 1, 0, 0, 1) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	// 建两个挂牌：live 在售；self 卖家自己暂停（有一条 listing.pause 审计）
	mk := func(status int16, reason string, seq int) int64 {
		a, l := ids.New(), ids.New()
		if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped,
				kek_version, api_key_fingerprint, source_tag, protocol)
			VALUES ($1, $2, $3, $4, $5, '\x00', '\x00', 'v1', $6, 2, 1)`,
			a, u.uid, "a"+fmt.Sprint(seq), fmt.Sprintf("https://relay%d.example.com/v1", seq), fmt.Sprintf("relay%d.example.com", seq),
			fmt.Sprintf("fp-d84-%d", seq)); err != nil {
			t.Fatal(err)
		}
		var reasonCol, byCol, pausedAt any
		if reason != "" {
			reasonCol, byCol, pausedAt = reason, enum.PausedBySeller, e.clk.Now().Add(-time.Hour)
		}
		if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag,
				short_code, status, version, pause_reason, paused_by, paused_at)
			VALUES ($1, $2, $3, 'm-d84', 'up', 1, 2, $4, $5, 1, $6, $7, $8)`,
			l, a, u.uid, ids.ShortCode(), status, reasonCol, byCol, pausedAt); err != nil {
			t.Fatal(err)
		}
		return l
	}
	live := mk(enum.ListingListed, "", 1)
	self := mk(enum.ListingPaused, enum.PauseSeller, 2)
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO audit_logs (id, actor_type, action, object_type, object_id, before, after, created_at)
		VALUES ($1, 1, 'listing.pause', 'listing', $2, '{"status":"listed"}', '{"status":"paused","pause_reason":"seller"}', $3)`,
		ids.New(), ids.Format(ids.Listing, self), e.clk.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	// 冻结（admin：先 SetSellFrozen，再暂停全部在售挂牌）→ 两条都是 seller_frozen
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, true, "疑似关联交易", e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := asset.PauseSellerListings(e.ctx, e.d.DB, u.uid, enum.PauseSellerFrozen); err != nil {
		t.Fatal(err)
	}
	row := func(id int64) (int16, *string) {
		var st int16
		var pr *string
		if err := e.d.DB.QueryRow(e.ctx, `SELECT status, pause_reason FROM listings WHERE id = $1`, id).Scan(&st, &pr); err != nil {
			t.Fatal(err)
		}
		return st, pr
	}
	if st, pr := row(live); st != enum.ListingPaused || pr == nil || *pr != enum.PauseSellerFrozen {
		t.Fatalf("live after freeze %d %v", st, pr)
	}
	if st, pr := row(self); st != enum.ListingPaused || pr == nil || *pr != enum.PauseSellerFrozen {
		t.Fatalf("self after freeze %d %v", st, pr)
	}

	// 解冻：冻结时由系统暂停的 live 恢复上架；卖家自己暂停的 self 保持暂停
	if err := SetSellFrozen(e.ctx, e.d.DB, u.uid, false, "复核无问题", e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if st, _ := row(live); st != enum.ListingListed {
		t.Fatalf("live after unfreeze %d, want listed", st)
	}
	if st, pr := row(self); st != enum.ListingPaused || pr == nil || *pr != enum.PauseSellerFrozen {
		t.Fatalf("self must stay paused: %d %v", st, pr)
	}
	var n int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'listing' AND object_id = $1 AND action = 'listing.system_resume'`,
		ids.Format(ids.Listing, live)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("resume audit %d %v", n, err)
	}
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'listing' AND object_id = $1 AND action = 'listing.system_resume'`,
		ids.Format(ids.Listing, self)).Scan(&n); err != nil || n != 0 {
		t.Fatalf("self must not resume %d %v", n, err)
	}
}
