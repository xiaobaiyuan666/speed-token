package gateway

import (
	"testing"

	"speedtoken/server/internal/platform/ids"
)

// 「排除卖家」按路由卖家排除，覆盖同一卖家全部上游平台的全部分组。
// 卖家 S 有两个上游平台、各一个分组资产、各一个挂牌（g1、g2），另一卖家 O 一个挂牌；
// 买家按 g1 的短码排除卖家 S 后，g1、g2 都不进候选，只走 O；再排除 O 时 503 写明「排除卖家」。
func TestExcludeSellerCoversAllPlatformGroups(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-grp", MaxOutput: 4096})
	s, o := w.user(), w.user()
	g1 := w.listing(listingSpec{Model: "m-grp", Seller: s, PriceIn: 1_000_000, PriceOut: 2_000_000})
	g2 := w.listing(listingSpec{Model: "m-grp", Seller: s, PriceIn: 1_100_000, PriceOut: 2_200_000})
	other := w.listing(listingSpec{Model: "m-grp", Seller: o, PriceIn: 5_000_000, PriceOut: 9_000_000})
	for i, l := range []testListing{g1, g2} {
		plat := ids.New()
		host := []string{"up-a.example.com", "up-b.example.com"}[i]
		w.exec(`INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, recharge_fx_ppm, markup_ppm)
			VALUES ($1, $2, $3, 'https://' || $4, $4, 7200000, 100000)`, plat, s, "plat-"+host[:4], host)
		w.exec(`UPDATE assets SET platform_id = $2, group_name = $3 FROM listings l WHERE l.asset_id = assets.id AND l.id = $1`,
			l.ID, plat, []string{"grp-max", "grp-pro"}[i])
	}
	w.g.snaps.Invalidate()
	for _, l := range []testListing{g1, g2, other} {
		w.fe.add("m-grp", l, "ok")
	}
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-grp", nil), bearer(secret)) }

	// 未排除时同一卖家的两个分组都能被选中
	seen := map[string]bool{}
	for i := 0; i < 24 && !(seen[g1.Short] && seen[g2.Short]); i++ {
		r := call()
		if r.Status != 200 {
			t.Fatalf("baseline: %d %s", r.Status, r.Body)
		}
		seen[w.listingOf(r)] = true
	}
	if !seen[g1.Short] && !seen[g2.Short] {
		t.Fatalf("baseline never routed to seller S: %v", seen)
	}

	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{g1.Short}}, ck, csrf); r.Status != 200 {
		t.Fatalf("put exclude: %d %s", r.Status, r.Body)
	}
	for i := 0; i < 12; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != other.Short {
			t.Fatalf("exclude S (group 1 short): %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
	}
	// 排除名单里换成 g2 的短码（同一卖家）效果相同；再加上 O 时没有候选
	w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{g2.Short}}, ck, csrf)
	for i := 0; i < 8; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != other.Short {
			t.Fatalf("exclude S (group 2 short): %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
	}
	w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{g2.Short, other.Short}}, ck, csrf)
	if r := call(); r.Status != 503 {
		t.Fatalf("exclude all: %d %s", r.Status, r.Body)
	}
}
