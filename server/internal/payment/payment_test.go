package payment

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

type fx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	s    *Service
	mock *paychan.Mock
	clk  *clock.Fake
	user int64
}

func newFx(t *testing.T) *fx {
	pool := dbtest.New(t)
	clk := clock.NewFake(time.Now().UTC())
	mock := paychan.NewMock([]byte("test-secret-0123456789"), nil)
	f := &fx{t: t, ctx: context.Background(), pool: pool, clk: clk, mock: mock}
	f.s = &Service{DB: pool, Settings: settings.New(pool), Clock: clk, Pay: paychan.NewDevRegistry(mock), Dev: true,
		SettleWait: 15 * time.Minute, TMax: 10 * time.Minute, SyncThreshold: 10_000}
	f.user = f.newUser("13700000001", enum.KYCNone)
	// 系统直接退是内置规则（没有开关）；只在任务 payment.refund_auto 里跑，用例不调 RunAutoRefunds 时照旧走财务审核
	return f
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

func (f *fx) newUser(phone string, kyc int16) int64 {
	id := ids.New()
	f.exec(`INSERT INTO users (id, phone, kyc_type) VALUES ($1, $2, $3)`, id, phone, kyc)
	return id
}

func code(err error) httpx.Code { return httpx.AsError(err).Code }

// pay 下单并经 mockpay 回调支付成功，返回订单号。
func (f *fx) pay(uid int64, amount int64) string {
	f.t.Helper()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: uid, Amount: amount, Channel: enum.ChannelWechat})
	if err != nil {
		f.t.Fatal(err)
	}
	if !strings.HasPrefix(res.PayURL, paychan.MockPayPathPrefix) {
		f.t.Fatalf("pay url %q", res.PayURL)
	}
	req, _, err := f.mock.BuildNotify(res.Order.OrderNo, money.Micros(amount))
	if err != nil {
		f.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if rec.Code != 200 {
		f.t.Fatalf("callback %d %s", rec.Code, rec.Body)
	}
	return res.Order.OrderNo
}

func (f *fx) wallet(uid int64) *wallet.Wallet {
	w, err := wallet.Get(f.ctx, f.pool, uid)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

func (f *fx) status(orderNo string) int16 {
	return int16(f.scalar(`SELECT status FROM recharge_orders WHERE order_no = $1`, orderNo))
}

func TestCreateValidation(t *testing.T) {
	f := newFx(t)
	cases := []struct {
		amount  int64
		channel int16
		want    httpx.Code
	}{
		{5_000_000, enum.ChannelWechat, httpx.CodeInvalidRequest},   // 低于 10 元
		{10_000_001, enum.ChannelWechat, httpx.CodeInvalidRequest},  // 不是分的整数倍
		{600_000_000, enum.ChannelWechat, httpx.CodeInvalidRequest}, // 首充上限 500 元
		{100_000_000, enum.ChannelOffline, httpx.CodeKYCRequired},   // 对公转账需企业实名
		{100_000_000, 9, httpx.CodeInvalidRequest},                  // 未知渠道
	}
	for _, c := range cases {
		if _, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: c.amount, Channel: c.channel}); code(err) != c.want {
			t.Errorf("amount %d channel %d: %v, want %s", c.amount, c.channel, err, c.want)
		}
	}
	// 累计充值超过 kyc_required_amount（1,000 元）未实名：403 kyc_required
	f.pay(f.user, 500_000_000)
	f.pay(f.user, 500_000_000)
	if _, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 10_000_000, Channel: enum.ChannelAlipay}); code(err) != httpx.CodeKYCRequired {
		t.Fatalf("kyc threshold: %v", err)
	}
	// 个人实名后可以继续充值
	f.exec(`UPDATE users SET kyc_type = 1 WHERE id = $1`, f.user)
	if _, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 10_000_000, Channel: enum.ChannelAlipay}); err != nil {
		t.Fatal(err)
	}
	// buy_requires_kyc 打开后未实名不能充值
	other := f.newUser("13700000002", enum.KYCNone)
	f.exec(`UPDATE system_settings SET value = 'true' WHERE key = 'buy_requires_kyc'`)
	f.s.Settings.Invalidate()
	if _, err := f.s.Create(f.ctx, CreateRequest{UserID: other, Amount: 10_000_000, Channel: enum.ChannelAlipay}); code(err) != httpx.CodeKYCRequired {
		t.Fatalf("buy_requires_kyc: %v", err)
	}
}

func TestMockpayCallbackFlow(t *testing.T) {
	f := newFx(t)
	orderNo := f.pay(f.user, 100_000_000)
	if st := f.status(orderNo); st != enum.RechargePaid {
		t.Fatalf("status %d", st)
	}
	w := f.wallet(f.user)
	if w.CashRefundable != 100_000_000 || w.TotalCredited != 100_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	if n := f.scalar(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'user.budget' AND object_id = $1`, ids.Format(ids.User, f.user)); n != 1 {
		t.Fatalf("budget task %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 60`, f.user); n != 1 {
		t.Fatalf("recharge message %d", n)
	}
	// 同一回调重放：幂等
	var trade string
	if err := f.pool.QueryRow(f.ctx, `SELECT channel_trade_no FROM recharge_orders WHERE order_no = $1`, orderNo).Scan(&trade); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, paychan.Notify{OrderNo: orderNo, ChannelTradeNo: trade, Amount: 100_000_000, Paid: true}); err != nil {
		t.Fatal(err)
	}
	if w2 := f.wallet(f.user); w2.CashRefundable != 100_000_000 {
		t.Fatalf("double credit %d", w2.CashRefundable)
	}
	// 验签失败 401，不入账
	res, _ := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelWechat})
	req, _, _ := f.mock.BuildNotify(res.Order.OrderNo, 20_000_000)
	req.Header.Set(paychan.MockHeaderSignature, "00")
	rec := httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if rec.Code != 401 || f.status(res.Order.OrderNo) != enum.RechargePending {
		t.Fatalf("bad signature %d", rec.Code)
	}
	// 金额不一致 → ABNORMAL；补单按实收入账
	req, _, _ = f.mock.BuildNotify(res.Order.OrderNo, 19_000_000)
	rec = httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if rec.Code != 200 || f.status(res.Order.OrderNo) != enum.RechargeAbnormal {
		t.Fatalf("mismatch %d %d", rec.Code, f.status(res.Order.OrderNo))
	}
	if _, _, err := f.s.Repair(f.ctx, ids.New(), res.Order.OrderNo, "credit", ""); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("repair note required: %v", err)
	}
	if _, _, err := f.s.Repair(f.ctx, ids.New(), res.Order.OrderNo, "credit", "渠道实收 19 元"); err != nil {
		t.Fatal(err)
	}
	if st := f.status(res.Order.OrderNo); st != enum.RechargePaid {
		t.Fatalf("repaired status %d", st)
	}
	if w3 := f.wallet(f.user); w3.CashRefundable != 119_000_000 {
		t.Fatalf("after repair %d", w3.CashRefundable)
	}
	// 关闭后收到支付成功 → ABNORMAL
	res2, _ := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelAlipay})
	if err := f.s.closeOrder(f.ctx, res2.Order.OrderNo, "timeout"); err != nil {
		t.Fatal(err)
	}
	req, _, _ = f.mock.BuildNotify(res2.Order.OrderNo, 20_000_000)
	rec = httptest.NewRecorder()
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(rec, req)
	if f.status(res2.Order.OrderNo) != enum.RechargeAbnormal {
		t.Fatalf("closed then paid %d", f.status(res2.Order.OrderNo))
	}
	// 生产渠道未接入：503
	rec = httptest.NewRecorder()
	f.s.HandlePayCallback("wechat").ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")))
	if rec.Code != 503 {
		t.Fatalf("wechat %d", rec.Code)
	}
}

func TestQueryPendingCloses(t *testing.T) {
	f := newFx(t)
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 20_000_000, Channel: enum.ChannelWechat})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET created_at = $2 WHERE order_no = $1`, res.Order.OrderNo, f.clk.Now())
	for _, step := range []time.Duration{2 * time.Minute, 4 * time.Minute, 10 * time.Minute} {
		f.clk.Advance(step)
		if err := f.s.QueryPending(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.scalar(`SELECT query_count FROM recharge_orders WHERE order_no = $1`, res.Order.OrderNo); n != 3 || f.status(res.Order.OrderNo) != enum.RechargePending {
		t.Fatalf("query_count %d status %d", n, f.status(res.Order.OrderNo))
	}
	f.clk.Advance(15 * time.Minute) // 第 31 分钟：第 4 次查单仍未支付 → 关闭
	if err := f.s.QueryPending(f.ctx); err != nil {
		t.Fatal(err)
	}
	if st := f.status(res.Order.OrderNo); st != enum.RechargeClosed {
		t.Fatalf("status %d", st)
	}
}

func TestOfflineTwoStep(t *testing.T) {
	f := newFx(t)
	ent := f.newUser("13700000009", enum.KYCEnterprise)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '上海示例科技有限公司', '\x00', '1234', 'h', 3, now())`, ids.New(), ent)
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 20_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	finA, finB := ids.New(), ids.New()
	c := OfflineConfirm{BankTradeNo: "BK001", AmountMicros: 20_000_000_000, PayerName: "别的公司", ArrivedOn: "2026-11-12"}
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, no, c); code(err) != httpx.CodeConflict {
		t.Fatalf("payer name mismatch: %v", err)
	}
	c.PayerName = "上海示例科技有限公司"
	c.AmountMicros = 19_999_990_000
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, no, c); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("amount differs without note: %v", err)
	}
	c.Note = "银行扣手续费 0.01 元"
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, no, c); err != nil {
		t.Fatal(err)
	}
	if f.wallet(ent).CashRefundable != 0 {
		t.Fatal("credited before review")
	}
	if _, err := f.s.ReviewOfflineConfirm(f.ctx, finA, no, true, ""); code(err) != httpx.CodeForbidden {
		t.Fatalf("self review: %v", err)
	}
	if _, err := f.s.ReviewOfflineConfirm(f.ctx, finB, no, true, ""); err != nil {
		t.Fatal(err)
	}
	if st := f.status(no); st != enum.RechargePaid {
		t.Fatalf("status %d", st)
	}
	if w := f.wallet(ent); w.CashRefundable != 19_999_990_000 {
		t.Fatalf("credited %d", w.CashRefundable)
	}
	// 同一银行流水号不能用于其他订单
	res2, _ := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	c.AmountMicros, c.Note = 1_000_000_000, ""
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, finA, res2.Order.OrderNo, c); code(err) != httpx.CodeConflict {
		t.Fatalf("dup bank trade no: %v", err)
	}
	if _, err := f.s.RejectOffline(f.ctx, res2.Order.OrderNo, "户名不一致，已原路退回"); err != nil {
		t.Fatal(err)
	}
	if st := f.status(res2.Order.OrderNo); st != enum.RechargeClosed {
		t.Fatalf("rejected status %d", st)
	}
}

// ---- 退款 ----

func (f *fx) settleNow() {
	f.t.Helper()
	f.clk.Advance(16 * time.Minute)
	if _, err := f.s.SettleWaiting(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) refund(no string) *Refund {
	r, err := scanRefund(f.pool.QueryRow(f.ctx, `SELECT `+refundCols+` FROM recharge_refunds WHERE refund_no = $1`, no))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fx) consume(uid int64, amount int64) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := wallet.Open(f.ctx, tx, uid)
	if err != nil {
		f.t.Fatal(err)
	}
	b.SetBatch(ids.New(), "test")
	if _, err := b.Charge(amount, false); err != nil {
		f.t.Fatal(err)
	}
	if _, err := b.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func TestRefundFlow(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 100_000_000)
	f.consume(f.user, 30_000_000)
	if _, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_001); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("not fen: %v", err)
	}
	if _, err := f.s.ApplyRefund(f.ctx, f.user, no, 110_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("over order: %v", err)
	}
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if rf.Status != enum.RefundSettling || f.status(no) != enum.RechargeRefunding {
		t.Fatalf("status %d %d", rf.Status, f.status(no))
	}
	// 申请期间关闸：同步目标为 0，余额不冻结
	w := f.wallet(f.user)
	if tgt, _ := wallet.BudgetFor(f.ctx, f.pool, w); tgt != 0 || w.Frozen != 0 {
		t.Fatalf("budget target %d frozen %d", tgt, w.Frozen)
	}
	if _, err := f.s.ApplyRefund(f.ctx, f.user, no, 10_000_000); code(err) != httpx.CodeConflict {
		t.Fatalf("second refund: %v", err)
	}
	// 未到等待期不重算
	if n, _ := f.s.SettleWaiting(f.ctx); n != 0 {
		t.Fatal("settled early")
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	// 可退 = min(100, 此刻 cash_refundable 70, 未退 100) = 70
	if got.Status != enum.RefundReviewing || *got.RefundableAmount != 70_000_000 {
		t.Fatalf("settled %+v", got)
	}
	w = f.wallet(f.user)
	if w.CashRefundable != 0 || w.Frozen != 70_000_000 || w.TotalCredited != 30_000_000 {
		t.Fatalf("wallet after freeze %+v", w)
	}
	if tgt, _ := wallet.BudgetFor(f.ctx, f.pool, w); tgt != 30_000_000 {
		t.Fatalf("budget back to C+D: %d", tgt)
	}
	done, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != enum.RefundDone || done.ChannelRefundNo == nil {
		t.Fatalf("done %+v", done)
	}
	if st := f.status(no); st != enum.RechargePartRefunded {
		t.Fatalf("order %d", st)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind IN (61, 62)`, f.user); n != 2 {
		t.Fatalf("refund messages %d", n)
	}
	if n := f.scalar(`SELECT refunded_amount FROM recharge_orders WHERE order_no = $1`, no); n != 70_000_000 {
		t.Fatalf("refunded %d", n)
	}
	if w = f.wallet(f.user); w.Frozen != 0 || w.CashRefundable != 0 {
		t.Fatalf("after done %+v", w)
	}
	// 渠道退款完成回调重放幂等
	if err := f.s.CompleteRefund(f.ctx, rf.RefundNo, *done.ChannelRefundNo); err != nil {
		t.Fatal(err)
	}
}

func TestRefundGiftClawbackAndReject(t *testing.T) {
	f := newFx(t)
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: f.user, Amount: 100_000_000, Channel: enum.ChannelWechat})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET gift_amount = 10000000 WHERE order_no = $1`, res.Order.OrderNo)
	req, _, _ := f.mock.BuildNotify(res.Order.OrderNo, 100_000_000)
	f.s.HandlePayCallback(paychan.MockName).ServeHTTP(httptest.NewRecorder(), req)
	if w := f.wallet(f.user); w.Gift != 10_000_000 {
		t.Fatalf("gift %d", w.Gift)
	}
	// 2 天后退一半（不触发「短时全额退款」重点审核）：赠送按比例扣回 5 元
	f.clk.Advance(48 * time.Hour)
	f.exec(`UPDATE recharge_orders SET paid_at = $2 WHERE order_no = $1`, res.Order.OrderNo, f.clk.Now().Add(-48*time.Hour))
	rf, err := f.s.ApplyRefund(f.ctx, f.user, res.Order.OrderNo, 50_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if rf.FocusReview {
		t.Fatal("unexpected focus review")
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if *got.RefundableAmount != 50_000_000 || got.GiftClawback != 5_000_000 || got.GiftClawed != 5_000_000 {
		t.Fatalf("%+v", got)
	}
	if w := f.wallet(f.user); w.Gift != 5_000_000 || w.Frozen != 50_000_000 || w.CashRefundable != 50_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	// 驳回：冻结退回、赠送退回、订单回到 PAID
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), got.ID, ""); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("reason required: %v", err)
	}
	if _, err := f.s.RejectRefund(f.ctx, ids.New(), got.ID, "材料不全"); err != nil {
		t.Fatal(err)
	}
	if w := f.wallet(f.user); w.Gift != 10_000_000 || w.Frozen != 0 || w.CashRefundable != 100_000_000 {
		t.Fatalf("after reject %+v", w)
	}
	if st := f.status(res.Order.OrderNo); st != enum.RechargePaid {
		t.Fatalf("order %d", st)
	}
}

func TestRefundableFor(t *testing.T) {
	// 示例：申请 600，此刻充值所得 583.26，可退 583.26
	r, _, _ := RefundableFor(600_000_000, 583_260_000, 1_000_000_000, 0, 0, 0, 0, false)
	if r != 583_260_000 {
		t.Fatalf("refundable %d", r)
	}
	// 赠送不够扣：应扣 5，gift 只剩 2，差 3 从退款额抵减
	r, claw, take := RefundableFor(50_000_000, 100_000_000, 100_000_000, 0, 10_000_000, 0, 2_000_000, false)
	if r != 47_000_000 || claw != 5_000_000 || take != 2_000_000 {
		t.Fatalf("%d %d %d", r, claw, take)
	}
	// 重点审核：该单赠送全部作废扣回
	_, claw, _ = RefundableFor(10_000_000, 100_000_000, 100_000_000, 0, 10_000_000, 0, 10_000_000, true)
	if claw != 10_000_000 {
		t.Fatalf("focus claw %d", claw)
	}
	// 欠款 → 0
	if r, _, _ := RefundableFor(10_000_000, -1, 100_000_000, 0, 0, 0, 0, false); r != 0 {
		t.Fatalf("debt %d", r)
	}
}

func TestRefundCancelAndFocus(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 50_000_000)
	// 充值后 24 小时内全额退款 → 重点审核
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 50_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !rf.FocusReview {
		t.Fatal("want focus review")
	}
	if _, _, err := f.s.CancelRefund(f.ctx, f.user, rf.RefundNo); err != nil {
		t.Fatal(err)
	}
	if st := f.status(no); st != enum.RechargePaid {
		t.Fatalf("order %d", st)
	}
	if w := f.wallet(f.user); w.CashRefundable != 50_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	if _, _, err := f.s.CancelRefund(f.ctx, f.user, rf.RefundNo); code(err) != httpx.CodeConflict {
		t.Fatalf("cancel twice: %v", err)
	}
	// 有未结争议不再整笔拦下，先扣掉争议中金额；扣完没有可退的才拒
	seller := f.newUser("13700000077", enum.KYCNone)
	did, item := ids.New(), ids.New()
	f.exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status) VALUES ($1, 'D1', $2, $3, 1, 1)`, did, f.user, seller)
	f.exec(`INSERT INTO dispute_items (id, dispute_id, usage_record_id, amount) VALUES ($1, $2, $3, 50000000)`, item, did, ids.New())
	if _, err := f.s.ApplyRefund(f.ctx, f.user, no, 10_000_000); code(err) != httpx.CodeConflict || !strings.Contains(err.Error(), "争议中 ¥50.00") {
		t.Fatalf("open dispute covers all: %v", err)
	}
	f.exec(`UPDATE dispute_items SET amount = 20000000 WHERE id = $1`, item)
	if _, err := f.s.ApplyRefund(f.ctx, f.user, no, 10_000_000); err != nil {
		t.Fatalf("open dispute partial: %v", err)
	}
}

// 退款与在途消费竞争：申请后、等待期内落账的消费都要算进去；重算时只冻结此刻还在的充值所得；并发下账本不变量成立。
func TestRefundRacesInflightConsumption(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 100_000_000)
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 等待期内网关的在途请求入账（经 billing，同一把钱包行锁）
	bill := &billing.Service{DB: f.pool, Settings: f.s.Settings, Clock: f.clk, SyncThreshold: 10_000}
	seller := f.newUser("13700000088", enum.KYCNone)
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('m1', 'M1', 'v', 1, 1000000, 1000000, 1000000, 1000000, 1)`)
	asset, lst := ids.New(), ids.New()
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1, $2, 'a', 'https://x.example.com', 'x.example.com', '\x00', '\x00', 'v1', 'fp')`, asset, seller)
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status)
		VALUES ($1, $2, $3, 'm1', 'm1', 1, 2, 'abc123', 4)`, lst, asset, seller)
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 1000000, 1000000, 1000000, 1000000, now() - interval '1 day')`, ids.New(), lst)
	var wg sync.WaitGroup
	const n = 20
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := billing.Meter{RequestID: ids.NewRequestID(), UserID: f.user, ListingID: lst, StatusCode: 200, UsageSeen: true,
				Usage: engine.Usage{InputTokens: 1_000_000}, ContentForwarded: true, CountSkipped: true,
				StartedAt: f.clk.Now(), EndedAt: f.clk.Now()}
			if err := bill.SubmitMeters(context.Background(), []billing.Meter{m}); err != nil {
				t.Error(err)
			}
		}()
	}
	// 重算与消费同时进行
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.clk.Advance(16 * time.Minute)
		if _, err := f.s.SettleWaiting(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	if _, err := f.s.SettleWaiting(f.ctx); err != nil {
		t.Fatal(err)
	}
	got := f.refund(rf.RefundNo)
	w := f.wallet(f.user)
	// 每次消费 1 元，共 20 元；冻结额 + 剩余充值所得 + 消费 = 100 元
	if got.Status != enum.RefundReviewing {
		t.Fatalf("status %d", got.Status)
	}
	consumed := f.scalar(`SELECT COALESCE(sum(buyer_cost), 0) FROM usage_records WHERE user_id = $1`, f.user)
	if consumed != n*1_000_000 {
		t.Fatalf("consumed %d", consumed)
	}
	if *got.RefundableAmount+w.CashRefundable+consumed != 100_000_000 || w.Frozen != *got.RefundableAmount {
		t.Fatalf("refundable %d cash %d frozen %d consumed %d", *got.RefundableAmount, w.CashRefundable, w.Frozen, consumed)
	}
	// 账本不变量：子余额 = 流水之和
	if s := f.scalar(`SELECT COALESCE(sum(amount), 0) FROM wallet_transactions WHERE user_id = $1 AND ledger = 1`, f.user); s != w.CashRefundable {
		t.Fatalf("ledger 1 sum %d != %d", s, w.CashRefundable)
	}
	if s := f.scalar(`SELECT COALESCE(sum(amount), 0) FROM wallet_transactions WHERE user_id = $1 AND ledger = 4`, f.user); s != w.Frozen {
		t.Fatalf("ledger 4 sum %d != %d", s, w.Frozen)
	}
}

// 退款申请与回调入账的 HTTP 外形（控制台视图）。
func TestOrderView(t *testing.T) {
	f := newFx(t)
	no := f.pay(f.user, 20_000_000)
	h := &handlers{s: f.s}
	o, err := getOrderByNo(f.ctx, f.pool, no)
	if err != nil {
		t.Fatal(err)
	}
	v, err := h.viewOrder(f.ctx, o, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.DisplayStatus != "paid" || !v.CanRefund || v.RefundableMicros != 20_000_000 || v.Channel.Code() != "wechat" {
		t.Fatalf("%+v", v)
	}
	_ = fmt.Sprint
	_ = io.EOF
}
