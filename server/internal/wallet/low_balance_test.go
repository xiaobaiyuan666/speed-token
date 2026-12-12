package wallet

import "testing"

// 余额偏低的模型按可用余额口径筛选（第三方只算充值余额，全自营再加赠送余额）。
func TestPickLowBalance(t *testing.T) {
	w := &Wallet{CashRefundable: 30_000_000, CashTransferred: 5_000_000, Gift: 20_000_000} // 充值 35 元、赠送 20 元
	rows := []lowBalanceRow{
		{code: "big", threshold: 120_000_000, calls: 50},                         // 120 > 35 → 列
		{code: "mid", threshold: 40_000_000, calls: 30},                          // 40 > 35 → 列
		{code: "self", threshold: 40_000_000, calls: 20, selfOperated: true},     // 40 < 55 → 不列
		{code: "self-big", threshold: 60_000_000, calls: 10, selfOperated: true}, // 60 > 55 → 列
		{code: "cheap", threshold: 10_000_000, calls: 5},                         // 不列
		{code: "unset", threshold: 0, calls: 1},                                  // 阈值未设不列
	}
	got := pickLowBalance(w, rows)
	if len(got) != 3 || got[0].ModelCode != "big" || got[1].ModelCode != "mid" || got[2].ModelCode != "self-big" {
		t.Fatalf("%+v", got)
	}
	if got[0].AvailableMicros != 35_000_000 || got[2].AvailableMicros != 55_000_000 || !got[2].SelfOperated || got[0].Calls30d != 50 {
		t.Fatalf("%+v", got)
	}
	if out := pickLowBalance(&Wallet{CashRefundable: 1_000_000_000}, rows); len(out) != 0 {
		t.Fatalf("enough balance: %+v", out)
	}
}

func TestLowBalanceModelsDB(t *testing.T) {
	f := newFx(t)
	uid, other := f.user(), f.user()
	for _, m := range []struct {
		code   string
		th     int64
		status int
	}{{"lb-a", 120_000_000, 1}, {"lb-b", 80_000_000, 1}, {"lb-off", 120_000_000, 2}, {"lb-cheap", 1_000_000, 1}, {"lb-old", 120_000_000, 1}} {
		f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
			count_method, tokenizer, status, low_balance_threshold) VALUES ($1, $1 || ' 名', 'X', 1, 1000000, 1000000, 0, 0, 1, 'tk', $3, $2)`, m.code, m.th, m.status)
	}
	today := `(now() AT TIME ZONE 'Asia/Shanghai')::date`
	f.exec(`INSERT INTO usage_daily (day, user_id, api_key_id, model_code, req_n) VALUES (`+today+`, $1, 1, 'lb-a', 3), (`+today+` - 2, $1, 2, 'lb-a', 4),
		(`+today+`, $1, 1, 'lb-b', 9), (`+today+`, $1, 1, 'lb-off', 9), (`+today+`, $1, 1, 'lb-cheap', 9), (`+today+` - 31, $1, 1, 'lb-old', 9),
		(`+today+`, $2, 1, 'lb-a', 99)`, uid, other)
	f.exec(`INSERT INTO wallets (user_id, cash_refundable, gift) VALUES ($1, 50000000, 100000000) ON CONFLICT (user_id) DO UPDATE SET cash_refundable = 50000000, gift = 100000000`, uid)
	w, err := Get(f.ctx, f.pool, uid)
	if err != nil {
		t.Fatal(err)
	}
	got, err := LowBalanceModels(f.ctx, f.pool, w)
	if err != nil {
		t.Fatal(err)
	}
	// 停用模型、阈值低于余额、30 天前的调用都不列；按调用次数降序；没有在售挂牌按第三方口径（不含赠送余额）
	if len(got) != 2 || got[0].ModelCode != "lb-b" || got[1].ModelCode != "lb-a" || got[1].Calls30d != 7 || got[0].DisplayName != "lb-b 名" ||
		got[0].AvailableMicros != 50_000_000 || got[0].SelfOperated {
		t.Fatalf("%+v", got)
	}
}
