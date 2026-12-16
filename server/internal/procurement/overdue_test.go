package procurement

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

// 退款逾期从开放市场应结抵扣、追偿逾期自动抵扣与结算限制。

func (f *fx) msgs(title string) int64 {
	return f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = $2`, f.supplier, title)
}

func (f *fx) monitor() MonitorResult {
	f.t.Helper()
	res, err := f.s.RunMonitor(f.ctx)
	if err != nil {
		f.t.Fatalf("monitor: %v", err)
	}
	return res
}

// blocked 返回供应商发起结算申请、转入余额被拒的原因（空串 = 没有被拦住）。
func (f *fx) blocked() (settle, transfer string) {
	f.t.Helper()
	payout := f.scalar(`SELECT id FROM payout_accounts WHERE user_id = $1`, f.supplier)
	_, err := f.settleSvc().CreateRequest(f.ctx, f.supplier, settlement.CreateRequestInput{StatementIDs: []int64{1}, PayoutAccountID: payout})
	var he *httpx.Error
	if errors.As(err, &he) && strings.Contains(he.Message, "平台采购款") {
		settle = he.Message
	}
	tr, err := wallet.TransferableFor(f.ctx, wallet.Deps{DB: f.pool, Settings: f.d.Settings, Clock: f.clk}, f.supplier)
	if err != nil {
		f.t.Fatal(err)
	}
	if strings.Contains(tr.BlockedReason, "平台采购款") {
		transfer = tr.BlockedReason
	}
	return
}

func (f *fx) refundOverdueDed(poID int64) *Deduction {
	f.t.Helper()
	return f.ded(f.scalar(`SELECT id FROM po_deductions WHERE po_id = $1 AND rule = $2`, poID, enum.PODedRefundOverdue))
}

// 退还批次逾期 → 转追偿 → 自动抵扣（暂挂的开放市场收入 → 已结束采购单的保证金）→ 仍欠的限制结算与转入余额 → 现金收回 → 关单：
// 预付 500 元的单子终止，退还批次 500 元；下一分钟补上期限（生成 + 15 天）并通知；到期前 3 天提醒一次；
// 过期：批次取消、预付余额 500 → 0（台账 refund_overdue）、生成「退款逾期转追偿」扣款单 500 元（已逾期），同一轮自动抵扣暂挂收入 92 元；
// 另一张收了 200 元保证金、还在待付款（执行中）的单子不动；之后新进来的 46 元收入当天只冻结不抵，24 小时后再抵；
// 那张单终止（已结束）后它的保证金也抵上；剩下 162 元现金收回 → 关单、解除限制。每一步两套不变式都平。
func TestPORefundOverdueAutoOffset(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	id, _, _ := f.livePO()
	f.depositOn()
	dp := f.depositPO()
	e1 := f.openDeal(100 * yuan) // 收入 92
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	rb := f.batch(id, enum.POPayRefund, 1)
	f.monitor()
	x, _ := GetPayment(f.ctx, f.pool, rb, false)
	if x.Status != enum.POPayDue || x.Amount != 500*yuan || x.DeadlineAt == nil || !x.DeadlineAt.Equal(x.CreatedAt.Add(15*24*time.Hour)) {
		t.Fatalf("refund batch %+v", x)
	}
	if f.msgs("请按期退还平台采购未用预付") != 1 {
		t.Fatal("deadline notice")
	}
	f.monitor() // 不重复通知
	if f.msgs("请按期退还平台采购未用预付") != 1 {
		t.Fatal("deadline notice repeated")
	}
	// 到期前 3 天提醒一次
	f.clk.Set(x.DeadlineAt.Add(-3*24*time.Hour + time.Minute))
	if res := f.monitor(); res.OverdueReminders != 1 {
		t.Fatalf("remind %+v", res)
	}
	f.monitor()
	if f.msgs("平台采购未用预付即将到期") != 1 {
		t.Fatal("reminder count")
	}
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("blocked before overdue: %q %q", s, tr)
	}
	// 过期：转追偿并当场自动抵扣暂挂收入
	f.clk.Set(x.DeadlineAt.Add(time.Minute))
	res := f.monitor()
	if res.RefundsOverdue != 1 || res.AutoOffsets != 1 {
		t.Fatalf("overdue run %+v", res)
	}
	x, _ = GetPayment(f.ctx, f.pool, rb, false)
	d := f.refundOverdueDed(id)
	if x.Status != enum.POPayCanceled || x.Amount != 500*yuan || x.OverdueDeductionID == nil || *x.OverdueDeductionID != d.ID {
		t.Fatalf("batch after overdue %+v", x)
	}
	if d.Status != enum.PODedEffective || d.Amount != 500*yuan || d.ToReceivable != 500*yuan || d.Recovered != 92*yuan ||
		d.RefundPaymentID == nil || *d.RefundPaymentID != rb || d.OverdueAt == nil || d.PayDueAt == nil {
		t.Fatalf("refund recovery %+v", d)
	}
	p := f.po(id)
	if p.Status != enum.POTerminated || p.PrepayBalance != 0 || p.Refunded != 0 || p.DeductionTotal != 0 {
		t.Fatalf("po after overdue %+v", p)
	}
	if v := f.scalar(`SELECT refund_overdue FROM purchase_orders WHERE id = $1`, id); v != 500*yuan {
		t.Fatalf("refund_overdue %d", v)
	}
	if v := f.scalar(`SELECT -amount FROM po_ledger WHERE po_id = $1 AND kind = $2`, id, enum.POLedRefundOverdue); v != 500*yuan {
		t.Fatalf("ledger %d", v)
	}
	if f.held(e1) {
		t.Fatal("e1 consumed but still held")
	}
	if v := f.scalar(`SELECT -amount FROM po_recovery_ledger WHERE deduction_id = $1 AND kind = $2`, d.ID, enum.PORecHoldOffset); v != 92*yuan {
		t.Fatalf("hold offset %d", v)
	}
	if q := f.po(dp); q.DepositUsed != 0 {
		t.Fatalf("active po deposit touched %+v", q)
	}
	if f.msgs("平台采购未用预付逾期，已转追偿") != 1 || f.msgs("平台采购逾期款已自动抵扣") != 1 {
		t.Fatal("overdue notices")
	}
	if s, tr := f.blocked(); s == "" || tr == "" {
		t.Fatalf("not blocked: %q %q", s, tr)
	}
	// 卖家中心概况、采购单汇总
	r := f.call(f.s.handleSellerRecovery, "GET", "", nil, f.supplier, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"overdue_micros":408000000`) || !strings.Contains(r.Body, `"settlement_blocked":true`) {
		t.Fatalf("seller recovery %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleGet, "GET", "", &f.fin, 0, pv(id))
	if !strings.Contains(r.Body, `"refund_overdue_micros":500000000`) || !strings.Contains(r.Body, `"recovery_overdue_micros":408000000`) {
		t.Fatalf("po quality %s", r.Body)
	}
	r = f.call(f.s.handleDeductionList, "GET", "", &f.fin, 0, map[string]string{"?": "todo=overdue"})
	if !strings.Contains(r.Body, `"rule":"refund_overdue"`) || !strings.Contains(r.Body, `"total":1`) {
		t.Fatalf("overdue list %s", r.Body)
	}
	// 不能手工发起这种规则
	if r := f.call(f.s.handleDeductionCreate, "POST", `{"rule":"refund_overdue","amount_micros":10000,"reason":"x"}`, &f.ops, 0, pv(id)); r.Code != 400 {
		t.Fatalf("manual refund_overdue %d", r.Code)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 新收入：当天只冻结
	e2 := f.openDeal(50 * yuan) // 收入 46
	if res := f.monitor(); res.AutoOffsets != 0 || !f.held(e2) || f.ded(d.ID).Recovered != 92*yuan {
		t.Fatalf("same day %+v held %v", res, f.held(e2))
	}
	// 那张保证金单终止（已结束）→ 24 小时后再抵：先暂挂收入 46，再保证金 200
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"不再合作"}`, &f.super, 0, pv(dp)); r.Code != 200 {
		t.Fatalf("terminate dp %d %s", r.Code, r.Body)
	}
	f.clk.Advance(24*time.Hour + time.Minute)
	if res := f.monitor(); res.AutoOffsets != 1 {
		t.Fatalf("next day %+v", res)
	}
	d = f.ded(d.ID)
	if d.Recovered != 338*yuan || f.held(e2) || f.po(dp).DepositUsed != 200*yuan {
		t.Fatalf("second offset %+v dp %+v", d, f.po(dp))
	}
	if f.po(id).Status != enum.POTerminated {
		t.Fatal("closed before recovered")
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 剩下 162 元现金收回 → 关单、解除限制
	if r := f.receipt(d.ID, 162*yuan, "RF162"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("still blocked: %q %q", s, tr)
	}
	f.monitor()
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 追偿逾期（质量扣款）：生效后下一分钟补期限（生效 + 15 天）；逾期前财务手工暂挂抵扣照旧；在途的追偿收款登记那部分不自动抵；
// 到期前不限制；逾期后标逾期、自动抵扣，执行中采购单自己的保证金不自动动；登记到账后余额为 0、限制解除；退款逾期以外的扣款合计照旧。
func TestPORecoveryOverdueQuality(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	id, _, _ := f.livePO()
	f.openDeal(200 * yuan)                    // 收入 184
	did := f.effectiveDeduction(id, 900*yuan) // 预付 500 + 追偿 400
	d := f.ded(did)
	if d.FromPrepay != 500*yuan || d.ToReceivable != 400*yuan || d.PayDueAt != nil {
		t.Fatalf("split %+v", d)
	}
	f.monitor()
	d = f.ded(did)
	if d.PayDueAt == nil || !d.PayDueAt.Equal(d.EffectiveAt.Add(15*24*time.Hour)) || f.msgs("平台采购追偿付款期限") != 1 {
		t.Fatalf("due %+v", d)
	}
	// 逾期前：财务手工抵扣 50（照旧），不限制结算
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":50000000}`, &f.fin, 0, dv(did)); r.Code != 200 {
		t.Fatalf("manual offset %d %s", r.Code, r.Body)
	}
	if s, _ := f.blocked(); s != "" {
		t.Fatalf("blocked early %q", s)
	}
	// 在途收款登记 300（超过复核阈值的登记进待复核：这里把阈值调低）
	f.setting("po_payment_review_threshold", "1000000")
	if r := f.receipt(did, 300*yuan, "PEND300"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	f.clk.Set(d.PayDueAt.Add(time.Minute))
	res := f.monitor()
	if res.RecoveriesOverdue != 1 || res.AutoOffsets != 1 || f.msgs("平台采购追偿已逾期") != 1 {
		t.Fatalf("overdue %+v", res)
	}
	d = f.ded(did)
	// 未收回 350，在途 300 → 只自动抵 50（暂挂收入还剩 134，够）
	if d.OverdueAt == nil || d.Recovered != 100*yuan {
		t.Fatalf("auto offset %+v", d)
	}
	if v := f.scalar(`SELECT count(*) FROM po_recovery_ledger WHERE deduction_id = $1 AND kind = $2 AND note LIKE '%逾期自动抵扣%' AND actor_id IS NULL`,
		did, enum.PORecHoldOffset); v != 1 {
		t.Fatalf("auto offset ledger %d", v)
	}
	// 剩下的 300 都有待复核的收款登记：拦截金额扣掉它，不拦
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("blocked though rest is under review %q %q", s, tr)
	}
	if p := f.po(id); p.DeductionTotal != 900*yuan {
		t.Fatalf("deduction_total %+v", p)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 复核通过登记的 300 → 结清，限制解除
	pid := f.scalar(`SELECT id FROM po_payments WHERE deduction_id = $1 AND kind = $2`, did, enum.POPayRecovery)
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("review receipt %d %s", r.Code, r.Body)
	}
	if d := f.ded(did); d.Outstanding() != 0 {
		t.Fatalf("outstanding %+v", d)
	}
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("still blocked %q %q", s, tr)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 已登记、待复核的退还批次不算逾期（钱可能已经到了）；复核驳回退回待到账后才按原期限转追偿。
// 驳回后在途调用把余额用到不足一分：批次随余额取消（每分钟收尾对齐退还金额），不生成追偿，单子抹零关闭。
func TestPORefundOverdueEdges(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	rb := f.batch(id, enum.POPayRefund, 1)
	f.monitor()
	f.setting("po_payment_review_threshold", "1000000")
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-20"}`, &f.fin, 0, ppv(rb)); r.Code != 200 {
		t.Fatalf("register %d %s", r.Code, r.Body)
	}
	x, _ := GetPayment(f.ctx, f.pool, rb, false)
	f.clk.Set(x.DeadlineAt.Add(time.Hour))
	if res := f.monitor(); res.RefundsOverdue != 0 {
		t.Fatalf("pending review converted %+v", res)
	}
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":false,"note":"银行没查到"}`, &f.fin2, 0, ppv(rb)); r.Code != 200 {
		t.Fatalf("review reject %d %s", r.Code, r.Body)
	}
	// 驳回后、转追偿前，在途调用把余额用到 0.004 元
	f.consume(id, it.ID, lid, 499_996_000, 0)
	if p := f.po(id); p.PrepayBalance != 4_000 {
		t.Fatalf("balance %+v", p)
	}
	// 每分钟的收尾先把退还批次对齐到余额（不足一分 → 取消），不会把已经用掉的钱转成追偿
	if res := f.monitor(); res.RefundsOverdue != 0 {
		t.Fatalf("after reject %+v", res)
	}
	x, _ = GetPayment(f.ctx, f.pool, rb, false)
	if x.Status != enum.POPayCanceled || x.OverdueDeductionID != nil {
		t.Fatalf("sub-fen batch %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1`, id); n != 0 {
		t.Fatalf("deductions %d", n)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// postpayOn：同一供应商另一个资产（渠道 C）上的后付月结采购单，上线到执行中。
func (f *fx) postpayOn() (id int64, it *Item, lid int64) {
	t := f.t
	t.Helper()
	aid, src, pid := ids.New(), ids.New(), ids.New()
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, '供应商渠道C', 'https://relay3.example.com/v1', 'relay3.example.com', '\x00', '\x00', 'v1', 'fp3')`, aid, f.supplier)
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status,
		rpm_limit, tpm_limit, engine_state) VALUES ($1, $2, $3, 'deepseek-chat', 'deepseek-chat', 1, 2, 'opn003', 4, 1, 100, 1000000, 2)`, src, aid, f.supplier)
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 1800000, 7200000, 500000, 1800000, $3)`, pid, src, f.clk.Now().AddDate(0, 0, -30))
	f.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, src, pid)
	b := strings.Replace(postpayExclusiveBody(f), `"exclusive":true`, `"exclusive":false`, 1)
	b = strings.Replace(b, `"sale_in_micros_per_m":1500000`, `"sale_in_micros_per_m":2000000`, 1)
	b = strings.Replace(b, ids.Format(ids.Listing, f.open), ids.Format(ids.Listing, src), 1)
	id = idOf(t, f.call(f.s.handleCreate, "POST", b, &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id)); r.Code != 200 {
		t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	lid = *items[0].PlatformListingID
	f.activateListing(lid)
	f.monitor()
	if p := f.po(id); p.Status != enum.POActive {
		t.Fatalf("not active %+v", p)
	}
	return id, items[0], lid
}

func (f *fx) monthly(poID int64, period string) *Statement {
	f.t.Helper()
	return f.stmt(f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final AND status <> $2 AND period_start = $3`, poID, enum.POStmtVoided, period))
}

func (f *fx) invoice(sid int64, no string) resp {
	x := f.stmt(sid)
	return f.call(f.s.handleStatementInvoice, "POST", fmt.Sprintf(`{"invoice_no":"%s","amount_micros":%d,"tax_rate_ppm":60000,"invoice_date":"2026-12-20","file_key":"inv/%s.pdf"}`,
		no, x.NetPayable, no), &f.fin, 0, sv(sid))
}

// 后付月结边界：
// ① 同一供应商同月两张后付单（渠道 A、渠道 C）：各出各的 11 月对账单，一张单一张票，同一发票号不能用在另一张单上；
// ② 跨月迟到账：11 月 30 日深夜的调用 12 月 1 日 00:00:05 才入账 → 归 12 月，11 月单不含它；
// ③ 11 月单有异议期间终止（12 月 10 日）：期末单从 11 月单截止（12 月 1 日）开始、含那笔迟到账；11 月单照常重出，期末单结转不变不跟着重出；全部付清才关单；
// ④ 终止恰在北京时间 1 月 1 日零点（1 月 3 日生成日之前）：不单独出 12 月月度单，期末单覆盖 12 月 1 日 → 1 月 1 日零点；
// 管理端对账单详情带「该供应商逾期未付的平台采购款」提示字段。每一步两套不变式都平。
func TestPOPostpayEdges(t *testing.T) {
	f := newFx(t)
	a, ita, la := f.postpayLive()
	c, itc, lc := f.postpayOn()
	f.consume(a, ita.ID, la, 10*yuan, 0)
	f.ledgerAt(a, bj(2026, 11, 20, 12))
	f.consume(c, itc.ID, lc, 20*yuan, 0)
	f.ledgerAt(c, bj(2026, 11, 21, 12))
	f.consume(a, ita.ID, la, 3*yuan, 0)
	f.ledgerAt(a, time.Date(2026, 12, 1, 0, 0, 5, 0, clock.Shanghai))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.monitor()
	na, nc := f.monthly(a, "2026-11-01"), f.monthly(c, "2026-11-01")
	if na.ID == nc.ID || na.POID != a || nc.POID != c || na.Cost != 10*yuan || nc.Cost != 20*yuan || na.NetPayable != 10*yuan {
		t.Fatalf("two statements a %+v c %+v", na, nc)
	}
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE supplier_id = $1 AND status <> $2`, f.supplier, enum.POStmtVoided); n != 2 {
		t.Fatalf("statements %d", n)
	}
	f.invariantsOK()
	// ① 一张单一张票
	f.confirmStmt(nc.ID)
	if r := f.invoice(nc.ID, "INV-C"); r.Code != 200 {
		t.Fatalf("invoice c %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementGet, "GET", "", &f.fin, 0, sv(nc.ID)); !strings.Contains(r.Body, `"supplier_overdue_micros":0`) {
		t.Fatalf("overdue hint %s", r.Body)
	}
	// ③ 11 月单有异议期间终止
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"数量对不上"}`, nil, f.supplier, sv(na.ID)); r.Code != 200 {
		t.Fatalf("dispute %d %s", r.Code, r.Body)
	}
	f.clk.Set(bj(2026, 12, 10, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"异议期间协商终止"}`, &f.super, 0, pv(a)); r.Code != 200 {
		t.Fatalf("terminate a %d %s", r.Code, r.Body)
	}
	fa := f.stmt(f.finalOf(a))
	if fa.CoverFrom == nil || !fa.CoverFrom.Equal(bj(2026, 12, 1, 0)) || fa.Cost != 3*yuan || fa.CarryIn != 0 || fa.NetPayable != 3*yuan {
		t.Fatalf("final a %+v", fa)
	}
	f.invariantsOK()
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"核对无误，按台账重出"}`, &f.fin, 0, sv(na.ID)); r.Code != 200 {
		t.Fatalf("reissue %d %s", r.Code, r.Body)
	}
	na2 := f.monthly(a, "2026-11-01")
	if na2.ID == na.ID || na2.Cost != 10*yuan || f.finalOf(a) != fa.ID {
		t.Fatalf("reissued %+v final %d", na2, f.finalOf(a))
	}
	f.confirmStmt(na2.ID)
	if r := f.invoice(na2.ID, "INV-C"); r.Code == 200 {
		t.Fatal("same invoice number on two statements")
	}
	f.payStatement(na2.ID, "INV-A11")
	if p := f.po(a); p.Status != enum.POTerminated {
		t.Fatalf("closed before final paid %+v", p)
	}
	f.payStatement(fa.ID, "INV-AF")
	if p := f.po(a); p.Status != enum.POClosed {
		t.Fatalf("a not closed %+v", p)
	}
	f.invariantsOK()
	// ④ 渠道 C：12 月成本 5 元，1 月 1 日零点终止
	f.consume(c, itc.ID, lc, 5*yuan, 0)
	f.ledgerAt(c, bj(2026, 12, 15, 12))
	f.clk.Set(bj(2027, 1, 1, 0))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"年末终止"}`, &f.super, 0, pv(c)); r.Code != 200 {
		t.Fatalf("terminate c %d %s", r.Code, r.Body)
	}
	fc := f.stmt(f.finalOf(c))
	if !fc.CoverFrom.Equal(bj(2026, 12, 1, 0)) || !fc.CoverTo.Equal(bj(2027, 1, 1, 0)) || fc.Cost != 5*yuan {
		t.Fatalf("final c %+v", fc)
	}
	f.clk.Set(bj(2027, 1, 3, 9))
	f.monitor()
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1 AND NOT is_final AND period_start = '2026-12-01'`, c); n != 0 {
		t.Fatalf("december monthly for c %d", n)
	}
	if r := f.stmtPay(sv(nc.ID)); r.Code != 200 { // 已登记发票，直接付款
		t.Fatalf("pay c %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PAYC","paid_on":"2027-01-04"}`, &f.fin, 0, ppv(f.scalar(`SELECT payment_id FROM po_statements WHERE id = $1`, nc.ID))); r.Code != 200 {
		t.Fatalf("register c %d %s", r.Code, r.Body)
	}
	f.payStatement(fc.ID, "INV-CF")
	if p := f.po(c); p.Status != enum.POClosed {
		t.Fatalf("c not closed %+v", p)
	}
	f.invariantsOK()
}

// 审查修正：逾期扣款单逐单「未付」与横幅合计同口径，扣掉已登记、待复核的追偿收款（付了一部分、等复核时两边对得上）。
func TestOverdueItemsMatchOwedTotal(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.openDeal(200 * yuan)
	did := f.effectiveDeduction(id, 900*yuan) // 预付 500 + 追偿 400
	f.monitor()
	d := f.ded(did)
	f.setting("po_payment_review_threshold", "1000000")
	if r := f.receipt(did, 100*yuan, "PART100"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	f.clk.Set(d.PayDueAt.Add(time.Minute))
	f.monitor()
	owed, err := wallet.POOverdueOwed(f.ctx, f.pool, f.supplier)
	if err != nil || owed <= 0 {
		t.Fatalf("owed %d %v", owed, err)
	}
	items, err := settlement.OverdueItems(f.ctx, f.pool, f.supplier)
	if err != nil || len(items) != 1 {
		t.Fatalf("items %+v %v", items, err)
	}
	if items[0].OutstandingMicros != owed || items[0].PendingReviewMicros != 100*yuan {
		t.Fatalf("item %+v owed %d", items[0], owed)
	}
}
