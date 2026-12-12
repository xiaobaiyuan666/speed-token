package verification

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestRetestBackoff(t *testing.T) {
	p := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	bo := ParseBackoff("30m,2h,6h,24h")
	want := []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 24 * time.Hour, 48 * time.Hour, 72 * time.Hour}
	for i, w := range want {
		if got := RetestDue(p, i, bo); !got.Equal(p.Add(w)) {
			t.Fatalf("attempt %d: %v want %v", i, got.Sub(p), w)
		}
	}
	if len(ParseBackoff("2h,1h")) != 4 || len(ParseBackoff("x")) != 4 {
		t.Fatal("bad backoff falls back to default")
	}
}

// 连不上被系统暂停的挂牌，到点系统自动排全量重测（不占卖家 3 次额度、计入探针预算），通过即恢复并记系统自动动作。
func TestAutoRetestResumes(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil) // unavailable，系统暂停
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET paused_at = now() - interval '10 minutes' WHERE id = $1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	// 还没到 30 分钟：建跟踪行，不排
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Fatalf("too early %d %v", n, err)
	}
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at = now() - interval '1 second' WHERE listing_id = $1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatalf("schedule %d %v", n, err)
	}
	rep := latestReport(t, pool, f.listingID)
	if rep.Trigger != enum.TriggerSample || rep.Scope != ScopeFull || rep.RequestedByType != enum.ActorSystem || !isAutoRetest(rep) || purposeFor(rep) != PurposeSampling {
		t.Fatalf("report %+v", rep)
	}
	if qt, _ := sellerQuota(ctx, pool, f.listingID, 3); qt.Used != 0 {
		t.Fatal("must not use seller quota")
	}
	runAll(t, s)
	if st, reason, _, _ := f.listing(t); st != enum.ListingListed || reason != "" {
		t.Fatalf("resumed? %d %q", st, reason)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = $1 AND object_id = $2`, ruleAutoRetest.Name, ids.Format(ids.Listing, f.listingID)).Scan(&n)
	if n != 1 {
		t.Fatalf("auto action %d", n)
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'listing.auto_retest_resume' AND auto_rule = $1`, ruleAutoRetest.Name).Scan(&n)
	if n != 1 {
		t.Fatal("audit")
	}
	// 恢复后下一轮清掉跟踪行
	if _, err := s.RunAutoRetest(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM listing_auto_retests WHERE listing_id = $1`, f.listingID).Scan(&n)
	if n != 0 {
		t.Fatal("tracking row removed")
	}
}

func TestAutoRetestBudgetAuthAndReminders(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET paused_at = now() - interval '24 days' WHERE id = $1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	s.OverrideParams = func(p *params) { p.ProbeDailyBudget = 1 }
	// 今天的例行探针已花掉预算
	mustExec(t, pool, `INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, via_engine, stream, success, cost_micros, settle, duration_ms)
		VALUES ($1, $2, $3, $4, 2, 'liveness', true, false, true, 5, false, 1)`, ids.New(), ids.RandomToken(12), f.listingID, f.sellerID)
	if _, err := s.RunAutoRetest(ctx); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at = now() - interval '1 second' WHERE listing_id = $1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Fatalf("budget stop %d %v", n, err)
	}
	st, err := AutoRetestOf(ctx, pool, s.Settings, f.listingID, time.Now())
	if err != nil || st == nil || !st.BudgetStop || st.DelistAt == nil || st.NoteAt != nil {
		t.Fatalf("status %+v %v", st, err)
	}
	// 卖家对这一轮暂停提交过补充说明：note_at 有值（卖家页显示「已提交说明」，不再催）
	mustExec(t, pool, `INSERT INTO listing_pause_notes (listing_id, paused_at, note, file_keys, created_at)
		SELECT id, paused_at, '上游已恢复，请复核', '{}', now() FROM listings WHERE id = $1`, f.listingID)
	if st, err = AutoRetestOf(ctx, pool, s.Settings, f.listingID, time.Now()); err != nil || st == nil || st.NoteAt == nil {
		t.Fatalf("note_at %+v %v", st, err)
	}
	// 暂停满 23 天的提醒只发一次
	var msgs int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '%即将自动下架%'`, f.sellerID).Scan(&msgs)
	if msgs != 1 {
		t.Fatalf("reminder %d", msgs)
	}
	// upstream_auth 不自动重测：跟踪行没有 next_at
	g := newFixture(t, pool, enum.ListingListed, nil, nil)
	g.setStatus(t, enum.ListingPaused, enum.PauseUpstreamAuth, enum.PausedBySystem)
	mustExec(t, pool, `UPDATE listings SET paused_at = now() - interval '3 hours' WHERE id = $1`, g.listingID)
	if _, err := s.RunAutoRetest(ctx); err != nil {
		t.Fatal(err)
	}
	var next *time.Time
	if err := pool.QueryRow(ctx, `SELECT next_at FROM listing_auto_retests WHERE listing_id = $1`, g.listingID).Scan(&next); err != nil || next != nil {
		t.Fatalf("upstream_auth must not auto retest %v %v", next, err)
	}
	// 换 Key 生效后系统自动重验
	if n, err := StartAutoRetest(ctx, pool, g.assetID); err != nil || n != 1 {
		t.Fatalf("after key change %d %v", n, err)
	}
	if !isAutoRetest(latestReport(t, pool, g.listingID)) {
		t.Fatal("auto retest report after key change")
	}
}

// 审查修复：已有进行中的验真时，Start 返回 ErrActive 但不能让调用方事务作废——
// 自动重测要能顺延 next_at，换 Key 生效事务里的 StartAutoRetest 之后还要接着写。
func TestAutoRetestSkipsActiveWithoutAbortingTx(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET paused_at = now() - interval '10 minutes' WHERE id = $1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	if _, err := s.RunAutoRetest(ctx); err != nil {
		t.Fatal(err)
	}
	// 卖家自己点了重新验真，报告在排队
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerManual, Scope: ScopeFull}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at = now() - interval '1 second' WHERE listing_id = $1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Fatalf("active report %d %v", n, err)
	}
	var next time.Time
	if err := pool.QueryRow(ctx, `SELECT next_at FROM listing_auto_retests WHERE listing_id = $1`, f.listingID).Scan(&next); err != nil || !next.After(time.Now()) {
		t.Fatalf("next_at must be pushed forward %v %v", next, err)
	}
	// 换 Key 生效：同一事务里撞上进行中的验真跳过，后面的语句照常执行
	g := newFixture(t, pool, enum.ListingListed, nil, nil)
	g.setStatus(t, enum.ListingPaused, enum.PauseUpstreamAuth, enum.PausedBySystem)
	if _, err := Start(ctx, pool, StartInput{ListingID: g.listingID, Trigger: enum.TriggerManual, Scope: ScopeFull}); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if n, err := StartAutoRetest(ctx, tx, g.assetID); err != nil || n != 0 {
		t.Fatalf("skip active %d %v", n, err)
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("tx must stay usable: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
