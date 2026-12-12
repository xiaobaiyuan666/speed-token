package payment

import (
	"errors"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// 买家取消待支付订单后首充额度立即释放；已支付的不能取消。
func TestCancelOrderReleasesFirstRecharge(t *testing.T) {
	f, st := newNoCloseFx(t) // 渠道关不掉旧单：新单顶替不了，待支付单照旧占首充额度
	a, err := f.create(f.user, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.create(f.user, 200_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("over first-recharge cap with pending: %v", err)
	}
	st.set(func(c *stubChannel) { c.closeErr = nil })
	if _, err := f.s.CancelOrder(f.ctx, f.user+1, a); code(err) != httpx.CodeNotFound {
		t.Fatalf("other user cancel: %v", err)
	}
	o, err := f.s.CancelOrder(f.ctx, f.user, a)
	if err != nil {
		t.Fatal(err)
	}
	if o.Status != enum.RechargeClosed || o.CloseReason == nil || *o.CloseReason != "user_canceled" {
		t.Fatalf("after cancel %+v", o)
	}
	b, err := f.create(f.user, 200_000_000)
	if err != nil {
		t.Fatalf("cap released: %v", err)
	}
	f.notifyPaid(b, 200_000_000)
	if _, err := f.s.CancelOrder(f.ctx, f.user, b); code(err) != httpx.CodeConflict {
		t.Fatalf("cancel paid: %v", err)
	}
}

// 渠道关单失败时不取消；渠道发现已支付时按支付入账、提示不能取消。
func TestCancelOrderClosesAtChannelFirst(t *testing.T) {
	f, st := newStubFx(t)
	a, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	st.set(func(c *stubChannel) { c.closeErr = errors.New("stub: SYSTEM_ERROR") })
	if _, err := f.s.CancelOrder(f.ctx, f.user, a); code(err) != httpx.CodeUnavailable {
		t.Fatalf("close failed: %v", err)
	}
	if f.status(a) != enum.RechargePending {
		t.Fatal("must stay pending when channel close fails")
	}
	st.set(func(c *stubChannel) { c.closeErr = nil })
	if _, err := f.s.CancelOrder(f.ctx, f.user, a); err != nil {
		t.Fatal(err)
	}
	if f.status(a) != enum.RechargeClosed || st.closes != 2 {
		t.Fatalf("status %d closes %d", f.status(a), st.closes)
	}
}

// 新下在线单时系统先关掉之前未付的在线单（审计 actor=系统 + 规则；内置，没有开关）。
func TestNewOrderSupersedesPending(t *testing.T) {
	f := newFx(t)
	a, err := f.create(f.user, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.create(f.user, 300_000_000) // 400 待付 + 300 > 500，但旧单先被关掉
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	var reason string
	if err := f.pool.QueryRow(f.ctx, `SELECT close_reason FROM recharge_orders WHERE order_no = $1`, a).Scan(&reason); err != nil || reason != "superseded" {
		t.Fatalf("old order reason %q %v", reason, err)
	}
	if f.status(b) != enum.RechargePending {
		t.Fatal("new order pending")
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge.close' AND actor_type = $2 AND auto_rule = 'recharge.supersede_pending'
		AND auto_rule_version = 1`, a, enum.ActorSystem); n != 1 {
		t.Fatalf("audit %d", n)
	}
}

// 第一步：已支付订单又收到另一笔流水 → 记「重复支付待退回」（按流水号去重），一键原路退回只退那一笔，钱包不动。
func TestDuplicatePaymentRecordedAndReturned(t *testing.T) {
	f, st := newStubFx(t)
	st.set(func(c *stubChannel) { c.refundRes = paychan.RefundResult{ChannelRefundNo: "WXRF1", Done: true} })
	no := f.pay(f.user, 100_000_000)
	var orderTrade string
	if err := f.pool.QueryRow(f.ctx, `SELECT channel_trade_no FROM recharge_orders WHERE order_no = $1`, no).Scan(&orderTrade); err != nil {
		t.Fatal(err)
	}
	req, n, err := f.mock.BuildNotify(no, money.Micros(100_000_000))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("dup callback %d", rec.Code)
	}
	// 同一笔重复流水的回调重放：只记一次
	if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, n); err != nil {
		t.Fatal(err)
	}
	if c := f.scalar(`SELECT count(*) FROM recharge_returns WHERE kind = 2 AND status = 1 AND amount = 100000000`); c != 1 {
		t.Fatalf("duplicates %d", c)
	}
	if w := f.wallet(f.user); w.CashRefundable != 100_000_000 {
		t.Fatalf("wallet must not be credited twice: %d", w.CashRefundable)
	}
	id := f.scalar(`SELECT id FROM recharge_returns WHERE kind = 2`)
	rt, err := f.s.StartDuplicateReturn(f.ctx, ids.New(), id, "")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Status != ReturnDone || len(st.refundCalls) != 1 {
		t.Fatalf("return %+v calls %d", rt, len(st.refundCalls))
	}
	call := st.refundCalls[0]
	if call.ChannelTradeNo != n.ChannelTradeNo || call.ChannelTradeNo == orderTrade || int64(call.Amount) != 100_000_000 || call.RefundNo != rt.ReturnNo {
		t.Fatalf("must refund the duplicate trade only: %+v (order trade %s)", call, orderTrade)
	}
	if f.status(no) != enum.RechargePaid {
		t.Fatal("original order untouched")
	}
	if _, err := f.s.StartDuplicateReturn(f.ctx, ids.New(), id, ""); code(err) != httpx.CodeConflict {
		t.Fatalf("second return %v", err)
	}
}

// 渠道明确失败 → 退回失败（转人工），可重试（沿用同一退款单号）或「已在商户后台退回」人工登记；结果不明留在退回中，查退款补上。
func TestAbnormalReturnFailAndManual(t *testing.T) {
	f, st := newStubFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000) // 金额不符 → 异常
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	rt, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "金额不符原路退")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Status != ReturnFailed || rt.ChannelError == nil || *rt.ChannelError != "insufficient_funds" || f.status(no) != enum.RechargeAbnormal {
		t.Fatalf("failed %+v", rt)
	}
	// 重试：结果不明 → 退回中；查退款查到成功 → 已退回
	st.set(func(c *stubChannel) { c.refundErr = errors.New("stub: context deadline exceeded") })
	rt2, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "重试")
	if err != nil {
		t.Fatal(err)
	}
	if rt2.Status != ReturnProcessing || rt2.ReturnNo != rt.ReturnNo {
		t.Fatalf("retry %+v", rt2)
	}
	if err := f.s.CompleteRefund(f.ctx, rt.ReturnNo, "WXRF9"); err != nil { // 退款回调按单号前缀分到原路退回单
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeRefunded {
		t.Fatalf("status %d", f.status(no))
	}

	// 另一张：渠道没接退款 → 失败，财务在商户后台退回后人工登记
	no2, err := f.create(f.user, 50_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no2, 40_000_000)
	f.s.Pay = paychan.NewRegistry()
	f.s.Pay.Register(enum.ChannelWechat, &stubNoRefund{Mock: f.mock})
	rt3, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no2, "金额不符原路退")
	if err != nil {
		t.Fatal(err)
	}
	if rt3.Status != ReturnFailed {
		t.Fatalf("no refund channel %+v", rt3)
	}
	if _, err := f.s.ManualReturn(f.ctx, ids.New(), no2, 0, "已在微信商户后台全额退回", "4200001"); err != nil {
		t.Fatal(err)
	}
	if f.status(no2) != enum.RechargeRefunded || f.scalar(`SELECT refunded_amount FROM recharge_orders WHERE order_no = $1`, no2) != 40_000_000 {
		t.Fatal("manual return should refund order")
	}
}

// stubNoRefund 是没有退款能力的渠道（非 mockpay 名称：模拟生产渠道没接退款）。
type stubNoRefund struct{ *paychan.Mock }

func (stubNoRefund) Name() string { return "wechat" }
