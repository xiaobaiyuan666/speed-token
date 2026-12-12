package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/accounting"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/settings"
)

// checkAccounting 在用例结束时（库还在）把全部台账生成会计凭证并核对每日不变式第 14 项：
// 采购单的预付、应付、追偿、保证金、待清算都要与台账一致、凭证借贷平衡。
// 采购用例的开放市场成交明细是直接写的（没有扣买家钱包），「调用扣费」两边不等会进待查差异，所以待查差异这一项不看。
func (f *fx) checkAccounting() {
	f.t.Cleanup(func() {
		if f.t.Failed() {
			return
		}
		end := time.Now()
		if f.clk.Now().After(end) {
			end = f.clk.Now()
		}
		end = end.Add(48 * time.Hour)
		s := accounting.New(&app.Deps{DB: f.pool, Settings: settings.New(f.pool), Clock: clock.NewFake(end)})
		var first *time.Time
		if err := db.InTx(f.ctx, f.pool, func(tx pgx.Tx) error {
			return tx.QueryRow(f.ctx, `SELECT min(t) FROM (SELECT min(created_at) t FROM po_ledger UNION ALL SELECT min(created_at) FROM po_recovery_ledger
				UNION ALL SELECT min(created_at) FROM seller_ledgers UNION ALL SELECT min(created_at) FROM settlement_entries
				UNION ALL SELECT min(created_at) FROM wallet_transactions UNION ALL SELECT min(invoice_registered_at) FROM po_statements) x`).Scan(&first)
		}); err != nil || first == nil {
			f.t.Fatalf("first day: %v", err)
		}
		bj := func(t time.Time) time.Time {
			b := t.In(clock.Shanghai)
			return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
		}
		from, to := bj(*first), bj(end)
		var res *accounting.CheckResult
		for d := from; !d.After(to); d = d.AddDate(0, 0, accounting.MaxRebuildDays) {
			e := d.AddDate(0, 0, accounting.MaxRebuildDays-1)
			if e.After(to) {
				e = to
			}
			_, r, err := s.Rebuild(f.ctx, d, e, 1)
			if err != nil {
				f.t.Fatalf("accounting rebuild %s~%s: %v", d.Format(time.DateOnly), e.Format(time.DateOnly), err)
			}
			res = r
		}
		var bad []string
		for _, it := range res.Items {
			if !it.OK && it.Key != accounting.RoleSuspense {
				bad = append(bad, it.Key+" "+it.Name)
			}
		}
		if len(bad) > 0 {
			f.t.Fatalf("会计分录与台账不平：%s", strings.Join(bad, "；"))
		}
		if n := f.scalar(`SELECT count(*) FROM acct_vouchers WHERE debit <> credit`); n != 0 {
			f.t.Fatalf("unbalanced vouchers %d", n)
		}
	})
}

// 一张后付单记应付 → 月度对账单 → 供应商上传专票 → 确认 → 付款：会计分录与台账一致，进项税额从采购成本转出。
func TestAccountingPOPostpayInvoice(t *testing.T) {
	f := newFx(t)
	f.checkAccounting()
	t.Cleanup(func() { SetInvoiceVerifier(nil) })
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"77001234","amount_micros":106000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-03","file_key":"k"}`,
		&f.fin, 0, sv(sid))
	if r.Code != 200 || !strings.Contains(r.Body, `"invoice_tax_micros":6000000`) {
		t.Fatalf("register %d %s", r.Code, r.Body)
	}
	if r := f.stmtPay(sv(sid)); r.Code != 200 {
		t.Fatalf("pay %d %s", r.Code, r.Body)
	}
	f.invariantsOK()
}

// 供应商上传专票自动查验——作废拦截、服务不可用须写人工查验原因、重新查验留记录；查验记录接口。
func TestInvoiceCheckUpload(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	f.exec(`UPDATE system_settings SET value = '"某某平台有限公司"' WHERE key = 'invoice_buyer_name'`)
	f.d.Settings.Invalidate()
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	key := f.fileOf(f.supplier, enum.FileInvoice, "专票.pdf")
	up := func(no, cc string) resp {
		return f.call(f.s.handleSellerInvoiceSubmit, "POST", fmt.Sprintf(`{"invoice_number":"%s","amount_micros":100000000,"tax_micros":6000000,
			"invoice_date":"2026-12-03","file_key":"%s","check_code":"%s"}`, no, key, cc), nil, f.supplier, sv(sid))
	}
	if r := up("24442000000012340001", "12ab"); r.Code != 400 || !strings.Contains(r.Body, "校验码") {
		t.Fatalf("bad check code %d %s", r.Code, r.Body)
	}
	// 作废：发票无效 → 系统按查验结论自动驳回（开关关掉时财务确认被拦，见 TestPOInvoiceAutoDecide）
	r := up("24442000000012340000", "123456")
	if r.Code != 201 || !strings.Contains(r.Body, `"verify_status":"invalid"`) || !strings.Contains(r.Body, "作废") || !strings.Contains(r.Body, `"has_check_code":true`) {
		t.Fatalf("void upload %d %s", r.Code, r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	if x, _ := getInvoice(f.ctx, f.pool, inv, false); x.Status != enum.POInvRejected || x.AutoRule == nil {
		t.Fatalf("void should be auto rejected %+v", x)
	}
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true,"manual_reason":"已人工查验一致"}`, &f.fin, 0, iv(inv)); r.Code != 409 {
		t.Fatalf("approve void %d %s", r.Code, r.Body)
	}
	// 服务不可用：查验失败 → 不写原因不能确认 → 重新查验（仍不可用，多一条记录）→ 写原因后确认
	r = up("24442000000012345555", "")
	if r.Code != 201 || !strings.Contains(r.Body, `"verify_status":"failed"`) {
		t.Fatalf("unavailable upload %d %s", r.Code, r.Body)
	}
	inv = extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true}`, &f.fin, 0, iv(inv)); r.Code != 400 || !strings.Contains(r.Body, "原因") {
		t.Fatalf("approve without reason %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAdminInvoiceReverify, "POST", "", &f.fin, 0, iv(inv)); r.Code != 200 || !strings.Contains(r.Body, `"last_check":{`) {
		t.Fatalf("reverify %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM invoice_checks WHERE target = 1 AND target_id = $1`, inv); n != 2 {
		t.Fatalf("checks %d", n)
	}
	r = f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true,"manual_reason":"查验服务超时，已在税务总局查验平台人工核对一致"}`, &f.fin, 0, iv(inv))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"accepted"`) || !strings.Contains(r.Body, "查验服务超时") {
		t.Fatalf("accept manual %d %s", r.Code, r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtInvoiced || x.InvoiceVerifyStatus == nil || *x.InvoiceVerifyStatus != enum.POInvVerifyFailed ||
		x.InvoiceManualReason == nil || x.InvoiceTax == nil || *x.InvoiceTax != 6_000_000 {
		t.Fatalf("statement %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_supplier_invoice.accept' AND after::text LIKE '%查验服务超时%'`); n != 1 {
		t.Fatalf("audit %d", n)
	}
	r = f.call(f.s.handleStatementChecks, "GET", "", &f.fin, 0, sv(sid))
	if r.Code != 200 || strings.Count(r.Body, `"outcome":`) != 3 || !strings.Contains(r.Body, `"outcome":"void"`) || !strings.Contains(r.Body, `"check_code":"****56"`) {
		t.Fatalf("checks list %d %s", r.Code, r.Body)
	}
}

// 财务手工登记专票前查验——作废、金额不符拦截；服务不可用须勾人工查验并写原因；一致直接登记。
func TestInvoiceCheckAdminRegister(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	reg := func(no, extra string) resp {
		return f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"`+no+`","amount_micros":106000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-03","file_key":"k"`+extra+`}`,
			&f.fin, 0, sv(sid))
	}
	if r := reg("77000000", ""); r.Code != 409 || !strings.Contains(r.Body, "作废") {
		t.Fatalf("void %d %s", r.Code, r.Body)
	}
	if r := reg("77008888", ""); r.Code != 409 || !strings.Contains(r.Body, "不符") || !strings.Contains(r.Body, "价税合计") {
		t.Fatalf("amount mismatch %d %s", r.Code, r.Body)
	}
	if r := reg("77005555", ""); r.Code != 400 || !strings.Contains(r.Body, "人工查验") {
		t.Fatalf("unavailable without manual %d %s", r.Code, r.Body)
	}
	if r := reg("77005555", `,"manual_checked":true,"manual_reason":"短"`); r.Code != 400 {
		t.Fatalf("short reason %d %s", r.Code, r.Body)
	}
	if x, _ := GetStatement(f.ctx, f.pool, sid, false); x.Status != enum.POStmtConfirmed {
		t.Fatalf("blocked registrations must not change the statement: %d", x.Status)
	}
	// 没有供应商档案、没设平台开票信息：真票、金额一致也只是「需人工核对」，不勾人工查验不能登记
	if r := reg("77001234", ""); r.Code != 400 || !strings.Contains(r.Body, "需人工核对") || !strings.Contains(r.Body, "人工查验") {
		t.Fatalf("unchecked without manual %d %s", r.Code, r.Body)
	}
	f.supplierProfile("某某科技有限公司", "1234")
	f.exec(`UPDATE system_settings SET value = '"某某平台有限公司"' WHERE key = 'invoice_buyer_name'`)
	f.d.Settings.Invalidate()
	r := reg("77001234", `,"invoice_code":"044001900111","tax_micros":6000000`)
	if r.Code != 200 || !strings.Contains(r.Body, `"invoice_verify_status":"matched"`) || !strings.Contains(r.Body, `"invoice_code":"044001900111"`) {
		t.Fatalf("matched %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM invoice_checks WHERE statement_id = $1 AND target = 2`, sid); n != 6 {
		t.Fatalf("check rows %d", n)
	}
}

// supplierProfile 给供应商补一份档案（升级前建的采购单没有；查验时比开票方名称与信用代码末位）。
func (f *fx) supplierProfile(company, usccTail string) {
	f.t.Helper()
	app := ids.New()
	f.exec(`INSERT INTO supplier_applications (id, app_no, user_id, kind, status) VALUES ($1, $2, $3, 1, 5)`, app, "SA"+ids.Encode(app), f.supplier)
	f.exec(`INSERT INTO supplier_profiles (user_id, app_id, version, supplier_type, intro, lines, payment_terms, tax_rate_ppm, qual_files, contacts,
		company_name, uscc_tail, approved_by, approved_at) VALUES ($1, $2, 1, 3, '', '[]', '[]', 60000, '[]', '[]', $3, $4, 1, now())`, f.supplier, app, company, usccTail)
}

// 老采购单的供应商没有档案（开票方没比）时，上传的真票是「需人工核对」，不勾人工查验不能确认；
// 补档案后重新查验变成一致；财务写的人工查验原因不返回给供应商。
func TestInvoiceCheckUncheckedParty(t *testing.T) {
	f := newFx(t)
	SetInvoiceChecker(invoicecheck.Fake{})
	t.Cleanup(func() { SetInvoiceChecker(nil) })
	f.exec(`UPDATE system_settings SET value = '"某某平台有限公司"' WHERE key = 'invoice_buyer_name'`)
	f.d.Settings.Invalidate()
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	key := f.fileOf(f.supplier, enum.FileInvoice, "专票.pdf")
	r := f.call(f.s.handleSellerInvoiceSubmit, "POST", `{"invoice_number":"24442000000012341234","amount_micros":100000000,"tax_micros":6000000,
		"invoice_date":"2026-12-03","file_key":"`+key+`"}`, nil, f.supplier, sv(sid))
	if r.Code != 201 || !strings.Contains(r.Body, `"verify_status":"unchecked"`) || !strings.Contains(r.Body, "未比开票方名称") {
		t.Fatalf("upload %d %s", r.Code, r.Body)
	}
	inv := extID(t, r, ids.POSupplierInvoice)
	if r := f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true}`, &f.fin, 0, iv(inv)); r.Code != 400 || !strings.Contains(r.Body, "需人工核对") {
		t.Fatalf("approve unchecked without manual %d %s", r.Code, r.Body)
	}
	// 补档案后重新查验：一致（查验规则内置、不能再关掉，这里让档案税率与票面不同触发税额提醒，
	// 保留在「待财务核对」，测后续人工路径；查验一致直接自动确认见 TestPOInvoiceAutoAcceptAndSwitch）
	f.supplierProfile("某某科技有限公司", "")
	f.exec(`UPDATE supplier_profiles SET tax_rate_ppm = 10000 WHERE user_id = $1`, f.supplier) // 档案 1%，发票按 6% 开
	r = f.call(f.s.handleAdminInvoiceReverify, "POST", "", &f.fin, 0, iv(inv))
	if r.Code != 200 || !strings.Contains(r.Body, `"verify_status":"matched"`) || !strings.Contains(r.Body, `"status":"pending"`) {
		t.Fatalf("reverify %d %s", r.Code, r.Body)
	}
	// 档案名称对不上的情形另由 Fake 7777 覆盖；这里退回「需人工核对」路径：删档案再查一次，写原因后确认
	f.exec(`DELETE FROM supplier_profiles WHERE user_id = $1`, f.supplier)
	f.exec(`UPDATE po_supplier_invoices SET verify_status = $2 WHERE id = $1`, inv, enum.POInvVerifyFailed)
	if r := f.call(f.s.handleAdminInvoiceReverify, "POST", "", &f.fin, 0, iv(inv)); r.Code != 200 || !strings.Contains(r.Body, `"verify_status":"unchecked"`) {
		t.Fatalf("reverify unchecked %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleAdminInvoiceReview, "POST", `{"approve":true,"manual_checked":true,"manual_reason":"内部：已电话核实开票方为本供应商"}`, &f.fin, 0, iv(inv))
	if r.Code != 200 || !strings.Contains(r.Body, "内部：已电话核实") {
		t.Fatalf("accept manual %d %s", r.Code, r.Body)
	}
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtInvoiced || x.InvoiceVerifyStatus == nil || *x.InvoiceVerifyStatus != enum.POInvVerifyUnchecked || x.InvoiceManualReason == nil {
		t.Fatalf("statement %+v", x)
	}
	// 供应商看自己的发票列表：有人工查验标记，没有财务写的原因
	r = f.call(f.s.handleSellerInvoiceList, "GET", "", nil, f.supplier, sv(sid))
	if r.Code != 200 || !strings.Contains(r.Body, `"manual_checked":true`) || strings.Contains(r.Body, "manual_reason") || strings.Contains(r.Body, "电话核实") {
		t.Fatalf("seller list leaks manual reason %d %s", r.Code, r.Body)
	}
}
