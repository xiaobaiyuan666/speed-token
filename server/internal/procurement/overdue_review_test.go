package procurement

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement"
)

// 审查修正的回归测试。

// （1）存量：生成 / 生效很久、还没有期限的退还批次和追偿，期限从补上并通知的这一刻起算，不会第一分钟就逾期。
func TestPOOverdueStockGrace(t *testing.T) {
	// 退还批次：40 天前生成、一直待到账
	f := newFx(t)
	id, _, _ := f.livePO()
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate %d %s", r.Code, r.Body)
	}
	rb := f.batch(id, enum.POPayRefund, 1)
	f.exec(`UPDATE po_payments SET created_at = created_at - interval '40 days' WHERE id = $1`, rb)
	now := f.clk.Now()
	if res := f.monitor(); res.RefundsOverdue != 0 {
		t.Fatalf("stock refund converted at once %+v", res)
	}
	x, _ := GetPayment(f.ctx, f.pool, rb, false)
	if x.Status != enum.POPayDue || x.DeadlineAt == nil || !x.DeadlineAt.Equal(now.Add(15*24*time.Hour)) || f.msgs("请按期退还平台采购未用预付") != 1 {
		t.Fatalf("stock refund batch %+v", x)
	}
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("stock refund blocked %q %q", s, tr)
	}
	f.invariantsOK()

	// 追偿：30 天前生效、还没有期限
	g := newFx(t)
	gid, _, _ := g.livePO()
	did := g.effectiveDeduction(gid, 900*yuan) // 预付 500 + 追偿 400
	g.exec(`UPDATE po_deductions SET effective_at = effective_at - interval '30 days', created_at = created_at - interval '30 days' WHERE id = $1`, did)
	now = g.clk.Now()
	if res := g.monitor(); res.RecoveriesOverdue != 0 || res.AutoOffsets != 0 {
		t.Fatalf("stock deduction overdue at once %+v", res)
	}
	d := g.ded(did)
	if d.OverdueAt != nil || d.PayDueAt == nil || !d.PayDueAt.Equal(now.Add(15*24*time.Hour)) || g.msgs("平台采购追偿付款期限") != 1 {
		t.Fatalf("stock deduction due %+v", d)
	}
	if s, tr := g.blocked(); s != "" || tr != "" {
		t.Fatalf("stock deduction blocked %q %q", s, tr)
	}
	// 新生成的照旧按起点 + 天数
	if got := dueFrom(now.Add(-time.Minute), now, 15); !got.Equal(now.Add(-time.Minute).Add(15 * 24 * time.Hour)) {
		t.Fatalf("fresh due %v", got)
	}
	// 到期前 3 天照常提醒，到期才逾期
	g.clk.Set(d.PayDueAt.Add(-3*24*time.Hour + time.Minute))
	g.monitor()
	if g.msgs("平台采购追偿即将到期") != 1 || g.ded(did).OverdueAt != nil {
		t.Fatal("reminder before overdue")
	}
	g.clk.Set(d.PayDueAt.Add(time.Minute))
	if res := g.monitor(); res.RecoveriesOverdue != 1 {
		t.Fatalf("overdue after due %+v", res)
	}
	g.invariantsOK()
}

// （2）被暂挂抵扣整条消耗的明细再被争议等其他暂挂挂上：只打标记，不从卖家可用余额挪钱、不回到待结算，第 13 项不变式照样平。
func TestPOConsumedEntryOtherHold(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	e1 := f.openDeal(100 * yuan) // 收入 92
	did := f.effectiveDeduction(id, 600*yuan)
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":92000000}`, &f.fin, 0, dv(did)); r.Code != 200 {
		t.Fatalf("offset %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_hold_consumed WHERE entry_id = $1`, e1); n != 1 {
		t.Fatalf("not consumed %d", n)
	}
	b0, err := settlement.GetBalances(f.ctx, f.pool, f.supplier)
	if err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error {
		_, err := holdSvc(f.clk.Now()).AddHold(f.ctx, tx, e1, enum.HoldDispute)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := settlement.GetBalances(f.ctx, f.pool, f.supplier)
	if b1.Payable != b0.Payable || b1.Pending != b0.Pending {
		t.Fatalf("money moved: before %+v after %+v", b0, b1)
	}
	if v := f.scalar(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND released_at IS NOT NULL AND (hold_flags & $2) <> 0`, e1, enum.HoldDispute); v != 1 {
		t.Fatal("consumed entry pulled back or not flagged")
	}
	f.monitor()
	f.invariantsOK()
	f.settleInvariantsOK()
}

// （3）未收回的追偿都已登记、待复核：过了期限也不标逾期、不拦结算；复核驳回后下一分钟才标逾期。
func TestPORecoveryReviewingNotOverdue(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	did := f.effectiveDeduction(id, 800*yuan) // 追偿 300
	f.monitor()
	d := f.ded(did)
	f.setting("po_payment_review_threshold", "1000000")
	if r := f.receipt(did, 300*yuan, "PAID300"); r.Code != 200 {
		t.Fatalf("receipt %d %s", r.Code, r.Body)
	}
	f.clk.Set(d.PayDueAt.Add(time.Hour))
	if res := f.monitor(); res.RecoveriesOverdue != 0 {
		t.Fatalf("marked overdue while reviewing %+v", res)
	}
	if d := f.ded(did); d.OverdueAt != nil || f.msgs("平台采购追偿已逾期") != 0 {
		t.Fatalf("overdue while reviewing %+v", d)
	}
	if s, tr := f.blocked(); s != "" || tr != "" {
		t.Fatalf("blocked while reviewing %q %q", s, tr)
	}
	pid := f.scalar(`SELECT id FROM po_payments WHERE deduction_id = $1 AND kind = $2`, did, enum.POPayRecovery)
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":false,"note":"银行没查到"}`, &f.fin2, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("reject %d %s", r.Code, r.Body)
	}
	if res := f.monitor(); res.RecoveriesOverdue != 1 {
		t.Fatalf("not overdue after reject %+v", res)
	}
	if s, tr := f.blocked(); s == "" || tr == "" {
		t.Fatalf("not blocked after reject %q %q", s, tr)
	}
	f.invariantsOK()
}

// （4）迁移 20261202000601 将原有待核对的行标为已处理，历史记录不再阻止暂挂收入抵扣。
// 第 13 项不变式对列入清单的台账照旧不比消耗明细。
func TestPOHoldReviewListRemoved(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.openDeal(100 * yuan) // 92
	f.openDeal(100 * yuan) // 92
	did := f.effectiveDeduction(id, 800*yuan)
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":50000000}`, &f.fin, 0, dv(did)); r.Code != 200 {
		t.Fatalf("offset %d %s", r.Code, r.Body)
	}
	rid := f.scalar(`SELECT id FROM po_recovery_ledger WHERE deduction_id = $1 AND kind = $2`, did, enum.PORecHoldOffset)
	f.exec(`INSERT INTO po_hold_consumed_review (recovery_ledger_id, deduction_id, supplier_id, expected, matched) VALUES ($1, $2, $3, 92000000, 0)`, rid, did, f.supplier)
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":10000000}`, &f.fin, 0, dv(did)); r.Code != 200 {
		t.Fatalf("hold offset must not be gated any more %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleRecoverySummary, "GET", "", &f.fin, 0, map[string]string{"?": "supplier_id=" + ids.Format(ids.User, f.supplier)}); strings.Contains(r.Body, "hold_reviews_pending") {
		t.Fatalf("summary %s", r.Body)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// （5）财务手工处理扣款单与逾期任务先拿同一把供应商级的锁：别人持有时手工抵扣排队等，不会交叉加锁。
func TestPORecoverySupplierLock(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	f.openDeal(100 * yuan)
	did := f.effectiveDeduction(id, 600*yuan)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockSupplierRecovery(f.ctx, tx, f.supplier); err != nil {
		t.Fatal(err)
	}
	done := make(chan resp, 1)
	go func() {
		done <- f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":10000000}`, &f.fin, 0, dv(did))
	}()
	select {
	case r := <-done:
		t.Fatalf("did not wait for the supplier lock: %d %s", r.Code, r.Body)
	case <-time.After(300 * time.Millisecond):
	}
	_ = tx.Rollback(context.Background())
	select {
	case r := <-done:
		if r.Code != 200 {
			t.Fatalf("offset %d %s", r.Code, r.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("offset stuck")
	}
	f.invariantsOK()
}
