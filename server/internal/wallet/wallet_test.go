package wallet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// ---- 纯内存：扣费顺序与抵欠款 ----

func memBook(w Wallet) *Book {
	return &Book{W: &w, before: w, consume: map[int16]int64{}, batchID: 1, threshold: DefaultSyncThreshold}
}

func TestChargeOrderThirdParty(t *testing.T) {
	// 示例：收入转入 300.00 后消费 76.32，按扣费顺序先扣收入转入，剩 223.68
	b := memBook(Wallet{CashRefundable: 1_012_720_000, CashTransferred: 300_000_000, Gift: 50_000_000})
	p, err := b.Charge(76_320_000, false)
	if err != nil {
		t.Fatal(err)
	}
	if b.W.CashTransferred != 223_680_000 || p.CashTransferred != 76_320_000 || p.Gift != 0 || b.W.Gift != 50_000_000 {
		t.Fatalf("%+v %+v", b.W, p)
	}
	// 收入转入扣完再扣充值所得，不扣赠送；不足扣成负数（欠款）
	p, _ = b.Charge(1_300_000_000, false)
	if p.CashTransferred != 223_680_000 || p.CashRefundable != 1_076_320_000 || b.W.CashRefundable != 1_012_720_000-1_076_320_000 || b.W.Gift != 50_000_000 {
		t.Fatalf("%+v %+v", b.W, p)
	}
	if b.W.Debt() != 63_600_000 {
		t.Fatalf("debt %d", b.W.Debt())
	}
}

func TestChargeOrderSelfOperated(t *testing.T) {
	b := memBook(Wallet{CashRefundable: 100, CashTransferred: 30, Gift: 50})
	p, _ := b.Charge(120, true)
	if p.Gift != 50 || p.CashTransferred != 30 || p.CashRefundable != 40 || b.W.CashRefundable != 60 {
		t.Fatalf("%+v %+v", b.W, p)
	}
	if b.consume[enum.LedgerGift] != 50 || b.consumed != 120 {
		t.Fatalf("consume %+v", b.consume)
	}
}

func TestCreditCashOffsetsDebt(t *testing.T) {
	b := memBook(Wallet{CashRefundable: -50})
	r, tr, err := b.CreditCash(enum.LedgerCashTransferred, enum.WTxIncomeTransfer, 120, enum.RefIncomeTransfer, 1, "")
	if err != nil || r != 50 || tr != 70 || b.W.CashRefundable != 0 || b.W.CashTransferred != 70 || b.credit != 120 {
		t.Fatalf("%d %d %v %+v", r, tr, err, b.W)
	}
	// gift、frozen 不能为负；cash_refundable 出账不能扣成负
	if err := b.Post(Posting{Ledger: enum.LedgerGift, Type: enum.WTxRefund, Amount: -1}); !errors.Is(err, ErrInsufficient) {
		t.Fatal(err)
	}
	if err := b.Post(Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxFreeze, Amount: -1}); !errors.Is(err, ErrInsufficient) {
		t.Fatal(err)
	}
}

// ---- 数据库 ----

type fx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	d    Deps
	clk  *clock.Fake
}

func newFx(t *testing.T) *fx {
	pool := dbtest.New(t)
	clk := clock.NewFake(time.Now().UTC())
	return &fx{t: t, ctx: context.Background(), pool: pool, clk: clk,
		d: Deps{DB: pool, Settings: settings.New(pool), Clock: clk, SyncThreshold: DefaultSyncThreshold}}
}

func (f *fx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fx) scalar(sql string, args ...any) int64 {
	f.t.Helper()
	var v int64
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

var phoneN = 0

func (f *fx) user() int64 {
	phoneN++
	id := ids.New()
	f.exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, id, "1390000"+string(rune('0'+phoneN/1000%10))+string(rune('0'+phoneN/100%10))+string(rune('0'+phoneN/10%10))+string(rune('0'+phoneN%10)))
	return id
}

func (f *fx) post(uid int64, p Posting) {
	f.t.Helper()
	err := pgxTx(f, func(tx pgx.Tx) error {
		b, err := Open(f.ctx, tx, uid)
		if err != nil {
			return err
		}
		if err := b.Post(p); err != nil {
			return err
		}
		_, err = b.Commit(f.ctx)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func pgxTx(f *fx, fn func(pgx.Tx) error) error {
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(f.ctx)
		return err
	}
	return tx.Commit(f.ctx)
}

type fakeEngine struct {
	set     map[string]float64
	readErr bool
}

func (e *fakeEngine) UserSetBudget(_ context.Context, u string, v float64) error {
	e.set[u] = v
	return nil
}

func (e *fakeEngine) UserInfo(_ context.Context, u string) (*engine.UserInfo, error) {
	v := e.set[u]
	if e.readErr {
		v += 1
	}
	return &engine.UserInfo{UserID: u, MaxBudget: &v}, nil
}

func TestBudgetSync(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	f.post(uid, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 100_000_000, RefType: enum.RefRechargeOrder, RefID: 1})
	f.post(uid, Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: 5_000_000, RefType: enum.RefGiftGrant, RefID: 2})
	if n := f.scalar(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'user.budget'`); n != 2 {
		t.Fatalf("tasks %d", n)
	}
	f.exec(`UPDATE wallets SET engine_drift = 1234 WHERE user_id = $1`, uid)
	eng := &fakeEngine{set: map[string]float64{}}
	h := BudgetHandler(f.pool, eng, nil)
	task := outbox.Task{Kind: outbox.KindUserBudget, ObjectID: ids.Format(ids.User, uid), ObjectVersion: 3}
	if err := h(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	// max_budget = (C + D) ÷ 1e6 = 105.001234 元
	if got := eng.set[task.ObjectID]; got != 105.001234 {
		t.Fatalf("budget %v", got)
	}
	if n := f.scalar(`SELECT engine_budget FROM wallets WHERE user_id = $1`, uid); n != 105_001_234 {
		t.Fatalf("engine_budget %d", n)
	}
	// 退款等待期写 0
	order := ids.New()
	f.exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status) VALUES ($1, 'RCX1', $2, 100000000, 1, 5)`, order, uid)
	f.exec(`INSERT INTO recharge_refunds (id, refund_no, order_id, user_id, requested_amount, status, settle_wait_until)
		VALUES ($1, 'RFX1', $2, $3, 10000, 1, now())`, ids.New(), order, uid)
	if err := h(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	if got := eng.set[task.ObjectID]; got != 0 {
		t.Fatalf("budget during settling %v", got)
	}
	// 回读不一致 → Permanent
	eng.readErr = true
	if err := h(f.ctx, task); err == nil {
		t.Fatal("want permanent error")
	}
}

func TestInvariants(t *testing.T) {
	f := newFx(t)
	a, b := f.user(), f.user()
	f.post(a, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 1000, RefType: enum.RefRechargeOrder, RefID: 1})
	f.post(b, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 1000, RefType: enum.RefRechargeOrder, RefID: 2})
	f.exec(`UPDATE wallets SET cash_refundable = cash_refundable + 1 WHERE user_id = $1`, b)
	res, err := CheckInvariants(f.ctx, f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 2 || len(res.Mismatched) != 1 || res.Mismatched[0] != b {
		t.Fatalf("%+v", res)
	}
	if n := f.scalar(`SELECT count(*) FROM wallets WHERE outflow_frozen_at IS NOT NULL`); n != 1 {
		t.Fatalf("frozen %d", n)
	}
}

func TestAdjustmentTwoStep(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	finA, finB := ids.New(), ids.New()
	if _, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 5_000_000, ApplicantID: finA}); err == nil {
		t.Fatal("reason required")
	}
	a, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 5_000_000,
		Reason: "运营补偿", ApplicantID: finA})
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := Get(f.ctx, f.pool, uid); w.Gift != 0 {
		t.Fatal("pending adjustment applied")
	}
	if _, err := ReviewAdjustment(f.ctx, f.d, a.ID, finA, true, ""); httpx.AsError(err).Code != httpx.CodeForbidden {
		t.Fatalf("self review: %v", err)
	}
	if _, err := ReviewAdjustment(f.ctx, f.d, a.ID, finB, true, "ok"); err != nil {
		t.Fatal(err)
	}
	w, _ := Get(f.ctx, f.pool, uid)
	if w.Gift != 5_000_000 || w.TotalCredited != 5_000_000 {
		t.Fatalf("%+v", w)
	}
	if n := f.scalar(`SELECT operator_id FROM wallet_transactions WHERE ref_type = $1 AND ref_id = $2`, enum.RefAdjustment, a.ID); n != finB {
		t.Fatalf("operator %d", n)
	}
	if _, err := ReviewAdjustment(f.ctx, f.d, a.ID, finB, true, ""); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("twice: %v", err)
	}
	// 调减超过余额不能通过
	d, _ := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: -6_000_000,
		Reason: "多发", ApplicantID: finA})
	if _, err := ReviewAdjustment(f.ctx, f.d, d.ID, finB, true, ""); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("over: %v", err)
	}
	// 驳回
	if _, err := ReviewAdjustment(f.ctx, f.d, d.ID, finB, false, "金额不对"); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT status FROM adjustments WHERE id = $1`, d.ID); n != int64(enum.ApprovalRejected) {
		t.Fatalf("status %d", n)
	}
	// 卖出收入台账调整
	s, _ := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustSellerLedger, TargetID: uid, Ledger: enum.SAPayable, Amount: 1_000_000,
		Reason: "计量复核补差", ApplicantID: finA})
	if _, err := ReviewAdjustment(f.ctx, f.d, s.ID, finB, true, ""); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT payable FROM seller_balances WHERE seller_id = $1`, uid); n != 1_000_000 {
		t.Fatalf("payable %d", n)
	}
	// payable 调账生成 type = adjustment 的结算明细（进对账单），并计入随时转的「已过观察期、未收录」部分
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1 AND type = $2 AND seller_income = 1000000`,
		uid, enum.EntryAdjustment); n != 1 {
		t.Fatalf("adjustment entries %d", n)
	}
	if tr, _, err := computeTransferable(f.ctx, f.pool, uid, 0); err != nil || tr.Released != 1_000_000 || tr.Payable != 1_000_000 {
		t.Fatalf("transferable %+v %v", tr, err)
	}
	// debt 调减不能低于 0
	dd, _ := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustSellerLedger, TargetID: uid, Ledger: enum.SADebt, Amount: -1,
		Reason: "减免", ApplicantID: finA})
	if _, err := ReviewAdjustment(f.ctx, f.d, dd.ID, finB, true, ""); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("debt below zero: %v", err)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action LIKE 'wallet.adjust%'`); n < 5 {
		t.Fatalf("audit %d", n)
	}
}

// ---- 卖出收入转入余额 ----

type sellerFx struct {
	*fx
	seller int64
	buyers []int64
}

func newSellerFx(t *testing.T, payable int64) *sellerFx {
	f := newFx(t)
	s := &sellerFx{fx: f, seller: f.user()}
	f.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, s.seller)
	f.exec(`UPDATE users SET can_sell = true WHERE id = $1`, s.seller)
	f.exec(`INSERT INTO seller_balances (seller_id, payable) VALUES ($1, $2)`, s.seller, payable)
	for i := 0; i < 3; i++ {
		s.buyers = append(s.buyers, f.user())
	}
	return s
}

// entry 写一条已过观察期、未被收录、无暂挂的成交明细。
func (s *sellerFx) entry(buyer, income int64) int64 {
	id := ids.New()
	s.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 1, $3, $4, $5, 0, $5, 3, now() - interval '1 day')`, id, s.seller, ids.New(), buyer, income)
	return id
}

func TestTransferAnytime(t *testing.T) {
	s := newSellerFx(t, 50_000_000)
	s.entry(s.buyers[0], 20_000_000)
	s.entry(s.buyers[1], 30_000_000)
	req := TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 500_000, IdempotencyKey: "k0"}
	if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("below min: %v", err)
	}
	req.Amount, req.IdempotencyKey = 60_000_000, "k1"
	if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("over available: %v", err)
	}
	req.Amount, req.IdempotencyKey = 30_000_000, "k2"
	tr, err := CreateTransfer(s.ctx, s.d, req)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Status != enum.TransferDone || *tr.AvailableBefore != 50_000_000 || *tr.BalanceAfter != 30_000_000 {
		t.Fatalf("%+v", tr)
	}
	w, _ := Get(s.ctx, s.pool, s.seller)
	if w.CashTransferred != 30_000_000 || w.TotalCredited != 30_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	if n := s.scalar(`SELECT payable * 1000 + transferred / 1000000 FROM seller_balances WHERE seller_id = $1`, s.seller); n != 20_000_000*1000+30 {
		t.Fatalf("seller balances %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM seller_ledgers WHERE ref_type = $1 AND ref_id = $2`, enum.RefIncomeTransfer, tr.ID); n != 2 {
		t.Fatalf("seller ledgers %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'user.budget' AND object_id = $1`, ids.Format(ids.User, s.seller)); n != 1 {
		t.Fatalf("budget task %d", n)
	}
	// 幂等：同 key 同参数返回同一笔；参数不同 409
	again, err := CreateTransfer(s.ctx, s.d, req)
	if err != nil || again.ID != tr.ID {
		t.Fatalf("idempotent %v %v", again, err)
	}
	req.Amount = 10_000_000
	if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeIdempotencyConflict {
		t.Fatalf("idempotency conflict: %v", err)
	}
	// 可转金额扣掉未被对账单收录的随时转：剩 20 元
	av, err := TransferableFor(s.ctx, s.d, s.seller)
	if err != nil || av.Available != 20_000_000 || av.DailyUsed != 30_000_000 {
		t.Fatalf("available %+v %v", av, err)
	}
}

func TestTransferDailyCapAndPrechecks(t *testing.T) {
	s := newSellerFx(t, 6_000_000_000)
	for i := 0; i < 6; i++ {
		s.entry(s.buyers[i%3], 1_000_000_000)
	}
	// 单日上限 5,000 元（且集中度门槛按 1,000 元：每笔 ≤ 1,000 元不触发）
	for i, amt := range []int64{1_000_000_000, 1_000_000_000, 1_000_000_000, 1_000_000_000, 1_000_000_000} {
		if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: amt, IdempotencyKey: "d" + string(rune('0'+i))}); err != nil {
			t.Fatalf("transfer %d: %v", i, err)
		}
	}
	if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_000_000, IdempotencyKey: "d9"}); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("daily cap: %v", err)
	}
	// 有欠款不能转
	s.exec(`UPDATE seller_balances SET debt = 1 WHERE seller_id = $1`, s.seller)
	s.clk.Advance(24 * time.Hour)
	if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_000_000, IdempotencyKey: "d10"}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("debt: %v", err)
	}
	// 卖出能力冻结不能转
	s.exec(`UPDATE seller_balances SET debt = 0 WHERE seller_id = $1`, s.seller)
	s.exec(`UPDATE seller_profiles SET status = 4 WHERE user_id = $1`, s.seller)
	if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_000_000, IdempotencyKey: "d11"}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("frozen: %v", err)
	}
}

// 实名 EXPIRED：kyc 只清 kyc_type、can_sell 置假，seller_profiles 仍 APPROVED；转入与展示都要拦住（(3)）。
func TestTransferRejectedWhenKYCExpired(t *testing.T) {
	s := newSellerFx(t, 50_000_000)
	s.entry(s.buyers[0], 20_000_000)
	s.exec(`UPDATE users SET can_sell = false, kyc_type = 0 WHERE id = $1`, s.seller)
	for i, mode := range []int16{enum.TransferAnytime, enum.TransferStatement} {
		req := TransferRequest{UserID: s.seller, Mode: mode, Amount: 5_000_000, IdempotencyKey: "x" + string(rune('0'+i))}
		if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeConflict {
			t.Fatalf("mode %d expired kyc: %v", mode, err)
		}
	}
	av, err := TransferableFor(s.ctx, s.d, s.seller)
	if err != nil || av.BlockedReason == "" {
		t.Fatalf("blocked reason %+v %v", av, err)
	}
	if n := s.scalar(`SELECT count(*) FROM income_transfers WHERE user_id = $1`, s.seller); n != 0 {
		t.Fatalf("transfers %d", n)
	}
	// 账号停用同样拦住
	s.exec(`UPDATE users SET can_sell = true, status = $2 WHERE id = $1`, s.seller, enum.UserDisabled)
	if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 5_000_000, IdempotencyKey: "x9"}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("disabled: %v", err)
	}
}

func TestTransferRelatedPartyAndConcentration(t *testing.T) {
	s := newSellerFx(t, 3_000_000_000)
	related := s.entry(s.buyers[0], 1_000_000_000)
	s.entry(s.buyers[1], 2_000_000_000)
	// buyers[0] 与卖家命中付款账户哈希（待复核）：明细打 related_party 暂挂、不计入可转金额
	s.exec(`INSERT INTO related_party_links (id, buyer_id, seller_id, signal) VALUES ($1, $2, $3, 4)`, ids.New(), s.buyers[0], s.seller)
	if _, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 2_500_000_000, IdempotencyKey: "r1"}); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("related excluded: %v", err)
	}
	if n := s.scalar(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, related); n&int64(enum.HoldRelatedParty) == 0 {
		t.Fatal("related_party hold not set")
	}
	// 剩下 2,000 元全来自 buyers[1]：单一买家 100% > 50%，金额 > 1,000 元，且 buyers[1] 与卖家疑似关联（非关联方系统放行）→ 人工复核
	s.suspect(s.buyers[1])
	tr, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_500_000_000, IdempotencyKey: "r2"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Status != enum.TransferReview {
		t.Fatalf("status %d", tr.Status)
	}
	if w, _ := Get(s.ctx, s.pool, s.seller); w.CashTransferred != 0 {
		t.Fatal("review transfer credited")
	}
	staff := ids.New()
	if _, err := ReviewTransfer(s.ctx, s.d, tr.ID, staff, false, ""); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
		t.Fatalf("reject reason required: %v", err)
	}
	done, err := ReviewTransfer(s.ctx, s.d, tr.ID, staff, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != enum.TransferDone {
		t.Fatalf("status %d", done.Status)
	}
	if w, _ := Get(s.ctx, s.pool, s.seller); w.CashTransferred != 1_500_000_000 {
		t.Fatalf("cash_transferred %d", w.CashTransferred)
	}
}

func TestTransferStatement(t *testing.T) {
	s := newSellerFx(t, 69_940_000_000)
	st := ids.New()
	s.exec(`INSERT INTO statements (id, statement_no, seller_id, period_start, period_end, payable_amount, status)
		VALUES ($1, 'ST202610', $2, '2026-10-01', '2026-10-31', 69940000000, 2)`, st, s.seller)
	req := TransferRequest{UserID: s.seller, Mode: enum.TransferStatement, StatementID: st, IdempotencyKey: "s1"}
	if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("not locked: %v", err)
	}
	s.exec(`UPDATE statements SET status = 4 WHERE id = $1`, st)
	// 已收录进对账单的金额不能随时转
	if av, _ := TransferableFor(s.ctx, s.d, s.seller); av.Available != 0 || av.InStatements != 69_940_000_000 {
		t.Fatalf("available %+v", av)
	}
	req.IdempotencyKey = "s2"
	tr, err := CreateTransfer(s.ctx, s.d, req)
	if err != nil {
		t.Fatal(err)
	}
	// 算例：应结 69,940 元整单转入
	if tr.Amount != 69_940_000_000 || tr.Status != enum.TransferDone {
		t.Fatalf("%+v", tr)
	}
	if n := s.scalar(`SELECT status * 10 + paid_via FROM statements WHERE id = $1`, st); n != 52 {
		t.Fatalf("statement %d", n)
	}
	req.IdempotencyKey = "s3"
	if _, err := CreateTransfer(s.ctx, s.d, req); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("twice: %v", err)
	}
}

func TestLowBalanceAlertOncePerDay(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	f.post(uid, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 10_000_000, RefType: enum.RefRechargeOrder, RefID: 1})
	f.exec(`UPDATE wallets SET alert_threshold = 50000000 WHERE user_id = $1`, uid)
	var calls int
	OnLowBalance = func(_ context.Context, u, cash, th int64) {
		if u == uid && cash == 10_000_000 && th == 50_000_000 {
			calls++
		}
	}
	defer func() { OnLowBalance = nil }()
	for i := 0; i < 3; i++ {
		if err := CheckAlert(f.ctx, f.pool, nil, uid); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("alerts %d, want 1 within 24h", calls)
	}
}

func TestEngineSpendCheck(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	f.exec(`UPDATE users SET engine_synced_at = now() WHERE id = $1`, uid)
	f.post(uid, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 10_000_000, RefType: enum.RefRechargeOrder, RefID: 1})
	f.exec(`UPDATE wallets SET total_consumed = 2000000, engine_drift = 500 WHERE user_id = $1`, uid)
	eng := &spendEngine{spend: 2.0005}
	if bad, err := CheckEngineSpend(f.ctx, f.pool, eng, nil); err != nil || bad != 0 {
		t.Fatalf("consistent: %d %v", bad, err)
	}
	// 指标：开发库里可能有别的已同步用户，只看本用户贡献的下限
	if testutil.ToFloat64(engineUnbounded) != 0 {
		t.Fatalf("unbounded gauge %v", testutil.ToFloat64(engineUnbounded))
	}
	eng.spend = 2.5
	if bad, _ := CheckEngineSpend(f.ctx, f.pool, eng, nil); bad != 1 {
		t.Fatalf("diff not detected")
	}
	if v := testutil.ToFloat64(engineBudgetDrift); v < 499_500 {
		t.Fatalf("drift gauge %v, want ≥ 499500 微元", v)
	}
	eng.nilBudget = true
	if bad, _ := CheckEngineSpend(f.ctx, f.pool, eng, nil); bad != 1 {
		t.Fatalf("nil max_budget not detected")
	}
	if testutil.ToFloat64(engineUnbounded) < 1 {
		t.Fatalf("unbounded gauge not set")
	}
}

type spendEngine struct {
	spend     float64
	nilBudget bool
}

func (e *spendEngine) UserSetBudget(context.Context, string, float64) error { return nil }
func (e *spendEngine) UserInfo(_ context.Context, u string) (*engine.UserInfo, error) {
	mb := 10.0
	info := &engine.UserInfo{UserID: u, Spend: e.spend, MaxBudget: &mb}
	if e.nilBudget {
		info.MaxBudget = nil
	}
	return info, nil
}
