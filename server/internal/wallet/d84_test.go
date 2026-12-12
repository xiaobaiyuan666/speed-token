package wallet

import (
	"testing"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
)

// suspect 把 buyer 与卖家记为疑似关联（待确认），集中度命中时仍转人工复核。
func (s *sellerFx) suspect(buyer int64) {
	a, b := min(buyer, s.seller), max(buyer, s.seller)
	s.exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status) VALUES ($1, $2, $3, 60, 1)`, ids.New(), a, b)
}

// 单管理员模式下调账发起即生效（同一事务记账，复核人 = 发起人，审计 approval.one_step）；
// 调减后为负等硬校验不过时整笔不生效、不留待复核单。
func TestAdjustmentOneStep(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	uid := f.user()
	sup := ids.New()
	a, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 2_000_000, Reason: "补偿", ApplicantID: sup})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != enum.ApprovalApproved || a.ReviewerID == nil || *a.ReviewerID != sup {
		t.Fatalf("one step %+v", a)
	}
	var gift int64
	if err := f.pool.QueryRow(f.ctx, `SELECT gift FROM wallets WHERE user_id = $1`, uid).Scan(&gift); err != nil || gift != 2_000_000 {
		t.Fatalf("gift %d %v", gift, err)
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND after->>'rule' = 'adjustment.review'`,
		approval.OneStepAuditAction, ids.Format(ids.Adjustment, a.ID)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one step audit %d %v", n, err)
	}
	// 调减超过余额：发起即失败，不留待复核
	if _, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: -5_000_000, Reason: "扣回", ApplicantID: sup}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("hard check at request: %v", err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM adjustments WHERE target_id = $1 AND status = $2`, uid, enum.ApprovalPending).Scan(&n); err != nil || n != 0 {
		t.Fatalf("no pending left %d %v", n, err)
	}
}

// 收入转入集中度命中、买家不是关联方的系统直接转入并记集中度风控告警；自营卖家不做集中度暂挂、不记告警。
func TestTransferConcentrationPass(t *testing.T) {
	s := newSellerFx(t, 3_000_000_000)
	s.entry(s.buyers[1], 3_000_000_000)
	tr, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_500_000_000, IdempotencyKey: "p1"})
	if err != nil || tr.Status != enum.TransferDone {
		t.Fatalf("non-related hit passes: %+v %v", tr, err)
	}
	if n := s.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1 AND subject_id = $2`, riskcore.RuleConcentration, s.seller); n != 1 {
		t.Fatalf("concentration alert %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'income_transfer.concentration_pass' AND object_id = $1`, ids.Format(ids.IncomeTransfer, tr.ID)); n != 1 {
		t.Fatalf("auto action %d", n)
	}
	// 自营卖家：直接转入、不记告警
	s.exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, s.seller)
	s.suspect(s.buyers[1]) // 自营卖家连关联方也不暂挂（平台自己的收入）
	tr2, err := CreateTransfer(s.ctx, s.d, TransferRequest{UserID: s.seller, Mode: enum.TransferAnytime, Amount: 1_500_000_000, IdempotencyKey: "p2"})
	if err != nil || tr2.Status != enum.TransferDone {
		t.Fatalf("self-operated passes: %+v %v", tr2, err)
	}
	if n := s.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1 AND subject_id = $2`, riskcore.RuleConcentration, s.seller); n != 1 {
		t.Fatalf("no extra alert for self-operated %d", n)
	}
}

// 卖出收入台账的调账同样一步生效（payable 调增生成 type=adjustment 的结算明细、计入随时转），
// 调减到负数等硬校验不过时整笔不生效、不留待复核。
func TestAdjustmentOneStepSellerLedger(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	uid := f.user()
	f.exec(`INSERT INTO seller_profiles (user_id, status) VALUES ($1, 2)`, uid)
	f.exec(`INSERT INTO seller_balances (seller_id, payable) VALUES ($1, 0)`, uid)
	sup := ids.New()
	a, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustSellerLedger, TargetID: uid, Ledger: enum.SAPayable,
		Amount: 1_000_000, Reason: "计量复核补差", ApplicantID: sup})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != enum.ApprovalApproved || a.ReviewerID == nil || *a.ReviewerID != sup {
		t.Fatalf("one step %+v", a)
	}
	if n := f.scalar(`SELECT payable FROM seller_balances WHERE seller_id = $1`, uid); n != 1_000_000 {
		t.Fatalf("payable %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1 AND type = $2 AND seller_income = 1000000`, uid, enum.EntryAdjustment); n != 1 {
		t.Fatalf("adjustment entries %d", n)
	}
	// 调减超过科目余额（deposit 不进对账单、直接调科目，扣成负数即拒）：发起即失败，不留待复核单
	// （pending / payable 的负数按顺序扣回，是补差的正规用法，不在这道校验里）
	if _, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustSellerLedger, TargetID: uid, Ledger: enum.SADeposit,
		Amount: -2_000_000, Reason: "扣回", ApplicantID: sup}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("hard check at request: %v", err)
	}
	if n := f.scalar(`SELECT count(*) FROM adjustments WHERE target_id = $1 AND status = $2`, uid, enum.ApprovalPending); n != 0 {
		t.Fatalf("no pending left %d", n)
	}
}
