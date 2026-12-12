package payment

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// lowBalanceModel 加一个启用模型，低余额阈值为 th（微元）。
func (f *fx) lowBalanceModel(code string, th int64) {
	f.t.Helper()
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
		count_method, low_balance_threshold) VALUES ($1, $1, 'v', 1, 1000000, 1000000, 1000000, 1000000, 1, $2)`, code, th)
}

func (f *fx) paused(uid int64) bool {
	f.t.Helper()
	v, err := wallet.RefundSettling(f.ctx, f.pool, uid)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

// 申请后剩余余额仍高于低余额阈值 → 申请时冻结、不停 Key；在途消费扣成负数的先从冻结里补回，多冻的退回。
func TestRefundKeepKeys(t *testing.T) {
	f := newFx(t)
	f.lowBalanceModel("m-keep", 5_000_000)
	no := f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 30_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if rf.KeysPaused || rf.HeldAmount != 30_000_000 || f.paused(f.user) {
		t.Fatalf("want keep keys: %+v", rf)
	}
	w := f.wallet(f.user)
	if w.CashRefundable != 70_000_000 || w.Frozen != 30_000_000 {
		t.Fatalf("wallet after apply %+v", w)
	}
	if tgt, _ := wallet.BudgetFor(f.ctx, f.pool, w); tgt != 70_000_000 {
		t.Fatalf("budget should be C+D without the held part: %d", tgt)
	}
	if n := f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'recharge_refund.keep_keys' AND object_id = $1`, rf.RefundNo); n != 1 {
		t.Fatalf("keep_keys auto action %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge_refund.keep_keys' AND object_id = $1 AND actor_type = $2`, rf.RefundNo, enum.ActorSystem); n != 1 {
		t.Fatalf("keep_keys system audit %d", n)
	}
	// 等待期内在途请求把可退现金扣成负数（-10）：重算可退 = min(30, -10 + 30) = 20，多冻的 10 退回补上欠款
	f.consume(f.user, 80_000_000)
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if got.Status != enum.RefundReviewing || *got.RefundableAmount != 20_000_000 {
		t.Fatalf("settled %+v", got)
	}
	if w := f.wallet(f.user); w.CashRefundable != 0 || w.Frozen != 20_000_000 {
		t.Fatalf("wallet after settle %+v", w)
	}
	// 驳回：冻结退回
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), got.ID, "测试"); err != nil {
		t.Fatal(err)
	}
	if w := f.wallet(f.user); w.CashRefundable != 20_000_000 || w.Frozen != 0 {
		t.Fatalf("wallet after reject %+v", w)
	}
}

// 剩余余额不高于阈值、开关关掉，都照旧暂停 Key、不冻结；不停 Key 的单子取消时冻结退回。
func TestRefundKeepKeysConditions(t *testing.T) {
	f := newFx(t)
	f.lowBalanceModel("m-th", 5_000_000)
	no := f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 96_000_000) // 剩 4 元 < 5 元阈值
	if err != nil {
		t.Fatal(err)
	}
	if !rf.KeysPaused || rf.HeldAmount != 0 || !f.paused(f.user) || f.wallet(f.user).Frozen != 0 {
		t.Fatalf("low remain should pause: %+v", rf)
	}
	if _, _, err := f.s.CancelRefund(f.ctx, f.user, rf.RefundNo); err != nil {
		t.Fatal(err)
	}
	rf, err = f.s.ApplyRefund(f.ctx, f.user, no, 10_000_000)
	if err != nil || rf.KeysPaused {
		t.Fatalf("keep %v %+v", err, rf)
	}
	if _, _, err := f.s.CancelRefund(f.ctx, f.user, rf.RefundNo); err != nil {
		t.Fatal(err)
	}
	if w := f.wallet(f.user); w.CashRefundable != 100_000_000 || w.Frozen != 0 {
		t.Fatalf("cancel should unfreeze %+v", w)
	}
}

// 退回全部可退余额按充值时间从新到旧拆单、同一批只等一次、算一次申请；取消一张整批取消。
func TestRefundAll(t *testing.T) {
	f := newFx(t)
	old := f.pay(f.user, 50_000_000)
	f.clk.Advance(time.Hour)
	mid := f.pay(f.user, 30_000_000)
	f.clk.Advance(time.Hour)
	newest := f.pay(f.user, 20_000_000)
	f.clk.Advance(48 * time.Hour)
	f.consume(f.user, 40_000_000) // 可退现金 60

	p, err := f.s.PreviewRefundAll(f.ctx, f.user, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.TotalMicros != 60_000_000 || len(p.Orders) != 3 || p.Orders[0].OrderNo != newest || p.Orders[0].AmountMicros != 20_000_000 ||
		p.Orders[1].OrderNo != mid || p.Orders[1].AmountMicros != 30_000_000 || p.Orders[2].OrderNo != old || p.Orders[2].AmountMicros != 10_000_000 ||
		p.KeepKeys || p.Blocked != "" {
		t.Fatalf("preview %+v", p)
	}
	res, err := f.s.ApplyRefundAll(f.ctx, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMicros != 60_000_000 || len(res.Refunds) != 3 || !res.KeysPaused {
		t.Fatalf("apply all %+v", res)
	}
	wait := res.Refunds[0].SettleWaitUntil
	for _, r := range res.Refunds {
		if r.BatchNo == nil || *r.BatchNo != res.BatchNo || !r.SettleWaitUntil.Equal(wait) || r.FocusReview {
			t.Fatalf("batch refund %+v", r)
		}
	}
	if f.status(old) != enum.RechargeRefunding || f.status(newest) != enum.RechargeRefunding {
		t.Fatal("orders should be refunding")
	}
	// 再来一次：没有可退的了
	if _, err := f.s.ApplyRefundAll(f.ctx, f.user); code(err) != httpx.CodeConflict {
		t.Fatalf("second apply all: %v", err)
	}
	// 取消一张 → 整批取消
	if _, n, err := f.s.CancelRefund(f.ctx, f.user, res.Refunds[1].RefundNo); err != nil || n != 3 {
		t.Fatalf("cancel batch %d %v", n, err)
	}
	if n := f.scalar(`SELECT count(*) FROM recharge_refunds WHERE batch_no = $1 AND status = $2`, res.BatchNo, enum.RefundCanceled); n != 3 {
		t.Fatalf("batch cancel %d", n)
	}
	if f.status(old) != enum.RechargePaid || f.paused(f.user) {
		t.Fatal("cancel should restore")
	}
	// 重新申请并结算：一次等待，三张都进待审核，合计冻结 60
	res, err = f.s.ApplyRefundAll(f.ctx, f.user)
	if err != nil {
		t.Fatal(err)
	}
	f.settleNow()
	var sum int64
	for _, r := range res.Refunds {
		got := f.refund(r.RefundNo)
		if got.Status != enum.RefundReviewing {
			t.Fatalf("settle %+v", got)
		}
		sum += *got.RefundableAmount
	}
	if w := f.wallet(f.user); sum != 60_000_000 || w.Frozen != 60_000_000 || w.CashRefundable != 0 {
		t.Fatalf("settled sum %d wallet %+v", sum, w)
	}
	// 30 天退款次数按申请算：同一批三张是 1 次（被取消的那批不算）
	if n := f.scalar(`SELECT count(DISTINCT COALESCE(batch_no, refund_no)) FROM recharge_refunds WHERE user_id = $1 AND status <> $2`, f.user, enum.RefundCanceled); n != 1 {
		t.Fatalf("distinct applications %d", n)
	}
}

// 争议中金额先从可退额扣掉；财务通过前退款后可退现金要留得出争议中金额。
func TestRefundDisputedHold(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 100_000_000)
	f.clk.Advance(48 * time.Hour)
	seller := f.newUser("13700000078", enum.KYCNone)
	did := ids.New()
	f.exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1, 'D2', $2, $3, 1, 2)`, did, f.user, seller)
	f.exec(`INSERT INTO dispute_items (id, dispute_id, usage_record_id, amount) VALUES ($1, $2, $3, 15000000)`, ids.New(), did, ids.New())
	p, err := f.s.PreviewRefundAll(f.ctx, f.user, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.DisputedMicros != 15_000_000 || p.AvailableMicros != 85_000_000 || p.TotalMicros != 85_000_000 {
		t.Fatalf("preview %+v", p)
	}
	// 申请 100 超过可退现金 85：不能不停 Key；重算时扣掉争议中 15
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !rf.KeysPaused {
		t.Fatal("amount over available should pause")
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if got.Status != enum.RefundReviewing || *got.RefundableAmount != 85_000_000 {
		t.Fatalf("settled %+v", got)
	}
	if got.DisputedAtSettle == nil || *got.DisputedAtSettle != 15_000_000 {
		t.Fatalf("disputed at settle %+v", got.DisputedAtSettle)
	}
	// 重算之后又发起一笔争议 20：退款后可退现金 15 留不出新增的 20，不能通过（重算时已有的 15 不再重复核）
	d2 := ids.New()
	f.exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1, 'D3', $2, $3, 1, 1)`, d2, f.user, seller)
	f.exec(`INSERT INTO dispute_items (id, dispute_id, usage_record_id, amount) VALUES ($1, $2, $3, 20000000)`, ids.New(), d2, ids.New())
	if msg, err := disputeApproveBlock(f.ctx, f.pool, got, f.wallet(f.user).CashRefundable); err != nil || !strings.Contains(msg, "新增争议 ¥20.00") {
		t.Fatalf("approve block %q %v", msg, err)
	}
	if _, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, ""); code(err) != httpx.CodeConflict || !strings.Contains(err.Error(), "新增争议 ¥20.00") {
		t.Fatalf("approve with uncovered dispute: %v", err)
	}
	f.exec(`UPDATE disputes SET status = 7 WHERE id = $1`, d2)
	done, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, "")
	if err != nil || done.Status != enum.RefundDone {
		t.Fatalf("approve %v %+v", err, done)
	}
}

// 遇到「退回全部」：单笔上限按这一批合计算，不能靠拆单绕过。
func TestAutoRefundBatchUsesBatchTotal(t *testing.T) {
	f := newFx(t)
	f.setSetting(SettingRefundAutoMax, 25_000_000)
	f.pay(f.user, 20_000_000)
	f.clk.Advance(time.Hour)
	f.pay(f.user, 20_000_000)
	f.clk.Advance(48 * time.Hour)
	res, err := f.s.ApplyRefundAll(f.ctx, f.user)
	if err != nil {
		t.Fatal(err)
	}
	f.settleNow()
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 0 {
		t.Fatalf("auto refunds %d %v", n, err)
	}
	for _, r := range res.Refunds {
		if m := f.manualReason(r.RefundNo); !strings.Contains(m, "这一批退回全部合计 ¥40.00") {
			t.Fatalf("manual reason %q", m)
		}
	}
}
