package procurement

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func postpayExclusiveBody(f *fx) string {
	b := poBody(f.supplier, f.open, "")
	b = strings.Replace(b, `"payment_terms":"prepay_tranche","prepay_total_micros":1000000000,
		"tranche_amount_micros":500000000,`, `"payment_terms":"postpay_monthly","prepay_total_micros":0,`, 1)
	b = strings.Replace(b, `"exclusive":false`, `"exclusive":true`, 1)
	return strings.Replace(b, `"sale_in_micros_per_m":2000000`, `"sale_in_micros_per_m":1500000`, 1) // 独家：不受开放挂牌价下限约束
}

// 后付月结 + 独家：签署后直接上线；独家期间暂停供应商开放挂牌（卖家不能自己恢复）；消耗全部记应付；
// 供应商卖出能力冻结时平台采购挂牌暂停、恢复后恢复；超管终止后开放挂牌恢复，应付结清后关闭。
func TestPOPostpayExclusive(t *testing.T) {
	f := newFx(t)
	r := f.call(f.s.handleCreate, "POST", postpayExclusiveBody(f), &f.ops, 0, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"payment_terms":"postpay_monthly"`) {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	id := idOf(t, r)
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	r = f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"going_live"`) || !strings.Contains(r.Body, `"display_consent":false`) {
		t.Fatalf("confirm: %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	lid := *items[0].PlatformListingID
	f.activateListing(lid)
	if res, _ := f.s.RunMonitor(f.ctx); res.Activated != 1 {
		t.Fatalf("activate %+v", res)
	}
	open, _ := asset.GetListing(f.ctx, f.pool, f.open, false)
	if open.Status != enum.ListingPaused || *open.PauseReason != enum.PausePOExclusive {
		t.Fatalf("open listing not paused: %d %v", open.Status, open.PauseReason)
	}
	f.consume(id, items[0].ID, lid, 10_000_000, 0)
	p := f.po(id)
	if p.Status != enum.POActive || p.PayableBalance != 10_000_000 || p.Consumed != 0 {
		t.Fatalf("postpay consume %+v", p)
	}
	// 供应商冻结 → 平台采购挂牌暂停；解冻 → 恢复
	f.exec(`UPDATE seller_profiles SET status = 3 WHERE user_id = $1`, f.supplier)
	f.s.RunMonitor(f.ctx)
	if l, _ := asset.GetListing(f.ctx, f.pool, lid, false); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOSupplier {
		t.Fatalf("supplier gate %+v", l)
	}
	f.exec(`UPDATE seller_profiles SET status = 2 WHERE user_id = $1`, f.supplier)
	f.s.RunMonitor(f.ctx)
	if l, _ := asset.GetListing(f.ctx, f.pool, lid, false); l.Status != enum.ListingListed {
		t.Fatalf("supplier gate resume %+v", l)
	}
	// 终止（超管）：挂牌下架、开放挂牌恢复；应付未结清不关闭
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":""}`, &f.super, 0, pv(id)); r.Code != 400 {
		t.Fatalf("terminate without reason: %d", r.Code)
	}
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"双方协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"terminated"`) {
		t.Fatalf("terminate: %d %s", r.Code, r.Body)
	}
	if open, _ = asset.GetListing(f.ctx, f.pool, f.open, false); open.Status != enum.ListingListed {
		t.Fatalf("open listing not resumed %d", open.Status)
	}
	// 后付月结的应付只走采购对账单：不能直接建应付结清批次；终止时立即出期末对账单→ 确认 → 登记发票 → 付款 → 关闭
	if r := f.call(f.s.handlePayableSettle, "POST", `{"amount_micros":10000000,"note":"11 月后付"}`, &f.fin, 0, pv(id)); r.Code != 409 || !strings.Contains(r.Body, "对账单") {
		t.Fatalf("payable settle in statement scope: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1 AND is_final AND net_payable = 10000000`, id); n != 1 {
		t.Fatalf("final statement on terminate: %d", n)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	sp := map[string]string{"id": ids.Format(ids.POStatement, sid)}
	if r := f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sp); r.Code != 200 {
		t.Fatalf("statement confirm: %d %s", r.Code, r.Body)
	}
	f.clk.Set(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 {
		t.Fatalf("no monthly after final %+v %v", res, err)
	}
	// 9% 须勾选人工核实并写原因；原因与审计都要留下（没装配查验渠道、查验相符时也一样）
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":10000000,"tax_rate_ppm":90000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf"}`, &f.fin, 0, sp); r.Code != 400 {
		t.Fatalf("9%% without manual review: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":10000000,"tax_rate_ppm":90000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf",
		"manual_checked":true,"manual_reason":"供应商为基础电信，已核实"}`, &f.fin, 0, sp); r.Code != 200 {
		t.Fatalf("invoice: %d %s", r.Code, r.Body)
	}
	var reason string
	if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(invoice_manual_reason, '') FROM po_statements WHERE id = $1`, sid).Scan(&reason); err != nil || reason != "供应商为基础电信，已核实" {
		t.Fatalf("manual reason %q %v", reason, err)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'po_statement.invoice_manual_check' AND object_id = $1`, ids.Format(ids.POStatement, sid)); n != 1 {
		t.Fatalf("manual check audit %d", n)
	}
	if r := f.stmtPay(sp); r.Code != 200 {
		t.Fatalf("statement pay: %d %s", r.Code, r.Body)
	}
	ps := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2`, id, enum.POPayPayableSettle)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PS1","paid_on":"2026-12-31"}`, &f.fin, 0, map[string]string{"id": ids.Format(ids.POPayment, ps)}); r.Code != 200 {
		t.Fatalf("register payable: %d %s", r.Code, r.Body)
	}
	if p = f.po(id); p.Status != enum.POClosed || p.PayableBalance != 0 || p.PayableSettled != 10_000_000 {
		t.Fatalf("closed %+v", p)
	}
	if inv, _ := f.s.CheckInvariants(f.ctx); len(inv.Failed) != 0 {
		t.Fatalf("invariants %+v", inv.Details)
	}
}

// 超阈值（5 万元）：财务复核后还要超管审批（审批人不能是复核人）；单笔付款超 5 万要第二人复核；首单预付上限。
func TestPOSuperApprovalAndPaymentReview(t *testing.T) {
	f := newFx(t)
	big := strings.Replace(poBody(f.supplier, f.open, ""), `"prepay_total_micros":1000000000,
		"tranche_amount_micros":500000000,`, `"prepay_total_micros":60000000000,"tranche_amount_micros":60000000000,`, 1)
	big = strings.Replace(big, `"prepay_tranche"`, `"prepay_full"`, 1)
	r := f.call(f.s.handleCreate, "POST", big, &f.ops, 0, nil)
	id := idOf(t, r)
	// 没有成交记录：首单预付上限 1 万元
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 400 || !strings.Contains(r.Body, "未消耗预付上限") {
		t.Fatalf("cap: %d %s", r.Code, r.Body)
	}
	f.exec(`UPDATE system_settings SET value = '1000000000000' WHERE key = 'po_prepay_new_cap'`)
	f.d.Settings.Invalidate()
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"needs_super":true`) {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true}`, &f.super, 0, pv(id)); r.Code != 409 {
		t.Fatalf("approve before review: %d", r.Code)
	}
	r = f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approving"`) {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
	superAsReviewer := staff{ID: f.fin.ID, Role: enum.RoleSuper}
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true}`, &superAsReviewer, 0, pv(id)); r.Code != 403 {
		t.Fatalf("reviewer approves: %d", r.Code)
	}
	// 退回需写原因；退回后回到草稿
	if r := f.call(f.s.handleApprove, "POST", `{"approve":false}`, &f.super, 0, pv(id)); r.Code != 400 {
		t.Fatalf("return without note: %d", r.Code)
	}
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true}`, &f.super, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) {
		t.Fatalf("approve: %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id))
	pay := map[string]string{"id": ids.Format(ids.POPayment, f.scalar(`SELECT id FROM po_payments WHERE po_id = $1`, id))}
	r = f.call(f.s.handleRegister, "POST", `{"bank_ref":"BIG1","paid_on":"2026-11-14"}`, &f.fin, 0, pay)
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_review"`) || f.po(id).PrepayBalance != 0 {
		t.Fatalf("register big: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin, 0, pay); r.Code != 403 {
		t.Fatalf("self review payment: %d", r.Code)
	}
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, pay); r.Code != 200 || !strings.Contains(r.Body, `"status":"done"`) {
		t.Fatalf("review payment: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POGoingLive || p.PrepayBalance != 60_000_000_000 {
		t.Fatalf("after payment %+v", p)
	}
	// 已付过预付不能取消（只能终止）；付款台账可按状态筛
	if r := f.call(f.s.handleCancel, "POST", `{"reason":"x"}`, &f.ops, 0, pv(id)); r.Code != 409 {
		t.Fatalf("cancel after paid: %d", r.Code)
	}
	r = f.call(f.s.handlePayments, "GET", "", &f.fin, 0, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"total":1`) || !strings.Contains(r.Body, `"po_no":"PO`) {
		t.Fatalf("payments ledger: %d %s", r.Code, r.Body)
	}
	// 上线验真 7 天没有通过（平台采购挂牌一直没上架）→ 终止，挂牌撤回，余额全额退还
	f.clk.Advance(8 * 24 * time.Hour)
	if res, _ := f.s.RunMonitor(f.ctx); res.Terminated != 1 {
		t.Fatalf("golive timeout %+v", res)
	}
	if n := f.scalar(`SELECT amount FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayRefund, enum.POPayDue); n != 60_000_000_000 {
		t.Fatalf("refund amount %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM listings WHERE po_item_id IS NOT NULL AND status <> $1`, enum.ListingDraft); n != 0 {
		t.Fatalf("platform listing not withdrawn %d", n)
	}
}

// 供应商拒绝、逾期未确认、草稿删除。
func TestPORejectTimeoutDelete(t *testing.T) {
	f := newFx(t)
	mk := func() int64 {
		r := f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil)
		return idOf(t, r)
	}
	a := mk()
	if r := f.call(f.s.handleDelete, "DELETE", "", &f.ops, 0, pv(a)); r.Code != 200 {
		t.Fatalf("delete: %d %s", r.Code, r.Body)
	}
	b := mk()
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(b))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(b))
	if r := f.call(f.s.handleSellerReject, "POST", `{"reason":"价格太低"}`, nil, f.supplier, pv(b)); r.Code != 200 || !strings.Contains(r.Body, `"status":"canceled"`) {
		t.Fatalf("reject: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM purchase_order_items WHERE po_id = $1 AND live`, b); n != 0 {
		t.Fatal("rejected items still live")
	}
	c := mk()
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(c))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(c))
	// 其他卖家看不到
	other := f.user("13900000077", enum.KYCEnterprise, true)
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, other, pv(c)); r.Code != 404 {
		t.Fatalf("other seller: %d", r.Code)
	}
	f.clk.Advance(8 * 24 * time.Hour)
	if res, _ := f.s.RunMonitor(f.ctx); res.Canceled != 1 {
		t.Fatalf("timeout %+v", res)
	}
	if f.po(c).Status != enum.POCanceled {
		t.Fatal("not canceled")
	}
	// 审批中心计数
	if r := f.call(f.s.handleTodo, "GET", "", &f.fin, 0, nil); r.Code != 200 || !strings.Contains(r.Body, `"payments_due":`) || strings.Contains(r.Body, `"po_review"`) {
		t.Fatalf("todo: %d %s", r.Code, r.Body)
	}
}

// 采购工作台：只列企业卖家在售且验真通过的开放挂牌，带平台数据；已挂在生效采购单上的标出来。
func TestCandidates(t *testing.T) {
	f := newFx(t)
	r := f.call(f.s.handleCandidates, "GET", "", &f.ops, 0, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"total":1`) || !strings.Contains(r.Body, `"has_payout_account":true`) || !strings.Contains(r.Body, `"live_po_id":null`) {
		t.Fatalf("candidates: %d %s", r.Code, r.Body)
	}
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	r = f.call(f.s.handleCandidates, "GET", "", &f.ops, 0, nil)
	if !strings.Contains(r.Body, `"live_po_id":"`+ids.Format(ids.PurchaseOrder, id)+`"`) {
		t.Fatalf("live po not marked: %s", r.Body)
	}
	// 个人卖家不在候选里
	f.exec(`UPDATE users SET kyc_type = 1 WHERE id = $1`, f.supplier)
	if r := f.call(f.s.handleCandidates, "GET", "", &f.ops, 0, nil); !strings.Contains(r.Body, `"total":0`) {
		t.Fatalf("individual seller listed: %s", r.Body)
	}
}
