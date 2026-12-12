package settlement

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 卖家侧调账（wallet 复核通过时调 Ledger.Adjust）：pending、payable 生成 type = adjustment 的结算明细，经对账单结算。

func (k *kit) adjust(seller int64, account int16, amount int64) (int64, error) {
	k.t.Helper()
	var id int64
	err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		var err error
		id, err = (Ledger{}).Adjust(k.ctx, tx, seller, account, amount, enum.RefAdjustment, ids.New(), k.clk.Now())
		return err
	})
	return id, err
}

func TestSellerAdjustPositivePayableGoesThroughStatement(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "adj-s1", true)
	eid, err := k.adjust(seller, enum.SAPayable, 12_340_000)
	if err != nil {
		t.Fatal(err)
	}
	if typ := k.int64(`SELECT type FROM settlement_entries WHERE id = $1`, eid); typ != int64(enum.EntryAdjustment) {
		t.Fatalf("entry type %d", typ)
	}
	if b := k.bal(seller); b.Payable != 12_340_000 || b.Pending != 0 {
		t.Fatalf("balances %+v", b)
	}
	// 随时转可用（未被对账单收录、已转可用）
	if v := k.int64(`SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE seller_id = $1 AND status = $2
		AND statement_id IS NULL AND hold_flags = 0`, seller, enum.EntryReleased); v != 12_340_000 {
		t.Fatalf("released unstated %d", v)
	}
	if free, _ := FreePayable(k.ctx, k.db, seller); free != 12_340_000 {
		t.Fatalf("free %d", free)
	}
	k.invariants()
	// 进 11 月对账单
	k.clk.Set(bj(2026, 12, 2, 3))
	k.generate(Period{2026, 11})
	st := k.statementOf(seller, Period{2026, 11})
	if st.Totals.Adjustment != 12_340_000 || st.Totals.Payable != 12_340_000 {
		t.Fatalf("statement %+v", st.Totals)
	}
	if free, _ := FreePayable(k.ctx, k.db, seller); free != 0 {
		t.Fatalf("free after statement %d", free)
	}
	k.invariants()
}

func TestSellerAdjustPositivePendingReleasesLater(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "adj-s2", true)
	if _, err := k.adjust(seller, enum.SAPending, 5_000_000); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Pending != 5_000_000 || b.Payable != 0 {
		t.Fatalf("balances %+v", b)
	}
	k.release() // 当天不转
	if b := k.bal(seller); b.Pending != 5_000_000 {
		t.Fatalf("released same day %+v", b)
	}
	k.clk.Set(bj(2026, 11, 2, 3))
	if n := k.release(); n != 1 {
		t.Fatalf("released %d", n)
	}
	if b := k.bal(seller); b.Pending != 0 || b.Payable != 5_000_000 {
		t.Fatalf("after release %+v", b)
	}
	k.clk.Set(bj(2026, 12, 2, 3))
	k.generate(Period{2026, 11})
	if st := k.statementOf(seller, Period{2026, 11}); st.Totals.Adjustment != 5_000_000 || st.Totals.Payable != 5_000_000 {
		t.Fatalf("statement %+v", st.Totals)
	}
	k.invariants()
}

// 负数调账不能把 payable 扣到已出对账单的应结金额以下：按 10.6 顺序扣回，不足记 debt；结算申请照常发起。
func TestSellerAdjustNegativeKeepsCommittedPayable(t *testing.T) {
	k := newKit(t)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	if _, err := k.s.RegisterDeposit(k.ctx, Staff{ID: 7, Role: enum.RoleFinance}, seller, "in", 100_000_000, "保证金协议"); err != nil {
		t.Fatal(err)
	}
	before := k.bal(seller)
	if _, err := k.adjust(seller, enum.SAPayable, -50_000_000); err != nil {
		t.Fatal(err)
	}
	b := k.bal(seller)
	if b.Payable < st.Totals.Payable {
		t.Fatalf("payable %d below committed %d", b.Payable, st.Totals.Payable)
	}
	fromPayable, fromDeposit := before.Payable-b.Payable, before.Deposit-b.Deposit
	if fromPayable != st.Totals.Carry || fromDeposit != 50_000_000-fromPayable || b.Debt != 0 {
		t.Fatalf("cascade: before %+v after %+v", before, b)
	}
	k.invariants()
	// 修复前：payable 被直接扣到应结金额以下，这里报「可用收入不足」
	if _, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc}); err != nil {
		t.Fatalf("request after negative adjustment: %v", err)
	}
	k.invariants()
	// 下期对账单：负数调整计入调整，保证金承担的部分加回（不重复扣）
	k.clk.Set(bj(2026, 12, 2, 3))
	k.generate(Period{2026, 11})
	st2 := k.statementOf(seller, Period{2026, 11})
	if st2.Totals.Adjustment != -50_000_000 || st2.Totals.External != fromDeposit {
		t.Fatalf("next statement %+v", st2.Totals)
	}
	k.invariants()

	// 超过 pending + 未占用 payable + deposit 的部分记 debt
	if _, err := k.adjust(seller, enum.SAPending, -60_000_000); err != nil {
		t.Fatal(err)
	}
	if b2 := k.bal(seller); b2.Deposit != 0 || b2.Debt != 60_000_000-b.Deposit {
		t.Fatalf("to debt %+v (deposit before %d)", b2, b.Deposit)
	}
	k.invariants()
}

func TestSellerAdjustDebtAndDepositDirect(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "adj-s3", true)
	if _, err := k.adjust(seller, enum.SADebt, -1); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("debt below zero: %v", err)
	}
	if _, err := k.adjust(seller, enum.SADeposit, -1); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("deposit below zero: %v", err)
	}
	if _, err := k.adjust(seller, enum.SADebt, 3_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := k.adjust(seller, enum.SADeposit, 7_000_000); err != nil {
		t.Fatal(err)
	}
	if b := k.bal(seller); b.Debt != 3_000_000 || b.Deposit != 7_000_000 {
		t.Fatalf("balances %+v", b)
	}
	if n := k.int64(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1`, seller); n != 0 {
		t.Fatalf("debt/deposit adjustments should not create entries: %d", n)
	}
	k.invariants()
}
