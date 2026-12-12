package payment

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
)

// reviewingRefund 让 uid 充值 paid、申请退 amount，等在途结算完进入待审核，返回退款单。
func (f *fx) reviewingRefund(uid, paid, amount int64) *Refund {
	f.t.Helper()
	no := f.pay(uid, paid)
	r, err := f.s.ApplyRefund(f.ctx, uid, no, amount)
	if err != nil {
		f.t.Fatal(err)
	}
	f.settleNow()
	got := f.refund(r.RefundNo)
	if got.Status != enum.RefundReviewing {
		f.t.Fatalf("refund not reviewing: %+v", got)
	}
	return got
}

func (f *fx) manualReason(no string) string {
	var s *string
	if err := f.pool.QueryRow(f.ctx, `SELECT manual_reason FROM recharge_refunds WHERE refund_no = $1`, no).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// （内置）：小额在线退款系统直接原路退；30 天内退款次数到上限、超上限、近期改密码的留给财务并写原因；
// 「充值后短时间内全额退」仍整笔扣回赠送但不再挡自动退；当天自动退合计超过熔断额的转人工并记告警，次日自动重新判定一次。
func TestAutoRefundApprove(t *testing.T) {
	f := newFx(t)
	// 熔断按北京时间「当天」合计：用例里时钟会往前推十几分钟，接近午夜跑时会跨到第二天、当天合计清零。固定在当天正午。
	sh := time.FixedZone("CST", 8*3600)
	y, m, d := time.Now().In(sh).Date()
	f.clk.Set(time.Date(y, m, d, 12, 0, 0, 0, sh).UTC())
	rf := f.reviewingRefund(f.user, 100_000_000, 30_000_000)
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 1 {
		t.Fatalf("auto refund n=%d err=%v", n, err)
	}
	got := f.refund(rf.RefundNo)
	if got.Status != enum.RefundDone || got.AutoRule == nil || *got.AutoRule != ruleRefundAuto.Name || got.ReviewerID != nil {
		t.Fatalf("auto refunded %+v", got)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge_refund.approve' AND actor_type = $2
		AND auto_rule = $3 AND auto_basis ? 'refund_auto_max_micros'`, rf.RefundNo, enum.ActorSystem, ruleRefundAuto.Name); n != 1 {
		t.Fatalf("audit %d", n)
	}
	if amt := f.scalar(`SELECT amount FROM auto_actions WHERE rule = $1 AND object_id = $2 AND breaker_group = 'refund'`, ruleRefundAuto.Name, rf.RefundNo); amt != 30_000_000 {
		t.Fatalf("auto action amount %d", amt)
	}

	// 充值后 24 小时内全额退：仍标重点审核（整笔扣回赠送），但 不挡系统直接退
	u2 := f.newUser("13700000202", enum.KYCNone)
	rf2 := f.reviewingRefund(u2, 50_000_000, 50_000_000)
	if !rf2.FocusReview {
		t.Fatalf("fast full refund should be focus review: %+v", rf2)
	}
	// 30 天内退款次数到上限（上限设 0：这一笔就算到上限）：重点审核，留给财务
	f.setSetting("refund_count_max", 0)
	u6 := f.newUser("13700000206", enum.KYCNone)
	rf6 := f.reviewingRefund(u6, 100_000_000, 10_000_000)
	f.setSetting("refund_count_max", 3)
	// 小笔的还是要在默认上限（500 元）内判：「充值后短时间内全额退」不该因此被拦住
	if _, err := f.s.RunAutoRefunds(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.refund(rf2.RefundNo); got.Status != enum.RefundDone || got.AutoRule == nil {
		t.Fatalf("fast full refund should be auto refunded: %+v %q", got, f.manualReason(rf2.RefundNo))
	}
	if got := f.refund(rf6.RefundNo); got.Status != enum.RefundReviewing || !contains(f.manualReason(rf6.RefundNo), "重点审核：30 天内退款已") {
		t.Fatalf("count focus stays manual: %+v %q", got, f.manualReason(rf6.RefundNo))
	}
	// 把单笔上限调低后再判：超过上限的、7 天内改过密码的都留给财务
	u3 := f.newUser("13700000203", enum.KYCNone)
	f.setSetting(SettingRefundAutoMax, 20_000_000)
	rf3 := f.reviewingRefund(u3, 100_000_000, 30_000_000)
	// 7 天内改过密码
	u4 := f.newUser("13700000204", enum.KYCNone)
	f.exec(`UPDATE users SET created_at = $2, password_changed_at = $3 WHERE id = $1`, u4, f.clk.Now().Add(-90*24*time.Hour), f.clk.Now().Add(-time.Hour))
	rf4 := f.reviewingRefund(u4, 100_000_000, 10_000_000)
	if _, err := f.s.RunAutoRefunds(f.ctx); err != nil {
		t.Fatal(err)
	}
	for no, want := range map[string]string{rf3.RefundNo: "超过系统直接退款上限", rf4.RefundNo: "改过登录密码"} {
		got := f.refund(no)
		if got.Status != enum.RefundReviewing || !contains(f.manualReason(no), want) {
			t.Fatalf("%s should stay manual with %q: status %d reason %q", no, want, got.Status, f.manualReason(no))
		}
	}
	// 只判一次：再跑不重复写
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 0 {
		t.Fatalf("rerun n=%d err=%v", n, err)
	}
	// 财务照常可以通过留给他的单
	if _, err := f.s.ApproveRefund(f.ctx, ids.New(), rf3.ID, ""); err != nil {
		t.Fatal(err)
	}

	// 熔断：当天系统已直接退 30 + 50 元，熔断额 40 元；再来一笔 15 元超额 → 转人工 + 熔断记录与告警
	f.setSetting(SettingRefundAutoMax, 500_000_000)
	f.setSetting("refund_auto_daily_total", 40_000_000)
	u5 := f.newUser("13700000205", enum.KYCNone)
	rf5 := f.reviewingRefund(u5, 100_000_000, 15_000_000)
	if _, err := f.s.RunAutoRefunds(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.refund(rf5.RefundNo); got.Status != enum.RefundReviewing || f.manualReason(rf5.RefundNo) != ManualBreakerRecheck {
		t.Fatalf("breaker should send to manual: %+v %q", got, f.manualReason(rf5.RefundNo))
	}
	if f.scalar(`SELECT count(*) FROM auto_breaker_trips WHERE breaker_group = 'refund'`) != 1 ||
		f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'auto_breaker_tripped'`) != 1 {
		t.Fatal("breaker trip and alert expected")
	}
	// 当天再跑不重判；北京时间次日重新判定一次，熔断已恢复 → 系统直接退
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 0 {
		t.Fatalf("same day rerun n=%d err=%v", n, err)
	}
	f.clk.Advance(24 * time.Hour)
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 1 {
		t.Fatalf("next day recheck n=%d err=%v", n, err)
	}
	if got := f.refund(rf5.RefundNo); got.Status != enum.RefundDone {
		t.Fatalf("recheck should auto refund: %+v %q", got, f.manualReason(rf5.RefundNo))
	}
	// 次日重判仍超限的写「仍超限」，不再自动重判
	f.setSetting("refund_auto_daily_total", 1_000_000)
	u7 := f.newUser("13700000207", enum.KYCNone)
	rf7 := f.reviewingRefund(u7, 100_000_000, 15_000_000)
	if _, err := f.s.RunAutoRefunds(f.ctx); err != nil || f.manualReason(rf7.RefundNo) != ManualBreakerRecheck {
		t.Fatalf("day 2 breaker %v %q", err, f.manualReason(rf7.RefundNo))
	}
	f.clk.Advance(24 * time.Hour)
	if _, err := f.s.RunAutoRefunds(f.ctx); err != nil || f.manualReason(rf7.RefundNo) != manualBreakerTwice {
		t.Fatalf("recheck still tripped %v %q", err, f.manualReason(rf7.RefundNo))
	}
	f.clk.Advance(24 * time.Hour)
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 0 || f.refund(rf7.RefundNo).Status != enum.RefundReviewing {
		t.Fatalf("no third check: n=%d err=%v", n, err)
	}
}

// 可重试的明确失败按 1、5、30 分钟自动重试 3 次（沿用原退款单号），仍失败只转人工；不可重试的直接转人工并给出线下退法。
func TestRefundAutoRetry(t *testing.T) {
	f, st := newStubFx(t)
	rf := f.reviewingRefund(f.user, 100_000_000, 40_000_000)
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	got, err := f.s.ApproveRefund(f.ctx, ids.New(), rf.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.RefundReviewing || got.NextRetryAt == nil || !got.NextRetryAt.Equal(f.clk.Now().Add(time.Minute).Truncate(time.Microsecond)) {
		t.Fatalf("first failure should schedule 1 minute: %+v", got)
	}
	if n, _ := f.s.RunRefundRetries(f.ctx); n != 0 {
		t.Fatal("not due yet")
	}
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute} {
		f.clk.Advance(wait)
		if n, err := f.s.RunRefundRetries(f.ctx); err != nil || n != 1 {
			t.Fatalf("retry %d: n=%d err=%v", i+1, n, err)
		}
		got = f.refund(rf.RefundNo)
		if got.RetryCount != int16(i+1) || got.Status != enum.RefundReviewing {
			t.Fatalf("after retry %d: %+v", i+1, got)
		}
	}
	if got.NextRetryAt != nil {
		t.Fatalf("after 3 retries must stop: %+v", got)
	}
	if len(st.refundCalls) != 4 || st.refundCalls[3].RefundNo != rf.RefundNo {
		t.Fatalf("calls %d", len(st.refundCalls))
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge_refund.retry' AND auto_rule = $2`, rf.RefundNo, ruleRefundRetry.Name); n != 3 {
		t.Fatalf("retry audits %d", n)
	}
	// 第 4 次由财务手点重试，渠道恢复 → 成功
	st.set(func(c *stubChannel) {
		c.refundErr, c.refundRes = nil, paychan.RefundResult{ChannelRefundNo: "WXOK", Done: true}
	})
	if got, err = f.s.RetryRefund(f.ctx, ids.New(), rf.ID, ""); err != nil || got.Status != enum.RefundDone {
		t.Fatalf("manual retry %+v %v", got, err)
	}

	// 不可重试：直接转人工，不排重试，管理端给建议
	u2 := f.newUser("13700000302", enum.KYCNone)
	rf2 := f.reviewingRefund(u2, 100_000_000, 40_000_000)
	st.set(func(c *stubChannel) { c.refundErr = errStubRejected })
	got, err = f.s.ApproveRefund(f.ctx, ids.New(), rf2.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.NextRetryAt != nil || got.ChannelError == nil || *got.ChannelError != "rejected" || RefundRetryable("rejected") {
		t.Fatalf("non-retryable %+v", got)
	}
	if s := failSuggestion(true, got.ChannelError); s == nil || !contains(*s, "同名银行卡") {
		t.Fatalf("suggestion %v", s)
	}
}

// ①：关单后到账、实收等于订单额、限额复核通过 → 系统自动补单入账并通知；超限的改为原路退回。
func TestAbnormalAutoCredit(t *testing.T) {
	f := newFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET status = $2, close_reason = 'expired' WHERE order_no = $1`, no, enum.RechargeClosed)
	f.notifyPaid(no, 100_000_000)
	if f.abnormalReason(no) != "paid_after_close" {
		t.Fatalf("reason %q", f.abnormalReason(no))
	}
	if n, err := f.s.RunAbnormalAuto(f.ctx); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if f.status(no) != enum.RechargePaid || f.wallet(f.user).CashRefundable != 100_000_000 {
		t.Fatalf("status %d wallet %d", f.status(no), f.wallet(f.user).CashRefundable)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge.repair.credit' AND actor_type = $2 AND auto_rule = $3`,
		no, enum.ActorSystem, ruleAbnormalCredit.Name); n != 1 {
		t.Fatalf("audit %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND dedupe_key = $2`, f.user, "recharge_paid:"+no); n != 1 {
		t.Fatalf("paid notification %d", n)
	}

	// 关单后到账但已超首充上限（另一张同额的已入账）→ 原路退回，不入账
	u2 := f.newUser("13700000402", enum.KYCNone)
	no2, err := f.create(u2, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET status = $2, close_reason = 'expired' WHERE order_no = $1`, no2, enum.RechargeClosed)
	f.pay(u2, 100_000_000)
	f.notifyPaid(no2, 100_000_000)
	f.setSetting(settings.KYCRequiredAmount, 150_000_000) // 两笔合计 200 > 150：限额复核不通过
	if _, err := f.s.RunAbnormalAuto(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no2) != enum.RechargeRefunded || f.wallet(u2).CashRefundable != 100_000_000 {
		t.Fatalf("over limit should return: status %d wallet %d", f.status(no2), f.wallet(u2).CashRefundable)
	}
	if n := f.scalar(`SELECT count(*) FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE o.order_no = $1 AND r.auto_rule = $2 AND r.status = $3`,
		no2, ruleAbnormalReturn.Name, ReturnDone); n != 1 {
		t.Fatalf("auto return %d", n)
	}
}

// ②③（内置）：金额不符 → 自动原路全额退回；可重试的渠道失败按 1、5、30 分钟自动重试，3 次仍失败转人工（订单仍异常）。
func TestAbnormalAutoReturn(t *testing.T) {
	f, st := newStubFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000)
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	if _, err := f.s.RunAbnormalAuto(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeAbnormal || f.scalar(`SELECT count(*) FROM recharge_returns WHERE status = $1 AND auto_rule IS NOT NULL
		AND next_retry_at IS NOT NULL AND retry_count = 0`, ReturnFailed) != 1 {
		t.Fatal("retryable channel failure should schedule an auto retry")
	}
	if len(st.refundCalls) != 1 || int64(st.refundCalls[0].Amount) != 60_000_000 {
		t.Fatalf("refund the paid amount: %+v", st.refundCalls)
	}
	// 自动重试 3 次仍失败 → 不再排重试，转人工
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute} {
		f.clk.Advance(wait)
		if n, err := f.s.RunRefundRetries(f.ctx); err != nil || n != 1 {
			t.Fatalf("return retry %d: n=%d err=%v", i+1, n, err)
		}
	}
	if len(st.refundCalls) != 4 || st.refundCalls[3].RefundNo != st.refundCalls[0].RefundNo {
		t.Fatalf("retries reuse the return no: %+v", st.refundCalls)
	}
	if f.scalar(`SELECT count(*) FROM recharge_returns WHERE status = $1 AND next_retry_at IS NULL AND retry_count = 3`, ReturnFailed) != 1 ||
		f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge_return.retry' AND auto_rule = $1`, ruleRefundRetry.Name) != 3 {
		t.Fatal("after 3 retries the return goes manual")
	}
	// 财务重试（沿用同一退款单号）成功
	st.set(func(c *stubChannel) {
		c.refundErr, c.refundRes = nil, paychan.RefundResult{ChannelRefundNo: "WXR2", Done: true}
	})
	if _, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "重试"); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeRefunded {
		t.Fatalf("status %d", f.status(no))
	}
	// 只判一次
	if n, _ := f.s.RunAbnormalAuto(f.ctx); n != 0 {
		t.Fatal("rerun")
	}
}

// 第二步：重复支付多出来的那一笔系统自动原路退回，只退那一笔流水；失败转人工（待办里仍是待退回 / 退回失败）。
func TestDuplicateAutoReturn(t *testing.T) {
	f, st := newStubFx(t)
	st.set(func(c *stubChannel) { c.refundRes = paychan.RefundResult{ChannelRefundNo: "WXDUP", Done: true} })
	no := f.pay(f.user, 100_000_000)
	var orderTrade string
	if err := f.pool.QueryRow(f.ctx, `SELECT channel_trade_no FROM recharge_orders WHERE order_no = $1`, no).Scan(&orderTrade); err != nil {
		t.Fatal(err)
	}
	_, n, err := f.mock.BuildNotify(no, money.Micros(100_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, n); err != nil {
		t.Fatal(err)
	}
	if c, err := f.s.RunAbnormalAuto(f.ctx); err != nil || c != 1 {
		t.Fatalf("n=%d err=%v", c, err)
	}
	if len(st.refundCalls) != 1 || st.refundCalls[0].ChannelTradeNo != n.ChannelTradeNo || st.refundCalls[0].ChannelTradeNo == orderTrade {
		t.Fatalf("must refund the duplicate trade only: %+v", st.refundCalls)
	}
	if f.scalar(`SELECT count(*) FROM recharge_returns WHERE kind = 2 AND status = $1 AND auto_rule = $2`, ReturnDone, ruleDuplicateReturn.Name) != 1 {
		t.Fatal("duplicate should be returned")
	}
	if f.status(no) != enum.RechargePaid || f.wallet(f.user).CashRefundable != 100_000_000 {
		t.Fatal("original order and wallet untouched")
	}
	// 再来一笔重复支付，渠道失败 → 退回失败（人工）；之后不再自动处理
	_, n2, _ := f.mock.BuildNotify(no, money.Micros(100_000_000))
	if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, n2); err != nil {
		t.Fatal(err)
	}
	st.set(func(c *stubChannel) { c.refundErr = errStubRejected })
	if _, err := f.s.RunAbnormalAuto(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.scalar(`SELECT count(*) FROM recharge_returns WHERE kind = 2 AND status = $1`, ReturnFailed) != 1 {
		t.Fatal("failure goes manual")
	}
	if c, _ := f.s.RunAbnormalAuto(f.ctx); c != 0 {
		t.Fatal("failed one is not retried automatically")
	}
}

// 原路退回「反复出现」只写风控告警、钱照样退回（不再转人工）；不可重试的渠道失败直接转人工、不排自动重试。
func TestReturnRepeatedAlertOnly(t *testing.T) {
	f, st := newStubFx(t)
	f.setSetting("auto_repeat_max", 1)
	st.set(func(c *stubChannel) { c.refundRes = paychan.RefundResult{ChannelRefundNo: "WXREP", Done: true} })
	no := f.pay(f.user, 100_000_000)
	for i := 0; i < 2; i++ {
		_, n, err := f.mock.BuildNotify(no, money.Micros(100_000_000))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, n); err != nil {
			t.Fatal(err)
		}
		if c, err := f.s.RunAbnormalAuto(f.ctx); err != nil || c != 1 {
			t.Fatalf("round %d: n=%d err=%v", i, c, err)
		}
	}
	if f.scalar(`SELECT count(*) FROM recharge_returns WHERE kind = 2 AND status = $1 AND auto_rule = $2`, ReturnDone, ruleDuplicateReturn.Name) != 2 {
		t.Fatal("both duplicates returned")
	}
	if f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1 AND subject_id = $2`, RuleReturnRepeated, f.user) != 1 ||
		f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = $1 AND outcome = 2`, ruleDuplicateReturn.Name) != 0 {
		t.Fatal("repeat writes one alert, no escalation")
	}
	// 不可重试：直接转人工
	_, n3, _ := f.mock.BuildNotify(no, money.Micros(100_000_000))
	if _, err := f.s.ApplyNotify(f.ctx, paychan.MockName, n3); err != nil {
		t.Fatal(err)
	}
	st.set(func(c *stubChannel) { c.refundErr = errStubRejected })
	if _, err := f.s.RunAbnormalAuto(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.scalar(`SELECT count(*) FROM recharge_returns WHERE kind = 2 AND status = $1 AND next_retry_at IS NULL`, ReturnFailed) != 1 {
		t.Fatal("non-retryable failure goes manual without retry")
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
