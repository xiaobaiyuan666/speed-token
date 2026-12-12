package payment

import (
	"testing"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 单管理员模式下对公入账一步完成——手工确认、导入流水自动配上都在同一事务入账（复核人 = 经办人，审计 approval.one_step）；
// 硬校验（户名 = 企业实名）照旧在发起时拦。
func TestOfflineOneStepSingleAdmin(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	ent := f.enterprise("13700008401", "上海示例科技有限公司")
	staff := ids.New()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	bad := OfflineConfirm{BankTradeNo: "D84A0", AmountMicros: 1_000_000_000, PayerName: "别的公司", ArrivedOn: "2026-11-24"}
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, staff, no, bad); code(err) != httpx.CodeConflict {
		t.Fatalf("payer name check must stay at submit: %v", err)
	}
	c := OfflineConfirm{BankTradeNo: "D84A1", AmountMicros: 1_000_000_000, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-24"}
	o, err := f.s.SubmitOfflineConfirm(f.ctx, staff, no, c)
	if err != nil {
		t.Fatal(err)
	}
	if o.Status != enum.RechargePaid || f.wallet(ent).CashRefundable != 1_000_000_000 {
		t.Fatalf("one step credit: status %d wallet %d", o.Status, f.wallet(ent).CashRefundable)
	}
	if f.scalar(`SELECT count(*) FROM recharge_orders WHERE order_no = $1 AND confirmed_by = $2 AND confirm_reviewed_by = $2`, no, staff) != 1 ||
		f.scalar(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND after->>'rule' = 'recharge.offline_confirm.review'`,
			approval.OneStepAuditAction, no) != 1 {
		t.Fatal("reviewer = entry staff and one_step audit")
	}

	// 导入流水自动配上：同样一步入账，规则 recharge.offline_bank_match
	res2, _ := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 2_000_000_000, Channel: enum.ChannelOffline})
	c2 := OfflineConfirm{BankTradeNo: "D84A2", AmountMicros: 2_000_000_000, PayerName: "上海示例科技有限公司", ArrivedOn: "2026-11-24"}
	if _, err := f.s.SubmitOfflineFromBank(f.ctx, BankSubmit{StaffID: staff, OrderNo: res2.Order.OrderNo, Confirm: c2, Source: "bank_import:BI9#1", Auto: true}); err != nil {
		t.Fatal(err)
	}
	if f.status(res2.Order.OrderNo) != enum.RechargePaid || f.wallet(ent).CashRefundable != 3_000_000_000 {
		t.Fatal("bank match credits in one step")
	}
}

// 关单后到账——金额等于订单金额、超期或买家取消关闭的，导入流水由系统直接恢复并入账（规则 recharge.offline_late_credit），
// 入账前复核限额；金额不一致、财务驳回关闭的不自动，留给人。
func TestOfflineLateAutoCredit(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	ent := f.enterprise("13700008402", "杭州示例科技有限公司")
	staff := ids.New()
	mk := func(amount int64, reason string) string {
		t.Helper()
		res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: amount, Channel: enum.ChannelOffline})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE recharge_orders SET status = $2, close_reason = $3 WHERE order_no = $1`, res.Order.OrderNo, enum.RechargeClosed, reason)
		return res.Order.OrderNo
	}
	late := func(no, trade string, amount int64) error {
		_, err := f.s.SubmitOfflineFromBank(f.ctx, BankSubmit{StaffID: staff, OrderNo: no, Reopen: true, Auto: true, Source: "bank_import:BI8#1",
			Confirm: OfflineConfirm{BankTradeNo: trade, AmountMicros: amount, PayerName: "杭州示例科技有限公司", ArrivedOn: "2026-11-24", Note: "关单后到账"}})
		return err
	}
	expired := mk(1_000_000_000, "offline_expired")
	if err := late(expired, "D84L1", 1_000_000_000); err != nil {
		t.Fatal(err)
	}
	if f.status(expired) != enum.RechargePaid || f.wallet(ent).CashRefundable != 1_000_000_000 {
		t.Fatal("late arrival credited")
	}
	if f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = 'recharge.offline_late_credit' AND object_id = $1`, expired) != 1 {
		t.Fatal("late credit rule recorded")
	}
	diff := mk(1_000_000_000, "offline_expired")
	if err := late(diff, "D84L2", 900_000_000); code(err) != httpx.CodeConflict || f.status(diff) != enum.RechargeClosed {
		t.Fatalf("amount differs must stay for human: %v", err)
	}
	rejected := mk(1_000_000_000, "offline_rejected: 户名不符")
	if err := late(rejected, "D84L3", 1_000_000_000); code(err) != httpx.CodeConflict {
		t.Fatalf("rejected order must stay for human: %v", err)
	}
	// 限额复核不过：不入账、订单不动（订单先建，入账前再把实名改成未实名——下单时实名门槛照旧）
	over := mk(1_000_000_000, "user_canceled")
	f.exec(`UPDATE users SET kyc_type = $2 WHERE id = $1`, ent, enum.KYCNone)
	f.setSetting(settings.KYCRequiredAmount, 1_500_000_000)
	if err := late(over, "D84L4", 1_000_000_000); code(err) != httpx.CodeConflict || f.status(over) != enum.RechargeClosed {
		t.Fatalf("limit recheck must block: %v status %d", err, f.status(over))
	}
}

// 一次性迁移：单管理员模式打开后，存量「对公入账待复核」金额一致的按经办登记入账，不一致的退回待经办；多人模式不动。
func TestResolveLegacyOfflineReviews(t *testing.T) {
	f := newFx(t)
	ent := f.enterprise("13700008403", "广州示例科技有限公司")
	staff := ids.New()
	mk := func(trade string, amount int64, note string) string {
		t.Helper()
		res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.SubmitOfflineConfirm(f.ctx, staff, res.Order.OrderNo, OfflineConfirm{BankTradeNo: trade, AmountMicros: amount,
			PayerName: "广州示例科技有限公司", ArrivedOn: "2026-11-24", Note: note}); err != nil {
			t.Fatal(err)
		}
		return res.Order.OrderNo
	}
	same := mk("D84R1", 1_000_000_000, "")
	diff := mk("D84R2", 800_000_000, "少到 200 元")
	if n, err := f.s.ResolveLegacyOfflineReviews(f.ctx); err != nil || n != 0 || f.wallet(ent).CashRefundable != 0 {
		t.Fatalf("multi-staff mode must not touch: n=%d err=%v", n, err)
	}
	dbtest.SingleAdmin(t, f.pool, true)
	if n, err := f.s.ResolveLegacyOfflineReviews(f.ctx); err != nil || n != 2 {
		t.Fatalf("resolve n=%d err=%v", n, err)
	}
	if f.status(same) != enum.RechargePaid || f.wallet(ent).CashRefundable != 1_000_000_000 {
		t.Fatal("same amount credited")
	}
	if f.status(diff) != enum.RechargePending || f.scalar(`SELECT count(*) FROM recharge_orders WHERE order_no = $1 AND confirm_submitted_at IS NULL
		AND channel_trade_no IS NULL`, diff) != 1 || f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge.offline_confirm.reset' AND object_id = $1`, diff) != 1 {
		t.Fatal("amount differs goes back to entry")
	}
	if n, _ := f.s.ResolveLegacyOfflineReviews(f.ctx); n != 0 {
		t.Fatal("one time")
	}
	// 退回待经办的（登记过到账）不能再被「7 天没上传凭证」自动关闭——钱可能已经到了；没登记过的照常关闭
	plain, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE recharge_orders SET created_at = now() - interval '10 days' WHERE order_no IN ($1, $2)`,
		diff, plain.Order.OrderNo); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.RunOfflineExpire(f.ctx); err != nil || n != 1 {
		t.Fatalf("expire n=%d err=%v", n, err)
	}
	if f.status(diff) != enum.RechargePending || f.status(plain.Order.OrderNo) != enum.RechargeClosed {
		t.Fatalf("reset order must stay pending: diff=%d plain=%d", f.status(diff), f.status(plain.Order.OrderNo))
	}
}

// 对公转账的退款（钱从平台账户网银退回）照旧人工——系统直接退只做微信 / 支付宝在线充值，
// 自动任务不能替财务把对公订单退掉（对公退款要财务在网银操作并登记流水号）。
func TestOfflineRefundStaysHuman(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	ent := f.enterprise("13700008411", "成都示例科技有限公司")
	staff := ids.New()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, staff, no, OfflineConfirm{BankTradeNo: "D84O1", AmountMicros: 1_000_000_000,
		PayerName: "成都示例科技有限公司", ArrivedOn: "2026-11-24"}); err != nil {
		t.Fatal(err)
	}
	rf, err := f.s.ApplyRefund(f.ctx, ent, no, 400_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.settleNow()
	got := f.refund(rf.RefundNo)
	if got.Status != enum.RefundReviewing {
		t.Fatalf("not reviewing: %+v", got)
	}
	if n, err := f.s.RunAutoRefunds(f.ctx); err != nil || n != 0 {
		t.Fatalf("offline must not auto refund: n=%d err=%v", n, err)
	}
	if r := f.refund(rf.RefundNo); r.Status != enum.RefundReviewing || !contains(f.manualReason(rf.RefundNo), "对公转账退款要财务网银退回") {
		t.Fatalf("offline refund stays for finance: %+v %q", r, f.manualReason(rf.RefundNo))
	}
	// 财务通过必须填网银退回的流水号，否则拒绝（钱不能悄无声息地「退回」）
	if _, err := f.s.ApproveRefund(f.ctx, staff, rf.ID, ""); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("offline approve requires bank ref: %v", err)
	}
	out, err := f.s.ApproveRefund(f.ctx, staff, rf.ID, "BANK-D84-1")
	if err != nil || out.Status != enum.RefundDone {
		t.Fatalf("finance approves with bank ref: %+v %v", out, err)
	}
}

// 对公入账一步完成后同一张单不能再经办一次（不会重复入账），也不会被存量收口任务再入一次。
func TestOfflineOneStepNoDoubleCredit(t *testing.T) {
	f := newFx(t)
	dbtest.SingleAdmin(t, f.pool, true)
	ent := f.enterprise("13700008412", "南京示例科技有限公司")
	staff := ids.New()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 1_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	c := OfflineConfirm{BankTradeNo: "D84D1", AmountMicros: 1_000_000_000, PayerName: "南京示例科技有限公司", ArrivedOn: "2026-11-24"}
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, staff, no, c); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SubmitOfflineConfirm(f.ctx, staff, no, c); code(err) != httpx.CodeConflict {
		t.Fatalf("second entry must conflict: %v", err)
	}
	if n, err := f.s.ResolveLegacyOfflineReviews(f.ctx); err != nil || n != 0 {
		t.Fatalf("resolver must not touch an already credited order: n=%d err=%v", n, err)
	}
	if f.status(no) != enum.RechargePaid || f.wallet(ent).CashRefundable != 1_000_000_000 {
		t.Fatalf("credited exactly once: status %d wallet %d", f.status(no), f.wallet(ent).CashRefundable)
	}
	if f.scalar(`SELECT count(*) FROM wallet_transactions WHERE user_id = $1 AND type = $2`, ent, enum.WTxRecharge) != 1 {
		t.Fatal("one recharge ledger entry")
	}
}
