package settlement

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/settings"
)

// monthStatement 给卖家出 2026 年 m 月（11 或 12）的对账单并确认；lock 为 true 时再锁定。
func (k *kit) monthStatement(seller, buyer, gross int64, m time.Month, lock bool) *Statement {
	k.t.Helper()
	p := Period{2026, m}
	k.deal(seller, buyer, gross, bj(2026, m, 3, 1))
	k.post()
	if m == 12 {
		k.clk.Set(bj(2027, 1, 10, 3))
	} else {
		k.clk.Set(bj(2026, m+1, 10, 3))
	}
	k.release()
	if _, err := k.s.Generate(k.ctx, p, seller); err != nil {
		k.t.Fatal(err)
	}
	st := k.statementOf(seller, p)
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		k.t.Fatal(err)
	}
	if lock {
		var err error
		if st, err = k.s.Lock(k.ctx, 7, st.ID); err != nil {
			k.t.Fatal(err)
		}
	}
	return st
}

func (k *kit) afterLockState(id int64) (done bool, note string) {
	k.t.Helper()
	var d *time.Time
	var n *string
	if err := k.db.QueryRow(k.ctx, `SELECT after_lock_done_at, after_lock_note FROM statements WHERE id = $1`, id).Scan(&d, &n); err != nil {
		k.t.Fatal(err)
	}
	if n != nil {
		note = *n
	}
	return d != nil, note
}

// 审查修复 1、4：等累积的锁定单每轮处理时，不能把同一卖家「已确认、还没锁定」的单标成已结束；锁定后两张合并申请。
// 自动申请过的单被取消回到锁定后，不再静默带进新的自动申请。已付款的单按实际去向写备注。
func TestAfterLockCarryOverAndRejected(t *testing.T) {
	k := newKit(t)
	seller, buyer, oct := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	k.exec(`UPDATE statements SET after_lock = 2 WHERE id = $1`, oct.ID)
	k.payout(seller, enum.AccountCorporate, true)
	k.setInt(settings.SettleMin, 1_000_000_000_000)
	nov := k.monthStatement(seller, buyer, 200_000_000, 11, false)
	k.exec(`UPDATE statements SET after_lock = 2 WHERE id = $1`, nov.ID)
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 0 {
		t.Fatalf("carry over %d %v", n, err)
	}
	if done, note := k.afterLockState(nov.ID); done || note != "" {
		t.Fatalf("confirmed-not-locked must stay pending: done=%v note=%q", done, note)
	}
	if done, note := k.afterLockState(oct.ID); done || !strings.Contains(note, "累积到下期") {
		t.Fatalf("oct %v %q", done, note)
	}
	if _, err := k.s.Lock(k.ctx, 7, nov.ID); err != nil {
		t.Fatal(err)
	}
	k.setInt(settings.SettleMin, 100_000_000)
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 1 {
		t.Fatalf("merge %d %v", n, err)
	}
	var reqID int64
	var stIDs []int64
	if err := k.db.QueryRow(k.ctx, `SELECT id, statement_ids FROM settlement_requests WHERE seller_id = $1 AND status = $2`, seller,
		enum.SettleInvoicePending).Scan(&reqID, &stIDs); err != nil {
		t.Fatal(err)
	}
	if len(stIDs) != 2 {
		t.Fatalf("oct + nov in one request: %v", stIDs)
	}

	// 卖家取消这张自动申请：两张单回到锁定，写明系统不再自动申请
	if _, err := k.s.CancelRequest(k.ctx, seller, reqID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{oct.ID, nov.ID} {
		if done, note := k.afterLockState(id); !done || !strings.Contains(note, "不再自动申请") {
			t.Fatalf("after cancel %d: %v %q", id, done, note)
		}
	}
	// 12 月对账单锁定后自动申请：只带 12 月这一张
	dec := k.monthStatement(seller, buyer, 300_000_000, 12, true)
	k.exec(`UPDATE statements SET after_lock = 2 WHERE id = $1`, dec.ID)
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 1 {
		t.Fatalf("dec %d %v", n, err)
	}
	if err := k.db.QueryRow(k.ctx, `SELECT statement_ids FROM settlement_requests WHERE seller_id = $1 AND status = $2`, seller,
		enum.SettleInvoicePending).Scan(&stIDs); err != nil {
		t.Fatal(err)
	}
	if len(stIDs) != 1 || stIDs[0] != dec.ID {
		t.Fatalf("cancelled statements must not be re-bundled: %v", stIDs)
	}

	// 已整单转入余额的单：备注照实写
	k.exec(`UPDATE statements SET status = $2, paid_via = $3, after_lock = 1, after_lock_done_at = NULL WHERE id = $1`, oct.ID, enum.StatementPaid,
		enum.PaidViaTransfer)
	if err := k.s.closeTakenAfterLock(context.Background(), seller); err != nil {
		t.Fatal(err)
	}
	if done, note := k.afterLockState(oct.ID); !done || note != "已由你自己整单转入余额" {
		t.Fatalf("paid note %v %q", done, note)
	}
}

// 审查修复 3：等待中的老单超过一轮 100 张时，新锁定的单下一轮也能轮到。
func TestAfterLockRotation(t *testing.T) {
	k := newKit(t)
	_, _, waiting := k.lockedStatement(enum.KYCEnterprise, 300_000_000) // 没有收款账户：一直在等
	k.exec(`UPDATE statements SET after_lock = 2 WHERE id = $1`, waiting.ID)
	// 复制出 100 张更早锁定、同样在等的单（同一卖家、不同账期）
	k.exec(`INSERT INTO statements SELECT (jsonb_populate_record(st, jsonb_build_object('id', st.id + g, 'statement_no', st.statement_no || '-' || g,
		'period_start', st.period_start - g * 31, 'period_end', st.period_end - g * 31, 'locked_at', st.locked_at - g * interval '1 hour'))).*
		FROM statements st, generate_series(1, 100) g WHERE st.id = $1`, waiting.ID)
	seller, _, fresh := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	k.exec(`UPDATE statements SET after_lock = 2 WHERE id = $1`, fresh.ID)
	k.payout(seller, enum.AccountCorporate, true)
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 0 {
		t.Fatalf("round 1 only sees the 100 oldest: %d %v", n, err)
	}
	if n, err := k.s.RunAfterLock(k.ctx); err != nil || n != 1 {
		t.Fatalf("round 2 must reach the fresh statement: %d %v", n, err)
	}
	if done, _ := k.afterLockState(fresh.ID); !done {
		t.Fatal("fresh statement auto-settled")
	}
}

// matchedCheck 无论号码都按「查验一致」返回（模拟查验渠道恢复）。
type matchedCheck struct{}

func (matchedCheck) Name() string { return "fake" }
func (matchedCheck) Verify(ctx context.Context, q invoicecheck.Query) (invoicecheck.Result, error) {
	q.Number = "00001111"
	return invoicecheck.Fake{}.Verify(ctx, q)
}

// 审查修复 2：财务「重新查验」得到新结论、退回后重传发票，都按新发票重新系统初审。
func TestAutoReviewRejudgeOnNewVerify(t *testing.T) {
	k := newKit(t)
	k.s.InvoiceCheck = invoicecheck.Fake{}
	k.platformInvoice()
	fin := Staff{ID: 11, Role: enum.RoleFinance}
	seller, _, st := k.lockedStatement(enum.KYCEnterprise, 300_000_000)
	acc := k.payout(seller, enum.AccountCorporate, true)
	r, err := k.s.CreateRequest(k.ctx, seller, CreateRequestInput{StatementIDs: []int64{st.ID}, PayoutAccountID: acc})
	if err != nil {
		t.Fatal(err)
	}
	id := reqIDOf(t, r)
	if _, err := k.upload(seller, id, "33335555", st.Totals.Payable); err != nil { // 查验服务不可用
		t.Fatal(err)
	}
	if _, err := k.s.RunAutoReview(k.ctx); err != nil {
		t.Fatal(err)
	}
	note := func() string {
		var n *string
		k.db.QueryRow(k.ctx, `SELECT auto_review_note FROM settlement_requests WHERE id = $1`, id).Scan(&n)
		if n == nil {
			return ""
		}
		return *n
	}
	if !strings.Contains(note(), "发票没有查验一致") {
		t.Fatalf("first judge %q", note())
	}
	k.s.InvoiceCheck = matchedCheck{}
	if err := k.s.VerifySellerInvoice(k.ctx, id, &fin.ID); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM settlement_requests WHERE id = $1 AND auto_review_at IS NULL AND auto_review_note IS NULL`, id) != 1 {
		t.Fatal("reverify must reset auto review")
	}
	if _, err := k.s.RunAutoReview(k.ctx); err != nil {
		t.Fatal(err)
	}
	if n := note(); n == "" || strings.Contains(n, "发票没有查验一致") || !strings.Contains(n, "第一次结算") {
		t.Fatalf("rejudged with new outcome %q", n)
	}
	// 财务退回发票、卖家重传：也清空重判
	if _, err := k.s.ReturnInvoice(k.ctx, fin, id, "抬头不对"); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM settlement_requests WHERE id = $1 AND auto_review_at IS NULL`, id) != 1 {
		t.Fatal("return must reset auto review")
	}
	if _, err := k.upload(seller, id, "33336666", st.Totals.Payable); err != nil {
		t.Fatal(err)
	}
	if k.int64(`SELECT count(*) FROM settlement_requests WHERE id = $1 AND status = $2 AND auto_review_at IS NULL`, id, enum.SettleReviewing) != 1 {
		t.Fatal("reupload pending auto review")
	}
}
