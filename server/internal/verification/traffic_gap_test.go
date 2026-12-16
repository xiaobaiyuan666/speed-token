package verification

import (
	"context"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"testing"
	"time"
)

func TestTrafficGap(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	s, _ := newTestService(t, pool, nil)
	now := s.now().Add(-10 * time.Minute)
	add := func(n, failures, ttft int) *fixture {
		t.Helper()
		f := newFixture(t, pool, enum.ListingListed, nil, nil)
		mustExec(t, pool, `INSERT INTO verification_probe_calls(id,call_id,listing_id,seller_id,purpose,check_code,stream,success,ttft_ms,created_at)
    SELECT $1::bigint+i,'test-probe-'||$2::bigint||'-'||i,$2,$3,2,'V3',true,true,100,$4 FROM generate_series(1,$5::int)i`, ids.New(), f.listingID, f.sellerID, now, n)
		mustExec(t, pool, `INSERT INTO usage_records(id,litellm_call_id,user_id,listing_id,model_code,usage_source,call_type,billing_state,request_time,source,is_stream,ttft_ms)
    SELECT $1::bigint+i,'test-real-'||$2::bigint||'-'||i,123,$2,$3,1,1,CASE WHEN i<=$4::int THEN 2 ELSE 1 END,$5,1,true,$6 FROM generate_series(1,$7::int)i`, ids.New(), f.listingID, f.model, failures, now, ttft, n)
		return f
	}
	check := func(want int) {
		t.Helper()
		if got, err := s.CheckTrafficGap(ctx); err != nil || got != want {
			t.Fatalf("gap scan=%d want=%d err %v", got, want, err)
		}
	}
	status := func(f *fixture, want string) {
		t.Helper()
		var got string
		var state, action int16
		if err := pool.QueryRow(ctx, `SELECT r.evidence->>'retest',r.action,l.status FROM risk_events r JOIN listings l ON l.id=r.subject_id WHERE l.id=$1 AND r.rule_code='probe_traffic_gap'`, f.listingID).Scan(&got, &action, &state); err != nil || got != want || action != enum.RiskAlert || state != enum.ListingListed {
			t.Fatalf("got %s, action %d state %d, want %s: %v", got, action, state, want, err)
		}
	}
	add(50, 5, 200) // 恰好 10 个百分点和两倍都不报警
	add(9, 0, 300)  // 流式样本不足
	late := add(50, 10, 300)
	mustExec(t, pool, `UPDATE usage_records SET request_time=request_time-interval '3 hours' WHERE listing_id=$1`, late.listingID)
	self := add(50, 10, 300)
	mustExec(t, pool, `UPDATE verification_probe_calls SET purpose=4 WHERE listing_id=$1`, self.listingID)
	long := add(10, 0, 300)
	mustExec(t, pool, `UPDATE usage_records SET cache_read_tokens=2500 WHERE listing_id=$1`, long.listingID)
	check(0)
	gap := add(50, 6, 130)
	active := add(10, 0, 201)
	if _, err := Start(ctx, pool, StartInput{ListingID: active.listingID, Trigger: enum.TriggerSample, Scope: ScopeIdentity}); err != nil {
		t.Fatal(err)
	}
	check(2)
	check(0)
	status(gap, "queued")
	status(active, "already_active")
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM verification_reports WHERE listing_id=$1 AND trigger=$2 AND scope=$3`, gap.listingID, enum.TriggerSample, ScopeFull).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expected one routine check, got %d %v", n, err)
	}
	s.OverrideParams = func(p *params) { p.ProbeDailyBudget = 0 }
	over := add(10, 0, 250)
	check(1)
	status(over, "budget_exhausted")
}
