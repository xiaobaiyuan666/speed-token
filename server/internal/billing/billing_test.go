package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// ---- 金额算例（算例 1、算例 2 示例数据逐行核算）----

func TestDocExample1(t *testing.T) {
	cost, err := money.Cost(money.Tokens{In: 12_345, CacheRead: 4_000, Out: 678},
		money.Prices{In: 2_000_000, CacheRead: 500_000, Out: 8_000_000, CacheWrite: 2_000_000})
	if err != nil || cost != 32_114 {
		t.Fatalf("buyer_cost = %d, %v; want 32114", cost, err)
	}
	fee, income, err := money.Split(cost, 80_000)
	if err != nil || fee != 2_569 || income != 29_545 {
		t.Fatalf("fee, income = %d, %d; want 2569, 29545", fee, income)
	}
}

func TestDocExample2StatementFloor(t *testing.T) {
	total := money.Micros(81_234_567_891 + 4_200)
	if total != 81_234_572_091 {
		t.Fatal(total)
	}
	got, carry := money.FloorToFen(total)
	if got != 81_234_570_000 || carry != 2_091 {
		t.Fatalf("FloorToFen = %d, %d", got, carry)
	}
}

func TestP06Examples(t *testing.T) {
	p := func(yuan string) money.UnitPrice {
		v, err := money.ParseUnitPrice(yuan)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name string
		tok  money.Tokens
		pr   money.Prices
		want money.Micros
	}{
		{"claude 星河", money.Tokens{In: 1240, Out: 356}, money.Prices{In: p("15.80"), Out: p("79.00")}, 47_716},
		{"qwen 自营", money.Tokens{In: 3812, Out: 1024, CacheRead: 2048}, money.Prices{In: p("2.40"), Out: p("9.60"), CacheRead: p("0.60")}, 20_208},
		{"glm 半分进位", money.Tokens{In: 2105, Out: 618}, money.Prices{In: p("4.50"), Out: p("4.50")}, 12_254},
		{"deepseek 星河", money.Tokens{In: 5120, Out: 880}, money.Prices{In: p("1.85"), Out: p("7.40")}, 15_984},
		{"gpt-4o 失败", money.Tokens{}, money.Prices{In: p("15.80"), Out: p("79.00")}, 0},
	}
	for _, c := range cases {
		got, err := money.Cost(c.tok, c.pr)
		if err != nil || got != c.want {
			t.Errorf("%s: %d, %v; want %d", c.name, got, err, c.want)
		}
	}
}

// ---- 计量交叉校验----

func TestCrossCheck(t *testing.T) {
	up := engine.Usage{InputTokens: 900, CacheReadTokens: 100, OutputTokens: 500}
	tol := DefaultTolerance
	// 一致
	r := CrossCheck(up, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{})
	if r.MeterState != enum.MeterConsistent || r.UsageSource != enum.UsageUpstream || r.Billed != up {
		t.Fatalf("consistent: %+v", r)
	}
	// 输入高报 20%（> 5%，差 200 > 50），改判：缓存按比例缩小
	up2 := engine.Usage{InputTokens: 1080, CacheReadTokens: 120, OutputTokens: 500}
	r = CrossCheck(up2, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{})
	if r.MeterState != enum.MeterRebilled || r.UsageSource != enum.UsagePlatform || !r.DevIn || r.DevOut {
		t.Fatalf("rebill: %+v", r)
	}
	if r.Billed.InputTotal() != 1000 || r.Billed.CacheReadTokens != 100 || r.Billed.InputTokens != 900 || r.Billed.OutputTokens != 500 {
		t.Fatalf("rebill billed: %+v", r.Billed)
	}
	// 同样偏差但 meter_rebill = false：按上游，偏差未改判
	r = CrossCheck(up2, false, i64(1000), i64(500), enum.CountTokenizer, false, false, tol, Overhead{})
	if r.MeterState != enum.MeterDeviationRaw || r.UsageSource != enum.UsageUpstream || r.Billed != up2 {
		t.Fatalf("no rebill: %+v", r)
	}
	// 输出高报，推理 token 保留上游值
	up3 := engine.Usage{InputTokens: 1000, OutputTokens: 900, ReasoningTokens: 200}
	r = CrossCheck(up3, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{})
	if !r.DevOut || r.Billed.OutputTokens != 700 {
		t.Fatalf("out rebill: %+v", r)
	}
	// 短请求不触发（差值 ≤ 50）
	r = CrossCheck(engine.Usage{InputTokens: 40, OutputTokens: 60}, false, i64(10), i64(20), enum.CountTokenizer, false, true, tol, Overhead{})
	if r.Deviation() {
		t.Fatalf("abs floor: %+v", r)
	}
	// ratio 法多 5 个百分点：输入高报 8% 在 tokenizer 下超容差，ratio 下不超
	up4 := engine.Usage{InputTokens: 1080, OutputTokens: 100}
	if !CrossCheck(up4, false, i64(1000), i64(100), enum.CountTokenizer, false, false, tol, Overhead{}).DevIn {
		t.Fatal("tokenizer 8% should deviate")
	}
	if CrossCheck(up4, false, i64(1000), i64(100), enum.CountRatio, false, false, tol, Overhead{}).DevIn {
		t.Fatal("ratio 8% should not deviate")
	}
	// 少报
	r = CrossCheck(engine.Usage{InputTokens: 800, OutputTokens: 500}, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{})
	if r.MeterState != enum.MeterUnderReport || r.Billed.InputTokens != 800 {
		t.Fatalf("under: %+v", r)
	}
	// 无计数
	r = CrossCheck(up, true, nil, nil, enum.CountTokenizer, true, true, tol, Overhead{})
	if r.MeterState != enum.MeterUnverifiable || r.UsageSource != enum.UsageEstimated {
		t.Fatalf("skipped: %+v", r)
	}
}

// ---- 入账事务 ----

func TestIngestThirdPartyDeal(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	f.fund(f.buyer, enum.LedgerCashTransferred, 10_000)
	f.fund(f.buyer, enum.LedgerGift, 500_000)
	m := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var cost, fee, income, paidR, paidT, paidG int64
	var src, billing int16
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, platform_fee, seller_income, paid_by_cash_refundable, paid_by_cash_transferred,
		paid_by_gift, usage_source, billing_state FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&cost, &fee, &income, &paidR, &paidT, &paidG, &src, &billing); err != nil {
		t.Fatal(err)
	}
	if cost != 32_114 || fee != 2_569 || income != 29_545 {
		t.Fatalf("amounts %d %d %d", cost, fee, income)
	}
	// 第三方挂牌：先扣收入转入 10,000，再扣充值所得 22,114；不扣赠送
	if paidT != 10_000 || paidR != 22_114 || paidG != 0 || src != enum.UsageUpstream || billing != enum.BillingCharged {
		t.Fatalf("paid %d %d %d src %d", paidR, paidT, paidG, src)
	}
	w := f.wallet(f.buyer)
	if w.CashRefundable != 1_000_000-22_114 || w.CashTransferred != 0 || w.Gift != 500_000 || w.TotalConsumed != 32_114 {
		t.Fatalf("wallet %+v", w)
	}
	// drift：engine_cost 0.032114 元 = 32,114 微元，D 不变
	if w.EngineDrift != 0 {
		t.Fatalf("drift %d", w.EngineDrift)
	}
	// 结算明细：release_at = ended_at + 8 天
	var gross, efee, eincome int64
	var release time.Time
	var hold int16
	if err := f.pool.QueryRow(f.ctx, `SELECT gross_amount, platform_fee, seller_income, release_at, hold_flags FROM settlement_entries
		WHERE seller_id = $1 AND type = 1`, f.seller).Scan(&gross, &efee, &eincome, &release, &hold); err != nil {
		t.Fatal(err)
	}
	if gross != 32_114 || efee != 2_569 || eincome != 29_545 || hold != 0 || !release.Equal(m.EndedAt.Add(8*24*time.Hour)) {
		t.Fatalf("entry %d %d %d %v %d", gross, efee, eincome, release, hold)
	}
	// 消费流水：一个批次 × 子余额一条
	if n := f.scalar(`SELECT count(*) FROM wallet_transactions WHERE user_id = $1 AND type = $2`, f.buyer, enum.WTxConsume); n != 2 {
		t.Fatalf("consume rows %d", n)
	}
	// 服务费收入由 settlement 过账时按批次记 platform_ledgers，入账不逐笔写
	if n := f.scalar(`SELECT count(*) FROM platform_ledgers WHERE account_code = 'fee_income'`); n != 0 {
		t.Fatalf("fee ledger rows %d", n)
	}
	if n := f.scalar(`SELECT req_n + success_n * 10 FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 11 {
		t.Fatalf("stats %d", n)
	}
	// 重复提交：幂等，不重复扣
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1`, m.RequestID); n != 1 {
		t.Fatalf("records %d", n)
	}
	if w2 := f.wallet(f.buyer); w2.CashRefundable != w.CashRefundable {
		t.Fatalf("double charged %d", w2.CashRefundable)
	}
}

func TestIngestSelfOperatedGiftOrder(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerGift, 10_000)
	f.fund(f.buyer, enum.LedgerCashTransferred, 5_000)
	f.fund(f.buyer, enum.LedgerCashRefundable, 100_000)
	m := f.meter(f.selfLst)
	m.Usage = engine.Usage{InputTokens: 3812, OutputTokens: 1024, CacheReadTokens: 2048}
	m.MeterIn, m.MeterOut = i64(5860), i64(1024)
	m.EngineCostRaw = ""
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var cost, fee, paidR, paidT, paidG int64
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, platform_fee, paid_by_cash_refundable, paid_by_cash_transferred, paid_by_gift
		FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).Scan(&cost, &fee, &paidR, &paidT, &paidG); err != nil {
		t.Fatal(err)
	}
	// 自营：gift → cash_transferred → cash_refundable；费率 0
	if cost != 20_208 || fee != 0 || paidG != 10_000 || paidT != 5_000 || paidR != 5_208 {
		t.Fatalf("cost %d fee %d paid %d %d %d", cost, fee, paidR, paidT, paidG)
	}
	if n := f.scalar(`SELECT COALESCE(sum(amount), 0) FROM platform_ledgers WHERE account_code = 'marketing_gift'`); n != 10_000 {
		t.Fatalf("marketing_gift %d", n)
	}
}

func TestIngestSelfPurchaseReversed(t *testing.T) {
	f := newFixture(t)
	f.fund(f.seller, enum.LedgerCashRefundable, 100_000)
	m := f.meter(f.listing)
	m.UserID = f.seller
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	w := f.wallet(f.seller)
	if w.CashRefundable != 100_000 {
		t.Fatalf("self purchase not refunded: %d", w.CashRefundable)
	}
	if n := f.scalar(`SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE seller_id = $1`, f.seller); n != 0 {
		t.Fatalf("seller net %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE type = 3 AND reversal_reason = $1`, enum.ReverseSelfPurchase); n != 1 {
		t.Fatalf("reversal rows %d", n)
	}
	if n := f.scalar(`SELECT COALESCE(sum(amount), 0) FROM platform_ledgers WHERE account_code = 'fee_income'`); n != 0 {
		t.Fatalf("fee net %d", n)
	}
	if n := f.scalar(`SELECT reversed_related_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 1 {
		t.Fatalf("reversed_related_n %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'self_purchase' AND subject_id = $1`, f.seller); n != 1 {
		t.Fatalf("self_purchase risk events %d", n)
	}
}

func TestIngestOverdraftPinned(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000)
	smart := f.meter(f.listing)
	pinned := f.meter(f.listing)
	pinned.Pinned = true
	if err := f.svc.SubmitMeters(f.ctx, []Meter{smart, pinned}); err != nil {
		t.Fatal(err)
	}
	w := f.wallet(f.buyer)
	if w.CashRefundable != 10_000-2*32_114 || w.Debt() != 2*32_114-10_000 {
		t.Fatalf("debt %+v", w)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 64`, f.buyer); n != 1 {
		t.Fatalf("debt message %d", n)
	}
	// 只有指定挂牌产生的欠款明细打 overdraft
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE hold_flags & $1 <> 0`, enum.HoldOverdraft); n != 1 {
		t.Fatalf("overdraft entries %d", n)
	}
}

// 单个买家欠款超过 overspend_alert 记风控告警 buyer_overspend（每买家每天一条），未超过不记。
func TestIngestOverspendAlert(t *testing.T) {
	f := newFixture(t)
	f.exec(`INSERT INTO system_settings (key, value) VALUES ('overspend_alert', '50000')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000)
	count := func() int64 {
		return f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1 AND subject_type = $2 AND subject_id = $3`,
			RuleBuyerOverspend, enum.SubjectUser, f.buyer)
	}
	// 欠款 32_114 − 10_000 = 22_114，未超过 50_000
	if err := f.svc.SubmitMeters(f.ctx, []Meter{f.meter(f.listing)}); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Fatalf("below threshold events %d", n)
	}
	// 再两笔：欠款 86_342 > 50_000
	if err := f.svc.SubmitMeters(f.ctx, []Meter{f.meter(f.listing), f.meter(f.listing)}); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("overspend events %d", n)
	}
	if n := f.scalar(`SELECT action FROM risk_events WHERE rule_code = $1 AND subject_id = $2`, RuleBuyerOverspend, f.buyer); n != int64(enum.RiskAlert) {
		t.Fatalf("action %d", n)
	}
	if n := f.scalar(`SELECT (evidence->>'debt_micros')::bigint FROM risk_events WHERE rule_code = $1 AND subject_id = $2`,
		RuleBuyerOverspend, f.buyer); n != 3*32_114-10_000 {
		t.Fatalf("evidence debt %d", n)
	}
	// 同一天再超支不重复记
	if err := f.svc.SubmitMeters(f.ctx, []Meter{f.meter(f.listing)}); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("dedupe events %d", n)
	}
}

func TestIngestFailedAndBlocked(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 100_000)
	failed := f.meter(f.listing)
	failed.StatusCode, failed.UsageSeen, failed.ContentForwarded, failed.ErrorCode = 429, false, false, "rate_limit_exceeded"
	blocked := Meter{RequestID: ids.NewRequestID(), UserID: f.buyer, ModelCode: "deepseek-chat", Blocked: true, StatusCode: 402,
		ErrorCode: "insufficient_balance", StartedAt: f.clk.Now(), EndedAt: f.clk.Now()}
	if err := f.svc.SubmitMeters(f.ctx, []Meter{failed, blocked}); err != nil {
		t.Fatal(err)
	}
	if w := f.wallet(f.buyer); w.CashRefundable != 100_000 {
		t.Fatalf("charged on failure: %d", w.CashRefundable)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records WHERE billing_state IN (2, 3) AND buyer_cost = 0`); n != 2 {
		t.Fatalf("records %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries`); n != 0 {
		t.Fatalf("entries %d", n)
	}
	if n := f.scalar(`SELECT err_429_n * 10 + req_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 11 {
		t.Fatalf("stats %d", n)
	}
}

func TestIngestProbe(t *testing.T) {
	f := newFixture(t)
	m := f.meter(f.listing)
	m.UserID, m.Probe = 0, true
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var gross, fee, income int64
	var buyer *int64
	if err := f.pool.QueryRow(f.ctx, `SELECT gross_amount, platform_fee, seller_income, buyer_id FROM settlement_entries WHERE type = 2`).
		Scan(&gross, &fee, &income, &buyer); err != nil {
		t.Fatal(err)
	}
	if gross != 32_114 || fee != 0 || income != 32_114 || buyer != nil {
		t.Fatalf("probe entry %d %d %d %v", gross, fee, income, buyer)
	}
	if n := f.scalar(`SELECT buyer_cost FROM usage_records WHERE litellm_call_id = $1`, m.RequestID); n != 0 {
		t.Fatalf("probe buyer_cost %d", n)
	}
	if n := f.scalar(`SELECT billing_state FROM usage_records WHERE litellm_call_id = $1`, m.RequestID); n != int64(enum.BillingPlatformPaid) {
		t.Fatalf("probe billing_state %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM listing_stats_5m`); n != 0 {
		t.Fatalf("probe counted in stats")
	}
}

func TestIngestRebilledAndDrift(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(f.listing)
	// 上游把输出报成 2,000（平台数到 678），deepseek-chat 开了 meter_rebill → 输出按 678 计费
	m.Usage.OutputTokens = 2_000
	m.EngineCostRaw = "0.042690" // 引擎按上游报数算：24,690 + 2,000 + 16,000 = 42,690
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var cost, out, upOut int64
	var src, st int16
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, out_tokens, upstream_out_tokens, usage_source, meter_state FROM usage_records
		WHERE litellm_call_id = $1`, m.RequestID).Scan(&cost, &out, &upOut, &src, &st); err != nil {
		t.Fatal(err)
	}
	if cost != 32_114 || out != 678 || upOut != 2_000 || src != enum.UsagePlatform || st != enum.MeterRebilled {
		t.Fatalf("rebill %d %d %d %d %d", cost, out, upOut, src, st)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'metering_mismatch' AND subject_id = $1`, f.listing); n != 1 {
		t.Fatalf("metering_mismatch risk events %d", n)
	}
	w := f.wallet(f.buyer)
	if w.EngineDrift != 42_690-32_114 {
		t.Fatalf("drift %d", w.EngineDrift)
	}
	// D 偏离 max_budget 超过 0.01 元，入队 user.budget
	if n := f.scalar(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'user.budget' AND object_id = $1`, ids.Format(ids.User, f.buyer)); n < 2 {
		t.Fatalf("budget tasks %d", n)
	}
	if n := f.scalar(`SELECT meter_dev_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 1 {
		t.Fatalf("meter_dev_n %d", n)
	}
}

// 并发扣款不超扣：同一买家多路并发入账（含重复 call id），余额 = 初始 − 去重后的金额之和，且等于流水之和。
func TestConcurrentIngestNoOvercharge(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	const n = 40
	meters := make([]Meter, n)
	for i := range meters {
		meters[i] = f.meter(f.listing)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 3*n)
	for round := 0; round < 3; round++ { // 每条提交 3 次（模拟 meter_flush 重放）
		for i := range meters {
			wg.Add(1)
			go func(m Meter) {
				defer wg.Done()
				if err := f.svc.SubmitMeters(context.Background(), []Meter{m}); err != nil {
					errs <- err
				}
			}(meters[i])
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	w := f.wallet(f.buyer)
	if w.CashRefundable != 10_000_000-n*32_114 {
		t.Fatalf("balance %d, want %d", w.CashRefundable, 10_000_000-n*32_114)
	}
	if s := f.scalar(`SELECT sum(amount) FROM wallet_transactions WHERE user_id = $1 AND ledger = 1`, f.buyer); s != w.CashRefundable {
		t.Fatalf("ledger sum %d != balance %d", s, w.CashRefundable)
	}
	if c := f.scalar(`SELECT count(*) FROM usage_records`); c != n {
		t.Fatalf("records %d", c)
	}
	if c := f.scalar(`SELECT count(*) FROM settlement_entries`); c != n {
		t.Fatalf("entries %d", c)
	}
}

// ---- 补录顺序：回调 → SpendLogs → 平台估算 ----

type fakeSpend struct {
	mu   sync.Mutex
	logs []engine.SpendLog
}

func (s *fakeSpend) ByCallIDs(_ context.Context, callIDs []string) ([]engine.SpendLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []engine.SpendLog
	for _, l := range s.logs {
		for _, id := range callIDs {
			if l.CallID == id {
				out = append(out, l)
			}
		}
	}
	return out, nil
}

func (s *fakeSpend) PullUsage(_ context.Context, from, to time.Time, _ string, _ int) ([]engine.UsageEvent, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []engine.UsageEvent
	for _, l := range s.logs {
		if !l.StartTime.Before(from) && l.StartTime.Before(to) {
			out = append(out, l.Event())
		}
	}
	return out, "", nil
}

func (f *fixture) disconnected() Meter {
	m := f.meter(f.listing)
	m.UsageSeen, m.Usage, m.ClientDisconnected, m.Stream = false, engine.Usage{}, true, true
	m.MeterIn, m.MeterOut = i64(16_345), i64(300)
	return m
}

func callbackFor(m Meter, listing int64, in, out int64) engine.UsageEvent {
	st, et := m.StartedAt, m.EndedAt
	return engine.UsageEvent{Source: "callback", CallID: m.RequestID, ListingID: ids.Format(ids.Listing, listing), Success: true, HasUsage: true,
		Usage: engine.Usage{InputTokens: in, OutputTokens: out}, EngineCost: "0.01", StartTime: &st, EndTime: &et,
		EngineUserID: ids.Format(ids.User, m.UserID)}
}

func TestBackfillFromCallback(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.disconnected()
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_pending`); n != 1 {
		t.Fatalf("pending %d", n)
	}
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{callbackFor(m, f.listing, 16_345, 300)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var src, us int16
	var cost int64
	if err := f.pool.QueryRow(f.ctx, `SELECT source, usage_source, buyer_cost FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&src, &us, &cost); err != nil {
		t.Fatal(err)
	}
	if src != enum.RecordFromCallback || us != enum.UsageUpstream || cost != 16_345*2+300*8 {
		t.Fatalf("source %d usage_source %d cost %d", src, us, cost)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_pending`); n != 0 {
		t.Fatalf("pending left %d", n)
	}
}

func TestBackfillFromSpendLogsThenEstimate(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	spend := &fakeSpend{}
	f.svc.Spend = spend
	a := f.disconnected()
	b := f.disconnected()
	if err := f.svc.SubmitMeters(f.ctx, []Meter{a, b}); err != nil {
		t.Fatal(err)
	}
	p, c := float64(16_345), float64(250)
	_ = p
	usage := json.RawMessage(`{"prompt_tokens":16345,"completion_tokens":250}`)
	spend.logs = append(spend.logs, engine.SpendLog{RequestID: "chatcmpl-x", CallID: a.RequestID, Status: "success", ModelID: ids.Format(ids.Listing, f.listing),
		User: ids.Format(ids.User, f.buyer), Spend: 0.0347, PromptTokens: 16_345, CompletionTokens: int64(c), StartTime: a.StartedAt, EndTime: a.EndedAt, UsageObject: usage})
	// SpendLogs 行在请求结束 30 秒后才查
	f.clk.Advance(time.Minute)
	if _, err := f.svc.ProcessPending(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var src int16
	if err := f.pool.QueryRow(f.ctx, `SELECT source FROM usage_records WHERE litellm_call_id = $1`, a.RequestID).Scan(&src); err != nil {
		t.Fatal(err)
	}
	if src != enum.RecordFromReconcile {
		t.Fatalf("a source %d", src)
	}
	// b：回调、SpendLogs 都没有；过了 deadline 按平台计数估算（输入 16,345、输出 300）
	if n := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1`, b.RequestID); n != 0 {
		t.Fatal("b ingested before deadline")
	}
	f.clk.Advance(20 * time.Minute)
	if _, err := f.svc.ProcessPending(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var us int16
	var cost int64
	if err := f.pool.QueryRow(f.ctx, `SELECT usage_source, buyer_cost FROM usage_records WHERE litellm_call_id = $1`, b.RequestID).Scan(&us, &cost); err != nil {
		t.Fatal(err)
	}
	if us != enum.UsagePlatformEstimated || cost != 16_345*2+300*8 {
		t.Fatalf("estimate %d %d", us, cost)
	}
}

func TestCallbackMismatchHoldAndResolve(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(f.listing)
	m.EngineCostRaw = ""
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	// 回调的 token 数与网关不一致 → mismatch 暂挂 + 差异；回调成本补写 engine_cost
	ev := callbackFor(m, f.listing, 12_000, 678)
	ev.Usage.CacheReadTokens = 4_000
	ev.EngineCost = "0.032114"
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE hold_flags & $1 <> 0`, enum.HoldMismatch); n != 1 {
		t.Fatalf("mismatch hold %d", n)
	}
	if n := f.scalar(`SELECT engine_cost FROM usage_records WHERE litellm_call_id = $1`, m.RequestID); n != 32_114 {
		t.Fatalf("engine_cost %d", n)
	}
	var diffID int64
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM reconcile_diffs WHERE kind = 1`).Scan(&diffID); err != nil {
		t.Fatal(err)
	}
	// 财务处理：解除暂挂（结论必填）
	staff := ids.New()
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/admin/reconcile/x/resolve", strings.NewReader(body))
		req.SetPathValue("id", ids.Format(DiffKind, diffID))
		req = req.WithContext(auth.WithStaff(req.Context(), &auth.Session{SubjectID: staff, Role: enum.RoleFinance}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleResolve).ServeHTTP(rec, req)
		return rec
	}
	if rec := call(`{"action":"release_hold","resolution":""}`); rec.Code != 400 {
		t.Fatalf("empty resolution: %d", rec.Code)
	}
	if rec := call(`{"action":"release_hold","resolution":"回调解析问题，以网关记录为准"}`); rec.Code != 200 {
		t.Fatalf("resolve: %d %s", rec.Code, rec.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE hold_flags & $1 <> 0`, enum.HoldMismatch); n != 0 {
		t.Fatalf("hold not released")
	}
	if rec := call(`{"action":"note","resolution":"again"}`); rec.Code != 409 {
		t.Fatalf("resolve twice: %d", rec.Code)
	}
}

func TestOrphanCallbackBackfill(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(f.listing)
	ev := callbackFor(m, f.listing, 1_000, 100)
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev}); err != nil {
		t.Fatal(err)
	}
	// 宽限期内不补录（等网关记录）
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records`); n != 0 {
		t.Fatal("ingested during grace")
	}
	f.clk.Advance(OrphanGrace + time.Second)
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var skipped bool
	var src int16
	var st int16
	if err := f.pool.QueryRow(f.ctx, `SELECT count_skipped, source, meter_state FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&skipped, &src, &st); err != nil {
		t.Fatal(err)
	}
	if !skipped || src != enum.RecordFromCallback || st != enum.MeterUnverifiable {
		t.Fatalf("orphan %v %d %d", skipped, src, st)
	}
	// 网关记录迟到：幂等跳过，不重复扣
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records`); n != 1 {
		t.Fatalf("records %d", n)
	}
}

// ---- 回调接口：只存白名单字段，正文丢弃 ----

func TestUsageCallbackHandler(t *testing.T) {
	f := newFixture(t)
	raw, err := os.ReadFile("../engine/testdata/sample-callback.json")
	if err != nil {
		t.Skip(err)
	}
	body := append(append([]byte("["), raw...), ']')
	req := httptest.NewRequest(http.MethodPost, "/internal/litellm/usage", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	httpx.Handle(f.svc.handleUsageCallback).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	var payload string
	if err := f.pool.QueryRow(f.ctx, `SELECT payload::text FROM usage_events_raw`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "messages") || strings.Contains(payload, "\"response\"") || !strings.Contains(payload, "57560249") {
		t.Fatalf("payload not whitelisted: %s", payload)
	}
	// 非法载荷 400
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleUsageCallback).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not json")))
	if rec.Code != 400 {
		t.Fatalf("bad payload %d", rec.Code)
	}
}

// ---- 日对账置 reconciled ----

func TestDailyReconcileMarksReconciled(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	// 把时钟放到某天北京时间 04:00，请求在前一日
	l := time.Date(2026, 11, 12, 4, 0, 0, 0, time.FixedZone("CST", 8*3600))
	f.clk.Set(l.Add(-20 * time.Hour))
	m := f.meter(f.listing)
	// 固定历史账期也要有挂牌统计的 UTC 日分区。这里请求跨 UTC 零点，按开始时刻归桶。
	day := m.StartedAt.UTC().Truncate(24 * time.Hour)
	f.exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS listing_stats_5m_%s PARTITION OF listing_stats_5m
		FOR VALUES FROM ('%s') TO ('%s')`, day.Format("20060102"), day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339)))
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	f.clk.Set(l)
	spend := &fakeSpend{}
	spend.logs = append(spend.logs, engine.SpendLog{RequestID: "r1", CallID: m.RequestID, Status: "success", ModelID: ids.Format(ids.Listing, f.listing),
		Spend: 0.032114, PromptTokens: 16_345, CompletionTokens: 678, StartTime: m.StartedAt, EndTime: m.EndedAt,
		UsageObject: json.RawMessage(`{"prompt_tokens":16345,"completion_tokens":678,"prompt_tokens_details":{"cached_tokens":4000}}`)})
	f.svc.Spend = spend
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE status = $1`, enum.EntryReconciled); n != 1 {
		t.Fatalf("reconciled %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs`); n != 0 {
		t.Fatalf("diffs %d", n)
	}
	// 同一天不重复执行
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2`); n != 1 {
		t.Fatalf("runs %d", n)
	}
	if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_runs WHERE kind = 2`); n != 1 {
		t.Fatalf("runs after rerun %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM listing_stats_5m WHERE listing_id=$1 AND bucket_start=$2 AND req_n=1 AND success_n=1`, f.listing, m.StartedAt.UTC().Truncate(5*time.Minute)); n != 1 {
		t.Fatalf("missing or duplicated storefront usage after reconciliation: %d", n)
	}
}

// ---- 轮询网关落表的 request_meters（gateway.meter_flush）与探针 ----

func (f *fixture) insertMeterRow(m Meter, base string, attempt int, keyID int64) {
	f.t.Helper()
	var listing any
	if m.ListingID != 0 {
		listing = m.ListingID
	}
	var key any
	if keyID != 0 {
		key = keyID
	}
	var upIn, upOut, upCR any
	if m.UsageSeen {
		upIn, upOut, upCR = m.Usage.InputTokens, m.Usage.OutputTokens, m.Usage.CacheReadTokens
	}
	f.exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, count_method, count_skipped, upstream_in, upstream_out,
		upstream_cache_read, created_at, call_type, is_stream, usage_seen, engine_cost_raw, content_forwarded, client_disconnected, status_code,
		started_at, ended_at, user_id, api_key_id, base_request_id, attempt, pinned, error_code)
		VALUES ($1, $2, 'deepseek-chat', $3, $4, 1, false, $5, $6, $7, $8, 1, false, $9, NULLIF($10, ''), $11, false, $12, $8, $13, $14, $15, $16, $17, false, NULLIF($18, ''))`,
		m.RequestID, listing, m.MeterIn, m.MeterOut, upIn, upOut, upCR, m.StartedAt, m.UsageSeen, m.EngineCostRaw, m.ContentForwarded, m.StatusCode,
		m.EndedAt, m.UserID, key, base, attempt, m.ErrorCode)
}

func TestPollMeters(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	key := ids.New()
	f.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail) VALUES ($1, $2, 'k', '\x01', 'sk-st-', 'abcd')`, key, f.buyer)
	base := ids.NewRequestID()
	// 第 0 次尝试 429 失败（网关层重试），第 1 次成功
	fail := f.meter(f.listing)
	fail.RequestID, fail.StatusCode, fail.UsageSeen, fail.ContentForwarded, fail.ErrorCode, fail.EngineCostRaw = base, 429, false, false, "rate_limit_exceeded", ""
	ok := f.meter(f.listing)
	ok.RequestID = base + ".1"
	f.insertMeterRow(fail, base, 0, key)
	f.insertMeterRow(ok, base, 1, key)
	// 网关拦截（没有路由到挂牌）
	blocked := Meter{RequestID: ids.NewRequestID(), UserID: f.buyer, StatusCode: 402, ErrorCode: "insufficient_balance", StartedAt: f.clk.Now(), EndedAt: f.clk.Now()}
	f.insertMeterRow(blocked, blocked.RequestID, 0, key)
	n, err := f.svc.PollMeters(f.ctx, 100)
	if err != nil || n != 3 {
		t.Fatalf("poll %d %v", n, err)
	}
	// 失败的中间尝试不出调用日志，只记质量统计；成功那次带 attempts、按 base 展示
	if c := f.scalar(`SELECT count(*) FROM usage_records WHERE billing_state = 1`); c != 1 {
		t.Fatalf("charged %d", c)
	}
	if c := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1`, base); c != 0 {
		t.Fatalf("superseded attempt recorded")
	}
	var b string
	var atts []byte
	if err := f.pool.QueryRow(f.ctx, `SELECT base_request_id, attempts FROM usage_records WHERE litellm_call_id = $1`, base+".1").Scan(&b, &atts); err != nil {
		t.Fatal(err)
	}
	if b != base || !strings.Contains(string(atts), `"attempt": 0`) || !strings.Contains(string(atts), "429") {
		t.Fatalf("base %s attempts %s", b, atts)
	}
	if c := f.scalar(`SELECT billing_state FROM usage_records WHERE litellm_call_id = $1`, blocked.RequestID); c != int64(enum.BillingBlocked) {
		t.Fatalf("blocked state %d", c)
	}
	if c := f.scalar(`SELECT req_n * 100 + success_n * 10 + err_429_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); c != 211 {
		t.Fatalf("stats %d", c)
	}
	// Key 已用额度累加（apikey.AddQuotaUsed）
	if c := f.scalar(`SELECT quota_used FROM api_keys WHERE id = $1`, key); c != 32_114 {
		t.Fatalf("quota_used %d", c)
	}
	// 再轮询：都已入账，不重复
	if n, _ := f.svc.PollMeters(f.ctx, 100); n != 0 {
		t.Fatalf("second poll %d", n)
	}
	// 买家日志按 base 请求 ID 查详情
	req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs/"+base, nil)
	req.SetPathValue("request_id", base)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec := httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLogDetail).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"request_id":"`+base+`"`) || !strings.Contains(rec.Body.String(), `"can_dispute":true`) {
		t.Fatalf("detail %d %s", rec.Code, rec.Body)
	}
	// 买家日志列表（含汇总）
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/logs", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
	var list struct {
		Items   []map[string]any `json:"items"`
		Total   int              `json:"total"`
		Summary logSummary       `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != 200 {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	if list.Total != 2 || list.Summary.CostMicros != 32_114 || list.Summary.Requests != 2 {
		t.Fatalf("list %+v", list)
	}
	// 列表行带 can_dispute（与详情同口径）：已计费那条可发起，被拦截的不行
	for _, it := range list.Items {
		want := it["billing_state"] == "charged" || it["billing_state"] == "charged_platform" || it["billing_state"] == "charged_estimated"
		if it["can_dispute"] != want {
			t.Fatalf("can_dispute %v for %v", it["can_dispute"], it)
		}
	}
	// 按卖家筛选：别的卖家为空，格式不对 400
	for q, want := range map[string]int{"?seller_id=" + ids.Format(ids.User, f.seller): 200, "?seller_id=" + ids.Format(ids.User, ids.New()): 200, "?seller_id=bad": 400} {
		req = httptest.NewRequest(http.MethodGet, "/api/console/buy/logs"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec = httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		if want == 200 && strings.Contains(q, ids.Format(ids.User, f.seller)) == strings.Contains(rec.Body.String(), `"total":0`) {
			t.Fatalf("%s: %s", q, rec.Body)
		}
	}
	// 卖家视角不含买家身份与请求 ID
	req = httptest.NewRequest(http.MethodGet, "/api/console/sell/logs", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleSellerLogs).ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), base) || strings.Contains(rec.Body.String(), ids.Format(ids.User, f.buyer)) ||
		!strings.Contains(rec.Body.String(), `"seller_income_micros":29545`) {
		t.Fatalf("seller logs %d %s", rec.Code, rec.Body)
	}
	// 方案：按请求 ID 查原因——用量记录里被拦截的、拒绝日志里的、都没有的
	lookup := func(rid string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/lookup?request_id="+rid, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLookup).ServeHTTP(rec, req)
		var v map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
			t.Fatalf("lookup %s: %d %s", rid, rec.Code, rec.Body)
		}
		return v
	}
	if v := lookup(blocked.RequestID); v["found"] != true || v["source"] != "usage" || v["error_code"] != "insufficient_balance" ||
		v["help"] != "/wallet?action=recharge" || v["fix"] == "" || v["billing_state"] != "blocked" {
		t.Fatalf("lookup blocked %+v", v)
	}
	rj := ids.NewRequestID()
	f.exec(`INSERT INTO gateway_rejections (id, request_id, user_id, api_key_id, call_type, status_code, error_code, message, created_at)
		VALUES ($1, $2, $3, $4, 1, 401, 'invalid_api_key', 'API Key 已停用', now())`, ids.New(), rj, f.buyer, key)
	if v := lookup(rj); v["found"] != true || v["source"] != "rejection" || v["message"] != "API Key 已停用" || v["help"] != "/buy/keys" {
		t.Fatalf("lookup rejection %+v", v)
	}
	if v := lookup("req_nothing"); v["found"] != false || v["hint"] == "" {
		t.Fatalf("lookup none %+v", v)
	}
	// 别人查不到
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/lookup?request_id="+rj, nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLookup).ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), `"found":true`) {
		t.Fatalf("other user sees rejection %s", rec.Body)
	}
	// 拒绝日志列表、status=blocked 筛选
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/rejections", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerRejections).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total":1`) || !strings.Contains(rec.Body.String(), rj) {
		t.Fatalf("rejections %d %s", rec.Code, rec.Body)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/logs?status=blocked", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total":1`) || !strings.Contains(rec.Body.String(), `"fix":"`) {
		t.Fatalf("status=blocked %d %s", rec.Code, rec.Body)
	}
}

func TestPollProbes(t *testing.T) {
	f := newFixture(t)
	callID := ids.NewRequestID()
	f.exec(`INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, out_tokens,
		cost_micros, settle, duration_ms, created_at) VALUES ($1, $2, $3, $4, 2, 'V2', true, 1000, 100, 2800, true, 1500, $5)`,
		ids.New(), callID, f.listing, f.seller, f.clk.Now())
	f.exec(`INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, out_tokens,
		cost_micros, settle, created_at) VALUES ($1, $2, $3, $4, 4, 'V2', true, 1000, 100, 2800, false, $5)`,
		ids.New(), ids.NewRequestID(), f.listing, f.seller, f.clk.Now())
	n, err := f.svc.PollProbes(f.ctx, 100)
	if err != nil || n != 1 {
		t.Fatalf("probes %d %v", n, err)
	}
	if c := f.scalar(`SELECT gross_amount FROM settlement_entries WHERE type = 2`); c != 2_800 {
		t.Fatalf("probe gross %d", c)
	}
	if n, _ := f.svc.PollProbes(f.ctx, 100); n != 0 {
		t.Fatalf("probe reingested %d", n)
	}
}
