package market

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

func TestPublicStorefront(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	ref := SellerRef(w.seller)
	query := func(ctx context.Context, ref string, want int) storefrontView {
		t.Helper()
		got := call(t, w.h.storefront, ctx, "/", map[string]string{"seller_ref": ref}, nil)
		if got.Code != want || got.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("store %s: %d %s", ref, got.Code, got.Raw)
		}
		var out storefrontView
		if want == 200 {
			if err := json.Unmarshal([]byte(got.Raw), &out); err != nil {
				t.Fatal(err)
			}
			for _, hidden := range []string{"seller_id", "asset_id", "relay1.example.com", "relay2.example.com", "platform_owner", "phone", "criteria", "listing_id", "内部调整"} {
				if strings.Contains(got.Raw, hidden) {
					t.Fatal(got.Raw)
				}
			}
		}
		return out
	}
	for _, v := range []string{"", "sl_bad", ids.Format(ids.User, w.seller), SellerRef(w.seller + 1)} {
		query(ctx, v, 404)
	}
	mustExec(t, w, "UPDATE listings SET engine_state=$1", enum.EngineActive)
	mustExec(t, w, "INSERT INTO seller_store_picks(seller_id,listing_id,position) VALUES($1,$2,2),($1,$3,1)", w.seller, w.l, w.lNew)
	testfx.Stats(t, w.h.d.DB, w.l, testfx.Stat{Bucket: w.now.Add(-time.Hour), Req: 100, Success: 97})
	testfx.Stats(t, w.h.d.DB, w.lNew, testfx.Stat{Bucket: w.now.Add(-time.Hour), Req: 100, Success: 99})
	directory := func(want int) {
		t.Helper()
		row := call(t, w.h.sellers, ctx, "/", nil, nil)
		var list SellerList
		if row.Code != 200 || json.Unmarshal([]byte(row.Raw), &list) != nil || row.Header.Get("Cache-Control") != "no-store" {
			t.Fatal(row.Raw)
		}
		if want == 0 {
			if len(list.Items) != 0 || list.Total != 0 {
				t.Fatal(row.Raw)
			}
		} else if len(list.Items) != 1 || list.Items[0].ListingCount != int64(want) || len(list.Items[0].Listings) != want {
			t.Fatal(row.Raw)
		}
	}
	directory(2)
	v := query(ctx, ref, 200)
	if v.Mine || v.Seller.Ref != ref || v.Seller.Name != "云栈-主" || !v.Seller.Grade.IsNew || v.Seller.Record != nil || v.Seller.ListingCount != 2 || len(v.Items) != 2 || v.Items[0].ShortCode != w.shN || !v.Items[1].Featured || !v.Items[0].Featured || !v.Items[0].CanBuy || *v.Items[0].In != 16000000 || v.History.Requests != 200 || v.History.Success == nil || *v.History.Success != 980000 {
		t.Fatalf("public: %+v", v)
	}
	mine := query(testfx.UserCtx(ctx, w.seller), ref, 200)
	if !mine.Mine || !mine.Items[0].Mine || mine.Items[1].CanBuy {
		t.Fatal(mine)
	}
	other := testfx.Seller(t, w.h.d.DB, enum.KYCIndividual, false)
	mustExec(t, w, "UPDATE assets SET seller_id=$1 WHERE id=(SELECT asset_id FROM listings WHERE id=$2)", other, w.l)
	owner := query(testfx.UserCtx(ctx, other), ref, 200)
	if owner.Mine || owner.Items[0].Mine || !owner.Items[1].Mine || owner.Items[1].CanBuy {
		t.Fatal(owner)
	}
	mustExec(t, w, "UPDATE users SET nickname='云帆模型服务' WHERE id=$1", w.seller)
	mustExec(t, w, "UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2", w.now, w.lNew)
	v = query(ctx, ref, 200)
	if v.Seller.Name != "云帆模型服务" || !v.Items[0].Featured || v.Items[1].Featured || v.Items[1].CanBuy || v.Items[1].In != nil {
		t.Fatal(v)
	}
	mustExec(t, w, "UPDATE listings SET status=$1,pause_reason=$3,paused_by=$4 WHERE id=$2", enum.ListingPaused, w.lNew, enum.PauseSeller, enum.PausedBySeller)
	v = query(ctx, ref, 200)
	directory(1)
	if len(v.Items) != 1 || v.History.Requests != 100 || v.Seller.ListingCount != 1 {
		t.Fatal(v)
	}
	mustExec(t, w, "UPDATE models_catalog SET status=2 WHERE model_code='gpt-4o'")
	query(ctx, ref, 404)
	mustExec(t, w, "UPDATE models_catalog SET status=1 WHERE model_code='gpt-4o'")
	mustExec(t, w, "UPDATE seller_profiles SET status=$1 WHERE user_id=$2", enum.SellerFrozen, w.seller)
	query(ctx, ref, 404)
	directory(0)
}

func TestPublicStorefrontReferences(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	mustExec(t, w, "UPDATE seller_profiles SET is_self_operated=true WHERE user_id=$1", w.seller)
	ref := SellerRef(w.seller)
	params := map[string]string{"short_code": w.sh}
	for _, h := range []resp{call(t, w.h.listing, ctx, "/", params, nil), call(t, w.h.trustReport, ctx, "/", params, nil)} {
		if h.Code != 200 || h.Body["seller_ref"] != ref {
			t.Fatal(h.Raw)
		}
	}
	quotes := call(t, w.h.quotes, ctx, "/", map[string]string{"code": "gpt-4o"}, nil)
	if quotes.Code != 200 || quotes.Body["items"].([]any)[0].(map[string]any)["seller_ref"] != ref {
		t.Fatal(quotes.Raw)
	}
	g := evaluateGrade(&sellerAgg{decided: 8, upheld: 1, ok: 950, den: 1000, cons: 995, judged: 1000, sampN: 3, sampPass: 3}, DefaultGradeRules(), w.now)
	raw, _ := json.Marshal(g)
	mustExec(t, w, `INSERT INTO seller_grades(seller_id,grade,is_new,grade_day,metrics,computed_at,changed_at,formula_grade) VALUES ($1,2,false,$2,$3::jsonb||'{"note":"内部调整"}',$4,$4,2)`, w.seller, g.GradeDay, raw, w.now)
	got := call(t, w.h.storefront, ctx, "/", map[string]string{"seller_ref": ref}, nil)
	var out storefrontView
	if got.Code != 200 || json.Unmarshal([]byte(got.Raw), &out) != nil || !out.Seller.SelfOperated || out.Seller.Name != "SpeedToken 自营" || strings.Contains(got.Raw, "云栈") || strings.Contains(got.Raw, "内部调整") || out.Seller.Record == nil || out.Seller.Record.Disputes == nil || out.Seller.Record.Disputes.Upheld == nil || *out.Seller.Record.Disputes.Upheld != 1 {
		t.Fatal(got.Raw)
	}
}

func TestAdminStoreSummary(t *testing.T) {
	w := buildGradeWorld(t)
	mustExec(t, w.trustWorld, "UPDATE listings SET engine_state=$1 WHERE id=$2", enum.EngineActive, w.l)
	mustExec(t, w.trustWorld, "INSERT INTO seller_store_picks(seller_id,listing_id,position) VALUES($1,$2,1),($1,$3,2)", w.seller, w.l, w.lNew)
	check := func(visible bool) {
		t.Helper()
		r := call(t, w.h.adminGradeDetail, w.ops1, "/", map[string]string{"seller_id": ids.Format(ids.User, w.seller)}, nil)
		var got struct {
			Store adminStorefront `json:"storefront"`
		}
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &got) != nil || got.Store.Visible != visible || got.Store.SellerRef != SellerRef(w.seller) || len(got.Store.Picks) != 2 || got.Store.Picks[0].ShortCode != w.sh || got.Store.Picks[0].Active != visible || got.Store.Picks[1].Active {
			t.Fatalf("admin %d %+v", r.Code, got.Store)
		}
	}
	check(true)
	mustExec(t, w.trustWorld, "UPDATE users SET can_sell=false WHERE id=$1", w.seller)
	check(false)
}

// 只在目录提供在售商品的探测记录。自测、超窗和已暂停挂牌不参与成功率。
func TestStorefrontDirectoryProbes(t *testing.T) {
	w := buildTrust(t)
	mustExec(t, w, `INSERT INTO verification_probe_calls(id,call_id,listing_id,seller_id,purpose,check_code,success,self_test_id,created_at)
        SELECT i,'store-'||i, CASE WHEN i=6 THEN $1::bigint ELSE $2::bigint END,$3,1,'test',i<>2,
            CASE WHEN i=3 THEN 1 END,
            CASE i WHEN 4 THEN now()-interval '8 days' WHEN 5 THEN now()+interval '1 day' ELSE now()-interval '1 hour' END
        FROM generate_series(1,6) i`, w.lNew, w.l, w.seller)
	read := func(minimum int64) PublicSeller {
		t.Helper()
		list, err := LoadSellerList(context.Background(), w.h.d.DB, nil, "gpt-4o", 1, 1, minimum)
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("seller list %v %v", list, err)
		}
		return list.Items[0]
	}
	if s := read(3); s.ProbeN7d != 3 || s.ProbeSuccessRate7d == nil || *s.ProbeSuccessRate7d != 666666 {
		t.Fatalf("probes before pause: %+v", s)
	}
	mustExec(t, w, "UPDATE listings SET status=$1,pause_reason=$3,paused_by=$4 WHERE id=$2", enum.ListingPaused, w.lNew, enum.PauseSeller, enum.PausedBySeller)
	if s := read(3); s.ProbeN7d != 2 || s.ProbeSuccessRate7d != nil {
		t.Fatalf("below threshold: %+v", s)
	}
	if s := read(2); s.ProbeSuccessRate7d == nil || *s.ProbeSuccessRate7d != 500000 {
		t.Fatalf("probes after pause: %+v", s)
	}
}
