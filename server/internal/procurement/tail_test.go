package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// （尾差抹零、期末对账单）的测试。

// 舍入边界：0.5 分进位、不足 0.5 分舍去、正好整分不动、负数（结转）不舍入；roundFen 对负数按绝对值进位。
func TestStmtNetRounding(t *testing.T) {
	cases := []struct {
		raw, net, carry, rounding int64
	}{
		{5000, 10000, 0, 5000},            // 正好 0.5 分 → 进 1 分
		{4999, 0, 0, -4999},               // 不足 0.5 分 → 舍成 0（负尾差）
		{15000, 20000, 0, 5000},           // 1.5 分 → 2 分
		{14999, 10000, 0, -4999},          // 1.4999 分 → 1 分
		{30000, 30000, 0, 0},              // 正好整分
		{10_000_123, 10_000_000, 0, -123}, // 10.000123 元 → 10.00 元
		{10_005_000, 10_010_000, 0, 5000}, // 10.005 元 → 10.01 元
		{0, 0, 0, 0},                      // 没有应付
		{-12_345, 0, -12_345, 0},          // 为负：整笔结转下期，不舍入
		{1, 0, 0, -1},                     // 1 微元
	}
	for _, c := range cases {
		net, carry, r := stmtNet(c.raw)
		if net != c.net || carry != c.carry || r != c.rounding {
			t.Errorf("stmtNet(%d) = %d %d %d, want %d %d %d", c.raw, net, carry, r, c.net, c.carry, c.rounding)
		}
		if net%fen != 0 {
			t.Errorf("stmtNet(%d) 净额不是整分", c.raw)
		}
		if net+carry != c.raw+r {
			t.Errorf("stmtNet(%d) 不守恒", c.raw)
		}
	}
	for v, want := range map[int64]int64{-5000: -10000, -4999: 0, -15001: -20000, 9999: 10000, 20000: 20000} {
		if got := roundFen(v); got != want {
			t.Errorf("roundFen(%d) = %d want %d", v, got, want)
		}
	}
	for v, want := range map[int64]bool{0: true, 9999: true, -9999: true, 10000: false, -10000: false} {
		if subFen(v) != want {
			t.Errorf("subFen(%d)", v)
		}
	}
}

// postpayLive：后付月结（非独家）上线到执行中。采购价输入 1 元 / 百万 token = 每 token 1 微元，consume(in = N) 的成本就是 N 微元。
func (f *fx) postpayLive() (id int64, it *Item, lid int64) {
	t := f.t
	t.Helper()
	b := strings.Replace(postpayExclusiveBody(f), `"exclusive":true`, `"exclusive":false`, 1)
	b = strings.Replace(b, `"sale_in_micros_per_m":1500000`, `"sale_in_micros_per_m":2000000`, 1)
	id = idOf(t, f.call(f.s.handleCreate, "POST", b, &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id)); r.Code != 200 {
		t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	lid = *items[0].PlatformListingID
	f.activateListing(lid)
	f.s.RunMonitor(f.ctx)
	if p := f.po(id); p.Status != enum.POActive {
		t.Fatalf("not active %+v", p)
	}
	return id, items[0], lid
}

// ledgerAt 把本单刚写的台账（入账时间是数据库真实时间）挪到 at（北京时间的某个时刻），模拟它发生在那个月。
func (f *fx) ledgerAt(poID int64, at time.Time) {
	f.t.Helper()
	f.exec(`ALTER TABLE po_ledger DISABLE TRIGGER po_ledger_append_only`)
	f.exec(`UPDATE po_ledger SET created_at = $2 WHERE po_id = $1 AND created_at BETWEEN now() - interval '1 hour' AND now() + interval '1 minute'`, poID, at)
	f.exec(`ALTER TABLE po_ledger ENABLE TRIGGER po_ledger_append_only`)
}

func bj(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, clock.Shanghai)
}

// payStatement：供应商确认（还在待确认时）→ 登记发票（价税合计 = 净额）→ 生成付款 → 登记付款。返回对账单。
func (f *fx) payStatement(sid int64, ref string) *Statement {
	t := f.t
	t.Helper()
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status == enum.POStmtPendingConfirm {
		if r := f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid)); r.Code != 200 {
			t.Fatalf("confirm %d %s", r.Code, r.Body)
		}
	}
	x, _ = GetStatement(f.ctx, f.pool, sid, false)
	if x.Status == enum.POStmtPaid {
		return x
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", fmt.Sprintf(`{"invoice_no":"%s","amount_micros":%d,"tax_rate_ppm":60000,"invoice_date":"2026-12-20","file_key":"inv/%s.pdf"}`,
		ref, x.NetPayable, ref), &f.fin, 0, sv(sid)); r.Code != 200 {
		t.Fatalf("invoice %d %s", r.Code, r.Body)
	}
	// 装了系统设置时登记发票的同一事务已生成付款批次；没生成的再手点「生成付款」
	if f.scalar(`SELECT count(*) FROM po_statements WHERE id = $1 AND payment_id IS NOT NULL`, sid) == 0 {
		if r := f.call(f.s.handleStatementPay, "POST", "", &f.fin, 0, sv(sid)); r.Code != 200 {
			t.Fatalf("pay %d %s", r.Code, r.Body)
		}
	}
	pid := f.scalar(`SELECT payment_id FROM po_statements WHERE id = $1`, sid)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"`+ref+`","paid_on":"2026-12-21"}`, &f.fin, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("register %d %s", r.Code, r.Body)
	}
	x, _ = GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtPaid {
		t.Fatalf("not paid %+v", x)
	}
	return x
}

func (f *fx) liveItems(poID int64) int64 {
	return f.scalar(`SELECT count(*) FROM purchase_order_items WHERE po_id = $1 AND live`, poID)
}

// 同月终止 + 终止时已有已出未付的月度单：
// 11 月 10.000123 元 → 12 月 3 日出 11 月对账单，净额 10.00 元、尾差 −0.000123 元记台账；11 月单还没付，
// 12 月 5 日又用 3.004999 元，12 月 10 日终止 → 立即出期末对账单（12-01 起，3.00 元、尾差 −0.004999）；之后的月度任务不再出 12 月单；
// 先付 11 月单 → 还不关（期末单未付）；再付期末单 → 关闭、释放资产 × 模型占用；关单后不足一分的在途调用 → 重新打开、抹零再关；
// 满一分的在途调用 → 重新打开、补出一张期末对账单。每一步两套不变式都平。
func TestPOFinalStatementSameMonth(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 10_000_123, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("monthly %+v %v", res, err)
	}
	nov := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final`, id)
	x, _ := GetStatement(f.ctx, f.pool, nov, false)
	if x.NetPayable != 10_000_000 || x.Rounding != -123 || x.IsFinal {
		t.Fatalf("nov statement %+v", x)
	}
	if p := f.po(id); p.PayableBalance != 10_000_000 || p.PayableRoundOff != -123 {
		t.Fatalf("payable after rounding %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND payable_delta = -123 AND ref_type = 'po_statement' AND ref_id = $3`,
		id, enum.POLedRoundOff, nov); n != 1 {
		t.Fatalf("rounding ledger %d", n)
	}
	f.invariantsOK()

	f.consume(id, it.ID, lid, 3_004_999, 0)
	f.ledgerAt(id, bj(2026, 12, 5, 12))
	f.clk.Set(bj(2026, 12, 10, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"双方协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	x, _ = GetStatement(f.ctx, f.pool, fin, false)
	if x.NetPayable != 3_000_000 || x.Rounding != -4_999 || x.Cost != 3_004_999 || x.CarryIn != 0 || x.Opening != 0 ||
		!x.CoverFrom.Equal(bj(2026, 12, 1, 0)) || !x.CoverTo.Equal(bj(2026, 12, 10, 10)) || x.PeriodStart.Format(time.DateOnly) != "2026-12-01" {
		t.Fatalf("final statement %+v", x)
	}
	if r := f.call(f.s.handleSellerStatementGet, "GET", "", nil, f.supplier, sv(fin)); !strings.Contains(r.Body, `"is_final":true`) ||
		!strings.Contains(r.Body, `"rounding_micros":-4999`) {
		t.Fatalf("seller dto %s", r.Body)
	}
	p := f.po(id)
	if p.Status != enum.POTerminated || p.PayableBalance != 13_000_000 || p.StmtFinalAt == nil {
		t.Fatalf("after terminate %+v", p)
	}
	f.invariantsOK()
	// 月度任务不再给 12 月出单
	f.clk.Set(bj(2027, 1, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 {
		t.Fatalf("monthly after final %+v %v", res, err)
	}
	// 逾期视为确认后照常开票付款：先付 11 月单，期末单没付不关
	f.payStatement(nov, "NOV")
	if p := f.po(id); p.Status != enum.POTerminated || p.PayableBalance != 3_000_000 {
		t.Fatalf("after nov paid %+v", p)
	}
	f.payStatement(fin, "FIN")
	p = f.po(id)
	if p.Status != enum.POClosed || p.PayableBalance != 0 || f.liveItems(id) != 0 {
		t.Fatalf("closed %+v live=%d", p, f.liveItems(id))
	}
	f.invariantsOK()

	// 关单后不足一分的在途调用：重新打开 → 任务抹零 → 再关
	f.consume(id, it.ID, lid, 3_000, 0)
	f.ledgerAt(id, bj(2027, 1, 4, 10))
	if p := f.po(id); p.Status != enum.POTerminated || p.PayableBalance != 3_000 {
		t.Fatalf("reopened %+v", p)
	}
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 || res.Closed != 1 {
		t.Fatalf("tail close %+v %v", res, err)
	}
	p = f.po(id)
	if p.Status != enum.POClosed || p.PayableBalance != 0 || p.PayableRoundOff != -123-4_999-3_000 {
		t.Fatalf("tail closed %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND ref_type = 'po' AND payable_delta = -3000`, id, enum.POLedRoundOff); n != 1 {
		t.Fatalf("tail ledger %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'purchase_order.round_off' AND object_id = $1`, ids.Format(ids.PurchaseOrder, id)); n != 1 {
		t.Fatalf("tail audit %d", n)
	}
	f.invariantsOK()

	// 关单后满一分的在途调用：重新打开 → 补出期末对账单（只算新的这一笔，抹掉的那笔不重算）→ 付清再关
	f.consume(id, it.ID, lid, 25_000, 0)
	f.ledgerAt(id, bj(2027, 1, 5, 10))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("supplementary final %+v %v", res, err)
	}
	sup := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final ORDER BY created_at DESC LIMIT 1`, id)
	x, _ = GetStatement(f.ctx, f.pool, sup, false)
	if x.Cost != 25_000 || x.NetPayable != 30_000 || x.Rounding != 5_000 || f.po(id).PayableBalance != 30_000 {
		t.Fatalf("supplementary %+v %+v", x, f.po(id))
	}
	f.invariantsOK()
	f.payStatement(sup, "SUP")
	if p := f.po(id); p.Status != enum.POClosed || p.PayableBalance != 0 {
		t.Fatalf("closed again %+v", p)
	}
	f.invariantsOK()
}

// 月初终止（还没到出上月对账单的日子）：期末对账单从起算时刻覆盖到终止，含整个 11 月；12 月 3 日不再出 11 月单；
// 期末单异议重出：作废原单、冲回尾差、放开认领后重算，金额不变；终止后迟到不足一分的台账在付清时随尾差抹零关单。
func TestPOFinalStatementEarlyMonth(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 7_777_777, 0)
	f.ledgerAt(id, bj(2026, 11, 25, 12))
	f.clk.Set(bj(2026, 12, 2, 10))
	if res, _ := f.s.RunMonitor(f.ctx); res.Statements != 0 {
		t.Fatalf("no statement before day 3 %+v", res)
	}
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"月初终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	x, _ := GetStatement(f.ctx, f.pool, fin, false)
	if x.Cost != 7_777_777 || x.NetPayable != 7_780_000 || x.Rounding != 2_223 || x.PeriodStart.Format(time.DateOnly) != "2026-11-14" {
		t.Fatalf("final %+v", x)
	}
	f.clk.Set(bj(2026, 12, 3, 9))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 {
		t.Fatalf("no monthly nov %+v %v", res, err)
	}
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1`, id); n != 1 {
		t.Fatalf("statements %d", n)
	}
	f.invariantsOK()
	// 异议 → 重出
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"核对一下"}`, nil, f.supplier, sv(fin)); r.Code != 200 {
		t.Fatalf("dispute %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"重算"}`, &f.fin, 0, sv(fin)); r.Code != 200 {
		t.Fatalf("reissue %d %s", r.Code, r.Body)
	}
	fin2 := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final AND status <> $2`, id, enum.POStmtVoided)
	x, _ = GetStatement(f.ctx, f.pool, fin2, false)
	if fin2 == fin || x.NetPayable != 7_780_000 || x.Rounding != 2_223 || f.po(id).PayableBalance != 7_780_000 {
		t.Fatalf("reissued %+v %+v", x, f.po(id))
	}
	if n := f.scalar(`SELECT count(*) FROM po_stmt_claims WHERE statement_id = $1`, fin); n != 0 {
		t.Fatalf("claims of voided %d", n)
	}
	f.invariantsOK()
	// 终止后迟到一笔 0.004 元的在途调用（不足一分）：期末单付清时应付只剩 0.4 分 → 直接抹零关单（这笔台账随抹零记认领，不再出单）
	f.consume(id, it.ID, lid, 4_000, 0)
	f.ledgerAt(id, bj(2026, 12, 4, 10))
	f.payStatement(fin2, "F2")
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 {
		t.Fatalf("no statement for tail %+v %v", res, err)
	}
	if n := f.scalar(`SELECT count(*) FROM po_stmt_claims WHERE po_id = $1 AND statement_id IS NULL`, id); n != 1 {
		t.Fatalf("null claims %d", n)
	}
	if p := f.po(id); p.Status != enum.POClosed || f.liveItems(id) != 0 {
		t.Fatalf("closed %+v", p)
	}
	f.invariantsOK()
}

// 预付单（不在对账单范围）退还按分取整：余额 499.994993 元 → 退还批次 499.99 元 → 到账后剩 0.004993 元，关单抹零（预付侧尾差）。
func TestPOPrepayRefundTail(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 5_007, 0) // 采购价 1 元 / 百万 token：成本 0.005007 元
	p := f.po(id)
	if p.PrepayBalance != 500_000_000-5_007 {
		t.Fatalf("balance %+v", p)
	}
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1`, id); n != 0 {
		t.Fatalf("prepay without overage gets no statement: %d", n)
	}
	rid := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayRefund, enum.POPayDue)
	if amt := f.scalar(`SELECT amount FROM po_payments WHERE id = $1`, rid); amt != 499_990_000 {
		t.Fatalf("refund amount %d", amt)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-20"}`, &f.fin, 0, ppv(rid)); r.Code != 200 {
		t.Fatalf("register refund %d %s", r.Code, r.Body)
	}
	p = f.po(id)
	if p.Status != enum.POClosed || p.PrepayBalance != 0 || p.PrepayRoundOff != -4_993 || f.liveItems(id) != 0 {
		t.Fatalf("closed with tail %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND amount = -4993 AND payable_delta = 0`, id, enum.POLedRoundOff); n != 1 {
		t.Fatalf("round_off ledger %d", n)
	}
	f.invariantsOK()
}

// 存量修复（迁移标 legacy_tail_fix 的旧单）：带着不足一分应付的已终止单，任务一轮就抹零关单并写时间线；不是尾差的留着、写明原因。
func TestPOLegacyTailFix(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 500_000_000+605, 0) // 用完再穿透 605 微元（记应付）
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"旧单"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	// 新规则下终止当时就会关（尾差抹零）；这里模拟 升级前留下的样子：撤回关单、补回 605 微元应付、打上存量标记
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("new rule closes at once %+v", p)
	}
	f.exec(`ALTER TABLE po_ledger DISABLE TRIGGER po_ledger_append_only`)
	f.exec(`DELETE FROM po_ledger WHERE po_id = $1 AND kind = $2`, id, enum.POLedRoundOff)
	f.exec(`ALTER TABLE po_ledger ENABLE TRIGGER po_ledger_append_only`)
	f.exec(`DELETE FROM po_events WHERE po_id = $1 AND action IN ('tail_round_off', 'closed')`, id)
	f.exec(`UPDATE purchase_orders SET status = $2, closed_at = NULL, payable_balance = 605, payable_round_off = 0, legacy_tail_fix = true WHERE id = $1`, id, enum.POTerminated)
	f.exec(`UPDATE purchase_order_items SET live = true WHERE po_id = $1`, id)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Closed != 1 {
		t.Fatalf("legacy fix %+v %v", res, err)
	}
	p := f.po(id)
	if p.Status != enum.POClosed || p.PayableBalance != 0 || p.LegacyTailFix || f.liveItems(id) != 0 {
		t.Fatalf("legacy closed %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'legacy_tail_fix' AND note LIKE '%已关闭%'`, id); n != 1 {
		t.Fatalf("legacy event %d", n)
	}
	f.invariantsOK()
	// 再跑一轮不重复写
	f.s.RunMonitor(f.ctx)
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'legacy_tail_fix'`, id); n != 1 {
		t.Fatalf("legacy event repeated %d", n)
	}
}
