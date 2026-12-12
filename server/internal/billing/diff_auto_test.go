package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// 补录一致自动关闭；金额差 ≤ 1 分且 token 差 ≤ 1 容差关闭（token 不一致的同时解除暂挂）；超出的、还在待补录的、刚记下的留给财务；
// 当天容差关闭合计超上限其余转人工（记熔断）；开关关掉什么都不做。
func TestReconcileDiffAutoClose(t *testing.T) {
	f := newFixture(t)
	now := f.clk.Now()
	old := now.Add(-time.Hour)
	diff := func(kind int16, call, detail string, at time.Time) int64 {
		id := ids.New()
		f.exec(`INSERT INTO reconcile_diffs (id, kind, litellm_call_id, listing_id, detail, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, kind, call, f.listing, detail, at)
		return id
	}
	rec := func(call string) int64 {
		id := ids.New()
		f.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, price_id, model_code, usage_source, call_type, billing_state,
			request_time, source) VALUES ($1, $2, $3, $4, $5, $6, 'deepseek-chat', 1, 1, 1, $7, 1)`, id, call, f.buyer, f.seller, f.listing, f.priceID, old)
		return id
	}
	status := func(id int64) (st int64, action string, auto *string) {
		if err := f.pool.QueryRow(f.ctx, `SELECT status, COALESCE(resolve_action, ''), auto_rule FROM reconcile_diffs WHERE id = $1`, id).Scan(&st, &action, &auto); err != nil {
			t.Fatal(err)
		}
		return
	}
	f.exec(`UPDATE system_settings SET value = '6000' WHERE key = 'reconcile_tolerance_daily_total'`)
	f.svc.Settings.Invalidate()

	d1 := diff(3, "c1", `{}`, old.Add(1*time.Second))
	rec("c1")
	d2 := diff(3, "c2", `{}`, old.Add(2*time.Second))
	rec("c2")
	f.exec(`INSERT INTO usage_pending (call_id, user_id, meter, deadline) VALUES ('c2', $1, '{}', $2)`, f.buyer, now)
	tok := func(in, out int64) string {
		return `{"booked":{"upstream_in_tokens":100,"upstream_out_tokens":50,"cache_read_tokens":0,"cache_write_tokens":0},
			"other":{"input_tokens":` + itoa(in) + `,"output_tokens":` + itoa(out) + `,"cache_read_tokens":0,"cache_write_tokens":0}}`
	}
	d3 := diff(1, "c3", tok(101, 50), old.Add(3*time.Second))
	f.exec(`UPDATE reconcile_diffs SET usage_record_id = $2 WHERE id = $1`, d3, rec("c3"))
	d4 := diff(1, "c4", tok(102, 50), old.Add(4*time.Second))
	f.exec(`UPDATE reconcile_diffs SET usage_record_id = $2 WHERE id = $1`, d4, rec("c4"))
	d5 := diff(2, "c5", `{"buyer_cost_micros":100000,"engine_cost_micros":105000}`, old.Add(5*time.Second))
	d6 := diff(2, "c6", `{"buyer_cost_micros":100000,"engine_cost_micros":120000}`, old.Add(6*time.Second))
	d7 := diff(2, "c7", `{"buyer_cost_micros":100000,"engine_cost_micros":100001}`, now.Add(-5*time.Minute))
	d8 := diff(4, "listing:x:2026-11-16", `{"business_engine_cost_micros":10000,"spendlogs_spend_micros":5000}`, old.Add(8*time.Second))

	res, err := f.svc.AutoCloseDiffs(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Backfilled != 1 || res.Tolerance != 2 || res.Manual != 1 {
		t.Fatalf("result %+v", res)
	}
	if st, a, r := status(d1); st != 2 || a != "note" || r == nil || *r != ruleDiffBackfilled.Name {
		t.Fatalf("d1 %d %s %v", st, a, r)
	}
	if st, a, r := status(d3); st != 2 || a != "release_hold" || r == nil || *r != ruleDiffTolerance.Name {
		t.Fatalf("d3 %d %s %v", st, a, r)
	}
	if st, _, _ := status(d5); st != 2 {
		t.Fatal("d5 not closed")
	}
	for _, id := range []int64{d2, d4, d6, d7, d8} { // 待补录、token 差 2、金额差 2 分、刚记下、超过当天合计
		if st, _, _ := status(id); st != 1 {
			t.Fatalf("diff %d closed", id)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM auto_breaker_trips WHERE breaker_group = 'recon_tolerance'`); n != 1 {
		t.Fatalf("trip %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE actor_type = 3 AND auto_rule IN ($1, $2) AND action = 'reconcile.resolve'`,
		ruleDiffBackfilled.Name, ruleDiffTolerance.Name); n != 3 {
		t.Fatalf("audits %d", n)
	}
	// 对账差异自动关闭是内置规则，没有开关（原 auto_reconcile_diff_close 已删除）
	_ = d2
}

func itoa(v int64) string {
	b := []byte{}
	if v == 0 {
		return "0"
	}
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}
