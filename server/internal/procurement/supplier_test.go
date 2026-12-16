package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

func av(id int64) map[string]string { return map[string]string{"id": ids.Format(ids.SupplierApp, id)} }
func iv(id int64) map[string]string {
	return map[string]string{"id": ids.Format(ids.POSupplierInvoice, id)}
}

func extID(t *testing.T, r resp, kind ids.Kind) int64 {
	t.Helper()
	m := r.json(t)
	s, _ := m["id"].(string)
	id, err := ids.Parse(kind, s)
	if err != nil {
		t.Fatalf("id in %d %s: %v", r.Code, r.Body, err)
	}
	return id
}

// fileOf 写一条本人上传的文件记录（对象存储不参与：校验只看 files 表的归属与用途）。
func (f *fx) fileOf(uid int64, purpose int16, name string) string {
	key := fmt.Sprintf("%s/2026/11/%s.pdf", enum.FilePurpose(purpose).Code(), ids.Format(ids.File, ids.New()))
	f.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, $3, 1, $4, 'application/pdf', 100, 'x')`,
		ids.New(), key, purpose, uid)
	_ = name
	return key
}

func (f *fx) appForm(lic string, extra string) string {
	return `{"supplier_type":"service_provider","intro":"华东地区的模型服务商","lines":[{"listing_id":"` + ids.Format(ids.Listing, f.open) + `",
		"rpm":50,"tpm":500000,"daily_m_tokens":200,"price_mode":"fixed","cost_in_micros_per_m":1000000,"cost_out_micros_per_m":4000000}],
		"payment_terms":["prepay_tranche","postpay_monthly"],"tax_rate_ppm":60000,` + extra + `
		"qual_files":[{"key":"` + lic + `","kind":"business_license","name":"营业执照.pdf"}],
		"contacts":[{"name":"张三","role":"商务负责人","phone":"13800000000","email":"zs@example.com","primary":true}]}`
}

// 入驻申请 → 校验 → 退回补充 → 重新提交 → 运营初审 → 财务复核（不能是初审人、关联回避）→ 档案 → 生成采购单草稿（预填）→ 资料变更 → 旧申请不能再生成。
func TestSupplierAppFlow(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '某某科技有限公司', '\x00', '0018', 'h-ent', 3, now())`, ids.New(), f.supplier)
	lic := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照.pdf")

	// 首页：能申请、带企业名称与协议标注
	r := f.call(f.s.handleSupplierHome, "GET", "", nil, f.supplier, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"eligible":true`) || !strings.Contains(r.Body, "某某科技有限公司") || !strings.Contains(r.Body, "以双方签署时的版本为准") {
		t.Fatalf("home %d %s", r.Code, r.Body)
	}
	// 个人实名不能申请
	solo := f.user("13900000077", enum.KYCIndividual, true)
	f.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, solo)
	if r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, solo, nil); r.Code != 403 || !strings.Contains(r.Body, "企业实名") {
		t.Fatalf("individual %d %s", r.Code, r.Body)
	}

	// 空草稿 → 提交不完整 400 → 保存完整内容
	r = f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"draft"`) || !strings.Contains(r.Body, `"kind":"onboard"`) {
		t.Fatalf("create %d %s", r.Code, r.Body)
	}
	app := extID(t, r, ids.SupplierApp)
	if r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil); r.Code != 409 {
		t.Fatalf("second live app %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 400 {
		t.Fatalf("submit empty %d %s", r.Code, r.Body)
	}
	// 承诺超过挂牌限速、没有营业执照、联系人没有主联系人、别人的文件 → 400
	bad := strings.Replace(f.appForm(lic, ""), `"rpm":50`, `"rpm":500`, 1)
	f.call(f.s.handleSupplierAppUpdate, "PUT", bad, nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 400 || !strings.Contains(r.Body, "限速") {
		t.Fatalf("over limit %d %s", r.Code, r.Body)
	}
	bad = strings.Replace(f.appForm(lic, ""), `"kind":"business_license"`, `"kind":"other"`, 1)
	f.call(f.s.handleSupplierAppUpdate, "PUT", bad, nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 400 || !strings.Contains(r.Body, "营业执照") {
		t.Fatalf("no license %d %s", r.Code, r.Body)
	}
	bad = strings.Replace(f.appForm(lic, ""), `"primary":true`, `"primary":false`, 1)
	f.call(f.s.handleSupplierAppUpdate, "PUT", bad, nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 400 || !strings.Contains(r.Body, "主联系人") {
		t.Fatalf("no primary %d %s", r.Code, r.Body)
	}
	other := f.fileOf(f.platform, enum.FileSupplierQual, "x")
	f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(other, ""), nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 400 || !strings.Contains(r.Body, "材料文件") {
		t.Fatalf("others file %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic, ""), nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("save %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_initial"`) || !strings.Contains(r.Body, `"company_name":"某某科技有限公司"`) {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	// 审核中不能改；撤回回到草稿再提交
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic, ""), nil, f.supplier, av(app)); r.Code != 409 {
		t.Fatalf("update while pending %d", r.Code)
	}
	if r := f.call(f.s.handleSupplierAppWithdraw, "POST", "", nil, f.supplier, av(app)); r.Code != 200 || !strings.Contains(r.Body, `"status":"draft"`) {
		t.Fatalf("withdraw %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app))

	// 管理端列表：待初审 1 张；草稿看不到
	if r := f.call(f.s.handleAdminAppList, "GET", "", &f.ops, 0, nil); !strings.Contains(r.Body, `"total":1`) {
		t.Fatalf("admin list %s", r.Body)
	}
	// 关联回避：ops2 的本人账号就是申请人
	f.exec(`INSERT INTO staff_identities (staff_id, linked_user_id, updated_by) VALUES ($1, $2, $3)`, f.ops2.ID, f.supplier, f.super.ID)
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass"}`, &f.ops2, 0, av(app)); r.Code != 403 || !strings.Contains(r.Body, "回避") {
		t.Fatalf("recuse %d %s", r.Code, r.Body)
	}
	// 退回理由必填（≥ 5 字）→ 退回 → 站内信
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"return","note":"补"}`, &f.ops, 0, av(app)); r.Code != 400 {
		t.Fatalf("return short note %d", r.Code)
	}
	r = f.call(f.s.handleAdminAppInitial, "POST", `{"action":"return","note":"营业执照照片不清楚，请重新上传"}`, &f.ops, 0, av(app))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"returned"`) || !strings.Contains(r.Body, `"return_count":1`) {
		t.Fatalf("return %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 31`, f.supplier); n != 1 {
		t.Fatalf("return message %d", n)
	}
	lic2 := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照2.pdf")
	f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic2, ""), nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("resubmit %d %s", r.Code, r.Body)
	}
	// 超管初审后自己复核 → 403；换财务复核通过
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass","note":"资质齐全"}`, &f.super, 0, av(app)); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_review"`) {
		t.Fatalf("initial %d %s", r.Code, r.Body)
	}
	for _, tc := range []struct {
		staff    *staff
		expected string
	}{{&f.super, `"total":0`}, {&f.ops, `"total":0`}, {&f.fin, `"total":1`}} {
		r := f.call(f.s.handleAdminAppList, "GET", "", tc.staff, 0, map[string]string{"?": "todo=review"})
		if r.Code != 200 || !strings.Contains(r.Body, tc.expected) {
			t.Fatalf("supplier review queue for %d: %s", tc.staff.ID, r.Body)
		}
	}
	if r := f.call(f.s.handleAdminAppReview, "POST", `{"action":"approve"}`, &f.super, 0, av(app)); r.Code != 403 || !strings.Contains(r.Body, "初审人") {
		t.Fatalf("self review %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleAdminAppReview, "POST", `{"action":"approve","note":"税率与对公账户核对一致"}`, &f.fin, 0, av(app))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) || !strings.Contains(r.Body, `"profile_version":1`) || !strings.Contains(r.Body, `"current":true`) {
		t.Fatalf("approve %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM supplier_app_events WHERE app_id = $1`, app); n < 8 {
		t.Fatalf("events %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_type = 'supplier_application' AND object_id = $1`, ids.Format(ids.SupplierApp, app)); n < 8 {
		t.Fatalf("audit %d", n)
	}

	// 通过时系统已生成采购单草稿（规则内置）：后付月结（优先于分批预付）、来源 onboarded、预留 = 承诺、
	// 售价逐项 max(采购价, 开放价)、有效期一年；运营不能再手点生成第二张
	if r := f.call(f.s.handleAdminAppPO, "POST", "", &f.ops, 0, av(app)); r.Code != 409 {
		t.Fatalf("second draft %d %s", r.Code, r.Body)
	}
	draftID := f.scalar(`SELECT id FROM purchase_orders WHERE supplier_app_id = $1 AND created_by IS NULL`, app)
	r = f.call(f.s.handleGet, "GET", "", &f.ops, 0, pv(draftID))
	if r.Code != 200 {
		t.Fatalf("po draft %d %s", r.Code, r.Body)
	}
	r.Body = `{"purchase_order":` + r.Body + `,"skipped":[]}`
	var res struct {
		PurchaseOrder struct {
			ID           string `json:"id"`
			Source       string `json:"source"`
			PaymentTerms string `json:"payment_terms"`
			ValidFrom    string `json:"valid_from"`
			ValidTo      string `json:"valid_to"`
			SupplierApp  *struct {
				ID string `json:"id"`
			} `json:"supplier_app"`
			Items []struct {
				Cost        Prices4 `json:"cost"`
				Sale        Prices4 `json:"sale"`
				ReservedRPM int     `json:"reserved_rpm"`
				ReservedTPM int     `json:"reserved_tpm"`
				Exclusive   bool    `json:"exclusive"`
			} `json:"items"`
		} `json:"purchase_order"`
		Skipped []AppPOSkip `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(r.Body), &res); err != nil {
		t.Fatal(err)
	}
	po := res.PurchaseOrder
	if po.Source != "onboarded" || po.PaymentTerms != "postpay_monthly" || po.SupplierApp == nil || len(po.Items) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("po draft %s", r.Body)
	}
	it := po.Items[0]
	if it.ReservedRPM != 50 || it.ReservedTPM != 500000 || it.Exclusive || it.Cost.In != 1000000 || it.Cost.Out != 4000000 ||
		it.Sale.In != 1800000 || it.Sale.Out != 7200000 || it.Sale.CacheRead != 1000000 || it.Sale.CacheWrite != 1800000 {
		t.Fatalf("item prefill %+v", it)
	}
	if po.ValidTo[:4] != "2027" {
		t.Fatalf("valid %s ~ %s", po.ValidFrom, po.ValidTo)
	}
	poID, _ := ids.Parse(ids.PurchaseOrder, po.ID)
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(poID)); r.Code != 200 {
		t.Fatalf("submit drafted po %d %s", r.Code, r.Body)
	}

	// 资料变更：按档案预填 → 改成参考价 8 折、税率 13% → 初审 → 复核 → 档案第 2 版；老申请不能再生成；新申请的资产已在生效采购单上 → 409
	r = f.call(f.s.handleSupplierAppCreate, "POST", `{"prefill":true}`, nil, f.supplier, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"kind":"change"`) || !strings.Contains(r.Body, `"rpm":50`) {
		t.Fatalf("change create %d %s", r.Code, r.Body)
	}
	chg := extID(t, r, ids.SupplierApp)
	form := strings.Replace(f.appForm(lic2, ""), `"price_mode":"fixed"`, `"price_mode":"ref_discount","discount_ppm":800000`, 1)
	form = strings.Replace(form, `"tax_rate_ppm":60000`, `"tax_rate_ppm":130000`, 1)
	// 13% 不在常规税率内，可以选但转人工复核（入驻本来就经运营初审 + 财务复核），申请上带复核提示
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", form, nil, f.supplier, av(chg)); r.Code != 200 || !strings.Contains(r.Body, `"tax_rate_review":"13%`) {
		t.Fatalf("change update 13%% %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", strings.Replace(form, `"tax_rate_ppm":130000`, `"tax_rate_ppm":50000`, 1), nil, f.supplier, av(chg)); r.Code != 200 {
		t.Fatalf("draft save 5%% %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(chg)); r.Code != 400 || !strings.Contains(r.Body, "免税") {
		t.Fatalf("submit 5%% %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleSupplierAppUpdate, "PUT", form, nil, f.supplier, av(chg))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(chg)); r.Code != 200 {
		t.Fatalf("change submit %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass"}`, &f.ops, 0, av(chg))
	if r := f.call(f.s.handleAdminAppReview, "POST", `{"action":"approve"}`, &f.fin, 0, av(chg)); r.Code != 200 || !strings.Contains(r.Body, `"profile_version":2`) {
		t.Fatalf("change approve %d %s", r.Code, r.Body)
	}
	if v := f.scalar(`SELECT tax_rate_ppm FROM supplier_profiles WHERE user_id = $1`, f.supplier); v != 130000 {
		t.Fatalf("profile tax %d", v)
	}
	if r := f.call(f.s.handleAdminAppPO, "POST", "", &f.ops, 0, av(app)); r.Code != 409 || !strings.Contains(r.Body, "取代") {
		t.Fatalf("old app po %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAdminAppPO, "POST", "", &f.ops, 0, av(chg)); r.Code != 409 || !strings.Contains(r.Body, "生效中的采购单") {
		t.Fatalf("occupied %d %s", r.Code, r.Body)
	}
	// 参考价折扣的试算价：参考价 2 / 8 元 × 0.8
	if r := f.call(f.s.handleAdminAppGet, "GET", "", &f.fin, 0, av(chg)); !strings.Contains(r.Body, `"cost_preview":{"in_micros_per_m":1600000,"out_micros_per_m":6400000`) {
		t.Fatalf("preview %s", r.Body)
	}
	// 驳回：再开一张变更、初审驳回 → 已驳回，档案不变
	r = f.call(f.s.handleSupplierAppCreate, "POST", `{"prefill":true}`, nil, f.supplier, nil)
	third := extID(t, r, ids.SupplierApp)
	f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(third))
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"reject","note":"本次变更没有任何改动"}`, &f.ops, 0, av(third)); r.Code != 200 || !strings.Contains(r.Body, `"status":"rejected"`) {
		t.Fatalf("reject %d %s", r.Code, r.Body)
	}
	if v := f.scalar(`SELECT version FROM supplier_profiles WHERE user_id = $1`, f.supplier); v != 2 {
		t.Fatalf("profile version after reject %d", v)
	}
}

type fakeVerifier struct{ status int16 }

func (v fakeVerifier) Verify(context.Context, InvoiceQuery) (InvoiceVerifyResult, error) {
	return InvoiceVerifyResult{Status: v.status, Note: "测试查验"}, nil
}

// 供应商上传专票 → 金额不符 / 格式 / 日期拒绝 → 待核对时财务不能手工登记 → 没查验结果不勾人工查验不能确认 → 驳回 → 重新上传（查验一致）→ 确认视同专票登记 → 付款。
func TestSupplierInvoiceFlow(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	t.Cleanup(func() { SetInvoiceVerifier(nil) })
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0) // 106 元
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("monthly %+v %v", res, err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	body := func(code, no string, amt, tax int64, date, key string) string {
		return fmt.Sprintf(`{"invoice_code":"%s","invoice_number":"%s","amount_micros":%d,"tax_micros":%d,"invoice_date":"%s","file_key":"%s"}`, code, no, amt, tax, date, key)
	}
	key := f.fileOf(f.supplier, enum.FileInvoice, "专票.pdf")
	// 待确认的对账单不能上传
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", body("", "12345678901234567890", 100_000_000, 6_000_000, "2026-12-03", key), nil, f.supplier, sv(sid)); r.Code != 409 {
		t.Fatalf("pending confirm %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	for _, c := range []struct {
		b, want string
	}{
		{body("", "12345678901234567890", 100_000_000, 5_000_000, "2026-12-03", key), "不符"},          // 价税合计 105 ≠ 106
		{body("123", "12345678", 100_000_000, 6_000_000, "2026-12-03", key), "发票代码"},                 // 代码格式
		{body("", "12345678", 100_000_000, 6_000_000, "2026-12-03", key), "20 位"},                    // 数电票号码
		{body("", "12345678901234567890", 100_000_000, 6_000_000, "2026-12-04", key), "晚于今天"},        // 明天
		{body("", "12345678901234567890", 100_000_000, 6_000_000, "2026-10-31", key), "早于对账期"},       // 对账期 11-01 起
		{body("", "12345678901234567890", 100_000_000, 6_005_000, "2026-12-03", key), "精确到分"},        // 半分
		{body("", "12345678901234567890", 100_000_000, 6_000_000, "2026-12-03", "nope.pdf"), "材料文件"}, // 不是自己的文件
	} {
		if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", c.b, nil, f.supplier, sv(sid)); r.Code != 400 || !strings.Contains(r.Body, c.want) {
			t.Fatalf("want 400 %q: %d %s", c.want, r.Code, r.Body)
		}
	}
	r := f.call(f.s.handleSellerInvoiceSubmit, "POST", body("044001900111", "00012345", 100_000_000, 6_000_000, "2026-12-03", key), nil, f.supplier, sv(sid))
	if r.Code != 201 || !strings.Contains(r.Body, `"status":"pending"`) || !strings.Contains(r.Body, `"verify_status":"pending"`) || !strings.Contains(r.Body, `"tax_rate_ppm":60000`) {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	inv1 := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", body("044001900111", "00012346", 100_000_000, 6_000_000, "2026-12-03", key), nil, f.supplier, sv(sid)); r.Code != 409 {
		t.Fatalf("second pending %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"X1","amount_micros":106000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-03","file_key":"k"}`,
		&f.fin, 0, sv(sid)); r.Code != 409 || !strings.Contains(r.Body, "供应商已上传") {
		t.Fatalf("manual register while pending %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementGet, "GET", "", &f.fin, 0, sv(sid)); !strings.Contains(r.Body, `"supplier_invoice":{"id":"`+ids.Format(ids.POSupplierInvoice, inv1)+`","status":"pending"`) {
		t.Fatalf("statement brief %s", r.Body)
	}
	// 没有查验结果：不勾「已人工查验」不能确认
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true}`, &f.fin, 0, iv(inv1)); r.Code != 400 || !strings.Contains(r.Body, "人工查验") {
		t.Fatalf("approve without check %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":false,"note":"短"}`, &f.fin, 0, iv(inv1)); r.Code != 400 {
		t.Fatalf("reject short %d", r.Code)
	}
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":false,"note":"发票抬头写错，请重开"}`, &f.fin, 0, iv(inv1)); r.Code != 200 || !strings.Contains(r.Body, `"status":"rejected"`) {
		t.Fatalf("reject %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 32`, f.supplier); n != 1 {
		t.Fatalf("reject message %d", n)
	}
	// 撤回：再传一张后撤回
	r = f.call(f.s.handleSellerInvoiceSubmit, "POST", body("044001900111", "00012345", 100_000_000, 6_000_000, "2026-12-03", key), nil, f.supplier, sv(sid))
	inv2 := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleSellerInvoiceWithdraw, "POST", "", nil, f.supplier, iv(inv2)); r.Code != 200 || !strings.Contains(r.Body, `"status":"withdrawn"`) {
		t.Fatalf("withdraw %d %s", r.Code, r.Body)
	}
	// 装配查验适配器（模拟另一模块）：查验一致 → 不用勾人工查验即可确认
	SetInvoiceVerifier(fakeVerifier{status: enum.POInvVerifyMatched})
	r = f.call(f.s.handleSellerInvoiceSubmit, "POST", body("", "24442000000012345678", 100_000_000, 6_000_000, "2026-12-03", key), nil, f.supplier, sv(sid))
	if r.Code != 201 || !strings.Contains(r.Body, `"verify_status":"matched"`) {
		t.Fatalf("submit verified %d %s", r.Code, r.Body)
	}
	inv3 := extID(t, r, ids.POSupplierInvoice)
	r = f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"note":"核对无误"}`, &f.fin, 0, iv(inv3))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"accepted"`) {
		t.Fatalf("accept %d %s", r.Code, r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtInvoiced || x.InvoiceNo == nil || *x.InvoiceNo != "24442000000012345678" || *x.InvoiceAmount != 106_000_000 ||
		*x.InvoiceTaxRatePPM != 60000 || x.InvoiceFileKey == nil || *x.InvoiceFileKey != key {
		t.Fatalf("statement after accept %+v", x)
	}
	if v := f.scalar(`SELECT supplier_invoice_id FROM po_statements WHERE id = $1`, sid); v != inv3 {
		t.Fatalf("link %d", v)
	}
	// 确认的同一事务已生成付款批次，再手点「生成付款」409
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE id = $1 AND payment_id IS NOT NULL`, sid); n != 1 {
		t.Fatalf("auto payment %d", n)
	}
	if r := f.call(f.s.handleStatementPay, "POST", "", &f.fin, 0, sv(sid)); r.Code != 409 {
		t.Fatalf("pay twice %d %s", r.Code, r.Body)
	}
	// 查验不符的不能确认（直接回写模拟另一模块的结果）
	SetInvoiceVerifier(fakeVerifier{status: enum.POInvVerifyMismatch})
	if r := f.call(f.s.handleSellerInvoiceList, "GET", "", nil, f.supplier, sv(sid)); !strings.Contains(r.Body, `"status":"accepted"`) || strings.Contains(r.Body, "file_key") {
		t.Fatalf("seller list %s", r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_supplier_invoices WHERE statement_id = $1`, sid); n != 3 {
		t.Fatalf("rows %d", n)
	}
	f.invariantsOK()
}

// 查验不符的发票财务不能确认。
func TestSupplierInvoiceMismatch(t *testing.T) {
	f := newFx(t)
	t.Cleanup(func() { SetInvoiceVerifier(nil) })
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 10_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	SetInvoiceVerifier(fakeVerifier{status: enum.POInvVerifyMismatch})
	key := f.fileOf(f.supplier, enum.FileInvoice, "x.pdf")
	r := f.call(f.s.handleSellerInvoiceSubmit, "POST", `{"invoice_number":"24442000000012349999","amount_micros":10000000,"tax_micros":0,"invoice_date":"2026-12-01","file_key":"`+key+`"}`,
		nil, f.supplier, sv(sid))
	if r.Code != 201 || !strings.Contains(r.Body, `"verify_status":"mismatched"`) {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true}`, &f.fin, 0, iv(inv)); r.Code != 409 || !strings.Contains(r.Body, "不符") {
		t.Fatalf("approve mismatched %d %s", r.Code, r.Body)
	}
}

// 方案：首次入驻新建草稿时，营业执照沿用企业实名材料（复制成供应商资质文件）、联系人预填经办人、
// 在售挂牌逐行预填限速与当前挂牌价；资料变更（已有档案）不走这里。
func TestSupplierAppPrefill(t *testing.T) {
	f := newFx(t)
	st, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.s.d.Storage = st
	kycKey := "kyc/2026/11/lic.png"
	if _, err := st.Put(f.ctx, kycKey, strings.NewReader("\x89PNG\r\n\x1a\n0000"), 0); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256, name) VALUES ($1, $2, $3, 1, $4, 'image/png', 12, 'x', '营业执照.png')`,
		ids.New(), kycKey, enum.FileKYC, f.supplier)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at,
		operator_name, operator_phone, operator_email, materials)
		VALUES ($1, $2, 2, '某某科技有限公司', '\x00', '0018', 'h-ent', 3, now(), '李四', '13900001111', 'ls@example.com', $3)`,
		ids.New(), f.supplier, `["`+kycKey+`"]`)
	r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	if r.Code != 200 {
		t.Fatalf("create %d %s", r.Code, r.Body)
	}
	var a struct {
		Lines []struct {
			ListingID string `json:"listing_id"`
			RPM, TPM  int
			CostIn    int64  `json:"cost_in_micros_per_m"`
			CostOut   int64  `json:"cost_out_micros_per_m"`
			Mode      string `json:"price_mode"`
		} `json:"lines"`
		QualFiles []struct{ Key, Kind string } `json:"qual_files"`
		Contacts  []AppContact                 `json:"contacts"`
	}
	if err := json.Unmarshal([]byte(r.Body), &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Lines) != 1 || a.Lines[0].ListingID != ids.Format(ids.Listing, f.open) || a.Lines[0].RPM != 100 || a.Lines[0].TPM != 1_000_000 ||
		a.Lines[0].CostIn != 1_800_000 || a.Lines[0].CostOut != 7_200_000 || a.Lines[0].Mode != "fixed" {
		t.Fatalf("lines %+v", a.Lines)
	}
	if len(a.Contacts) != 1 || a.Contacts[0].Name != "李四" || a.Contacts[0].Phone != "13900001111" || !a.Contacts[0].Primary || a.Contacts[0].Role != "经办人" {
		t.Fatalf("contacts %+v", a.Contacts)
	}
	if len(a.QualFiles) != 1 || a.QualFiles[0].Kind != "business_license" || a.QualFiles[0].Key == kycKey {
		t.Fatalf("license %+v", a.QualFiles)
	}
	// 复制出来的是本人的「供应商资质」文件，提交时的归属校验能过（财务复核也能看）
	var purpose int16
	var owner int64
	if err := f.pool.QueryRow(f.ctx, `SELECT purpose, owner_id FROM files WHERE key = $1`, a.QualFiles[0].Key).Scan(&purpose, &owner); err != nil ||
		purpose != enum.FileSupplierQual || owner != f.supplier {
		t.Fatalf("copied file purpose=%d owner=%d err=%v", purpose, owner, err)
	}
}

// 采购发票常规税率只有 6%、3%、1%、免税；9%、13% 转人工复核。
func TestTaxRatesD71(t *testing.T) {
	for _, r := range []int64{0, 10_000, 30_000, 60_000} {
		if !TaxRates[r] || !TaxRateAllowed(r) || TaxRateReviewNote(r) != "" {
			t.Fatalf("standard %d", r)
		}
	}
	for _, r := range []int64{90_000, 130_000} {
		if TaxRates[r] || !TaxRateAllowed(r) || TaxRateReviewNote(r) == "" {
			t.Fatalf("review %d", r)
		}
	}
	if TaxRateAllowed(50_000) || TaxRateAllowed(170_000) {
		t.Fatal("other rates")
	}
	// 票面 9% 的发票：给税率提示（系统自动确认见到提示就不确认）
	if w := taxWarning(context.Background(), nil, &SupplierInvoice{Amount: 100_000_000, Tax: 9_000_000}); !strings.Contains(w, "9%") {
		t.Fatalf("warning %q", w)
	}
	// 小额、逐行舍入的 6% 发票：票面税率偏离零点几个百分点，在 1 元容差内不算非常规税率
	if !nearStandardRate(1_100_000, 70_000) || !nearStandardRate(100_000_000, 6_010_000) || nearStandardRate(100_000_000, 9_000_000) {
		t.Fatal("nearStandardRate")
	}
}
