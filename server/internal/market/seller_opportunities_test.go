package market

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerOpportunities(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 30, 0, 0, clock.Shanghai)
	d, _ := testfx.Deps(t, now)
	p := d.DB
	h := &handlers{d: d, cache: &Cache{}}
	me := testfx.Seller(t, p, enum.KYCEnterprise, false)
	other := testfx.Seller(t, p, enum.KYCEnterprise, false)
	third := testfx.Seller(t, p, enum.KYCEnterprise, true)
	buyer := testfx.User(t, p)
	inactive := testfx.User(t, p)
	a := testfx.Asset(t, p, me, "我的接入", "mine.example", false)
	more := testfx.Asset(t, p, me, "另一接入", "second.example", false)
	b := testfx.Asset(t, p, other, "其他卖家", "other.example", false)
	for _, code := range []string{"fir", "oak", "cedar", "pine", "elm", "ash", "wood", "yew", "beech"} {
		testfx.Model(t, p, code, "树", enum.OriginOverseas, 1_000_000, 3_000_000)
	}
	ctx := testfx.UserCtx(context.Background(), me)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]map[string]any {
		t.Helper()
		r := call(t, h.sellerOpportunities, ctx, "/?seller_id=other", nil, nil)
		if r.Code != 200 || strings.Contains(r.Raw, "user_id") || strings.Contains(r.Raw, "buyer_id") || strings.Contains(r.Raw, "other.example") || strings.Contains(r.Raw, "其他卖家") {
			t.Fatalf("机会列表或字段错误 %d %s", r.Code, r.Raw)
		}
		out := map[string]map[string]any{}
		for _, row := range r.Body["items"].([]any) {
			x := row.(map[string]any)
			code := x["model_code"].(string)
			if out[code] != nil {
				t.Fatal("同模型重复推荐", r.Raw)
			}
			out[code] = x
		}
		return out
	}
	if r := call(t, h.sellerOpportunities, testfx.UserCtx(context.Background(), buyer), "/", nil, nil); r.Code != 403 {
		t.Fatal(r.Raw)
	}
	if r := call(t, h.sellerOpportunities, context.Background(), "/", nil, nil); r.Code != 401 {
		t.Fatal(r.Raw)
	}
	discover := func(body string) {
		exec(`INSERT INTO asset_probe_tasks (id,asset_id,seller_id,status,result) VALUES ($1,$2,$3,3,$4)`, ids.New(), a, me, body)
	}
	discover(`{"connectivity":"pass","models_listed":true,"models":[
        {"model_code":"fir","upstream_model":"fir-v1","listable":true},
        {"model_code":"oak","upstream_model":"oak-v1","listable":true},
        {"model_code":"ash","upstream_model":"ash-v1","listable":false},
        {"model_code":"wood","upstream_model":"wood-v1","listable":true},
        {"model_code":"beech","upstream_model":"beech","listable":true}
    ]}`)
	exec(`UPDATE assets SET import_model_map='{"wood-v1":"elm"}' WHERE id=$1`, a)
	draft, _ := testfx.Listing(t, p, more, testfx.ListingOpt{Model: "fir", Status: enum.ListingDraft})
	pause, _ := testfx.Listing(t, p, a, testfx.ListingOpt{Model: "pine", Status: enum.ListingPaused})
	testfx.Listing(t, p, a, testfx.ListingOpt{Model: "elm", Status: enum.ListingPaused, PauseReason: enum.PauseUnavailable})
	testfx.Listing(t, p, a, testfx.ListingOpt{Model: "yew", Status: enum.ListingPaused, PauseReason: "po_exclusive"})
	testfx.Listing(t, p, b, testfx.ListingOpt{Model: "oak"})
	testfx.Listing(t, p, testfx.Asset(t, p, other, "同店", "other2.example", false), testfx.ListingOpt{Model: "oak"})
	rival, _ := testfx.Listing(t, p, testfx.Asset(t, p, third, "另一店", "third.example", false), testfx.ListingOpt{Model: "oak", Verify: enum.VerifyRechecking})
	exec(`INSERT INTO user_watchlists(user_id,model_codes) VALUES($1,'{fir,oak,ash,wood,yew,cedar}'),($2,'{pine,elm,beech}'),($3,'{pine,elm,beech}')`, buyer, me, inactive)
	exec(`UPDATE users SET status=2 WHERE id=$1`, inactive)
	got := read()
	if len(got) != 2 || got["fir"]["action"] != "draft" || got["fir"]["listing_id"] != ids.Format(ids.Listing, draft) || got["oak"]["action"] != "add" || got["oak"]["sellers"] != float64(1) || got["oak"]["charged"] != false || got["oak"]["watched"] != true {
		t.Fatal(got)
	}
	// 7 天边界，排除自己、零金额、未来小时。日表和小时表在昨天零点衔接。
	exec(`INSERT INTO usage_daily(day,user_id,model_code,buyer_cost) VALUES
        ('2026-12-09',$1,'pine',1),('2026-12-08',$1,'beech',1),('2026-12-12',$2,'beech',1)`, buyer, me)
	exec(`INSERT INTO usage_hourly(bucket_start,user_id,model_code,buyer_cost) VALUES
        ('2026-12-14 00:00+08',$1,'elm',1),('2026-12-15 11:00+08',$1,'beech',1),
        ('2026-12-15 10:00+08',$1,'beech',0)`, buyer)
	got = read()
	if len(got) != 4 || got["pine"]["action"] != "resume" || got["pine"]["charged"] != true || got["pine"]["watched"] != false || got["elm"]["action"] != "reverify" {
		t.Fatal(got)
	}
	exec(`UPDATE listings SET verify_status=$2 WHERE id=$1`, rival, enum.VerifyVerified)
	if got = read(); got["oak"] != nil {
		t.Fatal(got)
	}
	exec(`UPDATE listing_prices SET canceled_at=$2 WHERE listing_id=$1`, rival, now)
	exec(`UPDATE listings SET status=$2,verify_status=$3 WHERE id IN ($1,$4)`, pause, enum.ListingListed, enum.VerifyVerified, draft)
	exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, pause, now)
	if got = read(); len(got) != 3 || got["fir"] != nil || got["oak"] == nil || got["pine"]["action"] != "check_price" {
		t.Fatal(got)
	}
	exec(`UPDATE assets SET protocol=$2 WHERE id=$1`, a, enum.ProtocolAnthropic)
	if got = read(); len(got) != 0 {
		t.Fatal("向 Anthropic 原生线路推荐了不兼容模型", got)
	}
	exec(`UPDATE assets SET protocol=$2 WHERE id=$1`, a, enum.ProtocolOpenAI)
	discover(`{"connectivity":"fail","models_listed":false}`)
	if got = read(); got["oak"] != nil {
		t.Fatal(got)
	}
	exec(`UPDATE seller_profiles SET status=$2 WHERE user_id=$1`, me, enum.SellerFrozen)
	exec(`UPDATE users SET can_sell=false WHERE id=$1`, me)
	if r := call(t, h.sellerOpportunities, ctx, "/", nil, nil); r.Code != 200 || r.Body["frozen"] != true {
		t.Fatal(r.Raw)
	}
}
