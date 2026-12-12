package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 「网关成功记录 − SpendLogs 行」连续 2 日为正 → 暂停 reconcile（(4)）；只有 1 日为正不暂停。
func TestDailyReconcileGapPausesListing(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	spend := &fakeSpend{}
	f.svc.Spend = spend
	// 用相对日期：request_meters 按日分区，分区只建到当前日期附近，写死日期会在跨日后找不到分区。
	now := time.Now().In(cst)
	base := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cst).AddDate(0, 0, -1)
	day := func(d int) time.Time { return base.AddDate(0, 0, d).Add(12 * time.Hour) }
	gw := func(m Meter, listing int64) {
		f.exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, upstream_in, upstream_out, status_code, created_at)
			VALUES ($1, $2, 'deepseek-chat', 16345, 678, 12345, 678, 200, $3)`, m.RequestID, listing, m.StartedAt)
	}
	for d := 0; d < 2; d++ {
		f.clk.Set(day(d))
		m1, m2, m3 := f.meter(f.listing), f.meter(f.listing), f.meter(f.selfLst)
		if err := f.svc.SubmitMeters(f.ctx, []Meter{m1, m2, m3}); err != nil {
			t.Fatal(err)
		}
		gw(m1, f.listing)
		gw(m2, f.listing)
		gw(m3, f.selfLst)
		// 失败请求不计入网关成功记录
		f.exec(`INSERT INTO request_meters (request_id, listing_id, model_code, status_code, error_code, created_at)
			VALUES ($1, $2, 'qwen-max', 502, 'upstream_error', $3)`, "fail-"+m3.RequestID, f.selfLst, m3.StartedAt)
		spend.mu.Lock()
		// m2 在 SpendLogs 缺行（上游重复响应 ID 被丢）；自营挂牌全部有行
		spend.logs = append(spend.logs, spendFor(m1, f.listing, 0.032114), spendFor(m3, f.selfLst, 0.032114))
		spend.mu.Unlock()
		f.clk.Set(base.AddDate(0, 0, 1+d).Add(4 * time.Hour))
		if _, err := f.svc.ReconcileDaily(f.ctx, false); err != nil {
			t.Fatal(err)
		}
		st := f.scalar(`SELECT status::bigint FROM listings WHERE id = $1`, f.listing)
		if d == 0 && st != int64(enum.ListingListed) {
			t.Fatalf("one day gap must not pause, status %d", st)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_listing_gaps WHERE listing_id = $1 AND gateway_n = 2 AND spendlogs_n = 1 AND missing_n = 1`, f.listing); n != 2 {
		t.Fatalf("gap rows %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_listing_gaps WHERE listing_id = $1 AND gateway_n = 1 AND missing_n = 0`, f.selfLst); n != 2 {
		t.Fatalf("self listing gap rows %d", n)
	}
	var reason string
	if err := f.pool.QueryRow(f.ctx, `SELECT status, pause_reason FROM listings WHERE id = $1`, f.listing).Scan(new(int16), &reason); err != nil {
		t.Fatal(err)
	}
	if st := f.scalar(`SELECT status::bigint FROM listings WHERE id = $1`, f.listing); st != int64(enum.ListingPaused) || reason != enum.PauseReconcile {
		t.Fatalf("status %d reason %q", st, reason)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'reconcile_gap' AND subject_id = $1 AND action = $2`, f.listing, enum.RiskPauseListing); n != 1 {
		t.Fatalf("risk events %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 25`, f.seller); n != 1 {
		t.Fatalf("notices %d", n)
	}
	if st := f.scalar(`SELECT status::bigint FROM listings WHERE id = $1`, f.selfLst); st != int64(enum.ListingListed) {
		t.Fatalf("self listing status %d", st)
	}
}
