package payment

import "testing"

// 首次充值到账自动开余额预警（max(20%, 常用模型低余额阈值)，取整到元）；关过的不再打开；第二笔不动（内置，没有开关）。
func TestAutoAlertOnFirstRecharge(t *testing.T) {
	f := newFx(t)
	f.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
		count_method, tokenizer, status, low_balance_threshold) VALUES ('tb15-model', 'tb15-model', 'X', 1, 1000000, 1000000, 0, 0, 1, 'tk', 1, 37500000)`)
	f.exec(`INSERT INTO usage_daily (day, user_id, model_code, req_n) VALUES ((now() AT TIME ZONE 'Asia/Shanghai')::date, $1, 'tb15-model', 9)`, f.user)
	f.pay(f.user, 100_000_000) // 100 元：20% = 20 元 < 模型阈值 37.5 元 → 38 元
	if v := f.scalar(`SELECT alert_threshold FROM wallets WHERE user_id = $1`, f.user); v != 38_000_000 {
		t.Fatalf("threshold %d", v)
	}
	if f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'wallet.alert_auto_set' AND auto_rule = 'wallet.alert_auto_default' AND actor_type = 3`) != 1 ||
		f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 70`, f.user) != 1 {
		t.Fatal("audit / message")
	}
	// 第二笔不改
	f.exec(`UPDATE wallets SET alert_threshold = 5000000, alert_auto = false WHERE user_id = $1`, f.user)
	f.pay(f.user, 50_000_000)
	if v := f.scalar(`SELECT alert_threshold FROM wallets WHERE user_id = $1`, f.user); v != 5_000_000 {
		t.Fatalf("second recharge changed %d", v)
	}

	// 没有常用模型：按 20%；买家关过（configured 非空）就不开
	u2 := f.newUser("13700000072", 0)
	f.exec(`INSERT INTO wallets (user_id, alert_configured_at, alert_auto) VALUES ($1, now(), false)`, u2)
	f.pay(u2, 50_000_000)
	if f.scalar(`SELECT count(*) FROM wallets WHERE user_id = $1 AND alert_threshold IS NULL`, u2) != 1 {
		t.Fatal("closed by buyer must stay closed")
	}
	u4 := f.newUser("13700000074", 0)
	f.exec(`DELETE FROM usage_daily WHERE model_code = 'tb15-model'`)
	f.exec(`UPDATE models_catalog SET status = 2 WHERE model_code = 'tb15-model'`)
	f.pay(u4, 50_500_000) // 50.5 元 × 20% = 10.1 → 11 元（在售挂牌里没有更高阈值时）
	v := f.scalar(`SELECT alert_threshold FROM wallets WHERE user_id = $1`, u4)
	if v < 11_000_000 || v%1_000_000 != 0 || v > 50_500_000 {
		t.Fatalf("u4 threshold %d", v)
	}
}
