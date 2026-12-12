package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 输出未通过内容安全检查（safety_blocked = 2）时按上游实际用量计费、卖家照常结算——
// 非流式扣下响应（400、没写出内容）也一样，并计入挂牌成功；护栏出错按失败策略中断（content_check_unavailable）不计费、
// 也不算卖家挂牌失败；输入命中（没有挂牌）走 blocked 不计费。
func TestIngestContentSafety(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	out := f.meter(f.listing)
	out.StatusCode, out.ErrorCode, out.ContentForwarded, out.SafetyBlocked = 400, "content_blocked", false, 2
	if err := f.svc.SubmitMeters(f.ctx, []Meter{out}); err != nil {
		t.Fatal(err)
	}
	var cost int64
	var state int16
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, billing_state FROM usage_records WHERE litellm_call_id = $1`, out.RequestID).
		Scan(&cost, &state); err != nil {
		t.Fatal(err)
	}
	if state != enum.BillingCharged || cost != 32_114 {
		t.Fatalf("output hit: state %d cost %d", state, cost)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1 AND type = 1`, f.seller); n != 1 {
		t.Fatalf("seller entries %d", n)
	}
	if n := f.scalar(`SELECT req_n * 10 + success_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 11 {
		t.Fatalf("stats after output hit %d", n)
	}

	// 同一状态但不是内容安全命中（普通 400、没写出内容）：仍然不计费（规则只对 safety_blocked = 2 放宽）
	plain := f.meter(f.listing)
	plain.StatusCode, plain.ErrorCode, plain.ContentForwarded = 400, "invalid_request", false
	unavail := f.meter(f.listing)
	unavail.StatusCode, unavail.ErrorCode, unavail.ContentForwarded = 503, "content_check_unavailable", false
	in := Meter{RequestID: "req_cs_in_" + out.RequestID, UserID: f.buyer, ModelCode: "deepseek-chat", Blocked: true, StatusCode: 400,
		ErrorCode: "content_blocked", SafetyBlocked: 1, StartedAt: f.clk.Now(), EndedAt: f.clk.Now()}
	if err := f.svc.SubmitMeters(f.ctx, []Meter{plain, unavail, in}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int16{plain.RequestID: enum.BillingFailed, unavail.RequestID: enum.BillingFailed, in.RequestID: enum.BillingBlocked} {
		if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, billing_state FROM usage_records WHERE litellm_call_id = $1`, id).Scan(&cost, &state); err != nil {
			t.Fatal(err)
		}
		if state != want || cost != 0 {
			t.Fatalf("%s: state %d cost %d", id, state, cost)
		}
	}
	// 普通 400 与护栏不可用都不计入挂牌请求数（不冤枉卖家）
	if n := f.scalar(`SELECT req_n * 10 + success_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 11 {
		t.Fatalf("stats %d", n)
	}
}

// 流式在第一段正文就命中：还没向买家转发内容、末尾 usage 块也没读到（200 content_blocked），
// 不能当失败——进待补录，过了 deadline 按平台计数计费、卖家照常结算，挂牌统计记一次成功。
func TestIngestContentSafetyStreamCutBeforeContent(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(f.listing)
	m.ErrorCode, m.ContentForwarded, m.UsageSeen, m.SafetyBlocked = "content_blocked", false, false, SafetyOutput
	m.Stream, m.EngineCostRaw = true, ""
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1`, m.RequestID); n != 0 {
		t.Fatal("ingested before deadline")
	}
	if n := f.scalar(`SELECT count(*) FROM usage_pending WHERE call_id = $1`, m.RequestID); n != 1 {
		t.Fatalf("pending %d", n)
	}
	f.clk.Advance(time.Hour)
	if _, err := f.svc.ProcessPending(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var us, state int16
	var cost int64
	if err := f.pool.QueryRow(f.ctx, `SELECT usage_source, billing_state, buyer_cost FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&us, &state, &cost); err != nil {
		t.Fatal(err)
	}
	if state != enum.BillingCharged || us != enum.UsagePlatformEstimated || cost == 0 {
		t.Fatalf("state %d source %d cost %d", state, us, cost)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE seller_id = $1 AND type = 1`, f.seller); n != 1 {
		t.Fatalf("seller entries %d", n)
	}
	if n := f.scalar(`SELECT req_n * 10 + success_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 11 {
		t.Fatalf("stats %d", n)
	}
}
