package asset_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestJudgeQuality(t *testing.T) {
	p := asset.QualityParams{MinSamples: 50, LowSuccessPPM: 800_000, MeterPausePPM: 100_000, MeterSumPPM: 50_000}
	cases := []struct {
		name string
		s    asset.QualityStats
		want string
	}{
		{"healthy", asset.QualityStats{Requests: 100, Success: 99, MeterN: 100, UpstreamT: 1000, PlatformT: 1000}, ""},
		{"low success", asset.QualityStats{Requests: 100, Success: 70}, enum.PauseLowSuccess},
		{"low success few samples", asset.QualityStats{Requests: 49, Success: 10}, ""},
		{"429 excluded from denominator", asset.QualityStats{Requests: 100, Success: 70, Err429: 20}, ""},
		{"429 cannot fill minimum", asset.QualityStats{Requests: 100, Success: 0, Err429: 99}, ""},
		{"exactly 80% ok", asset.QualityStats{Requests: 100, Success: 80}, ""},
		{"meter dev ratio", asset.QualityStats{Requests: 100, Success: 100, MeterDev: 11}, enum.PauseMetering},
		{"meter dev at threshold", asset.QualityStats{Requests: 100, Success: 100, MeterDev: 10}, ""},
		{"meter dev few samples", asset.QualityStats{Requests: 40, Success: 40, MeterDev: 30}, ""},
		{"token sum inflated", asset.QualityStats{Requests: 100, Success: 100, MeterN: 60, UpstreamT: 10_600, PlatformT: 10_000}, enum.PauseMetering},
		{"token sum at 5%", asset.QualityStats{Requests: 100, Success: 100, MeterN: 60, UpstreamT: 10_500, PlatformT: 10_000}, ""},
		{"token sum few samples", asset.QualityStats{MeterN: 10, UpstreamT: 20_000, PlatformT: 10_000}, ""},
		{"metering wins over low success", asset.QualityStats{Requests: 100, Success: 60, MeterDev: 30}, enum.PauseMetering},
	}
	for _, c := range cases {
		if got := asset.JudgeQuality(c.s, p).Reason; got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestQualityPauseJob(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	from := now.Add(-30 * 24 * time.Hour)
	low := k.Listing(s.ID, "q1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	dev := k.Listing(s.ID, "q2.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	sum := k.Listing(s.ID, "q3.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	ok := k.Listing(s.ID, "q4.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	old := k.Listing(s.ID, "q5.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	// 与 sum 同样的偏差，但计数没校准：只记录，不计入 token 合计核对
	uncal := k.Listing(s.ID, "q6.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	bucket := now.Truncate(5 * time.Minute).Add(-time.Hour)
	stat := func(lid int64, at time.Time, req, succ, dev int) {
		k.Exec(`INSERT INTO listing_stats_5m (listing_id, bucket_start, req_n, success_n, meter_dev_n) VALUES ($1, $2, $3, $4, $5)`, lid, at, req, succ, dev)
	}
	stat(low.ListingID, bucket, 60, 30, 0)
	stat(dev.ListingID, bucket, 60, 60, 12)
	stat(sum.ListingID, bucket, 60, 60, 0)
	stat(ok.ListingID, bucket, 60, 59, 1)
	stat(uncal.ListingID, bucket, 60, 60, 0)
	stat(old.ListingID, now.Add(-25*time.Hour).Truncate(5*time.Minute), 60, 0, 0) // 窗口外
	for i := 0; i < 55; i++ {
		k.Exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, upstream_in, upstream_out, created_at)
			VALUES ($1, $2, 'gpt-4o', 100, 100, 100, 120, $3)`, "rq-sum-"+ids.Encode(ids.New()), sum.ListingID, now.Add(-time.Hour))
		k.Exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, upstream_in, upstream_out, created_at)
			VALUES ($1, $2, 'gpt-4o', 100, 100, 100, 101, $3)`, "rq-ok-"+ids.Encode(ids.New()), ok.ListingID, now.Add(-time.Hour))
		k.Exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, upstream_in, upstream_out, created_at, out_uncalibrated)
			VALUES ($1, $2, 'gpt-4o', 100, 100, 100, 120, $3, true)`, "rq-uncal-"+ids.Encode(ids.New()), uncal.ListingID, now.Add(-time.Hour))
	}
	if err := asset.RunQualityPause(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{low.ListingID: enum.PauseLowSuccess, dev.ListingID: enum.PauseMetering, sum.ListingID: enum.PauseMetering}
	for lid, reason := range want {
		l, err := asset.GetListing(ctx, k.D.DB, lid, false)
		if err != nil {
			t.Fatal(err)
		}
		if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != reason || l.PausedBy == nil || *l.PausedBy != enum.PausedBySystem {
			t.Fatalf("listing %d: %+v", lid, l)
		}
		if l.VerifyStatus != enum.VerifySuspended {
			t.Errorf("verify status %d", l.VerifyStatus)
		}
		if k.Count(`SELECT count(*) FROM risk_events WHERE subject_type = $1 AND subject_id = $2 AND action = $3`, enum.SubjectListing, lid, enum.RiskPauseListing) != 1 {
			t.Errorf("risk event for %d", lid)
		}
		if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope = $1 AND scope_id = $2 AND lifted_at IS NULL`, enum.BlockListing, lid) != 1 {
			t.Errorf("blocklist for %d", lid)
		}
	}
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 25`, s.ID); n != 3 {
		t.Errorf("notices %d", n)
	}
	for _, lid := range []int64{ok.ListingID, old.ListingID, uncal.ListingID} {
		l, _ := asset.GetListing(ctx, k.D.DB, lid, false)
		if l.Status != enum.ListingListed {
			t.Errorf("listing %d should stay listed: %+v", lid, l)
		}
	}
	// 重跑不重复处置
	if err := asset.RunQualityPause(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if n := k.Count(`SELECT count(*) FROM risk_events WHERE action = $1`, enum.RiskPauseListing); n != 3 {
		t.Errorf("risk events after rerun %d", n)
	}
	// low_success 重新验真通过自动恢复；metering 不自动恢复（需运营复核）
	_ = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		if ok, err := asset.ResumeAfterVerification(ctx, tx, low.ListingID); err != nil || !ok {
			t.Errorf("low_success resume %v %v", ok, err)
		}
		if ok, err := asset.ResumeAfterVerification(ctx, tx, dev.ListingID); err != nil || ok {
			t.Errorf("metering must not auto resume %v %v", ok, err)
		}
		return nil
	})
	// AutoPause：reconcile；非在售不处置
	_ = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		done, err := asset.AutoPause(ctx, tx, ok.ListingID, enum.PauseReconcile, "缺行", asset.RuleReconcileGap, map[string]any{"missing_n": 3}, now)
		if err != nil || !done {
			t.Errorf("reconcile pause %v %v", done, err)
		}
		done, err = asset.AutoPause(ctx, tx, dev.ListingID, enum.PauseReconcile, "缺行", asset.RuleReconcileGap, nil, now)
		if err != nil || done {
			t.Errorf("paused listing must be skipped %v %v", done, err)
		}
		if _, err := asset.AutoPause(ctx, tx, ok.ListingID, enum.PauseSeller, "", asset.RuleReconcileGap, nil, now); err == nil {
			t.Error("seller reason must be refused")
		}
		return nil
	})
	l, _ := asset.GetListing(ctx, k.D.DB, ok.ListingID, false)
	if l.Status != enum.ListingPaused || *l.PauseReason != enum.PauseReconcile {
		t.Fatalf("reconcile %+v", l)
	}
}

// token_sum 口径：上游输入取含缓存读写的总量，逐行先减附加量 adj = min(快照, max(0, 上游 − 计数)) 再汇总。
func TestQualityTokenSumOverhead(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	from := now.Add(-30 * 24 * time.Hour)
	clean := k.Listing(s.ID, "o1.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)   // 有快照：扣减后一致
	noSnap := k.Listing(s.ID, "o2.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)  // 同样的数，没有快照
	cached := k.Listing(s.ID, "o3.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)  // 附加量被缓存吃掉
	inflate := k.Listing(s.ID, "o4.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from) // 附加量之外另有虚报
	row := func(lid int64, upIn, cr int64, oh any) {
		k.Exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, upstream_in, upstream_out, upstream_cache_read,
			overhead_in, overhead_bearer, created_at) VALUES ($1, $2, 'gpt-4o', 15, 100, $3, 100, $4, $5, 1, $6)`,
			"rq-oh-"+ids.Encode(ids.New()), lid, upIn, cr, oh, now.Add(-time.Hour))
	}
	for i := 0; i < 55; i++ {
		row(clean.ListingID, 22_015, 0, 22_000)
		row(noSnap.ListingID, 22_015, 0, nil)
		row(cached.ListingID, 5, 22_010, 22_000) // 旧口径只看非缓存 5 < 15，新口径 22015 − 22000 = 15
		row(inflate.ListingID, 25_015, 0, 22_000)
	}
	if err := asset.RunQualityPause(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	for lid, want := range map[int64]int16{clean.ListingID: enum.ListingListed, noSnap.ListingID: enum.ListingPaused,
		cached.ListingID: enum.ListingListed, inflate.ListingID: enum.ListingPaused} {
		l, err := asset.GetListing(ctx, k.D.DB, lid, false)
		if err != nil {
			t.Fatal(err)
		}
		if l.Status != want {
			t.Errorf("listing %d: status %d want %d", lid, l.Status, want)
		}
	}
	// 证据带扣减合计
	var ded int64
	if err := k.D.DB.QueryRow(ctx, `SELECT (evidence->>'overhead_deducted')::bigint FROM risk_events WHERE subject_id = $1 AND action = $2`,
		inflate.ListingID, enum.RiskPauseListing).Scan(&ded); err != nil || ded != 55*22_000 {
		t.Fatalf("overhead_deducted %d %v", ded, err)
	}
}

// 一次恢复后不能因同一批坏样本反复暂停。恢复后的新失败仍应正常触发，计量沿用完整窗口。
func TestQualityRecoveryFreshSamples(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	lid := k.Listing(seller.ID, "quality-cycle.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour)).ListingID
	bucket := now.Truncate(5 * time.Minute)
	add := func(at time.Time, n, succ, dev int) {
		k.Exec(`INSERT INTO listing_stats_5m (listing_id,bucket_start,req_n,success_n,meter_dev_n) VALUES ($1,$2,$3,$4,$5)`, lid, at, n, succ, dev)
	}
	check := func(want int16, why string) {
		t.Helper()
		if err := asset.RunQualityPause(ctx, k.D); err != nil {
			t.Fatal(err)
		}
		l, err := asset.GetListing(ctx, k.D.DB, lid, false)
		if err != nil || l.Status != want || (why != "" && (l.PauseReason == nil || *l.PauseReason != why)) {
			t.Fatalf("want %d %s, got %d %v", want, why, l.Status, err)
		}
	}
	resume := func() {
		t.Helper()
		err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			l, err := asset.GetListing(ctx, tx, lid, true)
			if err != nil {
				return err
			}
			return asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Now: k.Clock.Now(), Action: "listing.resume_after_verify"})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	add(bucket.Add(-time.Hour), 120, 60, 0)
	check(enum.ListingPaused, enum.PauseLowSuccess)
	k.Clock.Advance(time.Minute)
	resume()
	check(enum.ListingListed, "")
	k.Clock.Advance(10 * time.Minute)
	add(bucket.Add(10*time.Minute), 49, 2, 0)
	check(enum.ListingListed, "")
	k.Clock.Advance(5 * time.Minute)
	add(bucket.Add(15*time.Minute), 5, 0, 0)
	check(enum.ListingPaused, enum.PauseLowSuccess)
	resume()
	add(bucket.Add(-30*time.Minute), 60, 60, 30)
	check(enum.ListingPaused, enum.PauseMetering)
}

func TestStreamDeliveryWarning(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	seller, buyer := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now().Truncate(5 * time.Minute)
	f := k.Listing(seller.ID, "stream.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	k.Exec(`UPDATE listings SET status_changed_at=$2 WHERE id=$1`, f.ListingID, now.Add(-3*time.Hour))
	k.Exec(`INSERT INTO usage_records(id,litellm_call_id,user_id,seller_id,model_code,listing_id,asset_id,price_id,in_tokens,out_tokens,usage_source,call_type,buyer_cost,paid_by_cash_refundable,platform_fee,seller_income,billing_state,status_code,duration_ms,request_time,ended_at,source,overhead_bearer,is_stream,error_code)
 SELECT 910000+n,'alert-'||n,$1,$2,'gpt-4o',$3,$4,$5,20000,5000,1,1,72000,72000,0,72000,1,200,1150,
 $6::timestamptz-interval '1 minute'*n,$6::timestamptz-interval '1 minute'*n+interval '1 second',1,1,true,
 CASE WHEN n%60<15 THEN 'upstream_error' END FROM generate_series(1,120)n`, buyer.ID, seller.ID, f.ListingID, f.AssetID, f.PriceID, now)
	check := func(want int) {
		t.Helper()
		if err := asset.RunQualityPause(ctx, k.D); err != nil {
			t.Fatal(err)
		}
		if n := k.Count(`SELECT count(*) FROM risk_events WHERE subject_id=$1 AND action=$2 AND rule_code='stream_delivery_risk'`, f.ListingID, enum.RiskAlert); int(n) != want {
			t.Fatalf("events=%d want=%d", n, want)
		}
		if n := k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND kind=88 AND target=$2`, seller.ID, "/sell/quality?listing_id="+ids.Format(ids.Listing, f.ListingID)+"&delivery_window=24h"); int(n) != want {
			t.Fatalf("messages=%d want=%d", n, want)
		}
		if k.Count(`SELECT count(*) FROM listings WHERE id=$1 AND status=$2`, f.ListingID, enum.ListingListed) != 1 {
			t.Fatal("warning should leave listing active")
		}
	}
	k.Exec(`UPDATE usage_records SET client_disconnected=true WHERE id BETWEEN 910001 AND 910012`)
	check(0)
	k.Exec(`UPDATE usage_records SET client_disconnected=false,error_code='content_blocked' WHERE id BETWEEN 910001 AND 910012`)
	check(0)
	k.Exec(`UPDATE usage_records SET error_code='upstream_timeout' WHERE id BETWEEN 910001 AND 910012`)
	k.Exec(`UPDATE listings SET status_changed_at=$2 WHERE id=$1`, f.ListingID, now.Add(-time.Hour))
	check(0)
	k.Exec(`UPDATE listings SET status_changed_at=$2 WHERE id=$1`, f.ListingID, now.Add(-3*time.Hour))
	check(1)
	check(1)
	if k.Count(`SELECT count(*) FROM risk_events WHERE subject_id=$1 AND rule_code='stream_delivery_risk'
		AND evidence->>'previous_interruptions'='15' AND evidence->>'recent_interruptions'='15'`, f.ListingID) != 1 {
		t.Fatal("wrong hourly evidence")
	}
}
