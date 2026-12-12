package wallet

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 余额不足时自动转入卖出收入。

func TestPlanAutoAmount(t *testing.T) {
	r := AutoRule{Amount: 25_000_000, DailyMax: 60_000_000}
	const min = 1_000_000
	cases := []struct {
		name                         string
		used, platform, transferable int64
		want                         int64
		reason                       bool
	}{
		{"按每次金额", 0, 5_000_000_000, 100_000_000, 25_000_000, false},
		{"本人当日剩余", 50_000_000, 5_000_000_000, 100_000_000, 10_000_000, false},
		{"可转入不足取可转", 0, 5_000_000_000, 12_345_678, 12_340_000, false},
		{"平台剩余更小", 0, 3_000_000, 100_000_000, 3_000_000, false},
		{"到本人上限", 60_000_000, 5_000_000_000, 100_000_000, 0, true},
		{"到平台上限", 0, 0, 100_000_000, 0, true},
		{"平台剩余低于下限", 0, 500_000, 100_000_000, 0, true},
		{"没有可转", 0, 5_000_000_000, 0, 0, true},
		{"可转低于下限", 0, 5_000_000_000, 900_000, 0, true},
		{"本人剩余低于下限", 59_500_000, 5_000_000_000, 100_000_000, 0, true},
	}
	for _, c := range cases {
		p := planAutoAmount(r, c.used, c.platform, c.transferable, min)
		if p.Amount != c.want || (p.Reason != "") != c.reason {
			t.Errorf("%s: %+v", c.name, p)
		}
	}
}

func TestValidateAutoRule(t *testing.T) {
	ok := AutoRule{Threshold: 10_000_000, Amount: 50_000_000, DailyMax: 500_000_000}
	if err := validateAutoRule(ok, 1_000_000); err != nil {
		t.Fatal(err)
	}
	for _, r := range []AutoRule{
		{Threshold: 0, Amount: 50_000_000, DailyMax: 500_000_000},
		{Threshold: 10_000_001, Amount: 50_000_000, DailyMax: 500_000_000},
		{Threshold: 10_000_000, Amount: 500_000, DailyMax: 500_000_000},   // 低于单笔下限
		{Threshold: 10_000_000, Amount: 50_000_000, DailyMax: 40_000_000}, // 每天上限低于每次
		{Threshold: autoValueMax + 10_000, Amount: 50_000_000, DailyMax: 500_000_000},
	} {
		if err := validateAutoRule(r, 1_000_000); httpx.AsError(err).Code != httpx.CodeInvalidRequest {
			t.Errorf("%+v: %v", r, err)
		}
	}
}

func TestAutoTransferRun(t *testing.T) {
	s := newSellerFx(t, 100_000_000)
	// 北京时间 2026-11-18 12:00，避免跨日
	s.clk.Set(time.Date(2026, 11, 18, 4, 0, 0, 0, time.UTC))
	s.entry(s.buyers[0], 30_000_000)
	s.entry(s.buyers[1], 30_000_000)
	s.entry(s.buyers[2], 40_000_000)
	s.post(s.seller, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: 5_000_000, RefType: enum.RefRechargeOrder, RefID: 1})
	rule := AutoRule{UserID: s.seller, Enabled: true, Threshold: 10_000_000, Amount: 25_000_000, DailyMax: 60_000_000}

	// 平台总开关默认打开（迁移 20261124000301）
	if on, err := autoTransferOn(s.ctx, s.d); err != nil || !on {
		t.Fatalf("platform default on: %v %v", on, err)
	}
	// 运营关掉总开关：不能开启，任务不跑
	s.exec(`UPDATE system_settings SET value = 'false' WHERE key = 'income_auto_transfer_enabled'`)
	s.d.Settings.Invalidate()
	if err := SaveAutoRule(s.ctx, s.d, rule); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("platform off: %v", err)
	}
	s.exec(`UPDATE system_settings SET value = 'true' WHERE key = 'income_auto_transfer_enabled'`)
	s.d.Settings.Invalidate()
	// 非卖家不能开启
	if err := SaveAutoRule(s.ctx, s.d, AutoRule{UserID: s.buyers[0], Enabled: true, Threshold: 10_000_000, Amount: 25_000_000, DailyMax: 60_000_000}); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("non seller: %v", err)
	}
	if err := SaveAutoRule(s.ctx, s.d, rule); err != nil {
		t.Fatal(err)
	}
	if n := s.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'income_auto_transfer.update'`); n != 1 {
		t.Fatalf("audit %d", n)
	}

	run := func() AutoRunStats {
		t.Helper()
		st, err := RunAutoTransfers(s.ctx, s.d, nil)
		if err != nil || st.Failed != 0 {
			t.Fatalf("run %+v %v", st, err)
		}
		return st
	}
	var spendN int64
	spend := func(amt int64) {
		t.Helper()
		spendN++
		s.post(s.seller, Posting{Ledger: enum.LedgerCashTransferred, Type: enum.WTxAdjustDown, Amount: -amt, RefType: enum.RefAdjustment, RefID: spendN})
	}

	// 余额 5 元 < 阈值 10 元：转 25 元
	if st := run(); st.Done != 1 {
		t.Fatalf("first run %+v", st)
	}
	w, _ := Get(s.ctx, s.pool, s.seller)
	if w.CashTransferred != 25_000_000 || w.Cash() != 30_000_000 {
		t.Fatalf("wallet %+v", w)
	}
	if n := s.scalar(`SELECT count(*) FROM income_transfers WHERE user_id = $1 AND auto AND mode = $2 AND status = $3`, s.seller, enum.TransferAnytime, enum.TransferDone); n != 1 {
		t.Fatalf("auto transfers %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM seller_ledgers WHERE seller_id = $1 AND ref_type = $2`, s.seller, enum.RefIncomeTransfer); n != 2 {
		t.Fatalf("seller ledgers %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '收入自动转入余额到账'`, s.seller); n != 1 {
		t.Fatalf("notify %d", n)
	}
	if n := s.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'income_transfer.done' AND actor_type = $1 AND after->>'auto' = 'true'`, enum.ActorSystem); n != 1 {
		t.Fatalf("audit done %d", n)
	}
	// 余额已高于阈值：不触发
	if st := run(); st.Checked != 0 {
		t.Fatalf("above threshold %+v", st)
	}

	// 幂等：同一余额状态（version）重跑只返回已有那笔
	var v1 int64
	if err := s.pool.QueryRow(s.ctx, `SELECT (substr(idempotency_key, 6))::bigint FROM income_transfers WHERE user_id = $1 AND auto`, s.seller).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	if res, err := runAutoOne(s.ctx, s.d, autoCandidate{rule: rule, version: v1, cash: 5_000_000}); err != nil || res != autoResultDone {
		t.Fatalf("idempotent %d %v", res, err)
	}
	if n := s.scalar(`SELECT count(*) FROM income_transfers WHERE user_id = $1`, s.seller); n != 1 {
		t.Fatalf("transfers after rerun %d", n)
	}

	// 花掉 25 元（余额 5 元）：再转 25；再花掉 25：本人当日只剩 10 元
	spend(25_000_000)
	if st := run(); st.Done != 1 {
		t.Fatalf("second %+v", st)
	}
	spend(25_000_000)
	if st := run(); st.Done != 1 {
		t.Fatalf("third %+v", st)
	}
	if n := s.scalar(`SELECT amount FROM income_transfers WHERE user_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, s.seller); n != 10_000_000 {
		t.Fatalf("capped amount %d", n)
	}
	if used, _ := autoUsedToday(s.ctx, s.pool, s.seller, s.clk.Now()); used != 60_000_000 {
		t.Fatalf("used %d", used)
	}
	// 到本人上限：当日不再选（等北京时间次日），10 分钟后也不空跑
	spend(10_000_000)
	if st := run(); st.Checked != 0 {
		t.Fatalf("cap reached should not be selected %+v", st)
	}
	s.clk.Advance(11 * time.Minute)
	if st := run(); st.Checked != 0 {
		t.Fatalf("cap reached after 11m %+v", st)
	}

	// 第二天：有欠款不能转（与手动转入同一前置校验）
	s.clk.Advance(24 * time.Hour)
	s.exec(`UPDATE seller_balances SET debt = 1 WHERE seller_id = $1`, s.seller)
	if st := run(); st.Blocked != 1 {
		t.Fatalf("debt %+v", st)
	}
	v, _ := loadAutoView(s.ctx, s.d, s.seller)
	if *v.LastResult != "blocked" || v.TransferBlocked == "" {
		t.Fatalf("blocked view %+v", v)
	}
	// 没转成后余额又变了（活跃买家每次扣费都改 version）：10 分钟内仍不再试；过了再试
	spendN++
	s.post(s.seller, Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxAdjustDown, Amount: -1_000_000, RefType: enum.RefAdjustment, RefID: spendN})
	if st := run(); st.Checked != 0 {
		t.Fatalf("backoff ignores version change %+v", st)
	}
	s.clk.Advance(11 * time.Minute)
	if st := run(); st.Blocked != 1 {
		t.Fatalf("retry after backoff %+v", st)
	}
	s.exec(`UPDATE seller_balances SET debt = 0 WHERE seller_id = $1`, s.seller)
	// 关闭规则：不再跑
	rule.Enabled = false
	if err := SaveAutoRule(s.ctx, s.d, rule); err != nil {
		t.Fatal(err)
	}
	if st := run(); st.Checked != 0 {
		t.Fatalf("disabled %+v", st)
	}
	// 选人之后、动账之前用户关闭了规则：动账前锁规则行复核，整笔不转
	var ver int64
	if err := s.pool.QueryRow(s.ctx, `SELECT version FROM wallets WHERE user_id = $1`, s.seller).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	stale := rule
	stale.Enabled = true
	before := s.scalar(`SELECT count(*) FROM income_transfers WHERE user_id = $1`, s.seller)
	if res, err := runAutoOne(s.ctx, s.d, autoCandidate{rule: stale, version: ver, cash: 4_000_000}); err != nil || res != autoResultAborted {
		t.Fatalf("guard disabled %d %v", res, err)
	}
	if n := s.scalar(`SELECT count(*) FROM income_transfers WHERE user_id = $1`, s.seller); n != before {
		t.Fatalf("transfer after disable %d -> %d", before, n)
	}
	// 再开启但改了阈值：拿旧规则（选人时的快照）去转同样放弃
	rule.Enabled = true
	rule.Threshold = 20_000_000
	if err := SaveAutoRule(s.ctx, s.d, rule); err != nil {
		t.Fatal(err)
	}
	if res, err := runAutoOne(s.ctx, s.d, autoCandidate{rule: stale, version: ver, cash: 4_000_000}); err != nil || res != autoResultAborted {
		t.Fatalf("guard changed threshold %d %v", res, err)
	}
	// 新的一天按新规则转（剩余可用 40 元，每次 25 元）
	if st := run(); st.Done != 1 {
		t.Fatalf("reenabled %+v", st)
	}
	// 平台总开关关掉：任务直接返回
	s.exec(`UPDATE system_settings SET value = 'false' WHERE key = 'income_auto_transfer_enabled'`)
	s.d.Settings.Invalidate()
	spend(20_000_000)
	if st := run(); st.Checked != 0 {
		t.Fatalf("platform off %+v", st)
	}
}
