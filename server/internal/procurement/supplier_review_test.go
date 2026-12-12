package procurement

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func invBody(code, no string, amt, tax int64, date, key string) string {
	return fmt.Sprintf(`{"invoice_code":"%s","invoice_number":"%s","amount_micros":%d,"tax_micros":%d,"invoice_date":"%s","file_key":"%s"}`, code, no, amt, tax, date, key)
}

// 撤回与财务核对并发时不死锁（两边都按采购单 → 对账单 → 发票加锁）；撤回后还能正常核对后面的上传。
func TestSupplierInvoiceWithdrawVsReview(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 10*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.confirmStmt(sid)
	key := f.fileOf(f.supplier, enum.FileInvoice, "x.pdf")
	for i := 0; i < 5; i++ {
		r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", fmt.Sprintf("2444200000001234%04d", i), 10*yuan, 0, "2026-12-03", key), nil, f.supplier, sv(sid))
		if r.Code != 201 {
			t.Fatalf("submit %d %s", r.Code, r.Body)
		}
		inv := extID(t, r, ids.POSupplierInvoice)
		var wg sync.WaitGroup
		var rw, rr resp
		wg.Add(2)
		go func() {
			defer wg.Done()
			rw = f.call(f.s.handleSellerInvoiceWithdraw, "POST", "", nil, f.supplier, iv(inv))
		}()
		go func() {
			defer wg.Done()
			rr = f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":false,"note":"并发测试驳回一下"}`, &f.fin, 0, iv(inv))
		}()
		wg.Wait()
		// 恰好一边成功，另一边 409（状态已变），不能出现 500（死锁被中止）
		if rw.Code >= 500 || rr.Code >= 500 || (rw.Code == 200) == (rr.Code == 200) {
			t.Fatalf("round %d: withdraw %d %s / review %d %s", i, rw.Code, rw.Body, rr.Code, rr.Body)
		}
	}
	f.invariantsOK()
}

// 对账单跟着重出被作废时，挂在上面的待核对上传自动退回、释放发票号并站内信通知；同一张票能传到新单上。
func TestSupplierInvoiceAutoRejectOnRechain(t *testing.T) {
	f := newFx(t)
	// 12 月：成本 10、扣款 60 → 结转 −50（12 月单有异议）；1 月：成本 100 → 净额 50
	id, _, dec, it, lid := f.negMonthlyBase("2027-06-01")
	f.clk.Set(bj(2027, 1, 4, 10))
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"12 月少算了一批用量"}`, nil, f.supplier, sv(dec)); r.Code != 200 {
		t.Fatalf("dispute %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2027, 1, 10, 12))
	f.clk.Set(bj(2027, 2, 3, 9))
	f.s.RunMonitor(f.ctx)
	jan := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2027-01-01'`, id)
	if x := f.stmt(jan); x.NetPayable != 50*yuan {
		t.Fatalf("jan %+v", x)
	}
	f.clk.Set(bj(2027, 2, 4, 10))
	f.confirmStmt(jan)
	key := f.fileOf(f.supplier, enum.FileInvoice, "x.pdf")
	no := "24442000000012340001"
	r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", no, 50*yuan, 0, "2027-02-04", key), nil, f.supplier, sv(jan))
	if r.Code != 201 {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	before := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 32`, f.supplier)

	// 补录 12 月成本 20 → 12 月单重出（−50 → −30）→ 1 月单跟着重出（净额 70）
	f.consume(id, it.ID, lid, 20*yuan, 0)
	f.ledgerAt(id, bj(2026, 12, 28, 12))
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"补录 12 月用量后重出"}`, &f.fin, 0, sv(dec)); r.Code != 200 {
		t.Fatalf("reissue %d %s", r.Code, r.Body)
	}
	od := f.stmt(jan)
	if od.Status != enum.POStmtVoided || od.ReplacedBy == nil {
		t.Fatalf("jan not rechained %+v", od)
	}
	jan2 := *od.ReplacedBy
	if x := f.stmt(jan2); x.NetPayable != 70*yuan {
		t.Fatalf("jan2 %+v", x)
	}
	x, err := getInvoice(f.ctx, f.pool, inv, false)
	if err != nil || x.Status != enum.POInvRejected || x.ReviewNote == nil || !strings.Contains(*x.ReviewNote, "作废重出") {
		t.Fatalf("upload not auto-rejected %+v %v", x, err)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 32`, f.supplier); n != before+1 {
		t.Fatalf("auto reject message %d → %d", before, n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.auto_reject'`); n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 发票号已释放：同一号码（重开的票）能传到新单上
	f.confirmStmt(jan2)
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", no, 70*yuan, 0, "2027-02-04", key), nil, f.supplier, sv(jan2)); r.Code != 201 {
		t.Fatalf("resubmit on new statement %d %s", r.Code, r.Body)
	}
	f.invariantsOK()
}

// 同一张发票不能用两次——供应商上传与财务手工登记互查；不变式第 12 条能发现发票与对账单对不上。
func TestSupplierInvoiceCrossDedup(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.exec(`UPDATE purchase_orders SET valid_to = '2027-06-01' WHERE id = $1`, id)
	f.consume(id, it.ID, lid, 10*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-11-01'`, id)
	f.confirmStmt(nov)
	f.consume(id, it.ID, lid, 20*yuan, 0)
	f.ledgerAt(id, bj(2026, 12, 10, 12))
	f.clk.Set(bj(2027, 1, 3, 9))
	f.s.RunMonitor(f.ctx)
	dec := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-12-01'`, id)
	f.confirmStmt(dec)
	f.consume(id, it.ID, lid, 30*yuan, 0)
	f.ledgerAt(id, bj(2027, 1, 10, 12))
	f.clk.Set(bj(2027, 2, 3, 9))
	f.s.RunMonitor(f.ctx)
	jan := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2027-01-01'`, id)
	f.confirmStmt(jan)
	key := f.fileOf(f.supplier, enum.FileInvoice, "x.pdf")
	manual := func(sid int64, no string, amt int64) resp {
		return f.call(f.s.handleStatementInvoice, "POST", fmt.Sprintf(`{"invoice_no":"%s","amount_micros":%d,"tax_rate_ppm":0,"invoice_date":"2027-02-03","file_key":"k"}`, no, amt),
			&f.fin, 0, sv(sid))
	}

	// 财务手工登记 11 月单号码 N → 供应商在 12 月单上传 N（金额正好等于 12 月净额）→ 409
	n1 := "24442000000012345601"
	if r := manual(nov, n1, 10*yuan); r.Code != 200 {
		t.Fatalf("manual nov %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", n1, 20*yuan, 0, "2027-02-03", key), nil, f.supplier, sv(dec)); r.Code != 409 || !strings.Contains(r.Body, "不能用两次") {
		t.Fatalf("upload reuses manual %d %s", r.Code, r.Body)
	}
	// 两次手工登记同一号码也拦
	if r := manual(jan, n1, 30*yuan); r.Code != 409 || !strings.Contains(r.Body, "不能用两次") {
		t.Fatalf("manual twice %d %s", r.Code, r.Body)
	}
	// 供应商上传 12 月单号码 M 待核对 → 财务在 1 月单手工登记 M → 409；确认后再登记也 409
	n2 := "24442000000012345602"
	r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", n2, 20*yuan, 0, "2027-02-03", key), nil, f.supplier, sv(dec))
	if r.Code != 201 {
		t.Fatalf("upload dec %d %s", r.Code, r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	if r := manual(jan, n2, 30*yuan); r.Code != 409 {
		t.Fatalf("manual reuses pending upload %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true,"manual_reason":"测试：已人工查验一致"}`, &f.fin, 0, iv(inv)); r.Code != 200 {
		t.Fatalf("accept %d %s", r.Code, r.Body)
	}
	if r := manual(jan, n2, 30*yuan); r.Code != 409 {
		t.Fatalf("manual reuses accepted upload %d %s", r.Code, r.Body)
	}
	// 纸质票：供应商之间按代码 + 号码比，代码不同的同号票可以用
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("044001900111", "00012345", 30*yuan, 0, "2027-02-03", key), nil, f.supplier, sv(jan)); r.Code != 201 {
		t.Fatalf("paper upload %d %s", r.Code, r.Body)
	}
	f.invariantsOK()

	// 不变式：把已确认的上传改回待核对 → 报「已开票的单还挂着待核对上传」与「对账单指向的上传不是已确认」
	f.exec(`UPDATE po_supplier_invoices SET status = 1 WHERE id = $1`, inv)
	bad, err := f.s.supplierInvoiceInvariants(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(bad, ",")
	if !strings.Contains(got, "pending_invoice_on_closed_statement") || !strings.Contains(got, "statement_invoice_ref_bad") {
		t.Fatalf("invariants %v", bad)
	}
	f.exec(`UPDATE po_supplier_invoices SET status = 2 WHERE id = $1`, inv)
	// 绕过接口改了对账单的发票金额 → 报「发票与对账单对不上」
	f.exec(`UPDATE po_statements SET invoice_amount = invoice_amount + 1 WHERE id = $1`, dec)
	if bad, _ := f.s.supplierInvoiceInvariants(f.ctx, id); !strings.Contains(strings.Join(bad, ","), "supplier_invoice_vs_statement") {
		t.Fatalf("invariants amount %v", bad)
	}
	f.exec(`UPDATE po_statements SET invoice_amount = invoice_amount - 1 WHERE id = $1`, dec)
	// 绕过接口让两张单登记同一号码 → 报「发票号重复」
	f.exec(`UPDATE po_statements SET invoice_no = $2 WHERE id = $1`, nov, n2)
	if bad, _ := f.s.supplierInvoiceInvariants(f.ctx, id); !strings.Contains(strings.Join(bad, ","), "invoice_no_reused") {
		t.Fatalf("invariants dup %v", bad)
	}
}

// 卖家之间数据隔离；管理端按 status=draft 看不到从没提交过的草稿；驳回理由在历史里可见；
// 法人证件对财务不给预览地址。
func TestSupplierIsolationAndVisibility(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '某某科技有限公司', '\x00', '0018', 'h-ent', 3, now())`, ids.New(), f.supplier)
	other := f.user("13900000088", enum.KYCEnterprise, true)
	f.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, other)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '另一家公司', '\x00', '0019', 'h-ent2', 3, now())`, ids.New(), other)

	// A 的草稿：管理端 status=draft 看不到（从没提交过）
	r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	app := extID(t, r, ids.SupplierApp)
	if r := f.call(f.s.handleAdminAppList, "GET", "", &f.ops, 0, map[string]string{"?": "status=draft"}); r.Code != 200 || strings.Contains(r.Body, ids.Format(ids.SupplierApp, app)) {
		t.Fatalf("admin sees unsubmitted draft %d %s", r.Code, r.Body)
	}
	lic := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照.pdf")
	legal := f.fileOf(f.supplier, enum.FileSupplierQual, "法人身份证.pdf")
	form := strings.Replace(f.appForm(lic, ""), `{"key":"`+lic+`","kind":"business_license","name":"营业执照.pdf"}`,
		`{"key":"`+lic+`","kind":"business_license","name":"营业执照.pdf"},{"key":"`+legal+`","kind":"legal_id","name":"法人身份证.pdf"}`, 1)
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", form, nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("update %d %s", r.Code, r.Body)
	}

	// B 读 / 改 / 提交 / 撤回 / 放弃 A 的申请 → 404
	for name, c := range map[string]func() resp{
		"get":      func() resp { return f.call(f.s.handleSupplierAppGet, "GET", "", nil, other, av(app)) },
		"update":   func() resp { return f.call(f.s.handleSupplierAppUpdate, "PUT", form, nil, other, av(app)) },
		"submit":   func() resp { return f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, other, av(app)) },
		"withdraw": func() resp { return f.call(f.s.handleSupplierAppWithdraw, "POST", "", nil, other, av(app)) },
		"discard":  func() resp { return f.call(f.s.handleSupplierAppDiscard, "POST", "", nil, other, av(app)) },
	} {
		if r := c(); r.Code != 404 {
			t.Errorf("other seller %s app: %d %s", name, r.Code, r.Body)
		}
	}
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	// 撤回回到草稿（提交过）：status=draft 能看到
	f.call(f.s.handleSupplierAppWithdraw, "POST", "", nil, f.supplier, av(app))
	if r := f.call(f.s.handleAdminAppList, "GET", "", &f.ops, 0, map[string]string{"?": "status=draft"}); !strings.Contains(r.Body, ids.Format(ids.SupplierApp, app)) {
		t.Fatalf("withdrawn draft missing %s", r.Body)
	}
	f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app))
	// 法人证件：财务看详情没有预览地址、标 restricted；运营有
	if r := f.call(f.s.handleAdminAppGet, "GET", "", &f.fin, 0, av(app)); !strings.Contains(r.Body, `"kind":"legal_id","name":"法人身份证.pdf","preview_url":"","restricted":true`) {
		t.Fatalf("finance legal_id %s", r.Body)
	}
	if r := f.call(f.s.handleAdminAppGet, "GET", "", &f.ops, 0, av(app)); strings.Contains(r.Body, `"restricted":true`) {
		t.Fatalf("ops legal_id %s", r.Body)
	}
	// 驳回 → 首页历史带驳回理由
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"reject","note":"报价高于市场价太多"}`, &f.ops, 0, av(app)); r.Code != 200 {
		t.Fatalf("reject %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierHome, "GET", "", nil, f.supplier, nil); !strings.Contains(r.Body, `"reject_reason":"报价高于市场价太多"`) {
		t.Fatalf("home reject reason %s", r.Body)
	}

	// 对账单与发票：B 看、传、撤 A 的 → 404
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 10*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.confirmStmt(sid)
	key := f.fileOf(f.supplier, enum.FileInvoice, "x.pdf")
	okey := f.fileOf(other, enum.FileInvoice, "y.pdf")
	r = f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", "24442000000012349901", 10*yuan, 0, "2026-12-03", key), nil, f.supplier, sv(sid))
	inv := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleSellerInvoiceList, "GET", "", nil, other, sv(sid)); r.Code != 404 {
		t.Errorf("other list %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerInvoiceSubmit, "POST", invBody("", "24442000000012349902", 10*yuan, 0, "2026-12-03", okey), nil, other, sv(sid)); r.Code != 404 {
		t.Errorf("other submit %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerInvoiceWithdraw, "POST", "", nil, other, iv(inv)); r.Code != 404 {
		t.Errorf("other withdraw %d %s", r.Code, r.Body)
	}
	if x, _ := getInvoice(f.ctx, f.pool, inv, false); x.Status != enum.POInvPending {
		t.Fatalf("invoice changed by other %+v", x)
	}
}
