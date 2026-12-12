package payment

import (
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
)

func (f *fx) create(uid, amount int64) (string, error) {
	f.t.Helper()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: uid, Amount: amount, Channel: enum.ChannelWechat})
	if err != nil {
		return "", err
	}
	return res.Order.OrderNo, nil
}

// notifyPaid 模拟渠道回调支付成功 amount。
func (f *fx) notifyPaid(orderNo string, amount int64) {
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

func (f *fx) expire(orderNo string) {
	f.exec(`UPDATE recharge_orders SET expired_at = $2 WHERE order_no = $1`, orderNo, f.clk.Now().Add(-time.Minute))
}

func (f *fx) setBool(key string, v bool) {
	f.exec(`INSERT INTO system_settings (key, value) VALUES ($1, to_jsonb($2::boolean)) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, v)
	f.s.Settings.Invalidate()
}

func (f *fx) setSetting(key string, v int64) {
	f.exec(`INSERT INTO system_settings (key, value) VALUES ($1, to_jsonb($2::bigint)) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, v)
	f.s.Settings.Invalidate()
}

func (f *fx) abnormalReason(orderNo string) string {
	var r *string
	if err := f.pool.QueryRow(f.ctx, `SELECT abnormal_reason FROM recharge_orders WHERE order_no = $1`, orderNo).Scan(&r); err != nil {
		f.t.Fatal(err)
	}
	if r == nil {
		return ""
	}
	return *r
}

// 未实名累计上限：下单计入未过期的待支付单；入账时再复核，超限转 ABNORMAL 不入账。
func TestKYCLimitCountsPendingAndRechecksOnNotify(t *testing.T) {
	f, _ := newNoCloseFx(t) // 新单顶替旧单内置；渠道关不掉旧单时待支付单照旧计入限额
	f.pay(f.user, 500_000_000)
	c, err := f.create(f.user, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 500 已付 + 400 待付 + 400 > 1,000
	if _, err := f.create(f.user, 400_000_000); code(err) != httpx.CodeKYCRequired {
		t.Fatalf("pending not counted: %v", err)
	}
	// 待付单过期（还没被关闭任务关掉）后下单预检放行，但它仍可能被支付
	f.expire(c)
	d, err := f.create(f.user, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(c, 400_000_000)
	if st := f.status(c); st != enum.RechargePaid {
		t.Fatalf("c status %d", st)
	}
	f.notifyPaid(d, 400_000_000)
	if st := f.status(d); st != enum.RechargeAbnormal || f.abnormalReason(d) != "kyc_required_amount_exceeded" {
		t.Fatalf("d status %d reason %q", st, f.abnormalReason(d))
	}
	if w := f.wallet(f.user); w.CashRefundable != 900_000_000 {
		t.Fatalf("cash %d", w.CashRefundable)
	}
	// 回调重放幂等，不会再入账
	f.notifyPaid(d, 400_000_000)
	if w := f.wallet(f.user); w.CashRefundable != 900_000_000 {
		t.Fatalf("replay cash %d", w.CashRefundable)
	}
}

func TestFirstRechargeLimitCountsPendingAndRechecks(t *testing.T) {
	f, _ := newNoCloseFx(t) // 新单顶替旧单内置；渠道关不掉旧单时待支付单照旧计入限额
	a, err := f.create(f.user, 300_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 新用户：待付 300 + 300 > 首充上限 500
	if _, err := f.create(f.user, 300_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("first recharge pending: %v", err)
	}
	// 建单后首充上限调低：入账复核按当前上限，转 ABNORMAL
	f.setSetting("first_recharge_max", 200_000_000)
	f.setSetting("recharge_min", 10_000_000)
	f.notifyPaid(a, 300_000_000)
	if st := f.status(a); st != enum.RechargeAbnormal || f.abnormalReason(a) != "first_recharge_max_exceeded" {
		t.Fatalf("status %d reason %q", st, f.abnormalReason(a))
	}
	if w := f.wallet(f.user); w.CashRefundable != 0 {
		t.Fatalf("credited %d", w.CashRefundable)
	}
}

func TestWalletBalanceMax(t *testing.T) {
	f := newFx(t)
	u := f.newUser("13700000031", enum.KYCIndividual)
	f.pay(u, 500_000_000)
	f.setSetting(WalletBalanceMax, 600_000_000)
	if _, err := f.create(u, 200_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("balance max on create: %v", err)
	}
	no, err := f.create(u, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.setSetting(WalletBalanceMax, 550_000_000)
	f.notifyPaid(no, 100_000_000)
	if st := f.status(no); st != enum.RechargeAbnormal || f.abnormalReason(no) != "wallet_balance_max_exceeded" {
		t.Fatalf("status %d reason %q", st, f.abnormalReason(no))
	}
	// 财务手工「补单」同样先复核限额，超限的不能入账，只能原路退回
	before := f.wallet(u).CashRefundable
	if _, _, err := f.s.Repair(f.ctx, ids.New(), no, "credit", "超限补单"); code(err) != httpx.CodeConflict {
		t.Fatalf("manual credit over limit: %v", err)
	}
	if st := f.status(no); st != enum.RechargeAbnormal || f.wallet(u).CashRefundable != before {
		t.Fatalf("over-limit credit must not land: status %d", st)
	}
	// 限额放开后（如运营调高上限）再补单可以入账
	f.setSetting(WalletBalanceMax, 0)
	if _, _, err := f.s.Repair(f.ctx, ids.New(), no, "credit", "上限调整后补单"); err != nil {
		t.Fatalf("credit after limit raised: %v", err)
	}
	// 未配置（0）不限
	f.setSetting(WalletBalanceMax, 0)
	if _, err := f.create(u, 400_000_000); err != nil {
		t.Fatal(err)
	}
}

// 少付的异常单补单：按实收入账，赠送按实收比例发放；退款上限、全额判定按实收。
func TestUnderpaidRepairRefundUsesPaidAmount(t *testing.T) {
	f := newFx(t)
	u := f.newUser("13700000032", enum.KYCIndividual)
	f.pay(u, 100_000_000) // 别的充值，让 cash_refundable 足够
	no, err := f.create(u, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET gift_amount = 10000000 WHERE order_no = $1`, no)
	f.notifyPaid(no, 60_000_000)
	if st := f.status(no); st != enum.RechargeAbnormal {
		t.Fatalf("status %d", st)
	}
	if _, _, err := f.s.Repair(f.ctx, ids.New(), no, "credit", "渠道实收 60 元"); err != nil {
		t.Fatal(err)
	}
	w := f.wallet(u)
	if w.CashRefundable != 160_000_000 || w.Gift != 6_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	if g := f.scalar(`SELECT gift_amount FROM recharge_orders WHERE order_no = $1`, no); g != 6_000_000 {
		t.Fatalf("gift_amount %d", g)
	}
	if _, err := f.s.ApplyRefund(f.ctx, u, no, 60_010_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("refund above paid: %v", err)
	}
	rf, err := f.s.ApplyRefund(f.ctx, u, no, 60_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !rf.FocusReview {
		t.Fatal("full refund of paid amount right after paying should be focus review")
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if *got.RefundableAmount != 60_000_000 || got.GiftClawed != 6_000_000 {
		t.Fatalf("%+v", got)
	}
	if _, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, ""); err != nil {
		t.Fatal(err)
	}
	if st := f.status(no); st != enum.RechargeRefunded {
		t.Fatalf("order status %d, want REFUNDED", st)
	}
	if w := f.wallet(u); w.CashRefundable != 100_000_000 || w.Gift != 0 || w.Frozen != 0 {
		t.Fatalf("after refund %+v", w)
	}
}

func TestRepairReturnWritesPaidAmount(t *testing.T) {
	f := newFx(t)
	u := f.newUser("13700000033", enum.KYCIndividual)
	no, err := f.create(u, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000)
	// 原路退回调渠道退款（开发环境 mockpay 模拟成功），结果回写
	rt, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "金额不符，原路退回")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Status != ReturnDone || rt.Amount != 60_000_000 || rt.ChannelRefundNo == nil {
		t.Fatalf("return %+v", rt)
	}
	if r := f.scalar(`SELECT refunded_amount FROM recharge_orders WHERE order_no = $1`, no); r != 60_000_000 {
		t.Fatalf("refunded_amount %d", r)
	}
	if st := f.status(no); st != enum.RechargeRefunded {
		t.Fatalf("status %d", st)
	}
	if _, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "再退一次"); code(err) != httpx.CodeConflict {
		t.Fatalf("second return %v", err)
	}
}

// 对公转账多付：按实际到账入账，可以退全实收额。
func TestOverpaidOfflineRefundsPaidAmount(t *testing.T) {
	f := newFx(t)
	ent := f.newUser("13700000034", enum.KYCEnterprise)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, '上海示例科技有限公司', '\x00', '1234', 'h', 3, now())`, ids.New(), ent)
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	c := OfflineConfirm{BankTradeNo: "BK900", AmountMicros: 1_200_000_000, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-12", Note: "多转 200 元"}
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, ids.New(), no, c); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReviewOfflineConfirm(f.ctx, ids.New(), no, true, ""); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET paid_at = $2 WHERE order_no = $1`, no, f.clk.Now().Add(-time.Hour))
	rf, err := f.s.ApplyRefund(f.ctx, ent, no, 1_200_000_000)
	if err != nil {
		t.Fatalf("refund full paid amount: %v", err)
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if *got.RefundableAmount != 1_200_000_000 {
		t.Fatalf("refundable %d", *got.RefundableAmount)
	}
	if _, err := f.s.ApproveRefund(f.ctx, ids.New(), got.ID, "BKRF900"); err != nil {
		t.Fatal(err)
	}
	if st := f.status(no); st != enum.RechargeRefunded {
		t.Fatalf("order status %d", st)
	}
}

func TestRefundableForLargeAmountsNoOverflow(t *testing.T) {
	// 100 万元充值、10 万元赠送，退一半：gift × refundable 超 int64，旧实现溢出
	r, claw, take := RefundableFor(500_000_000_000, 1_000_000_000_000, 1_000_000_000_000, 0, 100_000_000_000, 0, 100_000_000_000, false)
	if r != 500_000_000_000 || claw != 50_000_000_000 || take != 50_000_000_000 {
		t.Fatalf("%d %d %d", r, claw, take)
	}
}
