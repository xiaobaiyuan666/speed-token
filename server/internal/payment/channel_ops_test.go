package payment

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

// stubChannel 在 mockpay 之上加真实渠道才有的能力（关单、退款、查退款、错误归类），用来测 payment 与它们的对接。
// 下单、回调验签仍走 mockpay（Name 也是 mockpay，fx.pay 照常可用）。
type stubChannel struct {
	*paychan.Mock

	mu            sync.Mutex
	closeErr      error
	closes        int
	paid          *paychan.Notify // 非空时 Query 返回它
	refundRes     paychan.RefundResult
	refundErr     error
	refundCalls   []paychan.RefundRequest
	queryRes      paychan.RefundNotify
	queryErr      error
	refundQueries int
}

var (
	_ paychan.Closer                = (*stubChannel)(nil)
	_ paychan.Refunder              = (*stubChannel)(nil)
	_ paychan.RefundQuerier         = (*stubChannel)(nil)
	_ paychan.RefundErrorClassifier = (*stubChannel)(nil)
)

func (c *stubChannel) CloseOrder(context.Context, string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes++
	return c.closeErr
}

func (c *stubChannel) Query(ctx context.Context, orderNo string) (paychan.Notify, error) {
	c.mu.Lock()
	p := c.paid
	c.mu.Unlock()
	if p != nil {
		return *p, nil
	}
	return c.Mock.Query(ctx, orderNo)
}

func (c *stubChannel) Refund(_ context.Context, req paychan.RefundRequest) (paychan.RefundResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refundCalls = append(c.refundCalls, req)
	return c.refundRes, c.refundErr
}

func (c *stubChannel) QueryRefund(_ context.Context, refundNo string) (paychan.RefundNotify, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refundQueries++
	n := c.queryRes
	if n.RefundNo == "" {
		n.RefundNo = refundNo
	}
	return n, c.queryErr
}

var errStubNoMoney = errors.New("stub: NOT_ENOUGH")

// errStubRejected 是不可重试的明确失败（测试用：如超过退款期）。
var errStubRejected = errors.New("stub: INVALID_REQUEST")

func (c *stubChannel) RefundErrorCategory(err error) string {
	if errors.Is(err, errStubNoMoney) {
		return "insufficient_funds"
	}
	if errors.Is(err, errStubRejected) {
		return "rejected"
	}
	return "unavailable"
}

func (c *stubChannel) set(fn func(c *stubChannel)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

func newStubFx(t *testing.T) (*fx, *stubChannel) {
	f := newFx(t)
	st := &stubChannel{Mock: f.mock}
	reg := paychan.NewRegistry()
	reg.Register(enum.ChannelWechat, st)
	f.s.Pay = reg
	return f, st
}

// newNoCloseFx 是渠道关单一律失败的夹具：新单顶替不了旧的未付在线单（顶替内置），用来测「待支付单计入限额」。
func newNoCloseFx(t *testing.T) (*fx, *stubChannel) {
	f, st := newStubFx(t)
	st.set(func(c *stubChannel) { c.closeErr = errors.New("stub: close failed") })
	return f, st
}

// 到期订单先调渠道关单，成功后才关本地；关单失败时先查单（已付入账、不关），未付则保留到过期 + ChannelCloseGrace 再只关本地。
func TestQueryPendingClosesAtChannelFirst(t *testing.T) {
	f, st := newStubFx(t)
	newExpired := func() string {
		t.Helper()
		res, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelWechat})
		if err != nil {
			t.Fatal(err)
		}
		// 四次查单都已做完、已过期
		f.exec(`UPDATE recharge_orders SET query_count = 4, created_at = $2, expired_at = $3 WHERE order_no = $1`,
			res.Order.OrderNo, f.clk.Now().Add(-31*time.Minute), f.clk.Now().Add(-time.Minute))
		return res.Order.OrderNo
	}

	// 1. 渠道关单成功 → 本地关闭
	no := newExpired()
	if err := f.s.QueryPending(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeClosed || st.closes != 1 {
		t.Fatalf("status %d closes %d", f.status(no), st.closes)
	}

	// 2. 关单失败、查单未付 → 保留待支付；过期超过 ChannelCloseGrace 后只关本地
	st.set(func(c *stubChannel) { c.closeErr, c.closes = errors.New("stub: SYSTEM_ERROR"), 0 })
	no = newExpired()
	if err := f.s.QueryPending(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargePending || st.closes != 1 {
		t.Fatalf("关单失败应保留待支付: status %d closes %d", f.status(no), st.closes)
	}
	f.clk.Advance(ChannelCloseGrace)
	if err := f.s.QueryPending(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeClosed {
		t.Fatalf("超过宽限仍失败应只关本地: %d", f.status(no))
	}

	// 3. 关单失败（已支付不能关）、查单已付 → 按查单入账，不关
	no = newExpired()
	st.set(func(c *stubChannel) {
		c.paid = &paychan.Notify{OrderNo: no, ChannelTradeNo: "4200000000CLOSEPAID", Amount: money.Micros(20_000_000), Paid: true, PaidAt: f.clk.Now()}
	})
	if err := f.s.QueryPending(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargePaid {
		t.Fatalf("关单时已付应入账: %d", f.status(no))
	}
	if w := f.wallet(f.user); w.CashRefundable != 20_000_000 {
		t.Fatalf("wallet %+v", w)
	}
}

// 渠道退款失败按渠道的类别写 channel_error；PROCESSING 超过 10 分钟由 payment.refund_query 查渠道补结果。
func TestRefundChannelCategoryAndRefundQuery(t *testing.T) {
	f, st := newStubFx(t)
	prepare := func(phone string) (uid int64, rf *Refund) {
		t.Helper()
		uid = f.newUser(phone, enum.KYCNone)
		no := f.pay(uid, 50_000_000)
		r, err := f.s.ApplyRefund(f.ctx, uid, no, 50_000_000)
		if err != nil {
			t.Fatal(err)
		}
		f.settleNow()
		return uid, f.refund(r.RefundNo)
	}

	uid, rf := prepare("13700000101")
	// 1. 渠道余额不足 → 转人工，类别 insufficient_funds（不再一律 channel_refund_failed）
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	got, err := f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.RefundReviewing || got.ChannelError == nil || *got.ChannelError != "insufficient_funds" {
		t.Fatalf("got %+v", got)
	}
	// 2. 重试：渠道受理、异步处理（Done=false）→ PROCESSING，记渠道退款单号；请求沿用原退款单号
	st.set(func(c *stubChannel) {
		c.refundErr, c.refundRes = nil, paychan.RefundResult{ChannelRefundNo: "50000000STUB1", Done: false}
	})
	got, err = f.s.RetryRefund(f.ctx, ids.New(), rf.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.RefundProcessing || got.ChannelRefundNo == nil || *got.ChannelRefundNo != "50000000STUB1" {
		t.Fatalf("retry %+v", got)
	}
	if len(st.refundCalls) != 2 || st.refundCalls[0].RefundNo != rf.RefundNo || st.refundCalls[1].RefundNo != rf.RefundNo ||
		st.refundCalls[1].Amount != money.Micros(50_000_000) {
		t.Fatalf("refund calls %+v", st.refundCalls)
	}
	// 3. 不到 10 分钟不查。updated_at 是数据库时钟（触发器 now()），settleNow 把假时钟拨快了，这里先对齐到真实时间
	f.clk.Set(time.Now().UTC())
	if n, err := f.s.QueryProcessingRefunds(f.ctx); err != nil || n != 0 || st.refundQueries != 0 {
		t.Fatalf("too early: n=%d err=%v queries=%d", n, err, st.refundQueries)
	}
	// 4. 超过 10 分钟：渠道仍在处理 → 不动
	f.clk.Advance(RefundQueryAfter + time.Minute)
	st.set(func(c *stubChannel) { c.queryErr = paychan.ErrRefundProcessing })
	if n, err := f.s.QueryProcessingRefunds(f.ctx); err != nil || n != 0 || st.refundQueries != 1 {
		t.Fatalf("processing: n=%d err=%v queries=%d", n, err, st.refundQueries)
	}
	if f.refund(rf.RefundNo).Status != enum.RefundProcessing {
		t.Fatal("仍在处理时不应改状态")
	}
	// 5. 查到成功 → DONE（与退款回调同一流程），钱包冻结核销
	st.set(func(c *stubChannel) {
		c.queryErr, c.queryRes = nil, paychan.RefundNotify{ChannelRefundNo: "50000000STUB1", Success: true}
	})
	if n, err := f.s.QueryProcessingRefunds(f.ctx); err != nil || n != 1 {
		t.Fatalf("success: n=%d err=%v", n, err)
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundDone {
		t.Fatalf("status %d", r.Status)
	}
	if w := f.wallet(uid); w.Frozen != 0 {
		t.Fatalf("wallet %+v", w)
	}

	// 6. 渠道侧没有这笔退款 → 转人工（not_found），财务可用原退款单号重试
	_, rf2 := prepare("13700000102")
	st.set(func(c *stubChannel) {
		c.refundRes, c.queryRes, c.queryErr = paychan.RefundResult{ChannelRefundNo: "50000000STUB2"}, paychan.RefundNotify{}, nil
	})
	if _, err := f.s.ApproveRefund(f.ctx, ids.New(), rf2.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.clk.Set(time.Now().UTC().Add(RefundQueryAfter + time.Minute))
	st.set(func(c *stubChannel) {
		c.queryErr = errors.Join(errors.New("stub: RESOURCE_NOT_EXISTS"), paychan.ErrRefundNotFound)
	})
	if n, err := f.s.QueryProcessingRefunds(f.ctx); err != nil || n != 1 {
		t.Fatalf("not found: n=%d err=%v", n, err)
	}
	if r := f.refund(rf2.RefundNo); r.Status != enum.RefundReviewing || r.ChannelError == nil || *r.ChannelError != "not_found" {
		t.Fatalf("not found %+v", r)
	}
}

// 渠道退款结果不明（超时、5xx、SYSTEM_ERROR）不转人工：留在 PROCESSING，回调或 refund_query 补结果；
// 明确失败转人工的单子，渠道后来报成功照常入账；驳回前先查渠道，渠道已退或还在处理时不许驳回（防重复退款）。
func TestRefundUnknownOutcomeNoDoubleRefund(t *testing.T) {
	f, st := newStubFx(t)
	prepare := func(phone string) (uid int64, rf *Refund) {
		t.Helper()
		uid = f.newUser(phone, enum.KYCNone)
		no := f.pay(uid, 30_000_000)
		r, err := f.s.ApplyRefund(f.ctx, uid, no, 30_000_000)
		if err != nil {
			t.Fatal(err)
		}
		f.settleNow()
		return uid, f.refund(r.RefundNo)
	}

	// 1. 渠道超时（结果不明）→ 仍是 PROCESSING，不写 channel_error；之后退款回调成功 → DONE
	uid, rf := prepare("13700000201")
	st.set(func(c *stubChannel) { c.refundErr = errors.New("stub: context deadline exceeded") })
	got, err := f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.RefundProcessing || got.ChannelError != nil {
		t.Fatalf("结果不明应保持退款中: %+v", got)
	}
	if err := f.s.CompleteRefund(f.ctx, rf.RefundNo, "50000000LATE1"); err != nil {
		t.Fatalf("回调成功应能入账: %v", err)
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundDone {
		t.Fatalf("status %d", r.Status)
	}
	if w := f.wallet(uid); w.Frozen != 0 || w.CashRefundable != 0 {
		t.Fatalf("wallet %+v", w)
	}

	// 2. 明确失败转人工（insufficient_funds），渠道后来报成功 → 照常入账，不再报「不在渠道退款中」
	uid, rf = prepare("13700000202")
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	if got, err = f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, ""); err != nil || got.Status != enum.RefundReviewing {
		t.Fatalf("got %+v err %v", got, err)
	}
	if err := f.s.CompleteRefund(f.ctx, rf.RefundNo, "50000000LATE2"); err != nil {
		t.Fatalf("转人工后渠道报成功应入账: %v", err)
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundDone || r.ChannelError != nil {
		t.Fatalf("%+v", r)
	}
	if w := f.wallet(uid); w.Frozen != 0 || w.CashRefundable != 0 {
		t.Fatalf("wallet %+v", w)
	}

	// 3. 驳回渠道失败过的单子前先查渠道
	uid, rf = prepare("13700000203")
	if got, err = f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, ""); err != nil || got.Status != enum.RefundReviewing {
		t.Fatalf("got %+v err %v", got, err)
	}
	before := st.refundQueries
	// 3a. 渠道仍在处理 → 不许驳回
	st.set(func(c *stubChannel) { c.queryErr = paychan.ErrRefundProcessing })
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), rf.ID, "测试"); err == nil {
		t.Fatal("渠道仍在处理时不应允许驳回")
	}
	// 3b. 查询出错 → 不许驳回
	st.set(func(c *stubChannel) { c.queryErr = errors.New("stub: SYSTEM_ERROR") })
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), rf.ID, "测试"); err == nil {
		t.Fatal("查询出错时不应允许驳回")
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundReviewing || st.refundQueries != before+2 {
		t.Fatalf("status %d queries %d", r.Status, st.refundQueries-before)
	}
	if w := f.wallet(uid); w.Frozen != 30_000_000 || w.CashRefundable != 0 {
		t.Fatalf("不许驳回时 frozen 不应退回: %+v", w)
	}
	// 3c. 渠道已退成功 → 按成功入账，驳回失败，钱包不回补
	st.set(func(c *stubChannel) {
		c.queryErr, c.queryRes = nil, paychan.RefundNotify{ChannelRefundNo: "50000000LATE3", Success: true}
	})
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), rf.ID, "测试"); err == nil {
		t.Fatal("渠道已退成功时不应允许驳回")
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundDone {
		t.Fatalf("应按成功入账: %d", r.Status)
	}
	if w := f.wallet(uid); w.Frozen != 0 || w.CashRefundable != 0 {
		t.Fatalf("重复退款: %+v", w)
	}

	// 3d. 渠道没有这笔退款 → 允许驳回，frozen 退回
	uid, rf = prepare("13700000204")
	st.set(func(c *stubChannel) { c.refundErr, c.queryRes = errStubNoMoney, paychan.RefundNotify{} })
	if got, err = f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, ""); err != nil || got.Status != enum.RefundReviewing {
		t.Fatalf("got %+v err %v", got, err)
	}
	st.set(func(c *stubChannel) { c.queryErr = paychan.ErrRefundNotFound })
	if got, err = f.s.RejectRefund(f.ctx, ids.New(), rf.ID, "测试"); err != nil || got.Status != enum.RefundRejected {
		t.Fatalf("渠道无此退款应允许驳回: %+v %v", got, err)
	}
	if w := f.wallet(uid); w.Frozen != 0 || w.CashRefundable != 30_000_000 {
		t.Fatalf("wallet %+v", w)
	}
}
