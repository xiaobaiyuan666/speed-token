package verification

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// 同一挂牌再次暂停时，旧任务即使验真通过也不能解除新一轮暂停。
func TestRecoveryCycleLatePass(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id,status) VALUES ($1,$2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET paused_at=now()-interval '1 hour' WHERE id=$1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	mustExec(t, pool, `UPDATE listings SET paused_at=clock_timestamp(),pause_reason='low_success' WHERE id=$1`, f.listingID)
	runAll(t, s)
	if status, reason, _, _ := f.listing(t); status != enum.ListingPaused || reason != enum.PauseLowSuccess {
		t.Errorf("late report resumed a new pause: %d %s", status, reason)
	}
}

func TestRecoveryCycleSchedule(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id,status) VALUES ($1,$2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET paused_at=now()-interval '5 days' WHERE id=$1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	before := latestReport(t, pool, f.listingID)
	now := time.Now()
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Errorf("replayed overdue attempts: %d %v", n, err)
	}
	if after := latestReport(t, pool, f.listingID); before.ID != after.ID {
		t.Error("cancelled a queued recovery")
	}
	current, err := AutoRetestOf(ctx, pool, s.Settings, f.listingID, now)
	if err != nil || current == nil || current.LastResult != "pending" || current.Attempts != 1 || current.NextAt == nil || !current.NextAt.After(now) {
		t.Errorf("bad backoff %+v %v", current, err)
	}
	mustExec(t, pool, `UPDATE listings SET pause_reason='metering' WHERE id=$1`, f.listingID)
	current, err = AutoRetestOf(ctx, pool, s.Settings, f.listingID, now)
	if err != nil || current == nil || current.LastResult != "" || !current.ReviewNeeded || current.Attempts != 0 || current.NextAt != nil {
		t.Errorf("stale pause status %+v %v", current, err)
	}
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at=now()-interval '1 second' WHERE listing_id=$1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Errorf("manual-only pause scheduled: %d %v", n, err)
	}
}

// 恢复后先数本轮三次探活，不能把前一轮的连通失败带进来。
func TestRecoveryCycleLiveness(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, status: 500})
	for range 3 {
		if err := s.livenessOne(ctx, f.listingID); err != nil {
			t.Fatal(err)
		}
	}
	if st, reason, _, _ := f.listing(t); st != enum.ListingPaused || reason != enum.PauseUnavailable {
		t.Fatal(st, reason)
	}
	// 前一轮的探活记录时间仍在本轮时间窗口内，不能重用旧的连续失败。
	mustExec(t, pool, `UPDATE listings SET status=$2,pause_reason=NULL,paused_by=NULL,paused_at=NULL,status_changed_at=now()-interval '1 minute' WHERE id=$1`, f.listingID, enum.ListingListed)
	for i := 1; i <= 3; i++ {
		if err := s.livenessOne(ctx, f.listingID); err != nil {
			t.Fatal(err)
		}
		if st, _, _, _ := f.listing(t); (st == enum.ListingPaused) != (i == 3) {
			t.Fatalf("attempt %d, status %d", i, st)
		}
	}
}
