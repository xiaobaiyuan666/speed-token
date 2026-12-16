package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func TestSellerStore(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	d, _ := testfx.Deps(t, now)
	h := &handlers{d: d}
	seller := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	other := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	buyer := testfx.User(t, d.DB)
	ctx := testfx.UserCtx(context.Background(), seller)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	put := func(uid int64, body string) resp {
		req := httptest.NewRequest("PUT", "/", strings.NewReader(body))
		if uid != 0 {
			req = req.WithContext(testfx.UserCtx(req.Context(), uid))
		}
		rec := httptest.NewRecorder()
		httpx.Handle(h.sellerStore).ServeHTTP(rec, req)
		return resp{Code: rec.Code, Raw: rec.Body.String()}
	}
	read := func() sellerStoreView {
		t.Helper()
		got := call(t, h.sellerStore, ctx, "/", nil, nil)
		var v sellerStoreView
		if got.Code != 200 || json.Unmarshal([]byte(got.Raw), &v) != nil ||
			v.SellerRef != SellerRef(seller) || v.Codes == nil || v.Items == nil ||
			strings.Contains(got.Raw, "seller_id") || strings.Contains(got.Raw, "direct.example") {
			t.Fatal(got.Raw)
		}
		return v
	}
	const clearAll = `{"short_codes":[]}`
	if put(0, clearAll).Code != 401 || put(buyer, clearAll).Code != 403 ||
		call(t, h.sellerStore, testfx.UserCtx(ctx, buyer), "/", nil, nil).Code != 403 {
		t.Fatal("store requires a seller")
	}
	if v := read(); v.Visible || v.Frozen || len(v.Items) != 0 {
		t.Fatal(v)
	}
	for i, c := range []string{"east01", "east02", "east03", "west01"} {
		owner := seller
		if c == "west01" {
			owner = other
		}
		model := fmt.Sprintf("example-%d", i)
		testfx.Model(t, d.DB, model, "test", enum.OriginOverseas, 2000000, 8000000)
		asset := testfx.Asset(t, d.DB, owner, c, "direct.example", false)
		testfx.Listing(t, d.DB, asset, testfx.ListingOpt{Model: model, Short: c, PriceIn: 1800000, PriceOut: 7200000})
	}
	exec("UPDATE listings SET engine_state=$1", enum.EngineActive)
	const picks = `{"short_codes":["east03","east01","east02"]}`
	if got := put(seller, picks); got.Code != 200 {
		t.Fatal(got.Raw)
	}
	ordered := []string{"east03", "east01", "east02"}
	if v := read(); !slices.Equal(v.Codes, ordered) || !v.Visible || len(v.Items) != 3 || !v.Items[0].Eligible || v.Items[0].In == nil || *v.Items[0].In != 1800000 {
		t.Fatal(v)
	}
	for _, body := range []string{`{}`, `{"short_codes":null}`, `{"short_codes":[""]}`, `{"short_codes":["east01","east01"]}`, `{"short_codes":["east01","east02","east03","west01"]}`} {
		if got := put(seller, body); got.Code != 400 {
			t.Fatal(body, got.Raw)
		}
	}
	if put(seller, `{"short_codes":["east01","west01"]}`).Code != 409 || !slices.Equal(read().Codes, ordered) {
		t.Fatal("a foreign listing must reject the entire edit")
	}
	// 已选项失效后仍能回看，刷新前的提交不应覆盖旧顺序。
	for _, step := range [][2]string{
		{"UPDATE listings SET verify_status=2", "UPDATE listings SET verify_status=1"},
		{"UPDATE listings SET route_tier=2", "UPDATE listings SET route_tier=1"},
		{"UPDATE listings SET engine_state=1", "UPDATE listings SET engine_state=2"},
		{"UPDATE models_catalog SET status=2", "UPDATE models_catalog SET status=1"},
		{"UPDATE listing_prices SET effective_to='2026-12-15 00:00:00+00'", "UPDATE listing_prices SET effective_to=NULL"},
		{"UPDATE listings SET status=5", "UPDATE listings SET status=4"},
	} {
		exec(step[0])
		v := read()
		if !slices.Equal(v.Codes, ordered) || len(v.Items) != 3 || v.Items[0].Eligible || put(seller, picks).Code != 409 {
			t.Fatal(step[0], v)
		}
		exec(step[1])
	}
	exec("INSERT INTO gateway_blocklist(id,scope,scope_id,reason) SELECT 1,$1,id,'test' FROM listings WHERE short_code='east03'", enum.BlockListing)
	if v := read(); v.Items[0].Eligible || !v.Items[1].Eligible || put(seller, picks).Code != 409 {
		t.Fatal(v)
	}
	exec("UPDATE seller_profiles SET status=$1 WHERE user_id=$2", enum.SellerFrozen, seller)
	if v := read(); !v.Frozen || v.Visible || put(seller, clearAll).Code != 403 || !slices.Equal(v.Codes, ordered) {
		t.Fatal(v)
	}
	exec("UPDATE seller_profiles SET status=$1 WHERE user_id=$2", enum.SellerApproved, seller)
	if put(seller, clearAll).Code != 200 || len(read().Codes) != 0 {
		t.Fatal("cannot clear invalid picks")
	}
	const first = `{"short_codes":["east01","east02"]}`
	const second = `{"short_codes":["east02","east01"]}`
	answers := make(chan resp, 4)
	for _, body := range []string{first, second, first, second} {
		go func() { answers <- put(seller, body) }()
	}
	for range cap(answers) {
		got := <-answers
		var v sellerStoreView
		if got.Code != 200 || json.Unmarshal([]byte(got.Raw), &v) != nil || len(v.Codes) != 2 {
			t.Fatal(got.Raw)
		}
	}
	if got := read().Codes; !slices.Equal(got, []string{"east01", "east02"}) && !slices.Equal(got, []string{"east02", "east01"}) {
		t.Fatal(got)
	}
}
