package procurement

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 审查修正的测试（期末对账单：迟到台账并入 / 等付清合成、重出时期初与结转按链上位置取、整分台账不随抹零了结）。

// forceFinal 绕过 finalDue 的等待规则直接补出一张期末对账单（模拟修正前已经出现的「首张没付、又补出一张」的样子）。
func (f *fx) forceFinal(id int64) int64 {
	f.t.Helper()
	var sid int64
	err := db.InTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		p, err := GetPO(f.ctx, tx, id, true)
		if err != nil {
			return err
		}
		x, err := issueFinal(f.ctx, tx, p, 7, f.clk.Now())
		if err != nil {
			return err
		}
		if x == nil {
			f.t.Fatal("forceFinal: nothing to issue")
		}
		sid = x.ID
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return sid
}

func (f *fx) disputeReissue(sid int64) int64 {
	f.t.Helper()
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"核对"}`, nil, f.supplier, sv(sid)); r.Code != 200 {
		f.t.Fatalf("dispute %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"reissue","note":"重算"}`, &f.fin, 0, sv(sid)); r.Code != 200 {
		f.t.Fatalf("reissue %d %s", r.Code, r.Body)
	}
	return f.scalar(`SELECT replaced_by FROM po_statements WHERE id = $1`, sid)
}

func (f *fx) openStatements(id int64) int64 {
	return f.scalar(`SELECT count(*) FROM po_statements WHERE po_id = $1 AND status <> $2`, id, enum.POStmtVoided)
}

// 首张期末单还在待确认：迟到的几笔（0.3 分、0.7 分、0.4 分）都并进它（作废重出、确认期限不变），不单独出 0.00 / 0.01 元的小单；
// 供应商确认后再来的迟到账先不出单，等付清后合成一张补出；付清后不足一分的迟到账随尾差抹零关单，不出单。
func TestPOFinalLateMerge(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 120_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 11, 25, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	x0, _ := GetStatement(f.ctx, f.pool, fin, false)
	if x0.NetPayable != 120_000_000 {
		t.Fatalf("final1 %+v", x0)
	}
	cur := fin
	for i, n := range []int64{3_000, 7_000, 4_000} {
		f.consume(id, it.ID, lid, n, 0)
		f.clk.Set(bj(2026, 11, 25, 10).Add(f.clk.Now().Sub(bj(2026, 11, 25, 10)) + 60e9))
		if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
			t.Fatalf("merge %d %+v %v", i, res, err)
		}
		nx := f.scalar(`SELECT replaced_by FROM po_statements WHERE id = $1`, cur)
		if nx == 0 || f.openStatements(id) != 1 {
			t.Fatalf("merge %d: replaced_by %d open %d", i, nx, f.openStatements(id))
		}
		cur = nx
		f.invariantsOK()
	}
	x, _ := GetStatement(f.ctx, f.pool, cur, false)
	if x.Cost != 120_014_000 || x.NetPayable != 120_010_000 || x.Status != enum.POStmtPendingConfirm || !x.ConfirmDeadline.Equal(x0.ConfirmDeadline) {
		t.Fatalf("merged %+v (deadline %v)", x, x0.ConfirmDeadline)
	}
	if p := f.po(id); p.PayableBalance != 120_010_000 {
		t.Fatalf("payable %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'statement_merged'`, id); n != 3 {
		t.Fatalf("merge events %d", n)
	}
	// 供应商确认后又来一笔 0.25 元：先不出单（等付清）
	if r := f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(cur)); r.Code != 200 {
		t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 250_000, 0)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 || f.openStatements(id) != 1 {
		t.Fatalf("wait while unpaid %+v %v", res, err)
	}
	f.consume(id, it.ID, lid, 130_000, 0)
	f.payStatement(cur, "M1")
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("supplementary %+v %v", res, err)
	}
	sup := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final AND status = $2`, id, enum.POStmtPendingConfirm)
	x, _ = GetStatement(f.ctx, f.pool, sup, false)
	if x.Cost != 380_000 || x.NetPayable != 380_000 || x.CarryIn != 0 || x.Opening != 0 {
		t.Fatalf("combined supplementary %+v", x)
	}
	f.invariantsOK()
	f.payStatement(sup, "M2")
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("closed %+v", p)
	}
	// 付清后迟到 0.7 分：不出 0.01 元的单，随尾差抹零关单
	f.consume(id, it.ID, lid, 7_000, 0)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 0 || res.Closed != 1 {
		t.Fatalf("tail close %+v %v", res, err)
	}
	if p := f.po(id); p.Status != enum.POClosed || p.PayableBalance != 0 {
		t.Fatalf("tail closed %+v", p)
	}
	f.invariantsOK()
}

// 期末单作废重出时已经有补出的期末单（修正前可能留下的样子）：重出的单子期初仍带上（期初没被别的单子算过），
// 上期结转取它在链上的前一张（月度单），不取之后补出的那张。
func TestPOFinalReissueChain(t *testing.T) {
	// 期初
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.exec(`UPDATE purchase_orders SET stmt_since = COALESCE(activated_at, created_at), stmt_opening = 1000000 WHERE id = $1`, id)
	f.consume(id, it.ID, lid, 2_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 25, 12))
	f.clk.Set(bj(2026, 12, 2, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	if x, _ := GetStatement(f.ctx, f.pool, fin, false); x.Opening != 1_000_000 || x.NetPayable != 3_000_000 {
		t.Fatalf("final1 %+v", x)
	}
	f.consume(id, it.ID, lid, 120_000, 0)
	f2 := f.forceFinal(id)
	if x, _ := GetStatement(f.ctx, f.pool, f2, false); x.Opening != 0 || x.Cost != 120_000 {
		t.Fatalf("final2 %+v", x)
	}
	n1 := f.disputeReissue(fin)
	if x, _ := GetStatement(f.ctx, f.pool, n1, false); x.Opening != 1_000_000 || x.Cost != 2_000_000 || x.NetPayable != 3_000_000 {
		t.Fatalf("reissued final1 lost opening %+v", x)
	}

	// 上期结转
	g := newFx(t)
	id, it, lid = g.postpayLive()
	g.consume(id, it.ID, lid, 10_000_000, 0)
	g.ledgerAt(id, bj(2026, 11, 20, 12))
	g.clk.Set(bj(2026, 12, 3, 9))
	g.s.RunMonitor(g.ctx)
	nov := g.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND NOT is_final`, id)
	g.exec(`UPDATE po_statements SET carry_out = -500000 WHERE id = $1`, nov) // 模拟上月扣款多于成本留下的负结转
	g.consume(id, it.ID, lid, 3_000_000, 0)
	g.ledgerAt(id, bj(2026, 12, 5, 12))
	g.clk.Set(bj(2026, 12, 10, 10))
	if r := g.call(g.s.handleTerminate, "POST", `{"reason":"终止"}`, &g.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin = g.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	if x, _ := GetStatement(g.ctx, g.pool, fin, false); x.CarryIn != -500_000 || x.NetPayable != 2_500_000 {
		t.Fatalf("final1 carry %+v", x)
	}
	g.consume(id, it.ID, lid, 120_000, 0)
	g.ledgerAt(id, bj(2026, 12, 10, 11))
	g.clk.Set(bj(2026, 12, 10, 12))
	g.forceFinal(id)
	n1 = g.disputeReissue(fin)
	if x, _ := GetStatement(g.ctx, g.pool, n1, false); x.CarryIn != -500_000 || x.NetPayable != 2_500_000 {
		t.Fatalf("reissued final1 took wrong carry %+v", x)
	}
}

// 关单时还有单笔达到一分、没上过对账单的台账（0.50 元在途成本 + 0.50 元扣款冲抵，应付回到 0）：不随抹零了结，
// 补出一张期末对账单（净额 0），供应商确认后再关单。
func TestPOWholeFenNotRoundedOff(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 2_000_000, 0)
	f.clk.Set(bj(2026, 11, 25, 10))
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	fin := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final`, id)
	f.payStatement(fin, "W1")
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("closed %+v", p)
	}
	f.consume(id, it.ID, lid, 500_000, 0) // 重新打开，应付 0.50
	f.effectiveDeduction(id, 500_000)     // 扣款生效：冲抵应付 0.50
	if p := f.po(id); p.Status != enum.POTerminated || p.PayableBalance != 0 {
		t.Fatalf("reopened %+v", p)
	}
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Closed != 0 || res.Statements != 1 {
		t.Fatalf("should issue, not round off %+v %v", res, err)
	}
	if n := f.scalar(`SELECT count(*) FROM po_stmt_claims WHERE po_id = $1 AND statement_id IS NULL`, id); n != 0 {
		t.Fatalf("null claims %d", n)
	}
	sup := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1 AND is_final AND status = $2`, id, enum.POStmtPendingConfirm)
	x, _ := GetStatement(f.ctx, f.pool, sup, false)
	if x.Cost != 500_000 || x.Deductions != 500_000 || x.NetPayable != 0 {
		t.Fatalf("zero final %+v", x)
	}
	f.invariantsOK()
	if r := f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sup)); r.Code != 200 {
		t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("closed after zero final %+v", p)
	}
	f.invariantsOK()
}
