package report

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
)

func TestSellQualityRecentBySeller(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	testfx.Stats(t, f.d.DB, f.lA, testfx.Stat{Bucket: f.now.Add(-30 * time.Minute), Req: 100, Success: 90, E429: 10})
	testfx.Stats(t, f.d.DB, f.lB, testfx.Stat{Bucket: f.now.Add(-30 * time.Minute), Req: 200, E429: 200})
	_, err := f.d.DB.Exec(bg, `INSERT INTO verification_reports(id,listing_id,trigger,verdict,finished_at,items)
    VALUES ($1,$2,1,2,$3,'{}'),($4,$2,1,1,$5,'{"groups":{"identity":{"status":"pass"}}}'),($6,$2,1,NULL,NULL,'{}')`,
		ids.New(), f.lA, f.now.Add(-time.Hour), ids.New(), f.now, ids.New())
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []int64{f.seller, f.selfOp} {
		r := call(t, f.h.sellQuality, testfx.UserCtx(bg, who), "/api/console/sell/quality")
		if r.Code != 200 || len(r.Body["items"].([]any)) != 1 {
			t.Fatalf("quality: %d %s", r.Code, r.Raw)
		}
		it := r.Body["items"].([]any)[0].(map[string]any)
		recent := it["recent"].(map[string]any)
		current := recent["current"].(map[string]any)
		if recent["status"] != "attention" || num(current["failed"]) != 0 || it["quality_tier"] != "normal" || len(it["metrics"].([]any)) != 0 {
			t.Fatalf("bad report: %s", r.Raw)
		}
		if who == f.seller {
			v := it["verification"].(map[string]any)
			if v["verdict"] != "pass" || v["groups"].(map[string]any)["identity"] != "pass" || num(current["limited"]) != 10 || num(current["success_rate_ppm"]) != 1000000 {
				t.Fatalf("wrong seller: %s", r.Raw)
			}
		} else if it["verification"] != nil || num(current["limited"]) != 200 || current["success_rate_ppm"] != nil {
			t.Fatalf("all 429: %s", r.Raw)
		}
	}
}

func TestSellQualityStreamIsolation(t *testing.T) {
	f := setup(t)
	id := ids.Format(ids.Listing, f.lA)
	ctx := context.Background()
	_, err := f.d.DB.Exec(ctx, `INSERT INTO risk_events(id,rule_code,subject_type,subject_id,action,status,evidence)
 VALUES($1,'stream_delivery_risk',3,$2,2,1,jsonb_build_object('listing_id',$3::text,'from',$4::timestamptz,'until',$5::timestamptz,
 'threshold_ppm',800000,'min_samples',50,'detail','INTERNAL_ONLY','reviewer_id',123))`,
		ids.New(), f.lA, id, f.now.Add(-2*time.Hour), f.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []int64{f.seller, f.selfOp} {
		r := call(t, f.h.sellQuality, testfx.UserCtx(ctx, who), "/api/console/sell/quality")
		if r.Code != 200 || strings.Contains(r.Raw, "INTERNAL_ONLY") || strings.Contains(r.Raw, "reviewer_id") || (who == f.seller) != strings.Contains(r.Raw, "stream_warning") {
			t.Fatal("unexpected seller evidence", r.Code, r.Raw)
		}
	}
}
