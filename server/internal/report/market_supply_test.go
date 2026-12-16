package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminMarketSupply(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := context.Background()
	const path = "/api/admin/market-supply"
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"empty-model", "disabled-model", "thin-model"} {
		testfx.Model(t, p, m, "Examples", enum.OriginDomestic, 100, 400)
	}
	exec(`UPDATE models_catalog SET status=$1 WHERE model_code='disabled-model'`, enum.CatalogDisabled)
	addListing := func(model string, seller int64, status int16, from time.Time) int64 {
		t.Helper()
		asset := testfx.Asset(t, p, seller, model, ids.ShortCode()+".example.com", false)
		id, _ := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: model, PriceIn: 100, PriceOut: 400, Status: status, PriceFrom: from})
		return id
	}
	addListing("gpt-4o", f.seller, enum.ListingListed, f.now) // 生效端点包含
	second := addListing("qwen-max", f.seller, enum.ListingListed, f.yday)
	addListing("thin-model", f.selfOp, enum.ListingListed, f.now.Add(time.Minute))
	expired := addListing("thin-model", f.seller, enum.ListingListed, f.yday)
	exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, expired, f.now)
	canceled := addListing("thin-model", f.seller, enum.ListingListed, f.yday)
	exec(`UPDATE listing_prices SET canceled_at=$2 WHERE listing_id=$1`, canceled, f.now)
	addListing("thin-model", f.seller, enum.ListingPaused, f.yday)
	pending := addListing("thin-model", f.seller, enum.ListingPendingReview, f.yday)
	exec(`INSERT INTO listing_reviews(id,listing_id,type,status) VALUES ($1,$2,1,$3)`, ids.New(), pending, enum.ReviewPending)

	blocked := testfx.User(t, p)
	exec(`UPDATE users SET status=$2 WHERE id=$1`, blocked, enum.UserDisabled)
	exec(`INSERT INTO user_watchlists(user_id,model_codes) VALUES ($1,'{thin-model,thin-model,disabled-model}'),($2,'{thin-model,empty-model}')`, f.buyer, blocked)
	// 同一买家跨天与 Key 只计一次，昨天的日汇总、七天外的扣费和零费用探针均不计入。
	f.seed(t)
	f.rollAll(t)
	exec(`INSERT INTO usage_daily(day,user_id,model_code,buyer_cost)
    VALUES ($1::date,1001,'thin-model',100),($1::date - 1,1002,'thin-model',100),
    ($1::date + 5,1003,'thin-model',100),($1::date,1004,'empty-model',0)`, f.today.AddDate(0, 0, -6).Format(time.DateOnly))
	exec(`INSERT INTO usage_hourly(bucket_start,user_id,model_code,buyer_cost)
    VALUES ($1,1001,'thin-model',200),($1,1005,'thin-model',100),($1,1006,'empty-model',0),
    ($1::timestamptz + interval '1 hour',1007,'empty-model',50)`, f.now.Truncate(time.Hour))
	get := func(role int16) map[string]modelSupply {
		t.Helper()
		r := call(t, f.h.adminMarketSupply, testfx.StaffCtx(ctx, 1, role), path)
		var result supplyReport
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &result) != nil || result.From != f.today.AddDate(0, 0, -6).Format(time.DateOnly) || result.To != f.today.Format(time.DateOnly) || !result.AsOf.Equal(f.now) {
			t.Fatalf("report: %d %s", r.Code, r.Raw)
		}
		for _, s := range []string{"user_id", "seller_id", "listing_id", "buyer_cost", "phone", "api_key_id"} {
			if strings.Contains(r.Raw, s) {
				t.Fatalf("private field %s in %s", s, r.Raw)
			}
		}
		out := map[string]modelSupply{}
		for _, m := range result.Items {
			out[m.Code] = m
		}
		return out
	}
	rows := get(enum.RoleOperator)
	if _, ok := rows["disabled-model"]; ok || len(rows) != 4 {
		t.Fatalf("scope: %v", rows)
	}
	if a := rows["gpt-4o"]; a.Sellers != 1 || a.Quotes != 2 || a.VerifiedSellers != 1 || a.VerifiedQuotes != 2 || a.Buyers != 1 {
		t.Fatalf("single seller: %+v", a)
	}
	if b := rows["qwen-max"]; b.Sellers != 2 || b.Quotes != 2 || b.VerifiedSellers != 2 || b.Buyers != 1 {
		t.Fatalf("multiple sellers: %+v", b)
	}
	if c := rows["thin-model"]; c.Sellers != 0 || c.Quotes != 0 || c.Unpriced != 3 || c.Paused != 1 || c.Pending != 1 || c.Buyers != 2 || c.Watchers != 1 {
		t.Fatalf("no quotes: %+v", c)
	}
	if d := rows["empty-model"]; d.Sellers != 0 || d.Watchers != 0 || d.Buyers != 0 {
		t.Fatalf("no signals: %+v", d)
	}
	// 复验中的在售报价仍可从后台联查，但不能把缺供算成恢复、单一卖家算成多家。
	exec(`UPDATE listings SET verify_status=$1 WHERE id=$2 OR model_code='thin-model'`, enum.VerifyRechecking, second)
	only := addListing("thin-model", f.selfOp, enum.ListingListed, f.now)
	exec(`UPDATE listings SET verify_status=$1 WHERE id=$2`, enum.VerifyRechecking, only)
	rows = get(enum.RoleOperator)
	if b := rows["qwen-max"]; b.Sellers != 2 || b.Quotes != 2 || b.VerifiedSellers != 1 || b.VerifiedQuotes != 1 || b.Rechecking != 1 {
		t.Fatalf("one verified seller: %+v", b)
	}
	if c := rows["thin-model"]; c.Quotes != 1 || c.VerifiedSellers != 0 || c.VerifiedQuotes != 0 || c.Rechecking != 1 || c.Unpriced != 3 {
		t.Fatalf("awaiting verification: %+v", c)
	}
	exec(`UPDATE listings SET verify_status=$1 WHERE id=$2`, enum.VerifyVerified, only)
	if c := get(enum.RoleSuper)["thin-model"]; c.VerifiedQuotes != 1 || c.VerifiedSellers != 1 || c.Rechecking != 0 {
		t.Fatalf("restored: %+v", c)
	}
	exec(`UPDATE user_watchlists SET model_codes='{}' WHERE user_id=$1`, f.buyer)
	if get(enum.RoleSuper)["thin-model"].Watchers != 0 {
		t.Fatal("unwatched model")
	}
	if call(t, f.h.adminMarketSupply, ctx, path).Code != 401 || call(t, f.h.adminMarketSupply, testfx.StaffCtx(ctx, 2, enum.RoleFinance), path).Code != 403 {
		t.Fatal("access")
	}
}
