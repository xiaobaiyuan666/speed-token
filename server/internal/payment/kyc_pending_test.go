package payment

import (
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

func (f *fx) kpNotify(orderNo string, amount int64) {
	f.t.Helper()
	req, _, err := f.mock.BuildNotify(orderNo, money.Micros(amount))
	if err != nil {
		f.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if rec.Code != 200 {
		f.t.Fatalf("callback %d %s", rec.Code, rec.Body)
	}
}

func (f *fx) kpCreate(uid, amount int64) (*CreateResult, error) {
	return f.s.Create(f.ctx, CreateRequest{UserID: uid, Amount: amount, Channel: enum.ChannelWechat})
}

// 未实名累计充值上限与首充上限都要把未过期的待支付在线订单算进去；入账时再复核一次。
func TestKYCLimitCountsPendingOrders(t *testing.T) {
	f, _ := newNoCloseFx(t) // 新单顶替旧单内置；渠道关不掉旧单时待支付单照旧计入限额
	// 首充上限 500 元：待支付 400 + 新单 200 超限
	o1, err := f.kpCreate(f.user, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.kpCreate(f.user, 200_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("first recharge with pending: %v", err)
	}
	f.kpNotify(o1.Order.OrderNo, 400_000_000)

	// 已付 400 + 待付 500 = 900 ≤ 1000；再来 200 超过未实名上限
	o2, err := f.kpCreate(f.user, 500_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.kpCreate(f.user, 200_000_000); code(err) != httpx.CodeKYCRequired {
		t.Fatalf("kyc limit with pending: %v", err)
	}

	// o2 过期后不再计入下单预检，可以再建 200 的单
	f.clk.Advance(31 * time.Minute)
	o3, err := f.kpCreate(f.user, 200_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 过期未关的 o2 仍被支付：400 + 500 = 900 入账
	f.kpNotify(o2.Order.OrderNo, 500_000_000)
	if st := f.status(o2.Order.OrderNo); st != enum.RechargePaid {
		t.Fatalf("o2 status %d", st)
	}
	// o3 付款：900 + 200 超过 1000，入账复核拦下，转 ABNORMAL，不入钱包
	f.kpNotify(o3.Order.OrderNo, 200_000_000)
	if st := f.status(o3.Order.OrderNo); st != enum.RechargeAbnormal {
		t.Fatalf("o3 status %d", st)
	}
	var reason string
	if err := f.pool.QueryRow(f.ctx, `SELECT abnormal_reason FROM recharge_orders WHERE order_no = $1`, o3.Order.OrderNo).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason == "" {
		t.Fatal("abnormal_reason empty")
	}
	if w := f.wallet(f.user); w.CashRefundable != 900_000_000 {
		t.Fatalf("wallet %d", w.CashRefundable)
	}

	// 已关闭的待支付订单不计入
	other := f.newUser("13700000009", enum.KYCNone)
	p, err := f.kpCreate(other, 500_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.closeOrder(f.ctx, p.Order.OrderNo, "timeout"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.kpCreate(other, 500_000_000); err != nil {
		t.Fatalf("closed pending still counted: %v", err)
	}
}

// 并发下单：同一未实名用户同时建多张单，待支付合计不能超过首充上限。
func TestCreateConcurrentPendingLimit(t *testing.T) {
	f := newFx(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.kpCreate(f.user, 200_000_000)
		}()
	}
	wg.Wait()
	sum := f.scalar(`SELECT COALESCE(sum(amount), 0) FROM recharge_orders WHERE user_id = $1 AND status = $2`, f.user, enum.RechargePending)
	if sum != 400_000_000 {
		t.Fatalf("pending sum %d, want 400 元（首充上限 500 元内最多两张 200 元）", sum)
	}
}
