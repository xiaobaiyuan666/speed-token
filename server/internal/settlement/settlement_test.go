package settlement

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// ---- 纯函数 ----

func TestComputeStatementFormula(t *testing.T) {
	// 应结 = 成交额 − 服务费（逐笔 − 冲正退回）+ 探针 − 冲正扣减 + 调整 − 已转入 + 上期尾差，向下取到分
	items := []StmtItem{
		{Type: enum.EntryDeal, Gross: 100_123_457, Fee: 8_009_877, Income: 92_113_580},
		{Type: enum.EntryDeal, Gross: 50_000_001, Fee: 4_000_000, Income: 46_000_001},
		{Type: enum.EntryReversal, OrigType: enum.EntryDeal, Gross: -10_000_000, Fee: -800_000, Income: -9_200_000},
		{Type: enum.EntryProbe, Gross: 1_234, Income: 1_234},
		{Type: enum.EntryRebate, Gross: 0, Fee: -5_000, Income: 5_000},
	}
	tt := Compute(items, 3_000_000, 3_120, 0)
	if tt.Gross != 150_123_458 || tt.Fee != 8_009_877+4_000_000-800_000 || tt.Reversal != 10_000_000 || tt.Probe != 1_234 || tt.Adjustment != 5_000 {
		t.Fatalf("totals %+v", tt)
	}
	sub := tt.Gross - tt.Fee + tt.Probe - tt.Reversal + tt.Adjustment - 3_000_000 + 3_120
	if tt.Payable+tt.Carry != sub || tt.Payable%10_000 != 0 || tt.Carry >= 10_000 || tt.Carry < 0 {
		t.Fatalf("payable %d carry %d sub %d", tt.Payable, tt.Carry, sub)
	}
	// 收入口径：应结 = Σ seller_income（含冲正负数）− 已转入 + 上期尾差
	var inc int64
	for _, it := range items {
		inc += it.Income
	}
	if sub != inc-3_000_000+3_120 {
		t.Fatalf("subtotal %d != income sum %d", sub, inc-3_000_000+3_120)
	}
}

func TestComputeNegativeAndDebt(t *testing.T) {
	neg := Compute([]StmtItem{{Type: enum.EntryReversal, OrigType: enum.EntryDeal, Gross: -50_000_000, Fee: -4_000_000, Income: -46_000_000}}, 0, 5_000, 0)
	if neg.Payable != 0 || neg.Carry != 0 || neg.Deficit != 46_000_000-5_000 {
		t.Fatalf("negative statement: %+v", neg)
	}
	off := Compute([]StmtItem{{Type: enum.EntryDeal, Gross: 100_000_000, Fee: 8_000_000, Income: 92_000_000}}, 0, 0, 30_000_000)
	if off.DebtOffset != 30_000_000 || off.Payable != 62_000_000 || off.Deficit != 0 {
		t.Fatalf("debt offset: %+v", off)
	}
	// 冲正由保证金或欠款承担的部分加回
	ext := Compute([]StmtItem{{Type: enum.EntryReversal, OrigType: enum.EntryDeal, Gross: -10_000_000, Fee: -800_000, Income: -9_200_000, External: 9_200_000}}, 0, 0, 0)
	if ext.Payable != 0 || ext.Deficit != 0 {
		t.Fatalf("external add-back: %+v", ext)
	}
}

func TestConcentration(t *testing.T) {
	sh := []buyerShare{{1, 610}, {2, 200}, {3, 190}}
	r := Concentration(sh, nil, 500_000, 800_000, 100)
	if r.MaxBuyerID != 1 || r.MaxPPM != 610_000 || r.Top3PPM != 1_000_000 {
		t.Fatalf("%+v", r)
	}
	if len(r.HitBuyerIDs) != 3 { // 单一买家命中 + 前三名合计命中
		t.Fatalf("hits %v", r.HitBuyerIDs)
	}
	// 金额没过起点：不命中
	if r := Concentration(sh, nil, 500_000, 800_000, 10_000); len(r.HitBuyerIDs) != 0 {
		t.Fatalf("below min amount: %v", r.HitBuyerIDs)
	}
	// 白名单买家不参与排名
	many := []buyerShare{{1, 610}, {2, 100}, {3, 100}, {4, 100}, {5, 90}}
	r = Concentration(many, map[int64]bool{1: true}, 500_000, 800_000, 10)
	if len(r.HitBuyerIDs) != 0 || r.MaxBuyerID != 2 {
		t.Fatalf("whitelist: %+v", r)
	}
	if PPMOf(9_000_000_000_000_000, 9_000_000_000_000_000) != 1_000_000 || PPMOf(1, 3) != 333_333 {
		t.Fatal("ppmOf")
	}
}

func TestSplitRefund(t *testing.T) {
	paid := [3]int64{600, 300, 101}
	got := SplitRefund(500, 1001, paid, [3]int64{}, false)
	if got[0]+got[1]+got[2] != 500 {
		t.Fatalf("sum %v", got)
	}
	for i := range got {
		if got[i] > paid[i] {
			t.Fatalf("over source %v", got)
		}
	}
	rest := SplitRefund(501, 1001, paid, got, true)
	for i := range rest {
		if rest[i]+got[i] != paid[i] {
			t.Fatalf("full refund leaves remainder %v + %v != %v", got, rest, paid)
		}
	}
}

func TestPeriodAndCutoff(t *testing.T) {
	p, err := ParsePeriod("2026-10")
	if err != nil || p.String() != "2026-10" {
		t.Fatal(p, err)
	}
	if !p.EndExclusive().Equal(bj(2026, 11, 1, 0)) || p.LastDay().Day() != 31 {
		t.Fatal(p.EndExclusive(), p.LastDay())
	}
	if PrevMonth(bj(2026, 1, 10, 3)).String() != "2025-12" {
		t.Fatal(PrevMonth(bj(2026, 1, 10, 3)))
	}
	if c := releaseCutoff(bj(2026, 11, 10, 3)); !c.Equal(bj(2026, 11, 10, 0)) {
		t.Fatal(c)
	}
}

// ---- 数据库：对账单金额、尾差、观察期 ----

func TestStatementAmountsAndRoundingCarry(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "h-seller", true)
	buyer := k.user(enum.KYCIndividual, "h-buyer", false)
	e1, _ := k.deal(seller, buyer, 100_123_457, bj(2026, 10, 5, 10))
	e2, _ := k.deal(seller, buyer, 50_000_001, bj(2026, 10, 31, 23))
	k.post()
	if b := k.bal(seller); b.Pending != k.income(e1)+k.income(e2) || b.Payable != 0 {
		t.Fatalf("after post %+v", b)
	}
	// 未释放前部分冲正 e2：随原明细一起转可用
	var rev *Reversal
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		var err error
		rev, err = k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: e2, Amount: 10_000_000, Reason: enum.ReverseDispute, RefundBuyer: true})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rev.Fee != money.DivRoundHalfUp(10_000_000*k.fee(e2), 50_000_001) || rev.Gross != 10_000_000 || rev.Refunded != 10_000_000 {
		t.Fatalf("reversal %+v", rev)
	}
	// 买家按原来源退回
	if v := k.int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, buyer); v != 10_000_000 {
		t.Fatalf("buyer refund %d", v)
	}
	// 观察期：11 月 9 日还没到 e2 的届满日（10-31 23:00 + 8 天 = 11-08 23:00 北京，cutoff = 当天零点）
	k.clk.Set(bj(2026, 11, 8, 12))
	if n := k.release(); n != 1 {
		t.Fatalf("released %d, want only e1", n)
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	if n := k.release(); n != 1 {
		t.Fatalf("released %d, want e2", n)
	}
	want := k.income(e1) + k.income(e2) - rev.Income
	if b := k.bal(seller); b.Pending != 0 || b.Payable != want {
		t.Fatalf("after release %+v want payable %d", b, want)
	}
	p := Period{2026, 10}
	k.generate(p)
	st := k.statementOf(seller, p)
	tt := st.Totals
	if tt.Gross != 150_123_458 || tt.Reversal != 10_000_000 || tt.Fee != k.fee(e1)+k.fee(e2)-rev.Fee {
		t.Fatalf("statement totals %+v", tt)
	}
	// 对账单金额 = 成交额 − 服务费 − 冲正（到分），尾差滚入下期
	if tt.Payable+tt.Carry != tt.Gross-tt.Fee-tt.Reversal || tt.Payable%10_000 != 0 || tt.Carry != want%10_000 {
		t.Fatalf("payable %d carry %d", tt.Payable, tt.Carry)
	}
	if res := k.generate(p); len(res.Created) != 0 {
		t.Fatal("second generate should be idempotent")
	}
	free, _ := FreePayable(k.ctx, k.db, seller)
	if free != tt.Carry {
		t.Fatalf("free payable %d, want carry %d", free, tt.Carry)
	}
	// 下一期：尾差带入
	e3, _ := k.deal(seller, buyer, 20_000_003, bj(2026, 11, 20, 9))
	k.post()
	k.clk.Set(bj(2026, 12, 10, 3))
	k.release()
	k.generate(Period{2026, 11})
	st2 := k.statementOf(seller, Period{2026, 11})
	if st2.Totals.CarryIn != tt.Carry || st2.Totals.Payable+st2.Totals.Carry != k.income(e3)+tt.Carry {
		t.Fatalf("next statement %+v", st2.Totals)
	}
	k.invariants()
}

func TestBookedEntryNeedsDailyReconcile(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 1_000_000, bj(2026, 10, 2, 9))
	k.exec(`UPDATE settlement_entries SET status = 1 WHERE id = $1`, e) // booked：未对平
	k.post()
	k.clk.Set(bj(2026, 11, 1, 1))
	if n := k.release(); n != 0 {
		t.Fatal("booked entry without daily reconcile must not release")
	}
	// 日对账已完成且窗口覆盖该明细，但明细仍是 booked（如该 listing 汇总差异超容差、当日不置已对平）：不放行
	k.exec(`INSERT INTO reconcile_runs (id, kind, window_start, window_end, finished_at) VALUES ($1, 2, $2, $3, now())`,
		ids.New(), bj(2026, 10, 1, 0), bj(2026, 10, 3, 0))
	if n := k.release(); n != 0 {
		t.Fatal("booked entry covered by a finished daily reconcile must still not release")
	}
	// 日对账显式置 reconciled 后才放行
	k.exec(`UPDATE settlement_entries SET status = 2 WHERE id = $1`, e)
	if n := k.release(); n != 1 {
		t.Fatal("reconciled entry should release")
	}
}

// ---- 冲正按 10.6 顺序扣回 ----

func TestReversalCascadeOrder(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	// A：10 月成交，已转可用并被 10 月对账单收录（已占用）
	a, _ := k.deal(seller, buyer, 100_000_000, bj(2026, 10, 2, 10))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	stA := k.statementOf(seller, Period{2026, 10})
	// C：11 月成交、已转可用、未出单（未占用的可用）；B：未到期（pending）
	c, _ := k.deal(seller, buyer, 40_000_000, bj(2026, 11, 1, 1))
	b, _ := k.deal(seller, buyer, 30_000_000, bj(2026, 11, 9, 12))
	k.post()
	k.release()
	if _, err := k.s.RegisterDeposit(k.ctx, Staff{ID: 9, Role: enum.RoleFinance}, seller, "in", 20_000_000, "保证金"); err != nil {
		t.Fatal(err)
	}
	before := k.bal(seller)
	if before.Pending != k.income(b) || before.Payable != stA.Totals.Payable+stA.Totals.Carry+k.income(c) || before.Deposit != 20_000_000 {
		t.Fatalf("setup %+v", before)
	}
	// 全额冲正 A：pending(B) → 未占用 payable(C) → deposit → debt；已被对账单占用的 A 不动
	var rev *Reversal
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		var err error
		rev, err = k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: a, Reason: enum.ReverseFinanceVoid, RefundBuyer: true})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var sp Split
	if err := k.db.QueryRow(k.ctx, `SELECT from_pending, from_payable, from_deposit, to_debt FROM settlement_reversal_splits WHERE entry_id = $1`,
		rev.EntryID).Scan(&sp.FromPending, &sp.FromPayable, &sp.FromDeposit, &sp.ToDebt); err != nil {
		t.Fatal(err)
	}
	ra := -k.income(rev.EntryID)
	free := k.income(c) + stA.Totals.Carry
	wantDebt := ra - k.income(b) - free - 20_000_000
	if sp.FromPending != k.income(b) || sp.FromPayable != free || sp.FromDeposit != 20_000_000 || sp.ToDebt != wantDebt {
		t.Fatalf("split %+v (reversal %d, b %d, free %d)", sp, ra, k.income(b), free)
	}
	after := k.bal(seller)
	if after.Pending != 0 || after.Deposit != 0 || after.Debt != wantDebt || after.Payable != stA.Totals.Payable {
		t.Fatalf("after %+v", after)
	}
	if k.int64(`SELECT status FROM settlement_entries WHERE id = $1`, a) != int64(enum.EntryReversed) {
		t.Fatal("original should be reversed")
	}
	if _, err := RemainingReversible(k.ctx, k.db, a); err != nil {
		t.Fatal(err)
	}
	// 再冲正同一明细被拒（库里触发器 + 应用层）
	err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: a, Amount: 1, Reason: enum.ReverseOther})
		return err
	})
	if !errors.Is(err, ErrAlreadyReversed) {
		t.Fatalf("want ErrAlreadyReversed, got %v", err)
	}
	// 11 月对账单：C + 冲正 A；扣回中由保证金、欠款承担的部分加回，避免与欠款抵扣重复
	k.clk.Set(bj(2026, 12, 10, 3))
	k.release()
	k.generate(Period{2026, 11})
	st := k.statementOf(seller, Period{2026, 11})
	if st.Totals.External != 20_000_000+wantDebt {
		t.Fatalf("external %d", st.Totals.External)
	}
	// 小计 = B + C − A + (deposit+debt) + carry = B + C − (B + free + deposit + debt) + deposit + debt + carry = 0
	if st.Totals.Payable != 0 || st.Totals.Deficit != 0 || st.Totals.DebtOffset != 0 {
		t.Fatalf("nov statement %+v", st.Totals)
	}
	final := k.bal(seller)
	if final.Debt != wantDebt || final.Payable != stA.Totals.Payable {
		t.Fatalf("final %+v", final)
	}
	k.invariants()
	// 下一期成交先抵扣欠款
	k.deal(seller, buyer, 200_000_000, bj(2026, 12, 1, 1))
	k.post()
	k.clk.Set(bj(2027, 1, 10, 3))
	k.release()
	k.generate(Period{2026, 12})
	st3 := k.statementOf(seller, Period{2026, 12})
	if st3.Totals.DebtOffset != wantDebt || k.bal(seller).Debt != 0 {
		t.Fatalf("debt offset %+v", st3.Totals)
	}
	k.invariants()
}

func TestReversalAfterTransferGoesToDebt(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCIndividual, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 10_000_000, bj(2026, 10, 2, 10))
	k.post()
	k.clk.Set(bj(2026, 10, 20, 3))
	k.release()
	inc := k.income(e)
	// 随时转（wallet 的路径：Lock → Move payable → transferred），金额落在 income_transfers
	tid := ids.New()
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		b, err := Ledger{}.Lock(k.ctx, tx, seller)
		if err != nil || b.Payable != inc {
			t.Fatalf("lock %+v %v", b, err)
		}
		if _, err := (Ledger{}).Move(k.ctx, tx, seller, enum.SAPayable, enum.SATransferred, inc, enum.SLTransfer, enum.RefIncomeTransfer, tid); err != nil {
			return err
		}
		_, err = tx.Exec(k.ctx, `INSERT INTO income_transfers (id, transfer_no, user_id, mode, amount, status, idempotency_key, completed_at)
			VALUES ($1, 'IT1', $2, 1, $3, 1, 'k1', now())`, tid, seller, inc)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: e, Reason: enum.ReverseRelatedParty, RefundBuyer: true})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Debt != inc || b.Transferred != inc {
		t.Fatalf("transferred income reversed should become debt: %+v", b)
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	if st.Totals.Transferred != inc || st.Totals.Payable != 0 || st.Totals.Deficit != 0 {
		t.Fatalf("statement %+v", st.Totals)
	}
	if k.int64(`SELECT absorbed_statement_id FROM income_transfers WHERE id = $1`, tid) != st.ID {
		t.Fatal("transfer should be absorbed by the statement")
	}
	if k.bal(seller).Debt != inc {
		t.Fatal("debt must not double count")
	}
	k.invariants()
}

// ---- 关联交易命中不结算 ----

func TestRelatedPartyBlocksLockAndIsExcluded(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "same-id", true)
	related := k.user(enum.KYCIndividual, "same-id-2", false)
	other := k.user(enum.KYCIndividual, "other", false)
	// 法人 = 买家本人：企业卖家的法人哈希等于买家的证件号哈希
	k.exec(`UPDATE identity_verifications SET legal_person_hash = 'same-id-2' WHERE user_id = $1`, seller)
	eRel, _ := k.deal(seller, related, 30_000_000, bj(2026, 10, 3, 1))
	eOk, _ := k.deal(seller, other, 50_000_000, bj(2026, 10, 3, 2))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		t.Fatal(err)
	}
	_, err := k.s.Lock(k.ctx, 7, st.ID)
	var lb *LockBlocked
	if !errors.As(err, &lb) {
		t.Fatalf("lock should be blocked by related party, got %v", err)
	}
	// 命中的明细已暂挂（提交了）并退回 pending
	if k.int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, eRel)&int64(enum.HoldRelatedParty) == 0 {
		t.Fatal("related entry should be held")
	}
	if k.int64(`SELECT count(*) FROM related_party_links WHERE seller_id = $1 AND buyer_id = $2 AND signal = $3`, seller, related, enum.RelLegalPerson) != 1 {
		t.Fatal("link not recorded")
	}
	if k.int64(`SELECT count(*) FROM risk_events WHERE rule_code = 'related_party'`) != 1 {
		t.Fatal("risk event not recorded")
	}
	if b := k.bal(seller); b.Pending != k.income(eRel) {
		t.Fatalf("held entry should be back in pending: %+v", b)
	}
	// 剔除并重出：新单只含无关联的成交
	ns, err := k.s.Regenerate(k.ctx, st.ID, "关联交易命中，剔除")
	if err != nil {
		t.Fatal(err)
	}
	if ns.Totals.Gross != 50_000_000 || ns.Totals.Payable+ns.Totals.Carry != k.income(eOk) {
		t.Fatalf("regenerated %+v", ns.Totals)
	}
	if k.int64(`SELECT status FROM statements WHERE id = $1`, st.ID) != int64(enum.StatementVoided) {
		t.Fatal("old statement should be voided")
	}
	if _, err := k.s.Confirm(k.ctx, seller, ns.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.Lock(k.ctx, 7, ns.ID); err != nil {
		t.Fatalf("lock after regenerate: %v", err)
	}
	// 关联明细不进可用、不进对账单
	k.clk.Set(bj(2026, 12, 10, 3))
	k.release()
	k.generate(Period{2026, 11})
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND statement_id IS NULL AND released_at IS NULL`, eRel) != 1 {
		t.Fatal("related entry must stay unsettled")
	}
	k.invariants()
}

func TestConcentrationBlocksUntilReviewed(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false) // 多人模式：发起与复核分两步
	k.exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	k.deal(seller, big, 90_000_000, bj(2026, 10, 3, 1))
	k.deal(seller, small, 10_000_000, bj(2026, 10, 3, 2))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	_, _ = k.s.Confirm(k.ctx, seller, st.ID)
	var lb *LockBlocked
	if _, err := k.s.Lock(k.ctx, 7, st.ID); !errors.As(err, &lb) {
		t.Fatalf("want concentration block, got %v", err)
	}
	fin, sup := Staff{ID: 7, Role: enum.RoleFinance}, Staff{ID: 8, Role: enum.RoleSuper}
	if _, err := k.s.RequestConcentrationReview(k.ctx, fin, st.ID, "pass", "长期大客户，已核实", big); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ReviewConcentration(k.ctx, Staff{ID: 7, Role: enum.RoleSuper}, st.ID, Decision{Decision: "approve"}); err == nil {
		t.Fatal("applicant must not review own request")
	}
	if _, err := k.s.ReviewConcentration(k.ctx, sup, st.ID, Decision{Decision: "approve", Note: "同意"}); err != nil {
		t.Fatal(err)
	}
	locked, err := k.s.Lock(k.ctx, 7, st.ID)
	if err != nil {
		t.Fatalf("lock after review: %v", err)
	}
	if locked.Status != enum.StatementLocked || locked.Totals.Payable == 0 {
		t.Fatalf("%+v", locked)
	}
	if k.int64(`SELECT count(*) FROM concentration_whitelist WHERE seller_id = $1 AND buyer_id = $2`, seller, big) != 1 {
		t.Fatal("whitelist pair not written")
	}
	if b := k.bal(seller); b.Payable != locked.Totals.Payable+locked.Totals.Carry {
		t.Fatalf("payable %+v", b)
	}
	k.invariants()
}

// ---- 结算申请 ----

func (k *kit) lockedStatement(kycType int16, gross int64) (seller, buyer int64, st *Statement) {
	k.t.Helper()
	seller = k.user(kycType, "s"+ids.Encode(ids.New()), true)
	buyer = k.user(enum.KYCIndividual, "b"+ids.Encode(ids.New()), false)
	k.deal(seller, buyer, gross, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if _, err := k.s.Generate(k.ctx, Period{2026, 10}, seller); err != nil {
		k.t.Fatal(err)
	}
	st = k.statementOf(seller, Period{2026, 10})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		k.t.Fatal(err)
	}
	st, err := k.s.Lock(k.ctx, 7, st.ID)
	if err != nil {
		k.t.Fatal(err)
	}
	return seller, buyer, st
}

func (k *kit) payout(seller int64, kind int16, verified bool) int64 {
	k.t.Helper()
	name := k.name(seller)
	no := "6222020000001234"
	acc, err := k.s.CreatePayoutAccount(k.ctx, seller, PayoutInput{HolderName: &name, AccountNo: &no, BankName: ptr("招商银行"), AccountKind: &kind})
	if err != nil {
		k.t.Fatal(err)
	}
	id, _ := ids.Parse(ids.PayoutAccount, acc.ID)
	// 保存后按实名户名比对自动验证；要「待验证」的用例退回待验证，要「已验证」的照旧走财务人工核验（可重复用）
	k.exec(`UPDATE payout_accounts SET status = $2, verified_at = NULL, verified_by = NULL, verify_method = NULL, verify_note = NULL WHERE id = $1`, id, enum.PayoutPending)
	if verified {
		if _, err := k.s.AdminVerifyPayout(k.ctx, Staff{ID: 7, Role: enum.RoleFinance}, id, "verified", "voucher", ""); err != nil {
			k.t.Fatal(err)
		}
		k.exec(`UPDATE payout_accounts SET changed_at = changed_at - interval '4 days' WHERE id = $1`, id)
	}
	return id
}

func ptr[T any](v T) *T { return &v }

// singleAdmin 设单管理员模式（开着时两步操作发起即生效）。迁移默认开，测试库（dbtest）默认关。
func (k *kit) singleAdmin(on bool) {
	k.exec(`INSERT INTO system_settings (key, value) VALUES ('approval_single_admin', to_jsonb($1::boolean)) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, on)
}

// 多人模式（单管理员模式关）：大额首审后停在待复核，等另一名财务复核。
func TestSettlementRequestLifecycle(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_review_threshold'`) // 100 元以上要第二复核
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	fin1, fin2, sup := Staff{ID: 11, Role: enum.RoleFinance}, Staff{ID: 12, Role: enum.RoleFinance}, Staff{ID: 13, Role: enum.RoleSuper}

	// 并发对同一张对账单发起两笔：只能成功一笔
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
		}(i)
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("exactly one request should succeed: %v / %v", errs[0], errs[1])
	}
	var reqID int64
	if err := k.db.QueryRow(k.ctx, `SELECT id FROM settlement_requests WHERE seller_id = $1`, seller).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Requested != st.Totals.Payable || b.Payable != st.Totals.Carry {
		t.Fatalf("after request %+v", b)
	}
	// 未传发票不能审核；状态只能逐步走
	if _, err := k.s.ApproveRequest(k.ctx, fin1, reqID, AdminRequestAction{}); err == nil {
		t.Fatal("approve before invoice should fail")
	}
	k.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, 'inv/a.pdf', 2, 1, $2, 'application/pdf', 1, 'x')`, ids.New(), seller)
	tax := int64(0)
	if _, err := k.s.UploadInvoice(k.ctx, seller, reqID, InvoiceInput{No: "12345678", Date: "2026-10-01", TotalMicros: 10_000, TaxMicros: &tax, FileKeys: []string{"inv/a.pdf"}}); err == nil {
		t.Fatal("invoice amount must equal request amount")
	}
	if _, err := k.s.UploadInvoice(k.ctx, seller, reqID, InvoiceInput{No: "12345678", Date: "2026-10-01", TotalMicros: st.Totals.Payable, TaxMicros: &tax, FileKeys: []string{"inv/a.pdf"}}); err != nil {
		t.Fatal(err)
	}
	r, err := k.s.ApproveRequest(k.ctx, fin1, reqID, AdminRequestAction{Note: "ok"})
	if err != nil || r.Status != enum.SettlementStatus(enum.SettleReviewing) || !r.AwaitingSecond {
		t.Fatalf("first review of big request should stay reviewing: %+v %v", r, err)
	}
	if _, err := k.s.CancelRequest(k.ctx, seller, reqID); err == nil {
		t.Fatal("cannot cancel after first review")
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin1, reqID, AdminRequestAction{}); err == nil {
		t.Fatal("first reviewer cannot second-review")
	}
	if r, err = k.s.ApproveRequest(k.ctx, fin2, reqID, AdminRequestAction{}); err != nil || r.Status != enum.SettlementStatus(enum.SettleApproved) {
		t.Fatalf("second review: %+v %v", r, err)
	}
	if r, err = k.s.MarkFailed(k.ctx, fin1, reqID, "账户信息有误"); err != nil || r.Status != enum.SettlementStatus(enum.SettleFailed) {
		t.Fatal(err)
	}
	if r, err = k.s.RetryRequest(k.ctx, sup, reqID, AdminRequestAction{}); err != nil || r.Status != enum.SettlementStatus(enum.SettleApproved) {
		t.Fatal(err)
	}
	if _, err := k.s.MarkPaid(k.ctx, fin1, reqID, AdminRequestAction{BankSerial: "B1"}); err == nil {
		t.Fatal("mark-paid requires voucher and date")
	}
	if r, err = k.s.MarkPaid(k.ctx, fin1, reqID, AdminRequestAction{BankSerial: "B1", PaidOn: "2026-11-12", VoucherKey: "pay/v.pdf"}); err != nil || r.Status != enum.SettlementStatus(enum.SettleDone) {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Requested != 0 || b.Settled != st.Totals.Payable {
		t.Fatalf("after paid %+v", b)
	}
	if k.int64(`SELECT status FROM statements WHERE id = $1`, st.ID) != int64(enum.StatementPaid) {
		t.Fatal("statement should be paid")
	}
	if err := k.s.DisablePayoutAccount(k.ctx, seller, acc); err != nil {
		t.Fatalf("disable after done: %v", err)
	}
	k.invariants()
}

func TestSettlementRequestGuards(t *testing.T) {
	k := newKit(t)
	// 个人卖家：individual_settlement_enabled=false → 403 individual_settlement_disabled
	ind, _, stInd := k.lockedStatement(enum.KYCIndividual, 300_000_000)
	accInd := k.payout(ind, enum.AccountPersonal, true)
	_, err := k.s.CreateRequest(k.ctx, ind, CreateRequestInput{StatementIDs: []int64{stInd.ID}, PayoutAccountID: accInd})
	if code := errCode(err); code != "individual_settlement_disabled" {
		t.Fatalf("individual seller: %v", err)
	}
	// 企业卖家：冷却期、低于最低金额、取消回到可用、有进行中的申请时停用账户 409
	ent, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(ent, enum.AccountCorporate, true)
	k.exec(`UPDATE payout_accounts SET changed_at = $2 WHERE id = $1`, acc, k.clk.Now())
	if _, err := k.s.CreateRequest(k.ctx, ent, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc}); errCode(err) != "conflict" {
		t.Fatalf("cooldown: %v", err)
	}
	k.exec(`UPDATE payout_accounts SET changed_at = $2 WHERE id = $1`, acc, k.clk.Now().AddDate(0, 0, -4))
	k.exec(`UPDATE system_settings SET value = '900000000' WHERE key = 'settle_min'`)
	k.s.Settings.Invalidate()
	if _, err := k.s.CreateRequest(k.ctx, ent, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc}); errCode(err) != "conflict" {
		t.Fatalf("below settle_min: %v", err)
	}
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_min'`)
	k.s.Settings.Invalidate()
	r, err := k.s.CreateRequest(k.ctx, ent, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := ids.Parse(ids.SettlementRequest, r.ID)
	if err := k.s.DisablePayoutAccount(k.ctx, ent, acc); errCode(err) != "conflict" {
		t.Fatalf("disable in use: %v", err)
	}
	if _, err := k.s.CancelRequest(k.ctx, ent, rid); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(ent); b.Requested != 0 || b.Payable != st.Totals.Payable+st.Totals.Carry {
		t.Fatalf("cancel should return to payable %+v", b)
	}
	// 整单转入余额（wallet 路径）：对账单置 PAID
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		if err := (Ledger{}).MarkStatementTransferred(k.ctx, tx, st.ID); err != nil {
			return err
		}
		_, err := (Ledger{}).Move(k.ctx, tx, ent, enum.SAPayable, enum.SATransferred, st.Totals.Payable, enum.SLTransfer, enum.RefIncomeTransfer, ids.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.CreateRequest(k.ctx, ent, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc}); errCode(err) != "conflict" {
		t.Fatalf("paid statement cannot be requested: %v", err)
	}
	k.invariants()
}

func errCode(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return string(he.Code)
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- 暂挂、复核、并发过账 ----

func TestEntryActionsNeedSuperReview(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false) // 多人模式：发起与复核分两步
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 10_000_000, bj(2026, 10, 3, 1))
	k.post()
	fin, sup := Staff{ID: 21, Role: enum.RoleFinance}, Staff{ID: 22, Role: enum.RoleSuper}
	if _, err := k.s.RequestEntryAction(k.ctx, fin, e, ActionHold, enum.HoldInvestigation, "认定程序"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.RequestEntryAction(k.ctx, fin, e, ActionVoid, 0, "x"); errCode(err) != "conflict" {
		t.Fatal("only one pending action per entry")
	}
	if k.int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e) != 0 {
		t.Fatal("request alone must not change entry")
	}
	if _, err := k.s.ReviewEntryAction(k.ctx, fin, e, ActionHold, Decision{Decision: "approve"}); errCode(err) != "forbidden" {
		t.Fatal("finance cannot review")
	}
	if _, err := k.s.ReviewEntryAction(k.ctx, sup, e, ActionHold, Decision{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	if k.release() != 0 {
		t.Fatal("held entry must not release")
	}
	if _, err := k.s.RequestEntryAction(k.ctx, fin, e, ActionReleaseHold, enum.HoldInvestigation, "结论：无问题"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ReviewEntryAction(k.ctx, sup, e, ActionReleaseHold, Decision{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Payable != k.income(e) {
		t.Fatalf("release-hold should release immediately: %+v", b)
	}
	// 判定不结算：全额冲正 + 原路退回
	if _, err := k.s.RequestEntryAction(k.ctx, fin, e, ActionVoid, 0, "判定不结算"); err != nil {
		t.Fatal(err)
	}
	a, err := k.s.ReviewEntryAction(k.ctx, sup, e, ActionVoid, Decision{Decision: "approve"})
	if err != nil || a.Reversal == nil || !a.Reversal.Full || a.Reversal.Refunded != 10_000_000 {
		t.Fatalf("void: %+v %v", a, err)
	}
	if b := k.bal(seller); b.Payable != 0 {
		t.Fatalf("void should claw back payable: %+v", b)
	}
	k.invariants()
}

func TestConcurrentPostingIsSingleCounted(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	var want int64
	for i := 0; i < 40; i++ {
		e, _ := k.deal(seller, buyer, int64(1_000_000+i), bj(2026, 10, 3, 1).Add(time.Duration(i)*time.Minute))
		want += k.income(e)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, err := k.s.PostPending(k.ctx, 7)
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if b := k.bal(seller); b.Pending != want {
		t.Fatalf("pending %d want %d", b.Pending, want)
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	var wg2 sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg2.Add(1)
		go func() { defer wg2.Done(); _, _ = k.s.ReleaseDue(k.ctx, 5) }()
	}
	wg2.Wait()
	for k.release() > 0 {
	}
	if b := k.bal(seller); b.Payable != want || b.Pending != 0 {
		t.Fatalf("after concurrent release %+v", b)
	}
	if err := k.s.PostPlatformAccounts(k.ctx); err != nil {
		t.Fatal(err)
	}
	k.invariants()
}

func TestRebateAndDeposit(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false) // 多人模式：发起与复核分两步
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 100_000_000, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	// 费率规则在出单之后才加：出单时系统不自动生成返还，这里测财务手动发起的路径
	k.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, 30000, '2026-01-01', 2)
		ON CONFLICT DO NOTHING`, ids.New())
	fin, sup := Staff{ID: 31, Role: enum.RoleFinance}, Staff{ID: 32, Role: enum.RoleSuper}
	rb, err := k.s.RequestRebate(k.ctx, fin, seller, Period{2026, 10}, 0, "新卖家激励")
	if err != nil {
		t.Fatal(err)
	}
	wantRebate := k.fee(e) - 3_000_000 // (8% − 3%) × 100 元
	if rb.RebateMicros != wantRebate {
		t.Fatalf("rebate %d want %d", rb.RebateMicros, wantRebate)
	}
	rid, _ := ids.Parse(ids.FeeRebate, rb.ID)
	if _, err := k.s.ReviewRebate(k.ctx, sup, rid, Decision{Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	st := k.statementOf(seller, Period{2026, 10})
	if st.Totals.Adjustment != wantRebate || st.Totals.Payable+st.Totals.Carry != k.income(e)+wantRebate {
		t.Fatalf("rebate should be in regenerated statement %+v", st.Totals)
	}
	if _, err := k.s.RegisterDeposit(k.ctx, fin, seller, "out", 10_000, "退还"); errCode(err) != "conflict" {
		t.Fatal("deposit out beyond balance")
	}
	k.invariants()
}

// 锁定前关联交易命中，命中明细退回 pending、原单等「剔除并重出」期间，payable 比原单金额少是正常状态，
// 不变量 payable_covers_statements 不报（开发库旧账号就是这样：e2e 一次失败运行里锁定被关联交易拦下后没有重出）。
// 真的少了（payable 被改小、不是暂挂退回的）照样报。
func TestInvariantPayableCoversStatementsWithHolds(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "inv-id", true)
	related := k.user(enum.KYCIndividual, "inv-id-2", false)
	other := k.user(enum.KYCIndividual, "inv-other", false)
	k.exec(`UPDATE identity_verifications SET legal_person_hash = 'inv-id-2' WHERE user_id = $1`, seller)
	k.deal(seller, related, 30_000_000, bj(2026, 10, 3, 1))
	k.deal(seller, related, 7_777_777, bj(2026, 10, 4, 1))
	k.deal(seller, other, 50_000_000, bj(2026, 10, 3, 2))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		t.Fatal(err)
	}
	var lb *LockBlocked
	if _, err := k.s.Lock(k.ctx, 7, st.ID); !errors.As(err, &lb) {
		t.Fatalf("lock should be blocked by related party, got %v", err)
	}
	used, err := committed(k.ctx, k.db, seller)
	if err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Payable >= used {
		t.Fatalf("precondition: payable %d should be below the original statement %d after the hold", b.Payable, used)
	}
	k.invariants()
	// 真少了：从 payable 挪走 1 分钱（不是暂挂退回），照样报
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		bk, err := openBook(k.ctx, tx, seller)
		if err != nil {
			return err
		}
		return bk.move(k.ctx, enum.SAPayable, enum.SAPending, 10_000, enum.SLRelease, enum.RefPostBatch, ids.New())
	}); err != nil {
		t.Fatal(err)
	}
	v, err := k.s.CheckInvariants(k.ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range v {
		if x.Check == "payable_covers_statements" {
			found = true
		} else {
			t.Errorf("unexpected violation %+v", x)
		}
	}
	if !found {
		t.Fatalf("real shortfall must still be flagged: %+v", v)
	}
	// st_settlement_invariant_violations_total 按不一致项数累加
	before := testutil.ToFloat64(invariantViolations)
	if err := k.s.RunInvariants(k.ctx); err == nil {
		t.Fatal("RunInvariants should fail on violations")
	}
	if d := testutil.ToFloat64(invariantViolations) - before; d != float64(len(v)) {
		t.Fatalf("violation counter delta %v, want %d", d, len(v))
	}
}

// 关联交易命中被暂挂后再被确认、全额冲正（risk.reversePair），冲正行不进原单，cascade 从 pending 扣回，payable 仍比原单少；
// 之后 ReleaseDue 以 0 元「转可用」已冲正的明细。两个时刻不变量都不能报（原写法排除已冲正明细，这里会误报）。
// 另一条部分冲正后解除暂挂、按剩余转可用，同样不报；真少了 1 分钱照样报。
func TestInvariantPayableCoversStatementsHeldThenReversed(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "inv-rev", true)
	related := k.user(enum.KYCIndividual, "inv-rev-2", false)
	other := k.user(enum.KYCIndividual, "inv-rev-other", false)
	k.exec(`UPDATE identity_verifications SET legal_person_hash = 'inv-rev-2' WHERE user_id = $1`, seller)
	full, _ := k.deal(seller, related, 30_000_000, bj(2026, 10, 3, 1))
	part, _ := k.deal(seller, related, 7_777_777, bj(2026, 10, 4, 1))
	k.deal(seller, other, 50_000_000, bj(2026, 10, 3, 2))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	st := k.statementOf(seller, Period{2026, 10})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		t.Fatal(err)
	}
	var lb *LockBlocked
	if _, err := k.s.Lock(k.ctx, 7, st.ID); !errors.As(err, &lb) {
		t.Fatalf("lock should be blocked by related party, got %v", err)
	}
	for _, id := range []int64{full, part} {
		if k.int64(`SELECT hold_flags & $2 FROM settlement_entries WHERE id = $1`, id, enum.HoldRelatedParty) == 0 {
			t.Fatalf("precondition: entry %d should be held after the blocked lock", id)
		}
	}
	k.invariants()
	payableHeld := k.bal(seller).Payable
	// 关联关系确认：full 全额冲正、part 冲正一部分（不经暂挂解除，与 reversePair、争议全额退款同一路径）
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		if _, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: full, Reason: enum.ReverseRelatedParty}); err != nil {
			return err
		}
		_, err := k.s.CreateReversal(k.ctx, tx, ReversalInput{EntryID: part, Amount: 3_000_000, Reason: enum.ReverseOther})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Payable != payableHeld {
		t.Fatalf("precondition: reversals of held entries should come out of pending, payable %d → %d", payableHeld, b.Payable)
	}
	if n := k.int64(`SELECT count(*) FROM settlement_entries WHERE reverses_entry_id = ANY($1) AND statement_id IS NULL`, []int64{full, part}); n != 2 {
		t.Fatalf("precondition: reversals should stay out of the statement, got %d", n)
	}
	k.invariants()
	// 已冲正的明细被 ReleaseDue 以 0 元转可用（released_at 有值、仍带暂挂标记）
	k.release()
	if n := k.int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND released_at IS NOT NULL AND released_amount = 0 AND status = 4`, full); n != 1 {
		t.Fatal("precondition: the reversed held entry should be released with 0")
	}
	k.invariants()
	// part 解除暂挂，按扣掉冲正后的剩余转可用（released_amount < seller_income）
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		_, err := k.s.ReleaseHold(k.ctx, tx, part, enum.HoldRelatedParty)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := k.int64(`SELECT count(*) FROM settlement_entries WHERE id = $1 AND released_at IS NOT NULL AND hold_flags = 0 AND released_amount < seller_income`, part); n != 1 {
		t.Fatal("precondition: part should be released net of its reversal")
	}
	k.invariants()
	// 真少了照样报
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		bk, err := openBook(k.ctx, tx, seller)
		if err != nil {
			return err
		}
		used, err := committedNetOfHolds(k.ctx, tx, seller)
		if err != nil {
			return err
		}
		return bk.move(k.ctx, enum.SAPayable, enum.SAPending, bk.bal.Payable-used+1, enum.SLRelease, enum.RefPostBatch, ids.New())
	}); err != nil {
		t.Fatal(err)
	}
	v, err := k.s.CheckInvariants(k.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 1 || v[0].Check != "payable_covers_statements" {
		t.Fatalf("real shortfall must still be flagged (and only it): %+v", v)
	}
}

// 审查修正：结算申请与平台采购两边互查发票号码——财务在采购对账单上手工登记过的号码（只写 po_statements），结算申请不能再用；
// 反过来结算申请在用的号码，SellerInvoiceTaken 能查到（采购侧 invoiceTaken 调它）。号码不分大小写。
func TestInvoiceNoCrossCheckWithProcurement(t *testing.T) {
	k := newKit(t)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	reqID, _ := ids.Parse(ids.SettlementRequest, r.ID)
	k.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, 'inv/x.pdf', 2, 1, $2, 'application/pdf', 1, 'x')`, ids.New(), seller)
	po := ids.New()
	k.exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, payment_terms, valid_from, valid_to, created_by) VALUES ($1::bigint, 'PO-X-'||$1::text, $2, 3, now(), now() + interval '30 day', 1)`, po, seller)
	k.exec(`INSERT INTO po_statements (id, statement_no, po_id, supplier_id, period_start, period_end, status, confirm_deadline, invoice_no)
		VALUES ($1::bigint, 'PS-X-'||$1::text, $2, $3, '2026-10-01', '2026-11-01', $4, now(), 'ab778899')`, ids.New(), po, seller, enum.POStmtInvoiced)
	tax := int64(0)
	in := InvoiceInput{No: "AB778899", Date: "2026-10-01", TotalMicros: st.Totals.Payable, TaxMicros: &tax, FileKeys: []string{"inv/x.pdf"}}
	if _, err := k.s.UploadInvoice(k.ctx, seller, reqID, in); errCode(err) != "conflict" {
		t.Fatalf("number registered on po statement must be rejected: %v", err)
	}
	in.No = "AB778800"
	if _, err := k.s.UploadInvoice(k.ctx, seller, reqID, in); err != nil {
		t.Fatal(err)
	}
	ref, who, found, err := SellerInvoiceTaken(k.ctx, k.db, "ab778800", 0)
	if err != nil || !found || who != seller || ref != r.RequestNo {
		t.Fatalf("seller invoice lookup %s %d %v %v", ref, who, found, err)
	}
}

// 审查修正：发起结算申请锁住卖家余额后整套再查一次。另一事务先锁余额行、挂上认定程序标记再提交，
// 申请在加锁前读到的是旧值，加锁后必须看到新标记并拦下。
func TestCreateRequestRechecksAfterLock(t *testing.T) {
	k := newKit(t)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	tx, err := k.db.Begin(k.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(k.ctx)
	if _, err := (Ledger{}).Lock(k.ctx, tx, seller); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(k.ctx, `UPDATE settlement_entries SET hold_flags = hold_flags | $2 WHERE seller_id = $1`, seller, enum.HoldInvestigation); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond) // 让申请走过加锁前的检查，停在等余额行锁
	if err := tx.Commit(k.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; errCode(err) != "conflict" {
		t.Fatalf("investigation committed while waiting for the lock must block the request: %v", err)
	}
}
