package procurement

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 审查修正的回归测试。

// negMonthlyBase：11 月成本 100 元；12 月 1 日扣款 60 元冲抵还没出单的 11 月应付；12 月 3 日出 11 月单 100 元；
// 12 月 5 日成本 10 元；1 月 3 日出 12 月单 −50 元（待确认，期限 1 月 10 日）。返回采购单、11 月单、12 月单。
func (f *fx) negMonthlyBase(validTo string) (id, nov, dec int64, it *Item, lid int64) {
	id, it, lid = f.postpayLive()
	f.exec(`UPDATE purchase_orders SET valid_to = $2 WHERE id = $1`, id, validTo)
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 1, 10))
	f.effectiveDeduction(id, 60*yuan)
	f.ledgerAt(id, bj(2026, 12, 1, 10))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	nov = f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-11-01'`, id)
	f.consume(id, it.ID, lid, 10*yuan, 0)
	f.ledgerAt(id, bj(2026, 12, 5, 12))
	f.clk.Set(bj(2027, 1, 3, 9))
	f.s.RunMonitor(f.ctx)
	dec = f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-12-01'`, id)
	if x := f.stmt(dec); x.CarryOut != -50*yuan || x.Status != enum.POStmtPendingConfirm {
		f.t.Fatalf("dec %+v", x)
	}
	return id, nov, dec, it, lid
}

// 存量：升级前已确认的负数期末单（已付款、carry_out < 0、链上最后一张）不会再走确认。新加的不变式报出它；
// 任务补转追偿（时间线「存量修复」），应付余额回到 11 月单净额，11 月单能付款，收回后关单；再跑任务不重复处理。
func TestPONegativeLegacyPaidTail(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 1, 10))
	f.effectiveDeduction(id, 30*yuan)
	f.ledgerAt(id, bj(2026, 12, 1, 10))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final`, id)
	f.clk.Set(bj(2026, 12, 4, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.finalOf(id)
	if x := f.stmt(fin); x.CarryOut != -30*yuan || x.NetPayable != 0 {
		t.Fatalf("final %+v", x)
	}
	// 模拟 升级前的确认：净额 0 直接已付款，carry_out 停在 −30
	f.exec(`UPDATE po_statements SET status = $2, confirmed_at = now(), paid_at = now() WHERE id = $1`, fin, enum.POStmtPaid)
	if p := f.po(id); p.PayableBalance != 70*yuan {
		t.Fatalf("payable %+v", p)
	}
	bad, err := f.s.stmtRecoveryInvariants(f.ctx, id)
	if err != nil || len(bad) != 1 || !strings.HasPrefix(bad[0], "negative_tail_not_recovered") {
		t.Fatalf("invariant should flag legacy negative tail: %v %v", bad, err)
	}
	f.s.RunMonitor(f.ctx)
	x := f.stmt(fin)
	if x.Status != enum.POStmtPaid || x.CarryOut != 0 || x.ToRecovery != 30*yuan || x.RecoveryDeductionID == nil {
		t.Fatalf("legacy final not converted %+v", x)
	}
	if p := f.po(id); p.PayableBalance != 100*yuan || p.PayableBalance != f.unpaidNet(id) || p.Status != enum.POTerminated {
		t.Fatalf("payable after fix %+v (unpaid %d)", p, f.unpaidNet(id))
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'legacy_negative_fix'`, id); n != 1 {
		t.Fatalf("legacy events %d", n)
	}
	f.invariantsOK()
	f.s.RunMonitor(f.ctx)
	if n := f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = $2`, id, enum.PODedStatement); n != 1 {
		t.Fatalf("converted twice %d", n)
	}
	f.payStatement(nov, "NOV")
	if r := f.receipt(*x.RecoveryDeductionID, 30*yuan, "RCL"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// 月度单重出后，中间隔着的月度单也跟着重出：12 月单有异议期间 1 月单已出（结转 −50）；2 月 5 日终止，期末单 −50 转追偿 50，
// 供应商付了 20；之后补录 12 月成本 20 元、重出 12 月单（−30）→ 1 月单（−50 → −30）和期末单都跟着重出：
// 撤回未收回的 30、已收回的 20 抵入新期末单 → −10，确认后转追偿 10。扣款单详情显示已撤回 30。供应商一共付 30 元，付清、收回后关单。
func TestPONegativeRechainMonthlyChain(t *testing.T) {
	f := newFx(t)
	id, nov, dec, it, lid := f.negMonthlyBase("2027-06-01")
	f.clk.Set(bj(2027, 1, 4, 10))
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"12 月少算了一批用量"}`, nil, f.supplier, sv(dec)); r.Code != 200 {
		t.Fatalf("dispute %d %s", r.Code, r.Body)
	}
	f.clk.Set(bj(2027, 2, 3, 9))
	f.s.RunMonitor(f.ctx)
	jan := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2027-01-01'`, id)
	if x := f.stmt(jan); x.CarryIn != -50*yuan || x.CarryOut != -50*yuan {
		t.Fatalf("jan %+v", x)
	}
	f.clk.Set(bj(2027, 2, 5, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.finalOf(id)
	f.confirmStmt(fin)
	x := f.stmt(fin)
	if x.CarryIn != -50*yuan || x.ToRecovery != 50*yuan || x.RecoveryDeductionID == nil {
		t.Fatalf("final %+v", x)
	}
	rd := *x.RecoveryDeductionID
	if r := f.receipt(rd, 20*yuan, "RC20"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	f.invariantsOK()

	f.clk.Set(bj(2027, 2, 6, 10))
	f.consume(id, it.ID, lid, 20*yuan, 0)
	f.ledgerAt(id, bj(2026, 12, 28, 12))
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"补录 12 月用量后重出"}`, &f.fin, 0, sv(dec)); r.Code != 200 {
		t.Fatalf("reissue %d %s", r.Code, r.Body)
	}
	dec2 := f.scalar(`SELECT replaced_by FROM po_statements WHERE id = $1`, dec)
	if x := f.stmt(dec2); x.CarryOut != -30*yuan {
		t.Fatalf("dec2 %+v", x)
	}
	oj := f.stmt(jan)
	if oj.Status != enum.POStmtVoided || oj.ReplacedBy == nil {
		t.Fatalf("jan not rechained %+v", oj)
	}
	jan2 := *oj.ReplacedBy
	if x := f.stmt(jan2); x.CarryIn != -30*yuan || x.CarryOut != -30*yuan || x.PeriodStart != oj.PeriodStart {
		t.Fatalf("jan2 %+v", x)
	}
	of := f.stmt(fin)
	if of.Status != enum.POStmtVoided || of.ReplacedBy == nil {
		t.Fatalf("final not rechained %+v", of)
	}
	fin2 := *of.ReplacedBy
	if x := f.stmt(fin2); x.CarryIn != -30*yuan || x.RecoveryCredit != 20*yuan || x.CarryOut != -10*yuan {
		t.Fatalf("fin2 %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'statement_rechained'`, id); n != 2 {
		t.Fatalf("rechain events %d", n)
	}
	// 扣款单详情：已收回 50 里有 30 是撤回，单列出来
	r := f.call(f.s.handleSellerDeductionGet, "GET", "", nil, f.supplier, dv(rd))
	if !strings.Contains(r.Body, `"withdrawn_micros":30000000`) || !strings.Contains(r.Body, `"recovered_micros":50000000`) || !strings.Contains(r.Body, `"outstanding_micros":0`) {
		t.Fatalf("seller deduction %s", r.Body)
	}
	if r := f.call(f.s.handleDeductionGet, "GET", "", &f.fin, 0, dv(rd)); !strings.Contains(r.Body, `"withdrawn_micros":30000000`) {
		t.Fatalf("admin deduction %s", r.Body)
	}
	// 作废的旧期末单照旧带着 to_recovery（前端按作废分支显示「已撤回」）
	if r := f.call(f.s.handleSellerStatementGet, "GET", "", nil, f.supplier, sv(fin)); !strings.Contains(r.Body, `"status":"voided"`) || !strings.Contains(r.Body, `"withdrawn_micros":30000000`) {
		t.Fatalf("voided final %s", r.Body)
	}
	f.invariantsOK()

	f.confirmStmt(dec2)
	f.confirmStmt(jan2)
	if x := f.stmt(jan2); x.ToRecovery != 0 || x.CarryOut != -30*yuan {
		t.Fatalf("jan2 confirmed should carry %+v", x)
	}
	f.confirmStmt(fin2)
	x = f.stmt(fin2)
	if x.ToRecovery != 10*yuan || x.RecoveryDeductionID == nil {
		t.Fatalf("fin2 confirmed %+v", x)
	}
	if p := f.po(id); p.PayableBalance != f.unpaidNet(id) {
		t.Fatalf("payable %d != unpaid %d", p.PayableBalance, f.unpaidNet(id))
	}
	f.invariantsOK()
	f.payStatement(nov, "NOV")
	if r := f.receipt(*x.RecoveryDeductionID, 10*yuan, "RC10"); r.Code != 200 {
		t.Fatalf("receipt new %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed || p.PayableBalance != 0 {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// 终止后链上最后一张月度单转追偿：存量的已终止单（升级前终止、没出过期末单、stmt_final_at 为空），12 月单 −50 待确认；
// 任务先把逾期的 12 月单视为确认——这时它就是链上最后一张——转追偿 50，再看期末单（没东西可出）；收回后关单。
func TestPONegativeMonthlyTailTerminated(t *testing.T) {
	f := newFx(t)
	id, nov, dec, _, _ := f.negMonthlyBase("2027-03-01")
	f.clk.Set(bj(2027, 1, 5, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	// 模拟 升级前终止的存量单：没有期末单、stmt_final_at 为空
	fin := f.finalOf(id)
	f.exec(`DELETE FROM po_stmt_claims WHERE statement_id = $1`, fin)
	f.exec(`DELETE FROM po_statements WHERE id = $1`, fin)
	f.exec(`UPDATE purchase_orders SET stmt_final_at = NULL WHERE id = $1`, id)
	f.clk.Set(bj(2027, 1, 11, 10))
	f.s.RunMonitor(f.ctx)
	x := f.stmt(dec)
	if x.Status != enum.POStmtPaid || !x.AutoConfirmed || x.ToRecovery != 50*yuan || x.CarryOut != 0 || x.RecoveryDeductionID == nil {
		t.Fatalf("monthly tail not converted %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1 AND is_final`, id); n != 0 {
		t.Fatalf("final issued %d", n)
	}
	p := f.po(id)
	if p.StmtFinalAt == nil || p.Status != enum.POTerminated || p.PayableBalance != 100*yuan || p.PayableBalance != f.unpaidNet(id) {
		t.Fatalf("po %+v (unpaid %d)", p, f.unpaidNet(id))
	}
	f.invariantsOK()
	f.payStatement(nov, "NOV")
	if p := f.po(id); p.Status != enum.POTerminated {
		t.Fatalf("closed before recovery %+v", p)
	}
	if r := f.receipt(*x.RecoveryDeductionID, 50*yuan, "RCM"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// 到期结清（POSettling）时转追偿：1 月 8 日到期 → 结清、出期末单（结转 −50）→ 供应商确认 → 转追偿 50；
// 12 月单确认时后面还有期末单，不转；付清 11 月单、收回后关单。
func TestPONegativeSettlingToRecovery(t *testing.T) {
	f := newFx(t)
	id, nov, dec, _, _ := f.negMonthlyBase("2027-01-08")
	f.clk.Set(bj(2027, 1, 9, 10))
	f.s.RunMonitor(f.ctx)
	if p := f.po(id); p.Status != enum.POSettling {
		t.Fatalf("not settling %+v", p)
	}
	fin := f.finalOf(id)
	if x := f.stmt(fin); x.CarryIn != -50*yuan || x.CarryOut != -50*yuan {
		t.Fatalf("final %+v", x)
	}
	f.confirmStmt(fin)
	x := f.stmt(fin)
	if x.ToRecovery != 50*yuan || x.RecoveryDeductionID == nil || x.Status != enum.POStmtPaid {
		t.Fatalf("final under settling %+v", x)
	}
	f.confirmStmt(dec)
	if x := f.stmt(dec); x.ToRecovery != 0 {
		t.Fatalf("dec converted %+v", x)
	}
	if p := f.po(id); p.Status != enum.POSettling || p.PayableBalance != f.unpaidNet(id) {
		t.Fatalf("po %+v (unpaid %d)", p, f.unpaidNet(id))
	}
	f.invariantsOK()
	f.payStatement(nov, "NOV")
	if r := f.receipt(*x.RecoveryDeductionID, 50*yuan, "RCS"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}
