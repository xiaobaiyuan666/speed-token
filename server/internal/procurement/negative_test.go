package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// （对账单净额为负转追偿应收）的测试。金额单位：采购价输入 1 元 / 百万 token，consume(in = N) 的成本就是 N 微元。

const yuan = int64(1_000_000)

// depositPO：给供应商另建一个资产 + 开放挂牌，在上面开一张分批预付采购单并收齐履约保证金（200 元），不上线。返回采购单 ID。
// 用来给后付单的追偿提供可抵扣的保证金（offsetDeposit 会用该供应商其他采购单的保证金）。
func (f *fx) depositPO() int64 {
	t := f.t
	t.Helper()
	aid, lid, pid := ids.New(), ids.New(), ids.New()
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, '供应商渠道B', 'https://relay2.example.com/v1', 'relay2.example.com', '\x00', '\x00', 'v1', 'fp2')`, aid, f.supplier)
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status,
		rpm_limit, tpm_limit, engine_state) VALUES ($1, $2, $3, 'deepseek-chat', 'deepseek-chat', 1, 2, 'opn002', 4, 1, 100, 1000000, 2)`, lid, aid, f.supplier)
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 1800000, 7200000, 500000, 1800000, $3)`, pid, lid, f.clk.Now().AddDate(0, 0, -30))
	f.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, lid, ""), &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id))
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"DPX","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayDepositIn, 1))); r.Code != 200 {
		t.Fatalf("deposit register: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.DepositHeld() != 200*yuan {
		t.Fatalf("deposit po %+v", p)
	}
	return id
}

func (f *fx) stmt(id int64) *Statement {
	f.t.Helper()
	x, err := GetStatement(f.ctx, f.pool, id, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return x
}

func (f *fx) finalOf(poID int64) int64 {
	return f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final AND status <> $2 ORDER BY created_at DESC LIMIT 1`, poID, enum.POStmtVoided)
}

func (f *fx) confirmStmt(sid int64) {
	f.t.Helper()
	if r := f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid)); r.Code != 200 {
		f.t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
}

// receipt 登记一笔追偿现金收款（低于复核阈值，登记即到账）。
func (f *fx) receipt(did, amount int64, ref string) resp {
	f.t.Helper()
	return f.call(f.s.handleDeductionReceipt, "POST", fmt.Sprintf(`{"amount_micros":%d,"bank_ref":"%s","paid_on":"2026-12-20"}`, amount, ref), &f.fin, 0, dv(did))
}

// unpaidNet 是采购单未付对账单净额之和（转追偿之后应付余额应等于它）。
func (f *fx) unpaidNet(poID int64) int64 {
	return f.scalar(`SELECT COALESCE(sum(net_payable), 0) FROM po_statements WHERE po_id = $1 AND status IN ($2, $3, $4, $5)`, poID,
		enum.POStmtPendingConfirm, enum.POStmtConfirmed, enum.POStmtDisputed, enum.POStmtInvoiced)
}

// 期末单负净额转追偿 → 暂挂 → 暂挂抵扣 → 保证金抵扣 → 现金收回 → 关单：
// 11 月成本 100 元；12 月 1 日（11 月单出单前）生效 60 元扣款冲抵了这 100 元应付；12 月 3 日出 11 月单 100 元（应付余额只剩 40，
// 低出的 60 是还没出单的扣款，不变式 9 放宽）；12 月 5 日在途 0.003 元；12 月 10 日终止 → 期末单 −59.997 元（净额 0，暂记结转）；
// 供应商确认 → 四舍五入到分转追偿 60 元（尾差 −0.003 元记「尾差抹零」），对账单结清，应付余额回到 100 元 = 11 月单净额；
// 供应商开放市场收入按追偿额暂挂；付清 11 月单后单子仍不关（追偿没收回）；暂挂抵扣 20 → 保证金抵扣 15 → 现金 25 → 关单。每一步不变式都平。
func TestPONegativeFinalToRecovery(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	f.depositOn()
	id, it, lid := f.postpayLive()
	dep := f.depositPO()
	deal := f.openDeal(50 * yuan) // 收入 46 元，已过账
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 1, 10))
	d1 := f.effectiveDeduction(id, 60*yuan)
	f.ledgerAt(id, bj(2026, 12, 1, 10))
	if d := f.ded(d1); d.FromPayable != 60*yuan || d.ToReceivable != 0 {
		t.Fatalf("deduction split %+v", d)
	}
	f.clk.Set(bj(2026, 12, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("monthly %+v %v", res, err)
	}
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final`, id)
	if x := f.stmt(nov); x.NetPayable != 100*yuan || x.CarryOut != 0 {
		t.Fatalf("nov %+v", x)
	}
	if p := f.po(id); p.PayableBalance != 40*yuan {
		t.Fatalf("payable before final %+v", p)
	}
	f.invariantsOK()
	f.consume(id, it.ID, lid, 3_000, 0)
	f.ledgerAt(id, bj(2026, 12, 5, 12))
	f.clk.Set(bj(2026, 12, 10, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"质量问题终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.finalOf(id)
	x := f.stmt(fin)
	if x.Deductions != 60*yuan || x.Cost != 3_000 || x.NetPayable != 0 || x.CarryOut != 3_000-60*yuan || x.ToRecovery != 0 || x.Status != enum.POStmtPendingConfirm {
		t.Fatalf("final before confirm %+v", x)
	}
	f.invariantsOK()

	// 供应商确认 → 转追偿
	f.confirmStmt(fin)
	x = f.stmt(fin)
	if x.Status != enum.POStmtPaid || x.NetPayable != 0 || x.CarryOut != 0 || x.ToRecovery != 60*yuan || x.Rounding != -3_000 || x.RecoveryDeductionID == nil {
		t.Fatalf("final converted %+v", x)
	}
	rd := *x.RecoveryDeductionID
	d := f.ded(rd)
	if d.Rule != enum.PODedStatement || d.Status != enum.PODedEffective || d.Amount != 60*yuan || d.ToReceivable != 60*yuan || d.Outstanding() != 60*yuan ||
		d.StatementID == nil || *d.StatementID != fin || d.FromPayable != 0 || d.FromPrepay != 0 {
		t.Fatalf("recovery deduction %+v", d)
	}
	p := f.po(id)
	if p.Status != enum.POTerminated || p.PayableBalance != 100*yuan || p.PayableBalance != f.unpaidNet(id) || p.PayableStmtRecovery != 60*yuan || p.DeductionTotal != 60*yuan {
		t.Fatalf("po after convert %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND payable_delta = $3 AND ref_id = $4`, id, enum.POLedStmtRecovery, 60*yuan, fin); n != 1 {
		t.Fatalf("stmt_recovery ledger %d", n)
	}
	if !f.held(deal) {
		t.Fatal("open-market income not held for recovery")
	}
	// 供应商、管理端都能看到「本期为负，转为追偿 60 元」并链接到追偿
	r := f.call(f.s.handleSellerStatementGet, "GET", "", nil, f.supplier, sv(fin))
	if !strings.Contains(r.Body, `"to_recovery_micros":60000000`) || !strings.Contains(r.Body, `"deduction_id":"`+ids.Format(ids.PODeduction, rd)+`"`) ||
		!strings.Contains(r.Body, `"outstanding_micros":60000000`) {
		t.Fatalf("seller statement %s", r.Body)
	}
	if r := f.call(f.s.handleStatementGet, "GET", "", &f.fin, 0, sv(fin)); !strings.Contains(r.Body, `"to_recovery_micros":60000000`) {
		t.Fatalf("admin statement %s", r.Body)
	}
	if r := f.call(f.s.handleSellerDeductionGet, "GET", "", nil, f.supplier, dv(rd)); r.Code != 200 || !strings.Contains(r.Body, `"rule":"statement"`) ||
		!strings.Contains(r.Body, `"statement_id":"`+ids.Format(ids.POStatement, fin)+`"`) {
		t.Fatalf("seller deduction %d %s", r.Code, r.Body)
	}
	// 系统生成的追偿单不能申辩、不能手工发起 statement 规则
	if r := f.call(f.s.handleSellerDeductionAppeal, "POST", `{"reason":"不服"}`, nil, f.supplier, dv(rd)); r.Code != 409 {
		t.Fatalf("appeal statement recovery %d", r.Code)
	}
	if r := f.call(f.s.handleDeductionCreate, "POST", `{"rule":"statement","reason":"x","evidence":{"text":"x"}}`, &f.ops, 0, pv(id)); r.Code != 400 {
		t.Fatalf("manual statement rule %d", r.Code)
	}
	f.invariantsOK()
	f.settleInvariantsOK()

	// 付清 11 月单：追偿没收回，单子不关
	f.payStatement(nov, "NOV")
	if p := f.po(id); p.Status != enum.POTerminated || p.PayableBalance != 0 {
		t.Fatalf("closed before recovery %+v", p)
	}
	f.s.RunMonitor(f.ctx)
	if p := f.po(id); p.Status != enum.POTerminated {
		t.Fatalf("monitor closed before recovery %+v", p)
	}
	f.invariantsOK()
	// 暂挂抵扣 20 → 保证金抵扣 15（用另一张单的保证金）→ 现金 25 → 关单
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":20000000}`, &f.fin, 0, dv(rd)); r.Code != 200 {
		t.Fatalf("hold offset %d %s", r.Code, r.Body)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"deposit","amount_micros":15000000}`, &f.fin, 0, dv(rd)); r.Code != 200 {
		t.Fatalf("deposit offset %d %s", r.Code, r.Body)
	}
	if p := f.po(dep); p.DepositUsed != 15*yuan {
		t.Fatalf("deposit used %+v", p)
	}
	if d := f.ded(rd); d.Outstanding() != 25*yuan {
		t.Fatalf("outstanding %+v", d)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	if r := f.receipt(rd, 25*yuan, "RC1"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	p = f.po(id)
	if p.Status != enum.POClosed || p.PayableBalance != 0 || f.liveItems(id) != 0 {
		t.Fatalf("closed after recovery %+v", p)
	}
	if f.held(deal) && f.scalar(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND released_at IS NULL`, deal) == 1 {
		// 暂挂抵扣按整条消耗：被用到的明细已转可用、去掉暂挂标记
		t.Fatal("hold not released after recovery")
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 月度单在执行中为负 → 照旧结转下期（不转追偿）；终止后结转进期末单，期末单仍负 → 逾期视为确认时转追偿：
// 11 月成本 100 元；12 月 1 日扣款 60 元冲抵；12 月成本 10 元；1 月 3 日出 12 月单 −50 元（确认后仍只结转，不出追偿单）；
// 1 月 5 日成本 20 元，1 月 10 日终止 → 期末单 20 − 50 = −30 元；逾期视为确认 → 转追偿 30 元；付 11 月单、收回 30 元后关单。
func TestPONegativeMonthlyCarryThenFinal(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.exec(`UPDATE purchase_orders SET valid_to = '2027-03-01' WHERE id = $1`, id) // 跨到 1 月
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 1, 10))
	f.effectiveDeduction(id, 60*yuan)
	f.ledgerAt(id, bj(2026, 12, 1, 10))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-11-01'`, id)
	f.consume(id, it.ID, lid, 10*yuan, 0)
	f.ledgerAt(id, bj(2026, 12, 5, 12))
	f.clk.Set(bj(2027, 1, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("dec monthly %+v %v", res, err)
	}
	dec := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND period_start = '2026-12-01'`, id)
	f.confirmStmt(dec)
	x := f.stmt(dec)
	if x.Status != enum.POStmtPaid || x.CarryOut != -50*yuan || x.ToRecovery != 0 || x.RecoveryDeductionID != nil {
		t.Fatalf("dec monthly should carry, not recover: %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = $2`, id, enum.PODedStatement); n != 0 {
		t.Fatalf("recovery while active %d", n)
	}
	f.invariantsOK()
	f.consume(id, it.ID, lid, 20*yuan, 0)
	f.ledgerAt(id, bj(2027, 1, 5, 12))
	f.clk.Set(bj(2027, 1, 10, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.finalOf(id)
	if x := f.stmt(fin); x.CarryIn != -50*yuan || x.Cost != 20*yuan || x.CarryOut != -30*yuan || x.NetPayable != 0 {
		t.Fatalf("final %+v", x)
	}
	f.invariantsOK()
	// 11 月单早已逾期视为确认、未付；期末单逾期视为确认 → 转追偿
	f.clk.Advance(8 * 24 * time.Hour)
	f.s.RunMonitor(f.ctx)
	x = f.stmt(fin)
	if x.Status != enum.POStmtPaid || !x.AutoConfirmed || x.ToRecovery != 30*yuan || x.CarryOut != 0 || x.RecoveryDeductionID == nil {
		t.Fatalf("final auto-confirm convert %+v", x)
	}
	if p := f.po(id); p.PayableBalance != 100*yuan || p.PayableBalance != f.unpaidNet(id) {
		t.Fatalf("payable after convert %+v (unpaid %d)", p, f.unpaidNet(id))
	}
	f.invariantsOK()
	f.payStatement(nov, "NOV")
	if r := f.receipt(*x.RecoveryDeductionID, 30*yuan, "RC2"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// negSetup：11 月成本 100；12 月 1 日扣款 60；12 月成本 10 → 1 月 3 日 12 月单 −50（待确认）；1 月 5 日终止 → 期末单结转 −50；
// 供应商确认期末单 → 转追偿 50 元。返回采购单、11 月单、12 月单、期末单、追偿扣款单。
func (f *fx) negSetup() (id, nov, dec, fin, rd int64, it *Item, lid int64) {
	t := f.t
	t.Helper()
	id, it, lid = f.postpayLive()
	f.exec(`UPDATE purchase_orders SET valid_to = '2027-03-01' WHERE id = $1`, id) // 跨到 1 月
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
	f.clk.Set(bj(2027, 1, 5, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin = f.finalOf(id)
	f.confirmStmt(fin)
	x := f.stmt(fin)
	if x.CarryIn != -50*yuan || x.ToRecovery != 50*yuan || x.RecoveryDeductionID == nil {
		t.Fatalf("final converted %+v", x)
	}
	// 12 月单还在待确认（链上不是最后一张），确认也不转追偿
	if x := f.stmt(dec); x.Status != enum.POStmtPendingConfirm || x.CarryOut != -50*yuan {
		t.Fatalf("dec %+v", x)
	}
	f.invariantsOK()
	return id, nov, dec, fin, *x.RecoveryDeductionID, it, lid
}

// 作废重出撤回已转的追偿（三种）：期末单转追偿 50 元之后，供应商对 12 月单提异议，期间对账补录了一笔 12 月的成本 20 元，
// 财务重出 12 月单（−50 → −30）→ 期末单的上期结转变了，跟着重出：
//   - 未收回：撤回 50 元（withdrawn），新期末单 −30 → 确认后转追偿 30；
//   - 部分收回 20：撤回未收回的 30，已收回的 20 抵入新期末单（recovery_credit）→ −30 + 20 = −10 → 确认后转追偿 10；
//   - 全部收回 50：不用撤回，50 抵入新期末单 → −30 + 50 = +20 → 平台按应付付回 20 元。
//
// 供应商最终反欠平台都是 30 元；每一步不变式都平；付清、收回后关单。
func TestPONegativeReissueWithdraw(t *testing.T) {
	for _, c := range []struct {
		name      string
		recovered int64
		newRec    int64 // 新期末单转追偿
		newNet    int64 // 新期末单应付净额
	}{
		{"none", 0, 30 * yuan, 0},
		{"partial", 20 * yuan, 10 * yuan, 0},
		{"full", 50 * yuan, 0, 20 * yuan},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			f.checkAccounting() // 对账单作废重出（撤回追偿、已收回的抵入新单）后会计分录与台账一致
			id, nov, dec, fin, rd, it, lid := f.negSetup()
			if c.recovered > 0 {
				if r := f.receipt(rd, c.recovered, "RCV"); r.Code != 200 {
					t.Fatalf("receipt %d %s", r.Code, r.Body)
				}
				f.invariantsOK()
			}
			// 12 月单异议 → 对账补录 12 月 20 元 → 重出
			f.clk.Set(bj(2027, 1, 6, 10))
			if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"12 月少算了一批用量"}`, nil, f.supplier, sv(dec)); r.Code != 200 {
				t.Fatalf("dispute %d %s", r.Code, r.Body)
			}
			f.consume(id, it.ID, lid, 20*yuan, 0)
			f.ledgerAt(id, bj(2026, 12, 28, 12))
			if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"补录 12 月用量后重出"}`, &f.fin, 0, sv(dec)); r.Code != 200 {
				t.Fatalf("reissue %d %s", r.Code, r.Body)
			}
			dec2 := f.scalar(`SELECT replaced_by FROM po_statements WHERE id = $1`, dec)
			if x := f.stmt(dec2); x.CarryOut != -30*yuan || x.Cost != 30*yuan {
				t.Fatalf("dec reissued %+v", x)
			}
			old := f.stmt(fin)
			if old.Status != enum.POStmtVoided || old.ReplacedBy == nil {
				t.Fatalf("final not rechained %+v", old)
			}
			fin2 := *old.ReplacedBy
			d := f.ded(rd)
			withdrawn := f.scalar(`SELECT COALESCE(-sum(amount), 0) FROM po_recovery_ledger WHERE deduction_id = $1 AND kind = $2`, rd, enum.PORecWithdrawn)
			if d.Outstanding() != 0 || withdrawn != 50*yuan-c.recovered {
				t.Fatalf("withdraw %+v withdrawn %d", d, withdrawn)
			}
			x := f.stmt(fin2)
			if x.CarryIn != -30*yuan || x.RecoveryCredit != c.recovered || x.Status != enum.POStmtPendingConfirm || !x.CreatedAt.Equal(old.CreatedAt) {
				t.Fatalf("final reissued %+v", x)
			}
			if x.NetPayable != c.newNet {
				t.Fatalf("new final net %d want %d", x.NetPayable, c.newNet)
			}
			if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'statement_rechained'`, id); n != 1 {
				t.Fatalf("rechain events %d", n)
			}
			f.invariantsOK()
			// 12 月新单确认：期末单还在链上之后，不转追偿
			f.confirmStmt(dec2)
			if x := f.stmt(dec2); x.ToRecovery != 0 || x.CarryOut != -30*yuan {
				t.Fatalf("dec2 confirmed %+v", x)
			}
			f.confirmStmt(fin2)
			x = f.stmt(fin2)
			if x.ToRecovery != c.newRec {
				t.Fatalf("new final to_recovery %d want %d (%+v)", x.ToRecovery, c.newRec, x)
			}
			p := f.po(id)
			if p.PayableBalance != f.unpaidNet(id) {
				t.Fatalf("payable %d != unpaid %d", p.PayableBalance, f.unpaidNet(id))
			}
			f.invariantsOK()
			// 付清 11 月单（及新期末单的应付）、收回新追偿 → 关单
			f.payStatement(nov, "NOV")
			if c.newNet > 0 {
				f.payStatement(fin2, "FIN2")
			}
			if c.newRec > 0 {
				if r := f.receipt(*x.RecoveryDeductionID, c.newRec, "RC9"); r.Code != 200 {
					t.Fatalf("receipt new %d %s", r.Code, r.Body)
				}
			}
			if p := f.po(id); p.Status != enum.POClosed || p.PayableBalance != 0 {
				t.Fatalf("not closed %+v", p)
			}
			// 供应商实际反欠（已付追偿 − 平台付回的抵入额）= 30 元
			paidBack := c.newNet
			collected := f.scalar(`SELECT COALESCE(-sum(r.amount), 0) FROM po_recovery_ledger r JOIN po_deductions d ON d.id = r.deduction_id
				WHERE d.po_id = $1 AND d.rule = $2 AND r.kind = $3`, id, enum.PODedStatement, enum.PORecCash)
			if collected-paidBack != 30*yuan {
				t.Fatalf("net owed %d", collected-paidBack)
			}
			f.invariantsOK()
		})
	}
}

// 转出的追偿有在途（待复核）的收款登记时不能撤回：月度单重出被拦下，整笔回滚。
func TestPONegativeReissueBlockedByOpenReceipt(t *testing.T) {
	f := newFx(t)
	_, _, dec, fin, rd, _, _ := f.negSetup()
	f.setting("po_payment_review_threshold", "10000") // 1 分以上要复核
	if r := f.receipt(rd, 10*yuan, "RCP"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	if d := f.ded(rd); d.Outstanding() != 50*yuan {
		t.Fatalf("receipt applied before review %+v", d)
	}
	// 让 12 月单重出后结转变化：补录一笔 12 月的扣款冲抵（直接改结转用的台账不方便，这里补录成本）
	f.clk.Set(bj(2027, 1, 6, 10))
	f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"核对"}`, nil, f.supplier, sv(dec))
	p := f.po(f.stmt(dec).POID)
	items, _ := Items(f.ctx, f.pool, p.ID)
	f.consume(p.ID, items[0].ID, *items[0].PlatformListingID, 20*yuan, 0)
	f.ledgerAt(p.ID, bj(2026, 12, 28, 12))
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"重出"}`, &f.fin, 0, sv(dec)); r.Code != 409 || !strings.Contains(r.Body, "在途") {
		t.Fatalf("reissue with open receipt %d %s", r.Code, r.Body)
	}
	if x := f.stmt(fin); x.Status != enum.POStmtPaid || x.ToRecovery != 50*yuan {
		t.Fatalf("final changed %+v", x)
	}
	if x := f.stmt(dec); x.Status != enum.POStmtDisputed {
		t.Fatalf("dec changed %+v", x)
	}
	f.invariantsOK()
}

// 不足半分的负数：期末单 99.996 − 100 = −0.004 元，确认时随尾差抹零（rounding +0.004 元），不生成追偿单；对账单结清，付清 11 月单后关单。
func TestPONegativeSubHalfFen(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 100*yuan, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 1, 10))
	f.effectiveDeduction(id, 100*yuan)
	f.ledgerAt(id, bj(2026, 12, 1, 10))
	f.clk.Set(bj(2026, 12, 3, 9))
	f.s.RunMonitor(f.ctx)
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final`, id)
	f.consume(id, it.ID, lid, 99_996_000, 0)
	f.ledgerAt(id, bj(2026, 12, 5, 12))
	f.clk.Set(bj(2026, 12, 6, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.finalOf(id)
	f.confirmStmt(fin)
	x := f.stmt(fin)
	if x.Status != enum.POStmtPaid || x.ToRecovery != 0 || x.CarryOut != 0 || x.Rounding != 4_000 || x.RecoveryDeductionID != nil {
		t.Fatalf("sub-half-fen final %+v", x)
	}
	if n := f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = $2`, id, enum.PODedStatement); n != 0 {
		t.Fatalf("recovery for sub-half-fen %d", n)
	}
	if p := f.po(id); p.PayableBalance != 100*yuan {
		t.Fatalf("payable %+v", p)
	}
	f.invariantsOK()
	f.payStatement(nov, "NOV")
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}
