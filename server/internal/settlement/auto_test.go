package settlement

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/settings"
)

func (k *kit) setInt(key string, v int64) {
	k.exec(`INSERT INTO system_settings (key, value) VALUES ($1, to_jsonb($2::bigint)) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, v)
	k.s.Settings.Invalidate()
}

func (k *kit) platformInvoice() {
	k.exec(`INSERT INTO system_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, PlatformInvoiceInfoKey,
		`{"name":"示例平台科技有限公司","tax_no":"91110000MA00000000","address_phone":"北京 010-1","bank_account":"示例银行 1"}`)
	k.s.Settings.Invalidate()
}

func (k *kit) invoiceFile(seller int64, key string) {
	k.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, 2, 1, $3, 'application/pdf', 1, 'x')`, ids.New(), key, seller)
}

func (k *kit) upload(seller, reqID int64, no string, total int64) (*SettlementRequest, error) {
	k.t.Helper()
	key := "inv/" + no + ".pdf"
	k.invoiceFile(seller, key)
	tax := int64(0)
	return k.s.UploadInvoice(k.ctx, seller, reqID, InvoiceInput{No: no, Date: "2026-11-01", TotalMicros: total, TaxMicros: &tax, FileKeys: []string{key}})
}

func reqIDOf(t *testing.T, r *SettlementRequest) int64 {
	id, err := ids.Parse(ids.SettlementRequest, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 保存后调核验渠道；一致 → 系统「已验证」（审计 actor=系统 + 规则），冷却期不省；不一致 / 退票 → 留在待验证，只记结论。
// 没有开关；渠道不可用时按实名户名比对自动验证；反复付款失败的账户转人工。
func TestPayoutChannelVerify(t *testing.T) {
	k := newKit(t)
	k.s.AccountVerify = accountverify.Fake{}
	seller := k.user(enum.KYCIndividual, "s"+ids.Encode(ids.New()), true)
	name := k.name(seller)
	kind := enum.AccountPersonal
	mk := func(no string) *PayoutAccount {
		t.Helper()
		acc, err := k.s.CreatePayoutAccount(k.ctx, seller, PayoutInput{HolderName: &name, AccountNo: &no, BankName: ptr("招商银行"), AccountKind: &kind})
		if err != nil {
			t.Fatal(err)
		}
		return acc
	}
	ok := mk("6222020000001234")
	if ok.Status != enum.PayoutAccountStatus(enum.PayoutVerified) || ok.VerifyMethod == nil || *ok.VerifyMethod != "channel" || !ok.InCooldown || ok.Usable {
		t.Fatalf("matched should verify but keep cooldown: %+v", ok)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'payout_account.verify' AND actor_type = $2 AND auto_rule = $3`,
		ok.ID, enum.ActorSystem, rulePayoutVerify.Name) != 1 {
		t.Fatal("auto verify audit")
	}
	bad := mk("6222020000000000")
	if bad.Status != enum.PayoutAccountStatus(enum.PayoutPending) || bad.ChannelOutcome == nil || *bad.ChannelOutcome != "mismatched" {
		t.Fatalf("mismatch stays pending: %+v", bad)
	}
	// 渠道不可用 / 没接入（生产现状）→ 户名与实名主体一致、类型相符的自动验证（kyc_name_match）
	down := mk("6222020000005555")
	if down.Status != enum.PayoutAccountStatus(enum.PayoutVerified) || *down.ChannelOutcome != "unavailable" || down.VerifyMethod == nil ||
		*down.VerifyMethod != "kyc_name_match" || !down.InCooldown {
		t.Fatalf("unavailable verifies by KYC name: %+v", down)
	}
	k.s.AccountVerify = accountverify.Unconfigured{}
	prod := mk("6222020000006789")
	if prod.Status != enum.PayoutAccountStatus(enum.PayoutVerified) || *prod.VerifyMethod != "kyc_name_match" {
		t.Fatalf("unconfigured: %+v", prod)
	}
	// 例外：同一账户累计付款失败两次及以上，改账户后不再自动验证，转财务
	for i := 0; i < 2; i++ {
		k.exec(`INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot, status, fail_count, failed_at)
			VALUES ($1::bigint, 'SR-F-'||$1::text, $2, '{1}', 1000000, jsonb_build_object('payout_account_id', $3::text), $4, 1, now())`,
			ids.New(), seller, prod.ID, enum.SettleFailed)
	}
	pid, _ := ids.Parse(ids.PayoutAccount, prod.ID)
	no := "6222020000007777"
	again, err := k.s.UpdatePayoutAccount(k.ctx, seller, pid, PayoutInput{AccountNo: &no})
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != enum.PayoutAccountStatus(enum.PayoutPending) {
		t.Fatalf("repeated payment failures must go to finance: %+v", again)
	}
}

// 上传发票后系统查验；一致自动过发票关；不符自动退回（顺延期限、可申请人工查验，之后不再自动退回，财务须勾「已人工查验」）；
// 服务不可用留给财务人工查验。
func TestSellerInvoiceAutoCheck(t *testing.T) {
	k := newKit(t)
	k.s.InvoiceCheck = invoicecheck.Fake{}
	k.platformInvoice()
	fin := Staff{ID: 11, Role: enum.RoleFinance}
	newReq := func() (int64, int64, int64) {
		seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
		acc := k.payout(seller, enum.AccountCorporate, true)
		r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
		if err != nil {
			t.Fatal(err)
		}
		return seller, reqIDOf(t, r), st.Totals.Payable
	}

	// 1. 一致
	s1, r1, amt := newReq()
	got, err := k.upload(s1, r1, "11112222", amt)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.SettlementStatus(enum.SettleReviewing) || got.Invoice == nil || got.Invoice.VerifyOutcome == nil ||
		*got.Invoice.VerifyOutcome != "matched" || got.Invoice.State != "verified" {
		t.Fatalf("matched %+v", got.Invoice)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND auto_rule = $2`, got.ID, ruleInvoicePass.Name) != 1 {
		t.Fatal("pass audit")
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin, r1, AdminRequestAction{}); err != nil {
		t.Fatalf("approve matched without manual check: %v", err)
	}

	// 2. 金额不符（…8888）→ 自动退回
	s2, r2, amt2 := newReq()
	k.clk.Advance(29 * 24 * time.Hour) // 临近 30 天开票期限
	got, err = k.upload(s2, r2, "11118888", amt2)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.SettlementStatus(enum.SettleInvoicePending) || got.InvoiceState != "returned" || got.ReturnedInvoice == nil || !got.CanRecheck {
		t.Fatalf("mismatch should be returned: %+v", got)
	}
	if got.InvoiceDeadline == nil || got.InvoiceDeadline.Before(k.clk.Now().Add(7*24*time.Hour-time.Minute)) {
		t.Fatalf("deadline should extend to +7d: %v", got.InvoiceDeadline)
	}
	if n, err := k.s.ExpireInvoicePending(k.ctx); err != nil || n != 0 {
		t.Fatalf("extended request must not expire: %d %v", n, err)
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '发票被系统退回' AND target LIKE '/account?tab=auto-reviews%'`, s2) != 1 {
		t.Fatal("adverse message with review entry")
	}
	if _, err := k.s.RequestInvoiceRecheck(k.ctx, s2, r2, "短"); errCode(err) != "invalid_request" {
		t.Fatalf("reason required: %v", err)
	}
	got, err = k.s.RequestInvoiceRecheck(k.ctx, s2, r2, "票面金额与我开具的一致，请人工核对")
	if err != nil || got.Status != enum.SettlementStatus(enum.SettleReviewing) || got.Invoice == nil || got.Invoice.RecheckAt == nil {
		t.Fatalf("recheck %+v %v", got, err)
	}
	if err := k.s.VerifySellerInvoice(k.ctx, r2, &fin.ID); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT status FROM settlement_requests WHERE id = $1`, r2) != int64(enum.SettleReviewing) {
		t.Fatal("after recheck request the system must not return it again")
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin, r2, AdminRequestAction{Note: "x"}); errCode(err) != "invalid_request" {
		t.Fatalf("needs manual check: %v", err)
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin, r2, AdminRequestAction{ManualChecked: true, Note: "国税平台查验一致"}); err != nil {
		t.Fatal(err)
	}

	// 3. 服务不可用（…5555）→ 留在待审核，财务人工查验
	s3, r3, amt3 := newReq()
	got, err = k.upload(s3, r3, "11115555", amt3)
	if err != nil || got.Status != enum.SettlementStatus(enum.SettleReviewing) || *got.Invoice.VerifyOutcome != "unavailable" {
		t.Fatalf("unavailable %+v %v", got, err)
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin, r3, AdminRequestAction{Note: "ok"}); errCode(err) != "invalid_request" {
		t.Fatalf("unavailable needs manual check: %v", err)
	}

	// 查验不一致时财务一次操作「已查验并通过」（勾已人工查验 + 写结果 + 通过）
	if _, err := k.s.ApproveRequest(k.ctx, fin, r3, AdminRequestAction{Note: "国税平台查验一致", ManualChecked: true}); err != nil {
		t.Fatalf("manual checked approve: %v", err)
	}
}

// secondStatement 给卖家再出一张 11 月的对账单并锁定。
func (k *kit) secondStatement(seller, buyer, gross int64) *Statement {
	k.t.Helper()
	k.deal(seller, buyer, gross, bj(2026, 11, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 12, 10, 3))
	k.release()
	if _, err := k.s.Generate(k.ctx, Period{2026, 11}, seller); err != nil {
		k.t.Fatal(err)
	}
	st := k.statementOf(seller, Period{2026, 11})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		k.t.Fatal(err)
	}
	st, err := k.s.Lock(k.ctx, 7, st.ID)
	if err != nil {
		k.t.Fatal(err)
	}
	return st
}

// （内置，没有开关）：第一次结算 / 账户第一次收款转人工；之后的小额、查验一致、风险全绿的系统初审到待付款；
// 近 30 天系统初审合计加本笔达到两人复核线的转人工（防拆单）；初审后新出现争议的退回人工、不能付。
func TestSettleAutoReview(t *testing.T) {
	k := newKit(t)
	k.s.InvoiceCheck = invoicecheck.Fake{}
	k.platformInvoice()
	fin := Staff{ID: 11, Role: enum.RoleFinance}
	seller, buyer, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	r1 := reqIDOf(t, r)
	if _, err := k.upload(seller, r1, "22221111", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if n, err := k.s.RunAutoReview(k.ctx); err != nil || n != 0 {
		t.Fatalf("first settlement must go manual: %d %v", n, err)
	}
	var note string
	k.db.QueryRow(k.ctx, `SELECT auto_review_note FROM settlement_requests WHERE id = $1`, r1).Scan(&note)
	if !strings.Contains(note, "第一次结算") || !strings.Contains(note, "第一次收款") {
		t.Fatalf("note %q", note)
	}
	if _, err := k.s.ApproveRequest(k.ctx, fin, r1, AdminRequestAction{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.MarkPaid(k.ctx, fin, r1, AdminRequestAction{BankSerial: "B1", PaidOn: "2026-11-12", VoucherKey: "pay/v.pdf"}); err != nil {
		t.Fatal(err)
	}

	// 第二张：账户已收过款、30 天前改的
	st2 := k.secondStatement(seller, buyer, 200_000_000)
	k.exec(`UPDATE payout_accounts SET changed_at = $2 WHERE id = $1`, acc, k.clk.Now().AddDate(0, 0, -40))
	r, err = k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st2.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	r2 := reqIDOf(t, r)
	if _, err := k.upload(seller, r2, "22222222", st2.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	// 拆单：近 30 天系统已初审 4.99 万（造数据），加本笔 ≥ 5 万 → 人工
	k.exec(`INSERT INTO auto_actions (id, rule, rule_version, object_type, object_id, repeat_key, user_id, outcome, amount, fund, basis, created_at)
		VALUES ($1, $2, 1, 'settlement_request', 'sr_fake', 'x', $3, 1, 49900000000, true, '{}', $4)`, ids.New(), ruleSettleApprove.Name, seller, k.clk.Now().AddDate(0, 0, -3))
	if n, _ := k.s.RunAutoReview(k.ctx); n != 0 {
		t.Fatal("split should go manual")
	}
	k.db.QueryRow(k.ctx, `SELECT auto_review_note FROM settlement_requests WHERE id = $1`, r2).Scan(&note)
	if !strings.Contains(note, "防拆单") {
		t.Fatalf("split note %q", note)
	}
	k.exec(`DELETE FROM auto_actions WHERE object_id = 'sr_fake'`)
	k.exec(`UPDATE settlement_requests SET auto_review_at = NULL, auto_review_note = NULL WHERE id = $1`, r2)
	if n, err := k.s.RunAutoReview(k.ctx); err != nil || n != 1 {
		t.Fatalf("auto approve %d %v", n, err)
	}
	rq, _ := k.s.loadReq(k.ctx, k.db, r2, false)
	if rq.Status != enum.SettleApproved || rq.AutoRule == nil || rq.Reviewer != nil {
		t.Fatalf("auto approved %+v", rq)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'settlement_request.approve' AND object_id = $1 AND actor_type = $2 AND auto_rule = $3`,
		ids.Format(ids.SettlementRequest, r2), enum.ActorSystem, ruleSettleApprove.Name) != 1 {
		t.Fatal("auto approve audit")
	}
	// 付款前新出现争议：登记付款不再把单退回（钱可能已付出），没写说明的拒绝并提示；单子仍是待付款
	k.exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1::bigint, 'DP-'||$1::text, $2, $3, 1, $4)`,
		ids.New(), buyer, seller, enum.DisputeOpen)
	if _, err := k.s.MarkPaid(k.ctx, fin, r2, AdminRequestAction{BankSerial: "B2", PaidOn: "2026-12-12", VoucherKey: "pay/v2.pdf"}); errCode(err) != "conflict" ||
		!strings.Contains(err.Error(), "未结争议") {
		t.Fatalf("risky mark-paid without note must be refused: %v", err)
	}
	rq, _ = k.s.loadReq(k.ctx, k.db, r2, false)
	if rq.Status != enum.SettleApproved || rq.AutoRule == nil {
		t.Fatalf("mark-paid must not revert %+v", rq)
	}
	// 付款前的拦截在任务里：退回人工审核（付款页不再显示）
	if _, err := k.s.RunAutoReview(k.ctx); err != nil {
		t.Fatal(err)
	}
	rq, _ = k.s.loadReq(k.ctx, k.db, r2, false)
	if rq.Status != enum.SettleReviewing || rq.AutoRule != nil || rq.AutoReviewNote == nil || !strings.Contains(*rq.AutoReviewNote, "未结争议") {
		t.Fatalf("reverted %+v", rq)
	}
	// 财务其实已经在网银付了：写一句说明后仍能登记，风险项与说明记进审计
	if _, err := k.s.MarkPaid(k.ctx, fin, r2, AdminRequestAction{BankSerial: "B2", PaidOn: "2026-12-12", VoucherKey: "pay/v2.pdf"}); errCode(err) != "conflict" {
		t.Fatalf("reverted without note: %v", err)
	}
	if _, err := k.s.MarkPaid(k.ctx, fin, r2, AdminRequestAction{BankSerial: "B2", PaidOn: "2026-12-12", VoucherKey: "pay/v2.pdf",
		Note: "退回前已在网银付出"}); err != nil {
		t.Fatalf("paid with note: %v", err)
	}
	if rq, _ = k.s.loadReq(k.ctx, k.db, r2, false); rq.Status != enum.SettleDone {
		t.Fatalf("done %+v", rq)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'settlement_request.mark_paid_with_risk' AND object_id = $1 AND actor_type = $2`,
		ids.Format(ids.SettlementRequest, r2), enum.ActorStaff) != 1 {
		t.Fatal("risk audit")
	}
}

// 确认时选「锁定后自动申请结算」并记住；锁定后系统代提交（审计 actor=系统 + 规则）；不足最低结算金额累积；
// 账户不可用写明原因不结束；进度条当前步在等卖家上传发票。
func TestAfterLockAutoSettle(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCEnterprise, "s"+ids.Encode(ids.New()), true)
	buyer := k.user(enum.KYCIndividual, "b"+ids.Encode(ids.New()), false)
	k.deal(seller, buyer, 300_000_000, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if _, err := k.s.Generate(k.ctx, Period{2026, 10}, seller); err != nil {
		t.Fatal(err)
	}
	st := k.statementOf(seller, Period{2026, 10})
	settle := AfterLockSettle
	if _, err := k.s.ConfirmWith(k.ctx, seller, st.ID, &ConfirmOption{AfterLock: &settle, Remember: true}); err != nil {
		t.Fatal(err)
	}
	if p, _ := k.s.GetSettlePrefs(k.ctx, seller); p.AfterLock != "settle" {
		t.Fatalf("prefs %+v", p)
	}
	if _, err := k.s.Lock(k.ctx, 7, st.ID); err != nil {
		t.Fatal(err)
	}
	// 还没有收款账户：写明原因，不结束
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 0 {
		t.Fatalf("no account %d %v", n, err)
	}
	got, _ := getStmt(k.ctx, k.db, st.ID, false)
	if got.AfterLockDoneAt != nil || got.AfterLockNote == nil || !strings.Contains(*got.AfterLockNote, "收款账户") {
		t.Fatalf("no account note %+v", got.AfterLockNote)
	}
	k.payout(seller, enum.AccountCorporate, true)
	// 不足最低结算金额：累积
	k.setInt(settings.SettleMin, 1_000_000_000)
	if n, _ := k.s.RunAfterLock(k.ctx); n != 0 {
		t.Fatal("below min")
	}
	got, _ = getStmt(k.ctx, k.db, st.ID, false)
	if !strings.Contains(*got.AfterLockNote, "累积到下期") {
		t.Fatalf("below min note %q", *got.AfterLockNote)
	}
	k.setInt(settings.SettleMin, 100_000_000)
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 1 {
		t.Fatalf("auto settle %d %v", n, err)
	}
	var reqID int64
	if err := k.db.QueryRow(k.ctx, `SELECT id FROM settlement_requests WHERE seller_id = $1 AND status = $2`, seller, enum.SettleInvoicePending).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'settlement_request.create' AND object_id = $1 AND actor_type = $2 AND auto_rule = $3`,
		ids.Format(ids.SettlementRequest, reqID), enum.ActorSystem, ruleAfterLockSettle.Name) != 1 {
		t.Fatal("auto create audit")
	}
	got, _ = getStmt(k.ctx, k.db, st.ID, false)
	if got.AfterLockDoneAt == nil {
		t.Fatal("done")
	}
	d, err := k.s.statementDTO(k.ctx, k.db, got, false)
	if err != nil || d.AfterLock == nil || *d.AfterLock != "settle" || len(d.Progress) != 5 || d.Progress[2].State != "current" ||
		!strings.Contains(d.Progress[2].Waiting, "上传发票") || d.Progress[1].By != "财务" {
		t.Fatalf("progress %+v %v", d.Progress, err)
	}
	if n, _ := k.s.RunAfterLock(k.ctx); n != 0 {
		t.Fatal("only once")
	}
}
