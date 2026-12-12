package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/enum"
)

// 稳定优先排序与按厂商的折扣上限。

func TestSortCandsStable(t *testing.T) {
	ls := []*Listing{
		{ID: 1, Tier: enum.TierNormal, SuccessPPM: -1, TTFTp50: 50}, // 没有成功率样本：排在有样本的后面
		{ID: 2, Tier: enum.TierNormal, SuccessPPM: 990_000, TTFTp50: 400},
		{ID: 3, Tier: enum.TierFallback, SuccessPPM: 1_000_000, TTFTp50: 10}, // 兜底层最后
		{ID: 4, Tier: enum.TierNormal, SuccessPPM: 990_000, TTFTp50: 200},    // 同成功率首字延迟低的在前
		{ID: 5, Tier: enum.TierNormal, SuccessPPM: 990_000, TTFTp50: 0},      // 同成功率没有首字延迟样本的在后
		{ID: 6, Tier: enum.TierNormal, SuccessPPM: 995_000, TTFTp50: 900},
	}
	if !sortCands(ls, apikey.SortStable, 3, 1) {
		t.Fatal("stable must sort")
	}
	var got []int64
	for _, l := range ls {
		got = append(got, l.ID)
	}
	want := []int64{6, 4, 2, 5, 1, 3}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stable order: %v want %v", got, want)
		}
	}
}

func TestDiscountHelpers(t *testing.T) {
	for in, want := range map[int64]string{500_000: "5", 650_000: "6.5", 100_000: "1", 950_000: "9.5"} {
		if g := discountText(in); g != want {
			t.Fatalf("discountText(%d) = %s want %s", in, g, want)
		}
	}
	ref := composite(3, 1, 1_000_000, 2_000_000) // 1.25 元
	l := &Listing{PriceIn: 500_000, PriceOut: 1_000_000}
	if ref != 1_250_000 || !discountOK(l, 500_000, ref, 3, 1) || discountOK(l, 450_000, ref, 3, 1) {
		t.Fatalf("discountOK: ref=%d", ref)
	}
}

func TestVendorCapsAndStableSort(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-d81", MaxOutput: 4096}) // 厂商 test，官方参考价 1 / 2 元 → 综合（3:1）1.25 元
	sa, sb := w.user(), w.user()
	a := w.listing(listingSpec{Model: "m-d81", Seller: sa, PriceIn: 500_000, PriceOut: 1_000_000})   // 综合 0.625 元 = 5 折
	b := w.listing(listingSpec{Model: "m-d81", Seller: sb, PriceIn: 1_000_000, PriceOut: 2_000_000}) // 10 折
	w.fe.add("m-d81", a, "ok")
	w.fe.add("m-d81", b, "ok")
	// 24 小时成功率：B 更高 → 稳定优先总选 B
	w.exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, sample_n) VALUES ($1,$3,900000,100,50),($2,$3,990000,500,50)`,
		a.ID, b.ID, enum.Window24h)
	w.g.snaps.Invalidate()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	h := bearer(secret)
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-d81", nil), h) }
	expect := func(want, label string) {
		t.Helper()
		for i := 0; i < 4; i++ {
			if r := call(); r.Status != 200 || w.listingOf(r) != want {
				t.Fatalf("%s: %d %s %s", label, r.Status, w.listingOf(r), r.Body)
			}
		}
	}

	stable := apikey.SortStable
	w.setKeyPrefs(kid, apikey.RoutePrefs{Sort: &stable})
	expect(b.Short, "stable")

	// 账号级折扣上限 test 最高 5 折 → B 被排除，只剩 A（Key 级没设折扣上限，沿用账号级）
	r := w.console("PUT", "/api/console/buy/routing", map[string]any{"vendor_caps": map[string]int64{"test": 500_000}}, ck, csrf)
	if r.Status != 200 {
		t.Fatalf("put vendor caps: %d %s", r.Status, r.Body)
	}
	var v RoutingDTO
	_ = json.Unmarshal([]byte(r.Body), &v)
	if v.Prefs.VendorCaps["test"] != 500_000 {
		t.Fatalf("vendor caps view: %s", r.Body)
	}
	found := false
	for _, x := range v.Vendors {
		found = found || x.Vendor == "test" && x.Models >= 1 && x.RefModels >= 1
	}
	if !found {
		t.Fatalf("vendors: %s", r.Body)
	}
	expect(a.Short, "vendor cap 5")

	// 4.5 折：都超 → 503 写明折扣上限
	w.console("PUT", "/api/console/buy/routing", map[string]any{"vendor_caps": map[string]int64{"test": 450_000}}, ck, csrf)
	if r := call(); r.Status != 503 || !strings.Contains(r.Body, "折扣上限") || !strings.Contains(r.Body, "4.5 折") {
		t.Fatalf("vendor cap 4.5: %d %s", r.Status, r.Body)
	}
	// Key 级空对象 = 不限，覆盖账号级
	empty := map[string]int64{}
	w.setKeyPrefs(kid, apikey.RoutePrefs{Sort: &stable, VendorCaps: &empty})
	expect(b.Short, "key overrides vendor cap")

	// 自定义路由里超折扣上限的挂牌跳过（prefOK）
	w.setKeyPrefs(kid, apikey.RoutePrefs{})
	w.setRoutes(kid, "m-d81", "none", rt{b, 1, 100})
	if r := call(); r.Status != 503 {
		t.Fatalf("custom route over cap must be skipped: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE api_keys SET custom_routes = NULL WHERE id = $1`, kid)

	// 没有官方参考价的模型不受折扣上限限制
	w.exec(`UPDATE models_catalog SET ref_price_in = 0 WHERE model_code = 'm-d81'`)
	w.g.snaps.Invalidate()
	if r := call(); r.Status != 200 {
		t.Fatalf("no ref price: %d %s", r.Status, r.Body)
	}

	// 校验：比例越界、不是 0.5 折的整数倍、目录里没有的厂商 → 400；10 折 = 不限不存；null 清除
	for _, bad := range []map[string]any{
		{"vendor_caps": map[string]int64{"test": 50_000}},
		{"vendor_caps": map[string]int64{"test": 1_050_000}},
		{"vendor_caps": map[string]int64{"test": 520_000}},
		{"vendor_caps": map[string]int64{"nope": 500_000}},
		{"vendor_caps": []int{1}},
	} {
		if r := w.console("PUT", "/api/console/buy/routing", bad, ck, csrf); r.Status != 400 {
			t.Fatalf("bad %v accepted: %d %s", bad, r.Status, r.Body)
		}
	}
	r = w.console("PUT", "/api/console/buy/routing", map[string]any{"vendor_caps": map[string]int64{"test": 1_000_000}, "sort": "stable"}, ck, csrf)
	v = RoutingDTO{}
	_ = json.Unmarshal([]byte(r.Body), &v)
	if r.Status != 200 || v.Prefs.VendorCaps == nil || len(v.Prefs.VendorCaps) != 0 || v.Prefs.Sort == nil || *v.Prefs.Sort != "stable" {
		t.Fatalf("10 折: %d %s", r.Status, r.Body)
	}
	r = w.console("PUT", "/api/console/buy/routing", map[string]any{"vendor_caps": nil}, ck, csrf)
	v = RoutingDTO{}
	_ = json.Unmarshal([]byte(r.Body), &v)
	if r.Status != 200 || v.Prefs.VendorCaps != nil {
		t.Fatalf("clear: %d %s", r.Status, r.Body)
	}
}
