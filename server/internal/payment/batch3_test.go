package payment

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func (f *fx) enterprise(phone, name string) int64 {
	u := f.newUser(phone, enum.KYCEnterprise)
	f.exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, decided_at)
		VALUES ($1, $2, 2, $3, '\x00', '1234', $4, 3, now())`, ids.New(), u, name, "h"+phone)
	return u
}

// 导入流水生成的经办记录记导入的人为经办人、审计 actor=系统 + 规则；导入的人不能复核，另一个人批量复核入账；
// 7 天没传凭证的对公订单自动关闭；关单后到账补单（恢复待支付 + 经办）仍要第二人复核。
func TestOfflineBankEntryAndExpire(t *testing.T) {
	f := newFx(t)
	ent := f.enterprise("13700000101", "北京示例科技有限公司")
	importer, reviewer := ids.New(), ids.New()
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 5_000_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	c := OfflineConfirm{BankTradeNo: "C001", AmountMicros: 5_000_000_000, PayerName: "北京示例科技有限公司", ArrivedOn: "2026-11-17"}
	if _, err := f.s.SubmitOfflineFromBank(f.ctx, BankSubmit{StaffID: importer, OrderNo: no, Confirm: c, Source: "bank_import:BI1#2", Auto: true,
		Basis: map[string]any{"import_no": "BI1", "line": 2}}); err != nil {
		t.Fatal(err)
	}
	if f.scalar(`SELECT count(*) FROM recharge_orders WHERE order_no = $1 AND confirmed_by = $2 AND confirm_source = 'bank_import:BI1#2'`, no, importer) != 1 {
		t.Fatal("entry by importer")
	}
	if f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'recharge.offline_confirm.submit' AND object_id = $1 AND actor_type = $2
		AND auto_rule = 'recharge.offline_bank_match' AND auto_basis ? 'import_no'`, no, enum.ActorSystem) != 1 {
		t.Fatal("auto audit")
	}
	if f.wallet(ent).CashRefundable != 0 {
		t.Fatal("must not credit before review")
	}
	// 导入的人不能复核（系统不算一个人）
	res1, err := f.s.ReviewOfflineBatch(f.ctx, importer, []string{no}, true, "")
	if err != nil || len(res1) != 1 || res1[0].OK {
		t.Fatalf("importer review must fail: %+v %v", res1, err)
	}
	res2, err := f.s.ReviewOfflineBatch(f.ctx, reviewer, []string{no, "RC_NOT_EXIST"}, true, "")
	if err != nil || !res2[0].OK || res2[1].OK {
		t.Fatalf("batch review: %+v %v", res2, err)
	}
	if f.wallet(ent).CashRefundable != 5_000_000_000 || f.status(no) != enum.RechargePaid {
		t.Fatal("credited after review")
	}

	// 7 天没传凭证：自动关闭（开关默认开）；传过凭证的不关
	old, _ := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 3_000_000_000, Channel: enum.ChannelOffline})
	kept, _ := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 2_000_000_000, Channel: enum.ChannelOffline})
	f.exec(`UPDATE recharge_orders SET voucher_key = 'transfer_voucher/x.png' WHERE order_no = $1`, kept.Order.OrderNo)
	f.exec(`UPDATE recharge_orders SET created_at = now() - interval '8 days' WHERE order_no IN ($1, $2)`, old.Order.OrderNo, kept.Order.OrderNo)
	if n, err := f.s.RunOfflineExpire(f.ctx); err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	if f.status(old.Order.OrderNo) != enum.RechargeClosed || f.status(kept.Order.OrderNo) != enum.RechargePending {
		t.Fatal("expire statuses")
	}
	if f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND auto_rule = 'recharge.offline_expire' AND actor_type = $2`, old.Order.OrderNo, enum.ActorSystem) != 1 {
		t.Fatal("expire audit")
	}
	if f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '对公转账订单已关闭'`, ent) != 1 {
		t.Fatal("expire notice")
	}
	// 关单后到账：补单 = 恢复待支付 + 经办，第二人复核才入账
	late := OfflineConfirm{BankTradeNo: "C009", AmountMicros: 3_000_000_000, PayerName: "北京示例科技有限公司", ArrivedOn: "2026-11-18", Note: "关单后到账补单"}
	if _, err := f.s.SubmitOfflineFromBank(f.ctx, BankSubmit{StaffID: importer, OrderNo: old.Order.OrderNo, Confirm: late, Source: "bank_import:BI2#3", Reopen: true}); err != nil {
		t.Fatal(err)
	}
	if f.status(old.Order.OrderNo) != enum.RechargePending || f.wallet(ent).CashRefundable != 5_000_000_000 {
		t.Fatal("reopen must not credit")
	}
	if _, err := f.s.ReviewOfflineConfirm(f.ctx, reviewer, old.Order.OrderNo, true, ""); err != nil {
		t.Fatal(err)
	}
	if f.wallet(ent).CashRefundable != 8_000_000_000 {
		t.Fatal("late credit after review")
	}
	// 入过账的订单不能再「补单」
	if _, err := f.s.SubmitOfflineFromBank(f.ctx, BankSubmit{StaffID: importer, OrderNo: no, Confirm: late, Reopen: true}); code(err) != httpx.CodeConflict {
		t.Fatalf("reopen paid order: %v", err)
	}
}
