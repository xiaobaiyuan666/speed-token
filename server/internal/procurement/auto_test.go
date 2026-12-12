package procurement

import (
	"fmt"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
)

// postpayConfirmed 建一张后付单、出 11 月对账单（应付 106 元）、供应商确认，返回对账单 ID 与上传发票的函数。
func (f *fx) postpayConfirmed() (sid int64, up func(no string) resp) {
	f.exec(`UPDATE system_settings SET value = '"某某平台有限公司"' WHERE key = 'invoice_buyer_name'`)
	f.d.Settings.Invalidate()
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	sid = f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.supplierProfile("某某科技有限公司", "") // 开票方比对依据（Fake 返回的开票方就是档案名称）
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	key := f.fileOf(f.supplier, enum.FileInvoice, "专票.pdf")
	return sid, func(no string) resp {
		return f.call(f.s.handleSellerInvoiceSubmit, "POST", fmt.Sprintf(`{"invoice_number":"%s","amount_micros":100000000,"tax_micros":6000000,
			"invoice_date":"2026-12-03","file_key":"%s"}`, no, key), nil, f.supplier, sv(sid))
	}
}

// 查验一致自动确认并在同一事务生成付款批次（审计 actor=系统 + 规则 + 版本 + 依据）；
// 作废自动驳回 → 供应商申请人工查验 → 回到待核对（带标记）→ 财务人工查验后可确认。
func TestPOInvoiceAutoDecide(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	sid, up := f.postpayConfirmed()

	// 作废（尾号 0000）→ 系统自动驳回，查验结论作理由，站内信写明可申请人工查验
	r := up("24442000000012340000")
	inv := extID(t, r, ids.POSupplierInvoice)
	if r.Code != 201 || !strings.Contains(r.Body, `"status":"rejected"`) || !strings.Contains(r.Body, `"auto_rule":"po_invoice.auto_reject"`) ||
		!strings.Contains(r.Body, `"can_recheck":true`) {
		t.Fatalf("auto reject %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 32 AND body LIKE '%申请人工查验%'`, f.supplier); n != 1 {
		t.Fatalf("reject message %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.reject' AND actor_type = $1 AND auto_rule = 'po_invoice.auto_reject'
		AND auto_rule_version = 1 AND auto_basis ? 'verify_status'`, enum.ActorSystem); n != 1 {
		t.Fatalf("reject audit %d", n)
	}
	// 申请人工查验：理由太短 400；别人 404；成功后回到待核对、标记申请时间；不能再申请
	if r := f.call(f.s.handleSellerInvoiceRecheck, "POST", `{"reason":"短"}`, nil, f.supplier, iv(inv)); r.Code != 400 {
		t.Fatalf("short reason %d", r.Code)
	}
	if r := f.call(f.s.handleSellerInvoiceRecheck, "POST", `{"reason":"发票是真的，税局查得到"}`, nil, f.platform, iv(inv)); r.Code != 404 {
		t.Fatalf("others %d", r.Code)
	}
	r = f.call(f.s.handleSellerInvoiceRecheck, "POST", `{"reason":"这张票在税务局查验平台查是正常的，请人工核对"}`, nil, f.supplier, iv(inv))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"pending"`) || !strings.Contains(r.Body, `"recheck_requested_at":"`) || strings.Contains(r.Body, `"can_recheck":true`) {
		t.Fatalf("recheck %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerInvoiceRecheck, "POST", `{"reason":"这张票在税务局查验平台查是正常的"}`, nil, f.supplier, iv(inv)); r.Code != 409 {
		t.Fatalf("recheck twice %d", r.Code)
	}
	// 财务：不勾人工查验不能确认；勾选写原因后确认，同一事务生成付款批次
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true}`, &f.fin, 0, iv(inv)); r.Code != 400 || !strings.Contains(r.Body, "人工查验") {
		t.Fatalf("approve without manual %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true,"manual_reason":"已在税务总局查验平台人工查验，发票状态正常"}`, &f.fin, 0, iv(inv))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"accepted"`) || !strings.Contains(r.Body, `"payment_id":"pop_`) {
		t.Fatalf("manual accept %d %s", r.Code, r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtInvoiced || x.PaymentID == nil {
		t.Fatalf("statement %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_payments WHERE id = $1 AND amount = 106000000 AND status = $2 AND requested_by IS NULL`, *x.PaymentID, enum.POPayDue); n != 1 {
		t.Fatalf("payment %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_statement.pay' AND actor_type = $1 AND auto_rule = 'po_statement.auto_payment'`, enum.ActorSystem); n != 1 {
		t.Fatalf("payment audit %d", n)
	}
	// 已有批次：手点「生成付款」409
	if r := f.call(f.s.handleStatementPay, "POST", "", &f.fin, 0, sv(sid)); r.Code != 409 {
		t.Fatalf("pay twice %d", r.Code)
	}
}

// 查验一致（尾号非特殊）→ 系统自动确认 + 自动生成付款；开关关掉回到财务人工核对；同一对账单第 4 次自动驳回转人工。
func TestPOInvoiceAutoAcceptAndSwitch(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	sid, up := f.postpayConfirmed()

	// 反复出现：作废的票连传 3 次都被自动驳回，第 4 次留给财务（标「反复出现」）
	for i := 0; i < 3; i++ {
		if r := up(fmt.Sprintf("2444200000001234%04d", 0)); !strings.Contains(r.Body, `"status":"rejected"`) {
			t.Fatalf("reject %d: %s", i, r.Body)
		}
	}
	r := up("24442000000012340000")
	if !strings.Contains(r.Body, `"status":"pending"`) || !strings.Contains(r.Body, `"verify_status":"invalid"`) {
		t.Fatalf("4th should stay pending %s", r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'po_invoice.auto_reject' AND outcome = 2`); n != 1 {
		t.Fatalf("escalate %d", n)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":false,"note":"发票已作废，请重新开具"}`, &f.fin, 0, iv(inv))

	// 查验一致：系统自动确认，并在同一事务里生成付款批次（规则内置，没有开关）
	r = up("24442000000012341235")
	if !strings.Contains(r.Body, `"status":"accepted"`) || !strings.Contains(r.Body, `"auto_rule":"po_invoice.auto_accept"`) {
		t.Fatalf("auto accept %s", r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtInvoiced || x.PaymentID == nil || x.InvoiceRegisteredBy != nil {
		t.Fatalf("statement %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.accept' AND actor_type = $1 AND auto_rule = 'po_invoice.auto_accept'
		AND (auto_basis->>'statement_net_payable_micros')::bigint = 106000000`, enum.ActorSystem); n != 1 {
		t.Fatalf("accept audit %d", n)
	}
	if r := f.call(f.s.handleStatementPay, "POST", "", &f.fin, 0, sv(sid)); r.Code != 409 {
		t.Fatalf("payment already created %d %s", r.Code, r.Body)
	}
	f.invariantsOK()
}

// 入驻通过时系统生成采购单草稿（created_by 为空、审计 actor=系统）；运营不能再生成第二张；草稿要运营提交，审批链不变。
func TestSupplierAutoDraft(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '某某科技有限公司', '\x00', '0018', 'h-ent', 3, now())`, ids.New(), f.supplier)
	lic := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照.pdf")
	r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	app := extID(t, r, ids.SupplierApp)
	f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic, ""), nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass"}`, &f.ops, 0, av(app))
	if r := f.call(f.s.handleAdminAppReview, "POST", `{"action":"approve"}`, &f.fin, 0, av(app)); r.Code != 200 {
		t.Fatalf("approve %d %s", r.Code, r.Body)
	}
	poID := f.scalar(`SELECT id FROM purchase_orders WHERE supplier_app_id = $1 AND status = $2 AND created_by IS NULL AND source = $3`, app, enum.PODraft, enum.POSourceOnboarded)
	if poID == 0 {
		t.Fatal("no system draft")
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'purchase_order.create' AND object_id = $1 AND actor_type = $2`, ids.Format(ids.PurchaseOrder, poID), enum.ActorSystem); n != 1 {
		t.Fatalf("po audit %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'supplier_application.purchase_order' AND auto_rule = 'supplier_application.auto_po_draft' AND actor_type = $1`, enum.ActorSystem); n != 1 {
		t.Fatalf("app audit %d", n)
	}
	if r := f.call(f.s.handleGet, "GET", "", &f.ops, 0, pv(poID)); !strings.Contains(r.Body, `"system_drafted":true`) || strings.Contains(r.Body, `"created_by"`) {
		t.Fatalf("detail %s", r.Body)
	}
	if r := f.call(f.s.handleAdminAppPO, "POST", "", &f.ops, 0, av(app)); r.Code != 409 || !strings.Contains(r.Body, "系统已按这张申请生成") {
		t.Fatalf("second draft %d %s", r.Code, r.Body)
	}
	// 运营核对后提交；财务（复核入驻的那位）可以复核这张单（系统起草不算发起人）
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(poID)); r.Code != 200 {
		t.Fatalf("submit po %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true,"note":"核对无误"}`, &f.ops, 0, pv(poID)); r.Code == 200 {
		t.Fatal("submitter must not review")
	}
}

// stmtPay：登记发票的同一事务已生成付款批次；已有就当作成功（旧用例原来在这里手点「生成付款」）。
func (f *fx) stmtPay(path map[string]string) resp {
	f.t.Helper()
	sid, err := ids.Parse(ids.POStatement, path["id"])
	if err != nil {
		f.t.Fatal(err)
	}
	if f.scalar(`SELECT count(*) FROM po_statements WHERE id = $1 AND payment_id IS NOT NULL`, sid) > 0 {
		return resp{Code: 200}
	}
	return f.call(f.s.handleStatementPay, "POST", "", &f.fin, 0, path)
}

// 税额与供应商档案税率对不上（差超过 1 元）时，查验一致也不自动确认，留给财务看「税额应约为 ¥X」提示核对。
func TestPOInvoiceAutoAcceptSkipsTaxWarning(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	sid, up := f.postpayConfirmed()
	f.exec(`UPDATE supplier_profiles SET tax_rate_ppm = 10000 WHERE user_id = $1`, f.supplier) // 档案 1%，发票按 6% 开
	r := up("24442000000012341234")
	if !strings.Contains(r.Body, `"status":"pending"`) || !strings.Contains(r.Body, `"verify_status":"matched"`) {
		t.Fatalf("tax warning must stay pending %s", r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleAdminInvoiceList, "GET", "", &f.fin, 0, nil); !strings.Contains(r.Body, "税额应约为") {
		t.Fatalf("admin sees warning %s", r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtConfirmed || x.PaymentID != nil {
		t.Fatalf("statement %+v", x)
	}
	// 档案税率对得上：同样的票自动确认
	f.call(f.s.handleSellerInvoiceWithdraw, "POST", "", nil, f.supplier, iv(inv))
	f.exec(`UPDATE supplier_profiles SET tax_rate_ppm = 60000 WHERE user_id = $1`, f.supplier)
	if r := up("24442000000012341235"); !strings.Contains(r.Body, `"status":"accepted"`) {
		t.Fatalf("auto accept %s", r.Body)
	}
}
