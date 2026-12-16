package verification

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 指纹（模型一致性存疑）暂停由系统自动重测恢复——连续两次全量验真通过、且两次相隔至少 2 小时才恢复；
// 单次通过、间隔不足 2 小时、复测灰区或失败都不恢复（失败与灰区转人工）。
func TestReviewPauseFingerprintNeedsTwoPassesTwoHoursApart(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil) // unavailable，下面改成 fingerprint
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2)`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET pause_reason = $2, paused_by = $3, paused_at = now() - interval '4 hours' WHERE id = $1`,
		f.listingID, enum.PauseFingerprint, enum.PausedBySystem)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})

	// 第一次自动重测（RunAutoRetest 建跟踪行、排到期的重测）通过：不恢复，2 小时后再测一次
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatalf("schedule %d %v", n, err)
	}
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 0 {
		t.Fatalf("second scan should keep the queued test: %d %v", n, err)
	}
	runAll(t, s)
	if st, reason, _, _ := f.listing(t); st != enum.ListingPaused || reason != enum.PauseFingerprint {
		t.Fatalf("one passing retest must not resume: %d %q", st, reason)
	}
	var human *string
	var next *time.Time
	if err := pool.QueryRow(ctx, `SELECT human_reason, next_at FROM listing_auto_retests WHERE listing_id = $1`, f.listingID).Scan(&human, &next); err != nil {
		t.Fatal(err)
	}
	if human != nil || next == nil || !next.After(time.Now().Add(90*time.Minute)) {
		t.Fatalf("one pass: human=%v next=%v (want next ~2h later)", human, next)
	}
	// 间隔不足 2 小时的第二次通过：仍不恢复
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at = now() - interval '1 second' WHERE listing_id = $1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatalf("schedule second %d %v", n, err)
	}
	runAll(t, s)
	if st, _, _, _ := f.listing(t); st != enum.ListingPaused {
		t.Fatalf("second pass within the 2h gap must not resume: %d", st)
	}
	// 把已通过的报告都提前 3 小时，再做一次通过 → 与上一次通过相隔 ≥ 2 小时，恢复上架并进 14 天加密抽检
	mustExec(t, pool, `UPDATE verification_reports SET created_at = now() - interval '3 hours', finished_at = now() - interval '3 hours'
		WHERE listing_id = $1 AND state = $2 AND verdict = $3`, f.listingID, StateFinished, enum.VerdictPass)
	mustExec(t, pool, `UPDATE listing_auto_retests SET next_at = now() - interval '1 second' WHERE listing_id = $1`, f.listingID)
	if n, err := s.RunAutoRetest(ctx); err != nil || n != 1 {
		t.Fatalf("schedule third %d %v", n, err)
	}
	runAll(t, s)
	st, reason, _, _ := f.listing(t)
	if st != enum.ListingListed || reason != "" {
		t.Fatalf("two passes >=2h apart resume: %d %q", st, reason)
	}
	var watch time.Time
	if err := pool.QueryRow(ctx, `SELECT low_price_watch_until FROM listings WHERE id = $1`, f.listingID).Scan(&watch); err != nil {
		t.Fatal(err)
	}
	if watch.Before(time.Now().Add(13 * 24 * time.Hour)) {
		t.Fatalf("after fingerprint resume, 14-day intensified sampling: %v", watch)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM auto_actions WHERE rule = $1`, ruleReviewPauseResume.Name); n != 1 {
		t.Fatalf("resume auto action %d", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM audit_logs WHERE action = 'listing.review_pause_resume'`); n != 1 {
		t.Fatalf("resume audit %d", n)
	}
}

// 指纹暂停后的重测出现灰区或失败：不恢复，写转人工原因（「暂停待复核」按它计数）。
func TestReviewPauseFingerprintFailGoesHuman(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `UPDATE listings SET pause_reason = $2, paused_by = $3, paused_at = now() - interval '1 hour' WHERE id = $1`,
		f.listingID, enum.PauseFingerprint, enum.PausedBySystem)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	for _, verdict := range []int16{enum.VerdictGray, enum.VerdictFail} {
		var out reviewPauseOutcome
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			out, err = s.reviewPauseRetest(ctx, tx, &reportRow{ID: ids.New(), ListingID: f.listingID}, enum.PauseFingerprint, verdict, nil, false)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.resume || out.human == "" {
			t.Fatalf("verdict %d: resume=%v human=%q", verdict, out.resume, out.human)
		}
	}
}

// 30 天内同一挂牌或同一主机名第二次指纹暂停：不自动重测，建行时写明转人工原因。
func TestReviewPauseSecondFingerprintWithin30DaysGoesHuman(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	mustExec(t, pool, `UPDATE listings SET pause_reason = $2, paused_by = $3, paused_at = now() - interval '1 hour' WHERE id = $1`,
		f.listingID, enum.PauseFingerprint, enum.PausedBySystem)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	// 这个挂牌本次暂停已有一条 fingerprint_gray；同主机名另一个挂牌 10 天前也因指纹被暂停 → 第二次
	mustExec(t, pool, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action, status, created_at, updated_at)
		VALUES ($1, 'fingerprint_gray', $2, $3, 3, 2, now() - interval '10 days', now() - interval '10 days')`,
		ids.New(), enum.SubjectListing, f.listingID)
	mustExec(t, pool, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action, status, created_at, updated_at)
		VALUES ($1, 'fingerprint_gray', $2, $3, 3, 2, now() - interval '5 days', now() - interval '5 days')`,
		ids.New(), enum.SubjectListing, f.listingID)
	why, err := reviewPauseException(ctx, pool, f.listingID, enum.PauseFingerprint, time.Now().Add(-time.Hour), s.params(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if why == "" {
		t.Fatal("second fingerprint pause within 30 days must go human")
	}
}

// 附加量暂停——回到正常范围恢复；仍明显变大但由卖家承担且稳定时恢复并认可新值；
// 买家承担转人工；卖家承担时附加量不固定也恢复。
func TestReviewPauseOverheadConditions(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `UPDATE listings SET pause_reason = $2, paused_by = $3, paused_at = now() - interval '1 hour',
		overhead_bearer = $4, overhead_in_tokens = 30000, overhead_baseline_tokens = 22000,
		overhead_last_tokens = 30000, overhead_last_min_tokens = 30000 WHERE id = $1`,
		f.listingID, enum.PauseOverhead, enum.PausedBySystem, enum.OverheadSeller)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	overheadFail := []failure{{Check: CheckOverhead, Reason: ReasonOverheadIncreased}}
	call := func(verdict int16, failures []failure, identityPass bool) reviewPauseOutcome {
		t.Helper()
		var out reviewPauseOutcome
		if err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			out, err = s.reviewPauseRetest(ctx, tx, &reportRow{ID: ids.New(), ListingID: f.listingID}, enum.PauseOverhead, verdict, failures, identityPass)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// 卖家承担 + 稳定 + 身份组通过：恢复并认可新基线
	out := call(enum.VerdictFail, overheadFail, true)
	if !out.resume || !out.acceptOverhead || out.human != "" {
		t.Fatalf("seller-borne stable: %+v", out)
	}
	// 买家承担：仍明显变大，转人工（买家直接为附加量付费）
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = $2 WHERE id = $1`, f.listingID, enum.OverheadBuyer)
	if out = call(enum.VerdictFail, overheadFail, true); out.resume || out.human == "" {
		t.Fatalf("buyer-borne: %+v", out)
	}
	// 买家承担且附加量不固定（max−min ≥ max(1000, 10%·max)）：转人工
	mustExec(t, pool, `UPDATE listings SET overhead_last_min_tokens = 1000 WHERE id = $1`, f.listingID)
	if out = call(enum.VerdictFail, overheadFail, true); out.resume || out.human == "" {
		t.Fatalf("buyer-borne unstable overhead: %+v", out)
	}
	// 卖家承担且附加量不固定：不再转人工，恢复并认可（买家按每次实际多出的部分扣减，不会多付）
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = $2 WHERE id = $1`, f.listingID, enum.OverheadSeller)
	if out = call(enum.VerdictFail, overheadFail, true); !out.resume || !out.acceptOverhead || out.human != "" {
		t.Fatalf("seller-borne unstable overhead: %+v", out)
	}
	// 回到正常范围（V17 不再判明显变大）：恢复，基线不变
	mustExec(t, pool, `UPDATE listings SET overhead_last_min_tokens = 30000 WHERE id = $1`, f.listingID)
	if out = call(enum.VerdictPass, nil, true); !out.resume || out.acceptOverhead || out.human != "" {
		t.Fatalf("back to normal: %+v", out)
	}
}

// 认可新附加量时上限只升不降；旧规则下因「附加量不固定」转人工的卖家承担挂牌，自动重测任务把它放回自动重测，
// 买家承担的仍留在人工。
func TestOverheadAcceptRatchetAndReleaseStaleHuman(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	mustExec(t, pool, `INSERT INTO seller_profiles (user_id, status) VALUES ($1, $2) ON CONFLICT DO NOTHING`, f.sellerID, enum.SellerApproved)
	mustExec(t, pool, `UPDATE listings SET pause_reason = $2, paused_by = $3, paused_at = now() - interval '3 days',
		overhead_bearer = $4, overhead_in_tokens = 36000, overhead_baseline_tokens = 36000,
		overhead_last_tokens = 18000, overhead_last_min_tokens = 0, overhead_last_median_tokens = 5000 WHERE id = $1`,
		f.listingID, enum.PauseOverhead, enum.PausedBySystem, enum.OverheadSeller)
	// 上限只升不降：最近实测 max 18000 < 原生效值 36000，认可后仍是 36000
	if err := AcceptOverheadBaseline(ctx, pool, f.listingID, "pause_retest"); err != nil {
		t.Fatal(err)
	}
	var in, base int64
	if err := pool.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_baseline_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&in, &base); err != nil {
		t.Fatal(err)
	}
	if in != 36000 || base != 36000 {
		t.Fatalf("ratchet: in %d base %d", in, base)
	}
	// 旧规则留下的人工行：卖家承担 → 放回自动重测
	mustExec(t, pool, `INSERT INTO listing_auto_retests (listing_id, paused_at, pause_reason, human_reason, updated_at)
		SELECT id, paused_at, pause_reason, '附加量不固定', now() FROM listings WHERE id = $1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	if err := s.releaseStaleOverheadHuman(ctx, s.params(ctx), s.now()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM listing_auto_retests WHERE listing_id = $1 AND human_reason IS NULL AND next_at IS NOT NULL`, f.listingID); n != 1 {
		t.Fatal("seller-borne stale human row must be released")
	}
	// 买家承担：仍是例外，留在人工
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = $2 WHERE id = $1`, f.listingID, enum.OverheadBuyer)
	mustExec(t, pool, `UPDATE listing_auto_retests SET human_reason = '附加量不固定', next_at = NULL WHERE listing_id = $1`, f.listingID)
	if err := s.releaseStaleOverheadHuman(ctx, s.params(ctx), s.now()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM listing_auto_retests WHERE listing_id = $1 AND human_reason = '附加量不固定' AND next_at IS NULL`, f.listingID); n != 1 {
		t.Fatal("buyer-borne human row must stay")
	}
}

func countRows(t testing.TB, q db.Querier, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := q.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReviewPauseFingerprintUsesLatestComparableReport(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingPaused, nil, nil)
	mustExec(t, pool, `UPDATE listings SET pause_reason=$2, paused_by=$3, paused_at=now()-interval '7 hours' WHERE id=$1`, f.listingID, enum.PauseFingerprint, enum.PausedBySystem)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	previous := ids.New()
	mustExec(t, pool, `INSERT INTO verification_reports(id,listing_id,trigger,scope,state,requested_by_type,created_at,finished_at,verdict,recovery_reason)
 VALUES($1,$2,$3,$4,$5,$6,now()-interval '4 hours',now()-interval '3 hours',$7,'low_success')`, previous, f.listingID, enum.TriggerSample, ScopeFull, StateFinished, enum.ActorSystem, enum.VerdictPass)
	check := func(want bool) {
		t.Helper()
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			res, err := s.reviewPauseRetest(ctx, tx, &reportRow{ID: ids.New(), ListingID: f.listingID}, enum.PauseFingerprint, enum.VerdictPass, nil, true)
			if err == nil && res.resume != want {
				t.Errorf("resume=%v want %v", res.resume, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	mustExec(t, pool, `UPDATE verification_reports SET recovery_reason='fingerprint' WHERE id=$1`, previous)
	check(true)
	mustExec(t, pool, `INSERT INTO verification_reports(id,listing_id,trigger,scope,state,requested_by_type,created_at,finished_at,verdict,recovery_reason)
 VALUES($1,$2,$3,$4,$5,$6,now()-interval '2 hours',now()-interval '1 hour',$7,'fingerprint')`, ids.New(), f.listingID, enum.TriggerSample, ScopeFull, StateFinished, enum.ActorSystem, enum.VerdictGray)
	check(false)
}
