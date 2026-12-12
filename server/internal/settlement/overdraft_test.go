package settlement

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func (k *kit) wallet(user, cashRefundable int64) {
	k.t.Helper()
	k.exec(`INSERT INTO wallets (user_id, cash_refundable) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET cash_refundable = EXCLUDED.cash_refundable`, user, cashRefundable)
}

// walletTx 记一条可退子余额流水（只用来给欠款定起始时刻）。
func (k *kit) walletTx(user, amount, after int64, at time.Time) {
	k.t.Helper()
	k.exec(`INSERT INTO wallet_transactions (id, user_id, ledger, type, amount, balance_after, ref_type, ref_id, created_at)
		VALUES ($1, $2, 1, $3, $4, $5, 1, $6, $7)`, ids.New(), user, enum.WTxConsume, amount, after, ids.New(), at)
}

func (k *kit) overdraftDeal(seller, buyer, gross int64, at time.Time) int64 {
	k.t.Helper()
	e, _ := k.deal(seller, buyer, gross, at)
	k.exec(`UPDATE settlement_entries SET hold_flags = hold_flags | $2, created_at = $3 WHERE id = $1`, e, enum.HoldOverdraft, at)
	return e
}

func (k *kit) held(entryID int64) bool {
	return k.int64(`SELECT hold_flags & $2 FROM settlement_entries WHERE id = $1`, entryID, enum.HoldOverdraft) != 0
}

func (k *kit) badDebt(buyer int64) (sum, rows int64) {
	sum = k.int64(`SELECT COALESCE(sum(amount), 0) FROM platform_ledgers WHERE account_code = $1 AND ref_type = $2 AND ref_id = $3`,
		enum.PABadDebt, enum.RefDebtWriteoff, buyer)
	rows = k.int64(`SELECT count(*) FROM platform_ledgers WHERE account_code = $1 AND ref_type = $2 AND ref_id = $3`,
		enum.PABadDebt, enum.RefDebtWriteoff, buyer)
	return
}

// 买家补足欠款后 overdraft 暂挂按先欠先还解除，解除后照常到期转可用。
func TestOverdraftReleasedWhenDebtRepaid(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e1 := k.overdraftDeal(seller, buyer, 2_000_000, bj(2026, 10, 2, 9))
	e2 := k.overdraftDeal(seller, buyer, 2_000_000, bj(2026, 10, 2, 10))
	e3 := k.overdraftDeal(seller, buyer, 2_000_000, bj(2026, 10, 2, 11))
	k.wallet(buyer, -6_000_000)
	k.post()
	k.clk.Set(bj(2026, 11, 1, 1))
	if n := k.release(); n != 0 {
		t.Fatalf("overdraft entries must not release, got %d", n)
	}
	if r, err := k.s.RunOverdraftRelease(k.ctx); err != nil || r.Released != 0 {
		t.Fatalf("debt fully outstanding: %+v %v", r, err)
	}
	// 补了 3 元：最新两笔（4 元）仍覆盖剩余 3 元欠款，最早一笔解除
	k.wallet(buyer, -3_000_000)
	if err := db.InTx(k.ctx, k.db, func(tx pgx.Tx) error {
		n, err := k.s.ReleaseOverdraft(k.ctx, tx, buyer)
		if err == nil && n != 1 {
			t.Errorf("released %d, want 1", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if k.held(e1) || !k.held(e2) || !k.held(e3) {
		t.Fatalf("partial repay: held e1=%v e2=%v e3=%v", k.held(e1), k.held(e2), k.held(e3))
	}
	if got := k.bal(seller).Payable; got != k.income(e1) {
		t.Fatalf("released entry past release_at should be payable immediately: payable %d want %d", got, k.income(e1))
	}
	// 全部补足：其余解除并转可用
	k.wallet(buyer, 0)
	r, err := k.s.RunOverdraftRelease(k.ctx)
	if err != nil || r.Released != 2 {
		t.Fatalf("full repay: %+v %v", r, err)
	}
	if k.held(e2) || k.held(e3) {
		t.Fatal("all overdraft holds should be released")
	}
	if got, want := k.bal(seller).Payable, k.income(e1)+k.income(e2)+k.income(e3); got != want {
		t.Fatalf("payable %d want %d", got, want)
	}
	if r, err := k.s.RunDebtWriteoff(k.ctx); err != nil || r.BadDebt != 0 || r.Voided != 0 {
		t.Fatalf("no debt, nothing to write off: %+v %v", r, err)
	}
	k.invariants()
}

// 满 debt_writeoff_days：指定挂牌的 overdraft 明细不结算（全额冲正、不退买家），智能路由的欠款核销坏账；补足后坏账冲回。
func TestDebtWriteoffAfterDays(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	now := bj(2027, 2, 20, 12)
	start := now.AddDate(0, 0, -100)
	k.walletTx(buyer, 5_000_000, 5_000_000, start.Add(-time.Hour)) // 欠款前为正
	k.walletTx(buyer, -15_000_000, -10_000_000, start)             // 这一批扣成欠款 10 元
	smart, _ := k.deal(seller, buyer, 11_000_000, start)           // 智能路由：照常结算
	pinned := k.overdraftDeal(seller, buyer, 4_000_000, start)     // 指定挂牌：暂挂
	k.exec(`UPDATE settlement_entries SET created_at = $2 WHERE id = $1`, smart, start)
	k.wallet(buyer, -10_000_000)
	k.post()

	// 未满 90 天：不结算、不核销
	k.clk.Set(start.AddDate(0, 0, 30))
	r, err := k.s.RunDebtWriteoff(k.ctx)
	if err != nil || r.Voided != 0 || r.BadDebt != 0 || r.Released != 0 {
		t.Fatalf("before writeoff days: %+v %v", r, err)
	}

	k.clk.Set(now)
	r, err = k.s.RunDebtWriteoff(k.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.Voided != 1 || r.BadDebt != 6_000_000 {
		t.Fatalf("writeoff: %+v (want voided 1, bad debt = 10 − 4 = 6 元)", r)
	}
	if st := k.int64(`SELECT status FROM settlement_entries WHERE id = $1`, pinned); st != int64(enum.EntryReversed) {
		t.Fatalf("pinned overdraft entry status %d, want reversed", st)
	}
	if rem := k.int64(`SELECT gross_amount + COALESCE((SELECT sum(gross_amount) FROM settlement_entries WHERE reverses_entry_id = $1), 0)
		FROM settlement_entries WHERE id = $1`, pinned); rem != 0 {
		t.Fatalf("pinned entry remaining %d, want fully reversed", rem)
	}
	if rr := k.int64(`SELECT reversal_reason FROM settlement_entries WHERE reverses_entry_id = $1 AND type = 3`, pinned); rr != int64(enum.ReverseOverdraft) {
		t.Fatalf("reversal_reason %d, want overdraft_unpaid", rr)
	}
	// 不退买家：欠款仍在
	if cr := k.int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, buyer); cr != -10_000_000 {
		t.Fatalf("buyer wallet changed: %d", cr)
	}
	if k.int64(`SELECT count(*) FROM wallet_transactions WHERE user_id = $1 AND type = $2`, buyer, enum.WTxVoidReturn) != 0 {
		t.Fatal("not-settled overdraft must not refund buyer")
	}
	// 智能路由的明细不受影响
	if st := k.int64(`SELECT status FROM settlement_entries WHERE id = $1`, smart); st == int64(enum.EntryReversed) {
		t.Fatal("smart routing entry must still settle")
	}
	// 重跑幂等
	if r, err := k.s.RunDebtWriteoff(k.ctx); err != nil || r.BadDebt != 0 || r.Voided != 0 {
		t.Fatalf("rerun: %+v %v", r, err)
	}
	if sum, n := k.badDebt(buyer); sum != 6_000_000 || n != 1 {
		t.Fatalf("bad debt sum %d rows %d", sum, n)
	}

	// 买家补足：坏账按差额冲回（只追加）
	k.wallet(buyer, 0)
	k.walletTx(buyer, 10_000_000, 0, now.Add(time.Hour))
	if r, err := k.s.RunDebtWriteoff(k.ctx); err != nil || r.BadDebt != -6_000_000 {
		t.Fatalf("recovery: %+v %v", r, err)
	}
	if sum, n := k.badDebt(buyer); sum != 0 || n != 2 {
		t.Fatalf("after recovery bad debt sum %d rows %d", sum, n)
	}
	if r, err := k.s.RunDebtWriteoff(k.ctx); err != nil || r.BadDebt != 0 {
		t.Fatalf("rerun after recovery: %+v %v", r, err)
	}
	k.post()
	k.invariants()
}
