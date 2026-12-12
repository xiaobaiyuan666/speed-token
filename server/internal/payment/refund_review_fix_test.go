package payment

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// payGift 充值 amount 并附赠 gift，paid_at 往前挪 48 小时（不触发「短时全额退款」重点审核）。
func (f *fx) payGift(uid, amount, gift int64) string {
	f.t.Helper()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: uid, Amount: amount, Channel: enum.ChannelWechat})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET gift_amount = $2 WHERE order_no = $1`, res.Order.OrderNo, gift)
	req, _, _ := f.mock.BuildNotify(res.Order.OrderNo, money.Micros(amount))
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(httptest.NewRecorder(), req)
	f.clk.Advance(48 * time.Hour)
	f.exec(`UPDATE recharge_orders SET paid_at = $2 WHERE order_no = $1`, res.Order.OrderNo, f.clk.Now().Add(-48*time.Hour))
	return res.Order.OrderNo
}

func (f *fx) dispute(no string, amount int64) int64 {
	f.t.Helper()
	seller := f.scalar(`SELECT COALESCE((SELECT id FROM users WHERE phone = '13700000099'), 0)`)
	if seller == 0 {
		seller = f.newUser("13700000099", enum.KYCNone)
	}
	did := ids.New()
	f.exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1, $2, $3, $4, 1, 1)`, did, no, f.user, seller)
	f.exec(`INSERT INTO dispute_items (id, dispute_id, usage_record_id, amount) VALUES ($1, $2, $3, $4)`, ids.New(), did, ids.New(), amount)
	return did
}

// 结算时要扣回的赠送不算进「退后余额」。充值 100 赠 20，退全部 100：剩余 = 120 − 100 − 扣回 20 = 0，要暂停 Key。
func TestKeepKeysCountsGiftClawback(t *testing.T) {
	f := newFx(t)
	f.lowBalanceModel("m-gift", 5_000_000)
	no := f.payGift(f.user, 100_000_000, 20_000_000)
	p, err := f.s.PreviewRefundAll(f.ctx, f.user, no, 50_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if p.TotalMicros != 100_000_000 || p.GiftClawbackMicros != 20_000_000 || p.KeepKeys {
		t.Fatalf("refund all should pause when gift is clawed back: %+v", p)
	}
	// 逐单退 50：扣回 10，剩余 120 − 50 − 10 = 60 > 5，不停 Key
	if p.ApplyKeepKeys == nil || !*p.ApplyKeepKeys || p.ApplyGiftClawback == nil || *p.ApplyGiftClawback != 10_000_000 {
		t.Fatalf("single preview %+v %+v", p.ApplyKeepKeys, p.ApplyGiftClawback)
	}
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !rf.KeysPaused || rf.HeldAmount != 0 {
		t.Fatalf("full refund with gift should pause: %+v", rf)
	}
}

// 已有暂停 Key 的单子在等结算时，新申请一律按暂停 Key 处理，不当场冻结、不记「不停 Key」。
func TestKeepKeysPausedWhenOtherPausedPending(t *testing.T) {
	f := newFx(t)
	// 第一笔申请时低余额阈值高（退后余额不够 → 暂停 Key），之后调回 5 元：第二笔本来能不停 Key，因第一笔暂停中仍按暂停处理
	f.lowBalanceModel("m-pend", 160_000_000)
	a := f.pay(f.user, 100_000_000)
	b := f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	if rf, err := f.s.ApplyRefund(f.ctx, f.user, a, 50_000_000); err != nil || !rf.KeysPaused {
		t.Fatalf("first %v %+v", err, rf)
	}
	f.exec(`UPDATE models_catalog SET low_balance_threshold = 5000000 WHERE model_code = 'm-pend'`)
	p, err := f.s.PreviewRefundAll(f.ctx, f.user, b, 10_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if p.KeepKeys || p.ApplyKeepKeys == nil || *p.ApplyKeepKeys {
		t.Fatalf("preview should pause while another paused refund is waiting: %+v", p)
	}
	rf, err := f.s.ApplyRefund(f.ctx, f.user, b, 10_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !rf.KeysPaused || rf.HeldAmount != 0 || f.wallet(f.user).Frozen != 0 {
		t.Fatalf("second should pause: %+v", rf)
	}
	if n := f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'recharge_refund.keep_keys'`); n != 0 {
		t.Fatalf("no keep_keys action expected, got %d", n)
	}
}

// 整批不停 Key 的系统决定每张退款单各记一条（按 RF 单号查得到，依据带批次号）。
func TestRefundAllKeepKeysPerRefund(t *testing.T) {
	f := newFx(t)
	f.lowBalanceModel("m-batch", 5_000_000)
	f.pay(f.user, 100_000_000)
	f.clk.Advance(time.Hour)
	f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	f.dispute("DK1", 30_000_000) // 可申请 170，剩余 30 > 5
	res, err := f.s.ApplyRefundAll(f.ctx, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if res.KeysPaused || len(res.Refunds) != 2 || res.TotalMicros != 170_000_000 {
		t.Fatalf("apply all %+v", res)
	}
	for _, r := range res.Refunds {
		if n := f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'recharge_refund.keep_keys' AND object_type = 'recharge_refund' AND object_id = $1
			AND basis->>'batch_no' = $2`, r.RefundNo, res.BatchNo); n != 1 {
			t.Fatalf("keep_keys action for %s: %d", r.RefundNo, n)
		}
		if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge_refund.keep_keys' AND object_id = $1 AND actor_type = $2`,
			r.RefundNo, enum.ActorSystem); n != 1 {
			t.Fatalf("keep_keys audit for %s: %d", r.RefundNo, n)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM auto_actions WHERE object_type = 'recharge_refund_batch'`); n != 0 {
		t.Fatalf("batch-level action should be gone: %d", n)
	}
}

// 同一批已有单子结算进了财务审核，再取消整批拒绝，不会只撤掉一部分。
func TestRefundCancelBatchAfterPartialSettle(t *testing.T) {
	f := newFx(t)
	f.pay(f.user, 50_000_000)
	f.clk.Advance(time.Hour)
	f.pay(f.user, 30_000_000)
	f.clk.Advance(48 * time.Hour)
	res, err := f.s.ApplyRefundAll(f.ctx, f.user)
	if err != nil || len(res.Refunds) != 2 {
		t.Fatalf("apply all %v %+v", err, res)
	}
	f.clk.Advance(16 * time.Minute)
	if err := f.s.settleOne(f.ctx, res.Refunds[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.CancelRefund(f.ctx, f.user, res.Refunds[1].RefundNo); code(err) != httpx.CodeConflict || !strings.Contains(err.Error(), "1 笔已进入财务审核") {
		t.Fatalf("cancel after partial settle: %v", err)
	}
	if got := f.refund(res.Refunds[1].RefundNo); got.Status != enum.RefundSettling {
		t.Fatalf("second should still settle: %+v", got)
	}
	if got := f.refund(res.Refunds[0].RefundNo); got.Status != enum.RefundReviewing {
		t.Fatalf("first should be reviewing: %+v", got)
	}
}

// 重算时已有的争议金额留在钱包里，之后买家花掉这部分，财务照样能通过。
func TestRefundApproveAfterSpendingDisputedPart(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	f.dispute("DS1", 50_000_000)
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if got.Status != enum.RefundReviewing || *got.RefundableAmount != 50_000_000 {
		t.Fatalf("settled %+v", got)
	}
	f.consume(f.user, 30_000_000) // 留下的 50 花掉 30，剩 20 < 争议 50
	if msg, err := disputeApproveBlock(f.ctx, f.pool, got, f.wallet(f.user).CashRefundable); err != nil || msg != "" {
		t.Fatalf("should not block: %q %v", msg, err)
	}
	done, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, "")
	if err != nil || done.Status != enum.RefundDone {
		t.Fatalf("approve %v %+v", err, done)
	}
}
