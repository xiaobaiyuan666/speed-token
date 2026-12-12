package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 单管理员模式（迁移默认开；测试库默认关，用例显式打开）下一个人只点一次——两步操作发起即生效、写审计 approval.one_step；
// 例外（付款失败两次、账户冻结等）仍转人工；存量待复核由 RunOneStepBacklog 收口。

func (k *kit) oneStepAudits(objectID string) int64 {
	return k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = $1`, objectID)
}

// 大额结算申请：首审即复核（复核人记同一人），一次点击到待付款。付款失败后卖家更正账户、过冷却期由系统重试；第二次失败转人工。
func TestD84SettlementOneClickAndFailedRetry(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_review_threshold'`)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	sup := Staff{ID: 13, Role: enum.RoleSuper}
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	id := reqIDOf(t, r)
	if _, err := k.upload(seller, id, "44441111", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	got, err := k.s.ApproveRequest(k.ctx, sup, id, AdminRequestAction{Note: "ok"})
	if err != nil || got.Status != enum.SettlementStatus(enum.SettleApproved) {
		t.Fatalf("big request must be approved in one click: %+v %v", got, err)
	}
	if k.int64(`SELECT count(*) FROM settlement_requests WHERE id = $1 AND reviewer_id = 13 AND second_reviewer_id = 13`, id) != 1 ||
		k.oneStepAudits(ids.Format(ids.SettlementRequest, id)) != 1 {
		t.Fatal("second reviewer / one_step audit")
	}

	// 付款失败：卖家没改账户 → 不重试
	if _, err := k.s.MarkFailed(k.ctx, sup, id, "户名与账号不符"); err != nil {
		t.Fatal(err)
	}
	if n, err := k.s.RunFailedRetry(k.ctx); err != nil || n != 0 {
		t.Fatalf("no account change: %d %v", n, err)
	}
	// 更正账号 → 自动验证（实名户名比对），冷却期内不重试；过了冷却期重试回待付款，快照换成新账号
	k.clk.Advance(time.Minute)
	no := "6222020000008888"
	if _, err := k.s.UpdatePayoutAccount(k.ctx, seller, acc, PayoutInput{AccountNo: &no}); err != nil {
		t.Fatal(err)
	}
	if n, _ := k.s.RunFailedRetry(k.ctx); n != 0 {
		t.Fatal("must wait for cooldown")
	}
	k.clk.Advance(4 * 24 * time.Hour)
	if n, err := k.s.RunFailedRetry(k.ctx); err != nil || n != 1 {
		t.Fatalf("auto retry %d %v", n, err)
	}
	rq, _ := k.s.loadReq(k.ctx, k.db, id, false)
	var snap map[string]any
	_ = json.Unmarshal(rq.Snapshot, &snap)
	if rq.Status != enum.SettleApproved || snap["account_no_tail"] != "8888" {
		t.Fatalf("retried %+v %v", rq.Status, snap)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'settlement_request.retry' AND auto_rule = $1`, ruleFailedRetry.Name) != 1 {
		t.Fatal("retry audit")
	}
	// 第二次失败 → 不再自动重试（进财务待办）
	if _, err := k.s.MarkFailed(k.ctx, sup, id, "退票"); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(time.Minute)
	no2 := "6222020000009999"
	if _, err := k.s.UpdatePayoutAccount(k.ctx, seller, acc, PayoutInput{AccountNo: &no2}); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(4 * 24 * time.Hour)
	if n, _ := k.s.RunFailedRetry(k.ctx); n != 0 || k.int64(`SELECT fail_count FROM settlement_requests WHERE id = $1`, id) != 2 {
		t.Fatal("second failure must go to finance")
	}
}

// 账户冻结、销户等原因的付款失败不自动重试。
func TestD84FailedRetryBlockedReason(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	sup := Staff{ID: 13, Role: enum.RoleSuper}
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	id := reqIDOf(t, r)
	if _, err := k.upload(seller, id, "44442222", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ApproveRequest(k.ctx, sup, id, AdminRequestAction{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.MarkFailed(k.ctx, sup, id, "收款账户已冻结"); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(time.Minute)
	no := "6222020000008888"
	if _, err := k.s.UpdatePayoutAccount(k.ctx, seller, acc, PayoutInput{AccountNo: &no}); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(4 * 24 * time.Hour)
	if n, _ := k.s.RunFailedRetry(k.ctx); n != 0 {
		t.Fatal("frozen account must go to finance")
	}
}

// 结算明细暂挂 / 解除 / 不结算：发起即生效，不留待复核。
func TestD84EntryActionOneStep(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 10_000_000, bj(2026, 10, 3, 1))
	k.post()
	sup := Staff{ID: 22, Role: enum.RoleSuper}
	a, err := k.s.RequestEntryAction(k.ctx, sup, e, ActionHold, enum.HoldInvestigation, "认定程序")
	if err != nil || a.Status != enum.ApprovalStatus(enum.ApprovalApproved) {
		t.Fatalf("hold %+v %v", a, err)
	}
	if k.int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e)&int64(enum.HoldInvestigation) == 0 ||
		k.oneStepAudits(ids.Format(ids.SettlementEntry, e)) != 1 {
		t.Fatal("hold must apply immediately with one_step audit")
	}
	if _, err := k.s.RequestEntryAction(k.ctx, sup, e, ActionReleaseHold, enum.HoldInvestigation, "无问题"); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if b := k.bal(seller); b.Payable != k.income(e) {
		t.Fatalf("released %+v", b)
	}
	a, err = k.s.RequestEntryAction(k.ctx, sup, e, ActionVoid, 0, "判定不结算")
	if err != nil || a.Reversal == nil || !a.Reversal.Full || a.Reversal.Refunded != 10_000_000 {
		t.Fatalf("void %+v %v", a, err)
	}
	if b := k.bal(seller); b.Payable != 0 {
		t.Fatalf("void claw back %+v", b)
	}
	if k.int64(`SELECT count(*) FROM settlement_entry_actions WHERE status = $1`, enum.ApprovalPending) != 0 {
		t.Fatal("no pending rows")
	}
	k.invariants()
}

// 集中度复核：首次结论由人做，提交即生效（复核人 = 发起人）；之后同一买卖对再命中由引用这条一人结论放行。
func TestD84ConcentrationOneStep(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	ctx := context.Background()
	k.exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	sep := k.concentratedStatement(seller, big, small, Period{2026, 10}, 90_000_000)
	var lb *LockBlocked
	if _, err := k.s.Lock(ctx, 7, sep.ID); !errors.As(err, &lb) {
		t.Fatalf("first hit must block %v", err)
	}
	rv, err := k.s.RequestConcentrationReview(ctx, Staff{ID: 7, Role: enum.RoleSuper}, sep.ID, "pass", "老客户", 0)
	if err != nil || rv.Status != enum.ApprovalStatus(enum.ApprovalApproved) {
		t.Fatalf("one step %+v %v", rv, err)
	}
	if k.int64(`SELECT count(*) FROM concentration_clearances WHERE seller_id = $1 AND buyer_id = $2 AND applicant_id = 7 AND reviewer_id = 7`, seller, big) != 1 ||
		k.oneStepAudits(ids.Format(ids.Statement, sep.ID)) != 1 {
		t.Fatal("clearance / audit")
	}
	if _, err := k.s.Lock(ctx, 7, sep.ID); err != nil {
		t.Fatal(err)
	}
	oct := k.concentratedStatement(seller, big, small, Period{2026, 11}, 120_000_000)
	locked, err := k.s.Lock(ctx, 7, oct.ID)
	if err != nil || locked.ConcAutoAt == nil {
		t.Fatalf("later hit cleared by Z15: %+v %v", locked, err)
	}
}

// 服务费返还：出对账单时系统按规则生成并随本期对账单结算；有关联交易线索的卖家跳过（记审计，财务核实后发起）。
func TestD84AutoRebate(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	flagged := k.user(enum.KYCEnterprise, "s2", true)
	buyer2 := k.user(enum.KYCIndividual, "b2", false)
	k.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, 30000, '2026-01-01', 2)
		ON CONFLICT DO NOTHING`, ids.New())
	e, _ := k.deal(seller, buyer, 100_000_000, bj(2026, 10, 3, 1))
	k.deal(flagged, buyer2, 100_000_000, bj(2026, 10, 3, 2))
	k.exec(`INSERT INTO related_party_links (id, buyer_id, seller_id, signal, status) VALUES ($1, $2, $3, 6, 1)`, ids.New(), k.user(enum.KYCIndividual, "x", false), flagged)
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	want := k.fee(e) - 3_000_000
	if k.int64(`SELECT count(*) FROM fee_rebates WHERE seller_id = $1 AND status = 2 AND created_by IS NULL AND reviewed_by IS NULL AND rebate_amount = $2`, seller, want) != 1 {
		t.Fatal("auto rebate not created")
	}
	st := k.statementOf(seller, Period{2026, 10})
	if st.Totals.Adjustment != want || st.Totals.Payable+st.Totals.Carry != k.income(e)+want {
		t.Fatalf("rebate must ride on the statement %+v", st.Totals)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'fee_rebate.auto' AND auto_rule = $1`, ruleAutoRebate.Name) != 1 {
		t.Fatal("auto rebate audit")
	}
	if k.int64(`SELECT count(*) FROM fee_rebates WHERE seller_id = $1`, flagged) != 0 ||
		k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'fee_rebate.auto_skip' AND object_id = $1`, ids.Format(ids.User, flagged)) != 1 {
		t.Fatal("related-party seller must be skipped and flagged")
	}
	k.invariants()
}

// 存量待复核（升级前多人模式发起的）：开回单管理员模式后由任务按原复核通过的逻辑收口。
func TestD84OneStepBacklog(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_review_threshold'`)
	fin := Staff{ID: 21, Role: enum.RoleFinance}
	// 待复核的暂挂
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 10_000_000, bj(2026, 10, 3, 1))
	k.post()
	if _, err := k.s.RequestEntryAction(k.ctx, fin, e, ActionHold, enum.HoldInvestigation, "认定程序"); err != nil {
		t.Fatal(err)
	}
	// 等第二人复核的大额结算申请
	s2, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(s2, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, s2, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	rid := reqIDOf(t, r)
	if _, err := k.upload(s2, rid, "44443333", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if got, err := k.s.ApproveRequest(k.ctx, fin, rid, AdminRequestAction{Note: "ok"}); err != nil || got.Status != enum.SettlementStatus(enum.SettleReviewing) {
		t.Fatalf("multi-admin first review %+v %v", got, err)
	}
	// 待复核的调账
	wd := wallet.Deps{DB: k.db, Settings: k.s.Settings, Clock: k.clk, SyncThreshold: wallet.DefaultSyncThreshold}
	adj, err := wallet.CreateAdjustment(k.ctx, wd, wallet.Adjustment{TargetType: enum.AdjustWallet, TargetID: buyer, Ledger: enum.LedgerGift,
		Amount: 1_000_000, Reason: "补偿", ApplicantID: 21})
	if err != nil || adj.Status != enum.ApprovalPending {
		t.Fatalf("pending adjustment %+v %v", adj, err)
	}
	// 多人模式下任务不动
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 0 {
		t.Fatalf("multi-admin: %d %v", n, err)
	}
	k.singleAdmin(true)
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 3 {
		t.Fatalf("backlog: %d %v", n, err)
	}
	if k.int64(`SELECT hold_flags FROM settlement_entries WHERE id = $1`, e)&int64(enum.HoldInvestigation) == 0 {
		t.Fatal("hold applied")
	}
	if k.int64(`SELECT status FROM settlement_requests WHERE id = $1 AND second_reviewer_id = 21`, rid) != int64(enum.SettleApproved) {
		t.Fatal("big request approved")
	}
	if k.oneStepAudits(ids.Format(ids.SettlementRequest, rid)) != 1 {
		t.Fatal("backlog must record approval.one_step for the settlement request")
	}
	if k.int64(`SELECT status FROM adjustments WHERE id = $1`, adj.ID) != int64(enum.ApprovalApproved) {
		t.Fatal("adjustment approved")
	}
	if n, _ := k.s.RunOneStepBacklog(k.ctx); n != 0 {
		t.Fatal("idempotent")
	}
}

// 存量收口不能把首审之后新出现的风险项（成交争议、欠款、认定程序、采购逾期）自动放过：留在待复核给财务。
func TestD84OneStepBacklogSkipsNewRisk(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_review_threshold'`)
	fin := Staff{ID: 21, Role: enum.RoleFinance}
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	rid := reqIDOf(t, r)
	if _, err := k.upload(seller, rid, "44445555", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if got, err := k.s.ApproveRequest(k.ctx, fin, rid, AdminRequestAction{Note: "ok"}); err != nil || got.Status != enum.SettlementStatus(enum.SettleReviewing) {
		t.Fatalf("multi-admin first review %+v %v", got, err)
	}
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 0 {
		t.Fatalf("multi-admin must not touch it: %d %v", n, err)
	}
	// 首审之后卖家出现欠款
	k.exec(`UPDATE seller_balances SET debt = 1000000 WHERE seller_id = $1`, seller)
	k.singleAdmin(true)
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 0 {
		t.Fatalf("risky request must stay for finance: %d %v", n, err)
	}
	if k.int64(`SELECT status FROM settlement_requests WHERE id = $1 AND second_reviewer_id IS NULL`, rid) != int64(enum.SettleReviewing) ||
		k.oneStepAudits(ids.Format(ids.SettlementRequest, rid)) != 0 {
		t.Fatal("must not auto-approve a request with new risk items")
	}
	// 风险消除后照常收口
	k.exec(`UPDATE seller_balances SET debt = 0 WHERE seller_id = $1`, seller)
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 1 {
		t.Fatalf("backlog after risk cleared: %d %v", n, err)
	}
	if k.int64(`SELECT status FROM settlement_requests WHERE id = $1 AND second_reviewer_id = 21`, rid) != int64(enum.SettleApproved) {
		t.Fatal("approved after risk cleared")
	}
}

// 只改户名 / 开户行（没有账号明文）时：核验渠道没接入的按实名户名比对自动验证，不再卡在「待验证」。
func TestD84PayoutVerifyWithoutAccountNo(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s"+ids.Encode(ids.New()), true)
	name := k.name(seller)
	kind := enum.AccountCorporate
	no := "6222020000004321"
	acc, err := k.s.CreatePayoutAccount(k.ctx, seller, PayoutInput{HolderName: &name, AccountNo: &no, BankName: ptr("招商银行"), AccountKind: &kind})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := ids.Parse(ids.PayoutAccount, acc.ID)
	// 模拟 升级前留下、还停在待验证的账户
	k.exec(`UPDATE payout_accounts SET status = $2, verified_at = NULL, verified_by = NULL, verify_method = NULL, verify_note = NULL WHERE id = $1`,
		id, enum.PayoutPending)
	before := k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'payout_account.verify' AND auto_rule = $2`,
		acc.ID, rulePayoutVerify.Name)
	got, err := k.s.UpdatePayoutAccount(k.ctx, seller, id, PayoutInput{HolderName: &name})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.PayoutAccountStatus(enum.PayoutVerified) || got.VerifyMethod == nil || *got.VerifyMethod != "kyc_name_match" {
		t.Fatalf("holder-only update must auto verify by KYC name: %+v", got)
	}
	if !got.InCooldown || got.Usable {
		t.Fatalf("cooldown must stay: %+v", got)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'payout_account.verify' AND auto_rule = $2`,
		acc.ID, rulePayoutVerify.Name) != before+1 {
		t.Fatal("auto verify audit")
	}
}

// 卖家已提异议的对账单不会被「逾期视为确认」改状态。
func TestD84DeemedSkipsDisputed(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	k.setJSON("statement_deemed_agreement_version", `"2.0"`)
	seller, st := k.pendingStatement(60_000_000)
	k.sellerAgreement("2.0", bj(2026, 11, 1, 0), seller)
	if _, err := k.s.SellerDispute(ctx, seller, st.ID, "金额不对"); err != nil {
		t.Fatal(err)
	}
	k.clk.Set(bj(2026, 12, 20, 3)) // 远远超过 7 天
	if n, err := k.s.RunDeemedConfirm(ctx); err != nil || n != 0 {
		t.Fatalf("disputed statement must not be deemed: %d %v", n, err)
	}
	got, _ := getStmt(ctx, k.db, st.ID, false)
	if got.Status != enum.StatementDisputed || got.DeemedConfirmedAt != nil {
		t.Fatalf("status %+v", got.Status)
	}
}

// 服务费返还手动发起：单管理员模式下发起即生效（复核人 = 发起人），返还明细随当期未锁定对账单重出。
func TestD84RequestRebateOneStep(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	seller := k.user(enum.KYCEnterprise, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	e, _ := k.deal(seller, buyer, 100_000_000, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	k.generate(Period{2026, 10})
	k.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, 30000, '2026-01-01', 2)
		ON CONFLICT DO NOTHING`, ids.New())
	fin := Staff{ID: 31, Role: enum.RoleFinance}
	rb, err := k.s.RequestRebate(k.ctx, fin, seller, Period{2026, 10}, 0, "新卖家激励")
	if err != nil {
		t.Fatal(err)
	}
	want := k.fee(e) - 3_000_000
	if rb.Status != enum.ApprovalStatus(enum.ApprovalApproved) || rb.EntryID == nil {
		t.Fatalf("one-step rebate %+v", rb)
	}
	if k.int64(`SELECT count(*) FROM fee_rebates WHERE seller_id = $1 AND created_by = 31 AND reviewed_by = 31 AND status = 2 AND rebate_amount = $2`,
		seller, want) != 1 {
		t.Fatal("rebate must be approved in one step")
	}
	if k.oneStepAudits(ids.Format(ids.FeeRebate, mustID(t, ids.FeeRebate, rb.ID))) != 1 {
		t.Fatal("one_step audit")
	}
	st := k.statementOf(seller, Period{2026, 10})
	if st.Totals.Adjustment != want || st.Totals.Payable+st.Totals.Carry != k.income(e)+want {
		t.Fatalf("statement must include the rebate %+v", st.Totals)
	}
	k.invariants()
}

func mustID(t *testing.T, kind ids.Kind, s string) int64 {
	t.Helper()
	id, err := ids.Parse(kind, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 存量待复核的集中度复核与服务费返还也由 RunOneStepBacklog 按原复核逻辑收口（写 approval.one_step，不禁用风险检查）。
func TestD84OneStepBacklogRebateAndConcentration(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	ctx := context.Background()
	// 待复核的服务费返还（先建：这张单要能正常锁定，不能被下面的低集中度门槛拦）
	s2, _, _ := k.lockedStatement(enum.KYCEnterprise, 100_000_000)
	k.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, 30000, '2026-01-01', 2)
		ON CONFLICT DO NOTHING`, ids.New())
	rb, err := k.s.RequestRebate(k.ctx, Staff{ID: 31, Role: enum.RoleFinance}, s2, Period{2026, 10}, 0, "新卖家激励")
	if err != nil || rb.Status != enum.ApprovalStatus(enum.ApprovalPending) {
		t.Fatalf("pending rebate %+v %v", rb, err)
	}
	// 待复核的集中度复核
	k.setJSON("concentration_min_amount", `1000000`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	sep := k.concentratedStatement(seller, big, small, Period{2026, 10}, 90_000_000)
	var lb *LockBlocked
	if _, err := k.s.Lock(ctx, 7, sep.ID); !errors.As(err, &lb) {
		t.Fatalf("first hit must block %v", err)
	}
	rv, err := k.s.RequestConcentrationReview(ctx, Staff{ID: 7, Role: enum.RoleSuper}, sep.ID, "pass", "老客户", 0)
	if err != nil || rv.Status != enum.ApprovalStatus(enum.ApprovalPending) {
		t.Fatalf("pending concentration review %+v %v", rv, err)
	}
	k.singleAdmin(true)
	if n, err := k.s.RunOneStepBacklog(ctx); err != nil || n != 2 {
		t.Fatalf("backlog: %d %v", n, err)
	}
	if k.int64(`SELECT count(*) FROM statement_concentration_reviews WHERE statement_id = $1 AND status = 2 AND reviewer_id = 7 AND applicant_id = 7`, sep.ID) != 1 ||
		k.oneStepAudits(ids.Format(ids.Statement, sep.ID)) != 1 {
		t.Fatal("concentration review not closed")
	}
	if _, err := k.s.Lock(ctx, 7, sep.ID); err != nil {
		t.Fatalf("statement should lock after the review: %v", err)
	}
	if k.int64(`SELECT count(*) FROM fee_rebates WHERE seller_id = $1 AND status = 2 AND reviewed_by = 31`, s2) != 1 ||
		k.oneStepAudits(ids.Format(ids.FeeRebate, mustID(t, ids.FeeRebate, rb.ID))) != 1 {
		t.Fatal("rebate not applied")
	}
	if n, _ := k.s.RunOneStepBacklog(ctx); n != 0 {
		t.Fatal("idempotent")
	}
}

// 付款失败、卖家实名户名更新后更正了户名（与原账户户名不同）：不自动重试，失败原因带「须人工处理」标记进财务待办。
func TestD84FailedRetryManualWhenHolderChanged(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(true)
	k.exec(`UPDATE system_settings SET value = '100000000' WHERE key = 'settle_review_threshold'`)
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	sup := Staff{ID: 13, Role: enum.RoleSuper}
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	id := reqIDOf(t, r)
	if _, err := k.upload(seller, id, "44447777", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.ApproveRequest(k.ctx, sup, id, AdminRequestAction{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.MarkFailed(k.ctx, sup, id, "退票"); err != nil {
		t.Fatal(err)
	}
	// 实名户名更新，卖家把收款账户户名改成新名字（checkHolder 要求与实名一致），核验通过
	newName := "改名后的主体"
	k.exec(`UPDATE identity_verifications SET real_name = $2 WHERE user_id = $1`, seller, newName)
	k.clk.Advance(time.Minute)
	if _, err := k.s.UpdatePayoutAccount(k.ctx, seller, acc, PayoutInput{HolderName: &newName}); err != nil {
		t.Fatal(err)
	}
	k.clk.Advance(4 * 24 * time.Hour)
	if n, err := k.s.RunFailedRetry(k.ctx); err != nil || n != 0 {
		t.Fatalf("holder changed must go to finance: %d %v", n, err)
	}
	if k.int64(`SELECT count(*) FROM settlement_requests WHERE id = $1 AND status = $2 AND fail_reason LIKE $3`,
		id, enum.SettleFailed, "%"+failManualMarker+"%") != 1 {
		t.Fatal("must mark the request as needing a human")
	}
	var first string
	if err := k.db.QueryRow(k.ctx, `SELECT fail_reason FROM settlement_requests WHERE id = $1`, id).Scan(&first); err != nil {
		t.Fatal(err)
	}
	// 再跑一轮不重复追加标记
	if n, _ := k.s.RunFailedRetry(k.ctx); n != 0 {
		t.Fatal("must not retry")
	}
	var second string
	if err := k.db.QueryRow(k.ctx, `SELECT fail_reason FROM settlement_requests WHERE id = $1`, id).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("marker appended twice: %q -> %q", first, second)
	}
}

// 存量「不结算」操作：钱已经出平台（对账单已结清）的不自动冲回，留给财务；对账单仍可结算时照常收口。
func TestD84OneStepBacklogSkipsVoidAfterPaid(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	_, _, st := k.lockedStatement(enum.KYCEnterprise, 100_000_000)
	entry := k.int64(`SELECT id FROM settlement_entries WHERE statement_id = $1 AND type = 1 LIMIT 1`, st.ID)
	fin := Staff{ID: 21, Role: enum.RoleFinance}
	if _, err := k.s.RequestEntryAction(k.ctx, fin, entry, ActionVoid, 0, "判定不结算"); err != nil {
		t.Fatal(err)
	}
	k.exec(`UPDATE statements SET status = $2 WHERE id = $1`, st.ID, enum.StatementPaid)
	k.singleAdmin(true)
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 0 {
		t.Fatalf("paid statement must not be clawed back automatically: %d %v", n, err)
	}
	if k.int64(`SELECT status FROM settlement_entry_actions WHERE entry_id = $1`, entry) != int64(enum.ApprovalPending) {
		t.Fatal("must stay for finance")
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE reverses_entry_id = $1`, entry) != 0 {
		t.Fatal("no automatic reversal on a paid statement")
	}
	// 财务把对账单改回未结清（或新单）后照常收口
	k.exec(`UPDATE statements SET status = $2 WHERE id = $1`, st.ID, enum.StatementLocked)
	if n, err := k.s.RunOneStepBacklog(k.ctx); err != nil || n != 1 {
		t.Fatalf("backlog on a settled-but-not-paid statement: %d %v", n, err)
	}
	if k.int64(`SELECT count(*) FROM settlement_entries WHERE reverses_entry_id = $1`, entry) != 1 {
		t.Fatal("void applied")
	}
}

// 存量集中度复核：对账单已作废的按「不放行」关闭，不再每分钟重试卡住。
func TestD84OneStepBacklogClosesVoidedConcentration(t *testing.T) {
	k := newKit(t)
	k.singleAdmin(false)
	ctx := context.Background()
	k.exec(`UPDATE system_settings SET value = '1000000' WHERE key = 'concentration_min_amount'`)
	seller := k.user(enum.KYCEnterprise, "s", true)
	big := k.user(enum.KYCIndividual, "b1", false)
	small := k.user(enum.KYCIndividual, "b2", false)
	sep := k.concentratedStatement(seller, big, small, Period{2026, 10}, 90_000_000)
	var lb *LockBlocked
	if _, err := k.s.Lock(ctx, 7, sep.ID); !errors.As(err, &lb) {
		t.Fatalf("want block %v", err)
	}
	if _, err := k.s.RequestConcentrationReview(ctx, Staff{ID: 7, Role: enum.RoleFinance}, sep.ID, "pass", "老客户", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.Regenerate(ctx, sep.ID, "明细有误，重出"); err != nil {
		t.Fatal(err)
	}
	k.singleAdmin(true)
	if n, err := k.s.RunOneStepBacklog(ctx); err != nil || n != 1 {
		t.Fatalf("voided statement review must be closed: %d %v", n, err)
	}
	if k.int64(`SELECT count(*) FROM statement_concentration_reviews WHERE statement_id = $1 AND status = 3 AND review_note LIKE '%已作废%'`, sep.ID) != 1 {
		t.Fatal("review must be closed as not approved")
	}
	if n, _ := k.s.RunOneStepBacklog(ctx); n != 0 {
		t.Fatal("idempotent")
	}
}
