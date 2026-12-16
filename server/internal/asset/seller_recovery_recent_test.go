package asset_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerRecoveryFollowup(t *testing.T) {
	k := newKit(t)
	s, other, buyer := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	const path = "/api/console/sell/listings?recovery=recent"
	setup := func(seller int64, host string, ago int, reason string) testkit.Fixture {
		f := k.Listing(seller, host, "gpt-4o", enum.ListingListed, 12000000, 48000000, now.Add(-10*24*time.Hour))
		when := now.Add(-time.Duration(ago) * time.Hour)
		k.Exec(`UPDATE listings SET status_changed_at=$1 WHERE id=$2`, when, f.ListingID)
		k.Exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason,created_at,lifted_at)
       VALUES ($1,$2,$3,$4,$5::timestamptz-interval '1 hour',$5)`, ids.New(), enum.BlockListing, f.ListingID, reason+": private", when)
		return f
	}
	a := setup(s.ID, "active.example.com", 4, "low_success")
	b := setup(s.ID, "again.example.com", 3, "unavailable")
	c := setup(s.ID, "empty.example.com", 0, "private-bad-code")
	_ = setup(s.ID, "expired.example.com", 169, "low_success")
	_ = setup(s.ID, "gone.example.com", 2, "delisted")
	_ = setup(other.ID, "other.example.com", 2, "seller")
	relist := setup(s.ID, "relist.example.com", 8, "unavailable")
	k.Exec(`UPDATE listings SET status_changed_at=$2,delisted_at=$3 WHERE id=$1`, relist.ListingID, now.Add(-time.Hour), now.Add(-3*time.Hour))
	k.Exec(`UPDATE listings SET status=6,status_changed_at=$2,paused_at=$2,pause_reason='unavailable',pause_note='private',paused_by=4 WHERE id=$1`, b.ListingID, now.Add(-time.Hour))
	k.Exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason,created_at,lifted_at)
     VALUES ($1,$2,$3,'unavailable',$4::timestamptz-interval '1 hour',$4)`, ids.New(), enum.BlockListing, b.ListingID, now.Add(-12*time.Hour))
	k.Exec(`UPDATE listings SET short_code='again1' WHERE id=$1`, b.ListingID)
	usage := func(f testkit.Fixture, uid int64, minutes int, state, code int, errorCode, base string) {
		ident := ids.New()
		k.Exec(`INSERT INTO usage_records(id,litellm_call_id,user_id,seller_id,model_code,listing_id,asset_id,price_id,in_tokens,out_tokens,usage_source,call_type,buyer_cost,paid_by_cash_refundable,platform_fee,seller_income,billing_state,status_code,duration_ms,request_time,ended_at,source,overhead_bearer,is_stream,error_code,base_request_id)
    VALUES($1,$2,$3,$4,'gpt-4o',$5,$6,$7,100,50,1,1,0,0,0,0,$8,$9,100,$10,$10::timestamptz+interval '100 milliseconds',1,1,true,$11,$12)`,
			ident, "follow-"+ids.Encode(ident), uid, s.ID, f.ListingID, f.AssetID, f.PriceID, state, code, now.Add(-time.Duration(minutes)*time.Minute), errorCode, base)
	}
	usage(a, buyer.ID, 240, 1, 200, "", "ok")
	usage(a, buyer.ID, 241, 1, 200, "", "before")
	usage(a, buyer.ID, 200, 1, 200, "upstream_error", "stream")
	usage(a, buyer.ID, 116, 2, 503, "upstream_error", "service")
	usage(a, buyer.ID, 99, 2, 429, "rate_limit_exceeded", "limited")
	usage(a, buyer.ID, 95, 2, 499, "client_disconnected", "disconnect")
	usage(a, buyer.ID, 90, 2, 502, "upstream_error", "retry")
	usage(b, buyer.ID, 89, 1, 200, "", "retry")
	usage(b, buyer.ID, 60, 1, 200, "", "paused")
	usage(c, buyer.ID, 1, 3, 403, "content_blocked", "blocked")
	usage(a, buyer.ID, 1, 3, 403, "content_blocked", "blocked2")
	usage(a, buyer.ID, 1, 4, 200, "", "probe")
	usage(a, s.ID, 1, 1, 200, "", "self")
	get := func(query string, total int) []any {
		t.Helper()
		r := s.Do("GET", path+query, nil)
		if r.Status != 200 || strings.Contains(string(r.Body), "private") {
			t.Fatal(r.Status, r.Body)
		}
		page := r.M(t)
		if page["total"] != float64(total) {
			t.Fatal(page)
		}
		return page["items"].([]any)
	}
	rows := get("", 3)
	first := rows[0].(map[string]any)
	if first["id"] != ids.Format(ids.Listing, b.ListingID) || first["recoveries"] != float64(2) || first["delivered"] != float64(1) || first["paused_at"] == nil || first["pause_reason"] != "unavailable" {
		t.Fatal(first)
	}
	if row := rows[1].(map[string]any); row["id"] != ids.Format(ids.Listing, c.ListingID) || row["previous_reason"] != "" || row["last_request_at"] != nil {
		t.Fatal(row)
	}
	row := rows[2].(map[string]any)
	if row["id"] != ids.Format(ids.Listing, a.ListingID) || row["previous_reason"] != "low_success" {
		t.Fatal(row)
	}
	for _, key := range []string{"delivered", "interrupted", "failed", "limited", "disconnected"} {
		if row[key] != float64(1) {
			t.Fatalf("%s: %v", key, row)
		}
	}
	if len(get("&page_size=1&page=2", 3)) != 1 || len(get("&page_size=1&page=4", 3)) != 0 || len(get("&status=paused", 1)) != 1 || len(get("&q=again1", 1)) != 1 || len(get("&q=other", 0)) != 0 {
		t.Fatal("pagination or filters")
	}
	if r := s.Do("GET", path+"&status=draft", nil); r.Status != 400 {
		t.Fatal(r.Status)
	}
}

func TestSellerRecoveryTakeover(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	since := k.Clock.Now().Add(-time.Hour)
	for _, test := range []struct{ initial, next string }{
		{enum.PauseSeller, enum.PauseSellerFrozen},
		{enum.PauseUpstreamCost, enum.PauseAccountDisabled},
	} {
		seller := k.Seller(enum.KYCEnterprise)
		f := k.Listing(seller.ID, "original.example.com", "gpt-4o", enum.ListingPaused, 12000000, 48000000, since)
		k.Exec(`UPDATE listings SET pause_reason=$2 WHERE id=$1`, f.ListingID, test.initial)
		k.Exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason,created_at,lifted_at)
         VALUES ($1,1,$2,$3,$4,NULL),($5,1,$2,'low_success',$4::timestamptz-interval '3 hours',$4::timestamptz-interval '2 hours')`,
			ids.New(), f.ListingID, test.initial+": private", since, ids.New())
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			_, err := asset.PauseSeller(ctx, tx, seller.ID, test.next)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if k.Count(`SELECT count(*) FROM gateway_blocklist b JOIN listings l ON l.id=b.scope_id
          WHERE b.scope=1 AND l.id=$1 AND b.reason=$2 AND l.pause_reason=$2 AND b.lifted_at IS NULL AND b.created_at=$3 AND l.paused_at=$3`, f.ListingID, test.next, since) != 1 {
			t.Fatal("active reason or original pause timestamp inconsistent after takeover", test.next)
		}
		if test.next == enum.PauseAccountDisabled {
			// 模拟升级前已被接管、拦截原因仍旧的暂停。恢复时应以本轮真实原因归档。
			k.Exec(`UPDATE gateway_blocklist SET reason=$2 WHERE scope=1 AND scope_id=$1 AND lifted_at IS NULL`, f.ListingID, test.initial)
		}
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			_, err := asset.ResumeSeller(ctx, tx, seller.ID, test.next)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		k.Clock.Advance(time.Minute)
		r := seller.Do("GET", "/api/console/sell/listings?recovery=recent", nil)
		if r.Status != 200 || !strings.Contains(string(r.Body), `"previous_reason":"`+test.next+`"`) || strings.Contains(string(r.Body), "private") {
			t.Fatal("wrong takeover history", r.Status, r.Body)
		}
		if k.Count(`SELECT count(*) FROM gateway_blocklist WHERE scope=1 AND scope_id=$1 AND reason='low_success' AND lifted_at IS NOT NULL`, f.ListingID) != 1 {
			t.Fatal("prior episode changed")
		}
	}
}
