package asset_test

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/risk"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
)

func TestStreamFollowup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second int
		phase         string
	}{
		{"both_recover", 12, 0, "recovered"},
		{"one_hour_still_bad", 19, 0, "mixed"},
		{"both_poor", 18, 19, "persistent"},
		{"quiet", -1, -1, "insufficient"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newKit(t)
			ctx := context.Background()
			seller, buyer := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
			base := k.Clock.Now().Truncate(5 * time.Minute)
			f := k.Listing(seller.ID, "watch.example.com", "gpt-4o", enum.ListingListed, 12000000, 48000000, base.Add(-time.Hour*24))
			k.Exec(`UPDATE listings SET status_changed_at=$1 WHERE id=$2`, base.Add(-3*time.Hour), f.ListingID)
			hour := func(offset, errors int) {
				if errors < 0 {
					return
				}
				k.Exec(`INSERT INTO usage_records(id,litellm_call_id,user_id,seller_id,model_code,listing_id,asset_id,price_id,in_tokens,out_tokens,usage_source,call_type,buyer_cost,paid_by_cash_refundable,platform_fee,seller_income,billing_state,status_code,duration_ms,request_time,ended_at,source,overhead_bearer,is_stream,error_code)
 SELECT $1::bigint+n,'watch-'||($1::bigint+n),$2,$3,'gpt-4o',$4,$5,$6,20000,5000,1,1,72000,72000,0,72000,1,200,1150,
 $7::timestamptz-interval '1 minute'*n,$7::timestamptz-interval '1 minute'*n+interval '1 second',1,1,true,
 CASE WHEN n<=$8 THEN 'upstream_error' END FROM generate_series(1,60)n`, 920000+offset*100, buyer.ID, seller.ID, f.ListingID, f.AssetID, f.PriceID, base.Add(time.Duration(offset)*time.Hour), errors)
			}
			run := func() {
				t.Helper()
				if err := asset.RunQualityPause(ctx, k.D); err != nil {
					t.Fatal(err)
				}
			}
			hour(-1, 16)
			hour(0, 15)
			run()
			hour(1, tc.first)
			hour(2, tc.second)
			k.Clock.Advance(115 * time.Minute)
			run()
			if k.Count(`SELECT count(*) FROM risk_events WHERE rule_code='stream_delivery_risk' AND evidence ? 'recheck'`) != 0 {
				t.Fatal("must wait for two new hours")
			}
			k.Clock.Advance(5 * time.Minute)
			run()
			run()
			if k.Count(`SELECT count(*) FROM risk_events WHERE subject_id=$1 AND evidence->'recheck'->>'phase'=$2 AND evidence->>'previous_interruptions'='16'`, f.ListingID, tc.phase) != 1 {
				t.Fatal("unexpected followup phase or modified initial observation", tc.phase)
			}
			if k.Count(`SELECT count(*) FROM risk_events WHERE subject_id=$1`, f.ListingID) != 1 {
				t.Fatal("duplicate events")
			}
			manual := tc.phase == "persistent"
			if n := k.Count(`SELECT count(*) FROM risk_events WHERE ` + riskcore.OpsNeedsHumanSQL()); (n == 1) != manual {
				t.Fatal("wrong ops queue", n)
			}
			auto := risk.New(&settlement.Service{DB: k.D.DB, Settings: k.D.Settings, Clock: k.Clock}, nil)
			if _, err := auto.AutoClose(ctx); err != nil {
				t.Fatal(err)
			}
			if n := k.Count(`SELECT count(*) FROM risk_events WHERE status=$1 AND auto_rule='risk.alert_recovered'`, enum.RiskDismissed); (n == 1) != (tc.phase == "recovered") {
				t.Fatal("wrong auto-close", n)
			}
			if n := k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND kind=88`, seller.ID); (n == 2) != (tc.phase == "recovered") {
				t.Fatal("wrong notifications", n)
			}
			if tc.phase == "mixed" || tc.phase == "insufficient" {
				k.Exec(`UPDATE risk_events SET created_at=$1 WHERE subject_id=$2`, base.Add(-8*24*time.Hour), f.ListingID)
				if _, err := auto.AutoClose(ctx); err != nil {
					t.Fatal(err)
				}
				if k.Count(`SELECT count(*) FROM risk_events WHERE status=$1 AND subject_id=$2`, enum.RiskPending, f.ListingID) != 1 {
					t.Fatal("active observation archived by initial notification age")
				}
			}
			if manual {
				hour(3, 0)
				hour(4, 0)
				k.Clock.Advance(2 * time.Hour)
				run()
				k.Exec(`UPDATE risk_events SET created_at=$1 WHERE subject_id=$2`, base.Add(-8*24*time.Hour), f.ListingID)
				if _, err := auto.AutoClose(ctx); err != nil {
					t.Fatal(err)
				}
				if k.Count(`SELECT count(*) FROM risk_events WHERE evidence->'recheck'->>'phase'='recovered' AND `+riskcore.OpsNeedsHumanSQL()) != 1 {
					t.Fatal("recovery or 7-day archival replaced a human decision")
				}
			}
			if k.Count(`SELECT count(*) FROM listings WHERE id=$1 AND status=$2`, f.ListingID, enum.ListingListed) != 1 {
				t.Fatal("warning paused supply")
			}
		})
	}
}
