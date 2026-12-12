package procurement

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement"
)

// 第二步审查修正的回归测试。

// effectiveDeduction 在采购单上发起一张「其他合同约定」扣款，复核、供应商确认后生效，返回扣款单 ID。
func (f *fx) effectiveDeduction(id, amount int64) int64 {
	f.t.Helper()
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":%d,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now), amount)
	r := f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id))
	if r.Code != 200 {
		f.t.Fatalf("deduction create: %d %s", r.Code, r.Body)
	}
	did := dedID(f.t, r)
	if r := f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did)); r.Code != 200 {
		f.t.Fatalf("deduction review: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerDeductionAccept, "POST", "", nil, f.supplier, dv(did)); r.Code != 200 {
		f.t.Fatalf("deduction accept: %d %s", r.Code, r.Body)
	}
	return did
}

func (f *fx) held(e int64) bool {
	return f.scalar(`SELECT hold_flags & 256 FROM settlement_entries WHERE id = $1`, e) != 0
}

// 追偿暂挂：已挂的优先留着（新成交进来不换掉旧暂挂）；暂挂抵扣按整条消耗，余下部分另记带暂挂的调整明细，
// 暂挂明细的名义金额始终有 pending 里的钱撑着——到期转可用的只有没挂的；剩下的追偿还能再用暂挂抵扣。
func TestPOHoldOffsetKeepsBacking(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	id, _, _ := f.livePO()
	e1 := f.openDeal(100_000_000) // 收入 92
	e2 := f.openDeal(50_000_000)  // 收入 46
	did := f.effectiveDeduction(id, 600_000_000)
	if d := f.ded(did); d.FromPrepay != 500_000_000 || d.ToReceivable != 100_000_000 {
		t.Fatalf("split %+v", d)
	}
	if !f.held(e1) || !f.held(e2) {
		t.Fatalf("holds e1 %v e2 %v", f.held(e1), f.held(e2))
	}
	// 新成交进来、每分钟重算：已挂的不换
	e3 := f.openDeal(30_000_000) // 收入 27.6
	f.s.RunMonitor(f.ctx)
	if !f.held(e1) || !f.held(e2) || f.held(e3) {
		t.Fatalf("holds moved: e1 %v e2 %v e3 %v", f.held(e1), f.held(e2), f.held(e3))
	}
	// 抵 60：e1（92）整条用掉，余 32 另记一条带暂挂的调整明细
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":60000000}`, &f.fin, 0, dv(did)); r.Code != 200 {
		t.Fatalf("offset: %d %s", r.Code, r.Body)
	}
	rem := f.scalar(`SELECT id FROM settlement_entries WHERE seller_id = $1 AND type = 6 AND seller_income = 32000000 AND hold_flags = 256`, f.supplier)
	if f.held(e1) || !f.held(e2) || rem == 0 {
		t.Fatalf("after offset e1 %v e2 %v rem %d", f.held(e1), f.held(e2), rem)
	}
	f.settleInvariantsOK()
	// 观察期过后：只有没挂的 e3 转可用，暂挂的 78 元还在 pending
	f.clk.Advance(9 * 24 * time.Hour)
	if _, err := f.settleSvc().ReleaseDue(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	f.s.RunMonitor(f.ctx)
	bal, _ := settlement.GetBalances(f.ctx, f.pool, f.supplier)
	if bal.Payable != 27_600_000 || bal.Pending != 78_000_000 {
		t.Fatalf("balances after release %+v", bal)
	}
	// 剩下的 40 元还能用暂挂抵扣（原来 pending 已被错放成 0，这里会报不足）
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":40000000}`, &f.fin, 0, dv(did)); r.Code != 200 || !strings.Contains(r.Body, `"outstanding_micros":0`) {
		t.Fatalf("second offset: %d %s", r.Code, r.Body)
	}
	bal, _ = settlement.GetBalances(f.ctx, f.pool, f.supplier)
	if bal.Payable != 65_600_000 || bal.Pending != 0 { // 92 + 46 + 27.6 − 100
		t.Fatalf("final balances %+v", bal)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1 AND hold_flags <> 0`, f.supplier); n != 0 {
		t.Fatalf("holds left %d", n)
	}
	f.settleInvariantsOK()
	f.invariantsOK()
}

// 未用完作废的单子：扣款不从预付余额扣（到期整笔作废，从余额扣等于没扣），直接记追偿应收。
func TestPOForfeitDeductionSkipsPrepay(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	id, _, _ := f.livePO()
	f.exec(`UPDATE purchase_orders SET unused_policy = $2 WHERE id = $1`, id, enum.POForfeit)
	did := f.effectiveDeduction(id, 100_000_000)
	if d := f.ded(did); d.FromPrepay != 0 || d.ToReceivable != 100_000_000 {
		t.Fatalf("forfeit split %+v", d)
	}
	if p := f.po(id); p.PrepayBalance != 500_000_000 || p.Recovered != 0 {
		t.Fatalf("prepay touched %+v", p)
	}
	f.invariantsOK()
}

// 保证金：供应商有未生效的扣款单时不生成退还批次；退还批次在途时那部分保证金不能拿去抵扣追偿。
func TestPODepositRefundGuards(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	if err := insertPayment(f.ctx, f.pool, id, enum.POPayDepositIn, 100_000_000, enum.POPayDue, nil, "保证金", 0); err != nil {
		t.Fatal(err)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"DP1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayDepositIn, 1))); r.Code != 200 {
		t.Fatalf("deposit: %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id))
	refund := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayRefund, enum.POPayDue)
	f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(refund))
	if f.po(id).Status != enum.POClosed {
		t.Fatal("not closed")
	}
	// 关单后发起扣款（待复核）：任务不生成保证金退还
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":50000000,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now))
	d1 := dedID(t, f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id)))
	if res, _ := f.s.RunMonitor(f.ctx); res.DepositRefunds != 0 {
		t.Fatalf("refund with pending deduction %+v", res)
	}
	f.call(f.s.handleDeductionReview, "POST", `{"approve":false,"note":"证据不足"}`, &f.fin, 0, dv(d1))
	if res, _ := f.s.RunMonitor(f.ctx); res.DepositRefunds != 1 {
		t.Fatalf("refund after reject %+v", res)
	}
	// 退还批次在途时又有扣款生效：保证金抵扣不能用在途退还的那 100 元
	did := f.effectiveDeduction(id, 50_000_000)
	if d := f.ded(did); d.ToReceivable != 50_000_000 {
		t.Fatalf("split %+v", d)
	}
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"deposit"}`, &f.fin, 0, dv(did)); r.Code != 409 || !strings.Contains(r.Body, "在途") {
		t.Fatalf("offset in-flight deposit: %d %s", r.Code, r.Body)
	}
	dr := f.batch(id, enum.POPayDepositRefund, 1)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"DR1","paid_on":"2026-11-16"}`, &f.fin, 0, ppv(dr)); r.Code != 200 {
		t.Fatalf("deposit refund register: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.DepositRefunded != 100_000_000 || p.DepositUsed != 0 {
		t.Fatalf("deposit %+v", p)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 追偿收款待复核期间不能再用暂挂 / 保证金抵扣那部分；复核通过后全额记账。
func TestPORecoveryOffsetRespectsOpenReceipt(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.openDeal(200_000_000)
	did := f.effectiveDeduction(id, 600_000_000) // 预付 500，追偿 100
	f.setting("po_payment_review_threshold", "10000")
	r := f.call(f.s.handleDeductionReceipt, "POST", `{"amount_micros":100000000,"bank_ref":"RC1","paid_on":"2026-11-14"}`, &f.fin, 0, dv(did))
	if r.Code != 200 {
		t.Fatalf("receipt: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold"}`, &f.fin, 0, dv(did)); r.Code != 409 || !strings.Contains(r.Body, "在途") {
		t.Fatalf("offset during review: %d %s", r.Code, r.Body)
	}
	pid := f.scalar(`SELECT id FROM po_payments WHERE deduction_id = $1`, did)
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("receipt review: %d %s", r.Code, r.Body)
	}
	if d := f.ded(did); d.Outstanding() != 0 {
		t.Fatalf("outstanding %+v", d)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 采购对账单：打开允许超额时从当时起算（之前的应付记期初，不补历史月份）；对账单范围内不能直接建应付结清批次；
// 已出单未付款的应付不被质量扣款冲抵、也不被预付到账抵扣，对账单能按票面付出去。
func TestPOStatementScopeAndReserve(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	for range 3 {
		f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	}
	if p := f.po(id); p.Status != enum.POExhausted || p.PayableBalance != 100_000_000 {
		t.Fatalf("exhausted %+v", f.po(id))
	}
	f.clk.Advance(6 * 24 * time.Hour)
	if r := f.call(f.s.handleOverage, "POST", `{"allowed":true}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatalf("overage: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.StmtSince == nil || p.StmtOpening != 100_000_000 || p.Status != enum.POActive {
		t.Fatalf("stmt since %+v", p)
	}
	if r := f.call(f.s.handlePayableSettle, "POST", `{"amount_micros":10000000}`, &f.fin, 0, pv(id)); r.Code != 409 {
		t.Fatalf("manual settle in scope: %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 超额 200 元
	// 开通超额与台账入账使用数据库时钟。保留二者的先后关系，一起移到模拟账期。
	f.exec(`ALTER TABLE po_ledger DISABLE TRIGGER po_ledger_append_only`)
	f.exec(`UPDATE po_ledger l SET created_at = $2::timestamptz + (l.created_at - p.stmt_since)
		FROM purchase_orders p WHERE p.id = $1 AND l.po_id = p.id`, id, f.clk.Now())
	f.exec(`ALTER TABLE po_ledger ENABLE TRIGGER po_ledger_append_only`)
	f.exec(`UPDATE purchase_orders SET stmt_since = $2 WHERE id = $1`, id, f.clk.Now())
	f.clk.Set(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("statement %+v %v", res, err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	r := f.call(f.s.handleSellerStatementGet, "GET", "", nil, f.supplier, sv(sid))
	if !strings.Contains(r.Body, `"opening_micros":100000000`) || !strings.Contains(r.Body, `"cost_micros":200000000`) || !strings.Contains(r.Body, `"net_payable_micros":300000000`) {
		t.Fatalf("statement amounts: %s", r.Body)
	}
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":300000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf"}`, &f.fin, 0, sv(sid)); r.Code != 200 {
		t.Fatalf("invoice: %d %s", r.Code, r.Body)
	}
	// 质量扣款生效：已开票对账单占着的 300 元应付不冲抵，记追偿应收
	did := f.effectiveDeduction(id, 100_000_000)
	if d := f.ded(did); d.FromPayable != 0 || d.ToReceivable != 100_000_000 {
		t.Fatalf("deduction split %+v", d)
	}
	// 下一批预付到账：同样不抵扣已出单的应付
	if x, _ := GetPayment(f.ctx, f.pool, f.batch(id, enum.POPayPrepay, 2), false); x.Status == enum.POPayDue {
		if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-12-03"}`, &f.fin, 0, ppv(x.ID)); r.Code != 200 {
			t.Fatalf("register 2: %d %s", r.Code, r.Body)
		}
	}
	if p := f.po(id); p.PayableBalance != 300_000_000 || p.PayableOffset != 0 {
		t.Fatalf("payable after deduction / prepay %+v", p)
	}
	if r := f.stmtPay(sv(sid)); r.Code != 200 {
		t.Fatalf("statement pay: %d %s", r.Code, r.Body)
	}
	pid := f.scalar(`SELECT payment_id FROM po_statements WHERE id = $1`, sid)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PS1","paid_on":"2026-12-06"}`, &f.fin, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("statement register: %d %s", r.Code, r.Body)
	}
	f.invariantsOK()
}

// 自动掉包扣款：连续两份认定报告、中间没有通过的，第二张从第一张覆盖到的时刻起算；运营手工发起重叠时段的掉包扣款被拒。
func TestPOSubstitutionNoOverlap(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 200 元
	report := func() time.Time {
		f.clk.Advance(time.Minute)
		at := f.clk.Now()
		f.exec(`INSERT INTO verification_reports (id, listing_id, trigger, items, verdict, state, started_at, finished_at)
			VALUES ($1, $2, 2, '{"groups":{"identity":{"status":"fail"}}}', 2, 3, $3, $3)`, ids.New(), f.open, at)
		return at
	}
	t1 := report()
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.DeductionsAuto != 1 {
		t.Fatalf("auto 1 %+v %v", res, err)
	}
	f.clk.Advance(time.Minute)
	f.consume(id, it.ID, lid, 50_000_000, 12_500_000) // 100 元
	t2 := report()
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.DeductionsAuto != 1 {
		t.Fatalf("auto 2 %+v %v", res, err)
	}
	var from time.Time
	var amt int64
	if err := f.pool.QueryRow(context.Background(), `SELECT period_from, amount FROM po_deductions WHERE po_id = $1 AND period_to = $2`, id, t2).Scan(&from, &amt); err != nil {
		t.Fatal(err)
	}
	if !from.Equal(t1) || amt != 100_000_000 {
		t.Fatalf("second period from %v (want %v) amount %d", from, t1, amt)
	}
	sb := fmt.Sprintf(`{"rule":"substitution","period_from":"%s","period_to":"%s","reason":"人工复验掉包","evidence":{"text":"复验记录"}}`,
		ts(t1.Add(-30*time.Second)), ts(t2))
	if r := f.call(f.s.handleDeductionCreate, "POST", sb, &f.ops, 0, pv(id)); r.Code != 409 || !strings.Contains(r.Body, "重叠") {
		t.Fatalf("manual overlap: %d %s", r.Code, r.Body)
	}
}

// 供应商看采购详情时，未生效扣款单数不含内部复核中的。
func TestPOSellerOpenDeductionCount(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now))
	did := dedID(t, f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id)))
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); !strings.Contains(r.Body, `"open_deductions":0`) {
		t.Fatalf("seller sees internal deduction: %s", r.Body)
	}
	if r := f.call(f.s.handleGet, "GET", "", &f.ops, 0, pv(id)); !strings.Contains(r.Body, `"open_deductions":1`) {
		t.Fatalf("admin count: %s", r.Body)
	}
	f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did))
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); !strings.Contains(r.Body, `"open_deductions":1`) {
		t.Fatalf("seller count after notify: %s", r.Body)
	}
}

// 撤销：运营只能撤销自己发起、还没复核的扣款单；已通知供应商的由财务（≠ 发起人）撤销。
func TestPODeductionWithdrawRules(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now))
	did := dedID(t, f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id)))
	if r := f.call(f.s.handleDeductionWithdraw, "POST", `{"reason":"不是我发起的"}`, &f.ops2, 0, dv(did)); r.Code != 403 {
		t.Fatalf("other operator withdraw: %d %s", r.Code, r.Body)
	}
	f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did))
	if r := f.call(f.s.handleDeductionWithdraw, "POST", `{"reason":"想撤"}`, &f.ops, 0, dv(did)); r.Code != 409 {
		t.Fatalf("withdraw after review: %d %s", r.Code, r.Body)
	}
	opsAsFin := staff{ID: f.ops.ID, Role: enum.RoleFinance}
	if r := f.call(f.s.handleDeductionDecide, "POST", `{"decision":"withdraw","note":"自己撤"}`, &opsAsFin, 0, dv(did)); r.Code != 403 {
		t.Fatalf("creator decide: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleDeductionDecide, "POST", `{"decision":"uphold","note":"维持"}`, &f.fin, 0, dv(did)); r.Code != 409 {
		t.Fatalf("uphold before appeal: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleDeductionDecide, "POST", `{"decision":"withdraw","note":"证据有误"}`, &f.fin, 0, dv(did)); r.Code != 200 || !strings.Contains(r.Body, `"status":"withdrawn"`) {
		t.Fatalf("finance withdraw: %d %s", r.Code, r.Body)
	}
}

// 「暂停」等级：到期不顺延直接结清；不能提交新的采购单、不能追加预付。
func TestPOSuspendedGrade(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	r := f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil)
	if r.Code != 200 {
		t.Fatalf("create draft: %d %s", r.Code, r.Body)
	}
	draft := idOf(t, r)
	f.exec(`INSERT INTO seller_grades (seller_id, grade, grade_day, computed_at, changed_at) VALUES ($1, 4, '2026-11-14', $2, $2)`, f.supplier, f.clk.Now())
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(draft)); r.Code != 409 || !strings.Contains(r.Body, "暂停") {
		t.Fatalf("submit suspended: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":100000000,"reason":"加量"}`, &f.ops, 0, pv(id)); r.Code != 409 {
		t.Fatalf("top-up suspended: %d %s", r.Code, r.Body)
	}
	f.clk.Set(f.po(id).ValidTo.Add(time.Minute))
	res, err := f.s.RunMonitor(f.ctx)
	if err != nil || res.Extended != 0 || res.NotExtended != 1 || f.po(id).Status != enum.POSettling {
		t.Fatalf("suspended expiry %+v %v %+v", res, err, f.po(id))
	}
}

// 追加预付后按新的预付总额补算保证金：补收批次到账前，追加的预付不能登记付款。
func TestPOTopUpDeposit(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.depositOn() // 中转类要保证金（20%）
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":100000000,"reason":"加量"}`, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("top-up: %d %s", r.Code, r.Body)
	}
	tb := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND requested_by IS NOT NULL`, id)
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":true}`, &f.fin, 0, ppv(tb)); r.Code != 200 {
		t.Fatalf("approve: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.DepositRequired != 220_000_000 {
		t.Fatalf("deposit required %d", p.DepositRequired)
	}
	if amt := f.scalar(`SELECT amount FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayDepositIn, enum.POPayDue); amt != 220_000_000 {
		t.Fatalf("deposit batch %d", amt)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK3","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(tb)); r.Code != 409 || !strings.Contains(r.Body, "保证金") {
		t.Fatalf("top-up before deposit: %d %s", r.Code, r.Body)
	}
}

// po_statement_day 限定在 1～28。
func TestPOStatementDayClamp(t *testing.T) {
	f := newFx(t)
	f.setting("po_statement_day", "31")
	if d := statementDay(f.ctx, f.s); d != 28 {
		t.Fatalf("day %d", d)
	}
	f.setting("po_statement_day", "0")
	if d := statementDay(f.ctx, f.s); d != 1 {
		t.Fatalf("day %d", d)
	}
}

// 全量回归发现：部分冲正过的成交明细不拿来挂追偿暂挂（按原收入算覆盖额会高估，且不能拿来抵扣）；
// 挂上之后才被冲正的，下一次重算时解除、换没冲正的补挂，补挂的能直接用暂挂抵扣。
func TestPORecoveryHoldSkipsReversed(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	e1 := f.openDeal(100_000_000)                // 收入 92
	did := f.effectiveDeduction(id, 550_000_000) // 预付 500，追偿 50
	if !f.held(e1) {
		t.Fatal("e1 not held")
	}
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.settleSvc().CreateReversal(f.ctx, tx, settlement.ReversalInput{EntryID: e1, Amount: 50_000_000, Reason: enum.ReverseDispute, Remark: "部分冲正"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	e2 := f.openDeal(80_000_000) // 收入 73.6
	f.s.RunMonitor(f.ctx)
	if f.held(e1) || !f.held(e2) {
		t.Fatalf("after reversal: e1 %v e2 %v", f.held(e1), f.held(e2))
	}
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":50000000}`, &f.fin, 0, dv(did)); r.Code != 200 || !strings.Contains(r.Body, `"outstanding_micros":0`) {
		t.Fatalf("offset: %d %s", r.Code, r.Body)
	}
	f.settleInvariantsOK()
	f.invariantsOK()
}
