package gateway

import (
	"encoding/json"
	"testing"

	"speedtoken/server/internal/platform/ids"
)

// markProcured 把挂牌 l 标成平台采购挂牌（补一张最小的采购单与明细，po_item_id 指过去）；src 是供应商同资产的开放挂牌。
func (w *world) markProcured(l, src testListing, supplier int64) {
	w.t.Helper()
	poID, itemID := ids.New(), ids.New()
	w.exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, supplier_type, status, payment_terms, valid_from, valid_to, created_by)
		VALUES ($1, $2, $3, 2, 6, 3, now() - interval '1 day', now() + interval '1 day', 1)`, poID, "PO-"+ids.RandomToken(6), supplier)
	w.exec(`INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm)
		SELECT $1, $2, asset_id, model_code, $3, 100, 100, 100, 100, 100, 100, 100, 100, 1, 1 FROM listings WHERE id = $4`, itemID, poID, src.ID, l.ID)
	w.exec(`UPDATE listings SET po_item_id = $2 WHERE id = $1`, l.ID, itemID)
	w.g.snaps.Invalidate()
}

// 排除卖家只比「路由卖家」——平台采购挂牌归平台自营，不归供应商。
// 排除采购挂牌 = 排除全部自营（平台自有 + 各供应商的采购挂牌），不连带供应商自己的开放挂牌；
// 排除供应商开放挂牌不影响采购挂牌；「用过的卖家」里采购挂牌并到自营那一行，不与供应商并成一行。
func TestExcludeSellerProcuredUsesRouteSeller(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-poex", MaxOutput: 4096})
	supplier, platform := w.user(), w.user()
	open := w.listing(listingSpec{Model: "m-poex", Seller: supplier})
	own := w.listing(listingSpec{Model: "m-poex", Seller: platform, SelfOp: true})
	po := w.listing(listingSpec{Model: "m-poex", Seller: platform, SelfOp: true, AssetOwner: supplier})
	w.markProcured(po, open, supplier)
	for _, l := range []testListing{open, own, po} {
		w.fe.add("m-poex", l, "ok")
	}
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	call := func() resp { return w.do("POST", "/v1/chat/completions", chatBody("m-poex", nil), bearer(secret)) }

	// 排除采购挂牌 → 自营（own、po）都不选，只走供应商的开放挂牌
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{po.Short}}, ck, csrf); r.Status != 200 {
		t.Fatalf("put exclude po: %d %s", r.Status, r.Body)
	}
	for i := 0; i < 8; i++ {
		if r := call(); r.Status != 200 || w.listingOf(r) != open.Short {
			t.Fatalf("exclude po: %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
	}
	// 排除供应商的开放挂牌 → 采购挂牌照常可选（不会因为是同一供应商被连带排除）
	w.console("PUT", "/api/console/buy/routing", map[string]any{"exclude_sellers": []string{open.Short}}, ck, csrf)
	seen := map[string]bool{}
	for i := 0; i < 16; i++ {
		r := call()
		if r.Status != 200 || w.listingOf(r) == open.Short {
			t.Fatalf("exclude open: %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
		seen[w.listingOf(r)] = true
	}
	if !seen[po.Short] {
		t.Fatalf("po listing never routed after excluding supplier's open listing: %v", seen)
	}

	// 放行采购挂牌相当于放行自营。排除另一条自营挂牌后应无可选项。
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"allow_sellers": []string{po.Short}, "exclude_sellers": []string{own.Short}}, ck, csrf); r.Status != 200 {
		t.Fatalf("put allow procured: %d %s", r.Status, r.Body)
	}
	if r := call(); r.Status != 503 {
		t.Fatalf("procured excluded as platform: %d %s", r.Status, r.Body)
	}
	// 放行供应商的普通挂牌不会选到同一供应商的采购挂牌。
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"allow_sellers": []string{open.Short}, "exclude_sellers": nil}, ck, csrf); r.Status != 200 {
		t.Fatalf("put allow supplier: %d %s", r.Status, r.Body)
	}
	if r := call(); r.Status != 200 || w.listingOf(r) != open.Short {
		t.Fatalf("allow supplier: %d %s %s", r.Status, w.listingOf(r), r.Body)
	}

	// 用过的卖家：三条挂牌各有调用 → 两行（供应商一行、自营一行），自营那一行合并 own 与 po
	for _, l := range []testListing{open, own, po} {
		w.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, request_time, source)
			SELECT $1, $2, $3, seller_id, id, model_code, 1, 1, 1, now(), 1 FROM listings WHERE id = $4`, ids.New(), "req_"+ids.Encode(ids.New()), uid, l.ID)
	}
	r := w.console("GET", "/api/console/buy/routing/sellers", nil, ck, csrf)
	var v struct {
		Items []struct {
			Ref          string `json:"ref"`
			DisplayName  string `json:"display_name"`
			Calls        int64  `json:"calls"`
			SelfOperated bool   `json:"self_operated"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.Body), &v); err != nil || r.Status != 200 {
		t.Fatalf("sellers: %d %s", r.Status, r.Body)
	}
	if len(v.Items) != 2 {
		t.Fatalf("want 2 sellers (supplier, self-operated), got %s", r.Body)
	}
	for _, it := range v.Items {
		switch {
		case it.SelfOperated:
			if it.Calls != 2 || it.Ref == open.Short || it.DisplayName == "" {
				t.Fatalf("self-operated row: %+v", it)
			}
		default:
			if it.Ref != open.Short || it.Calls != 1 {
				t.Fatalf("supplier row: %+v", it)
			}
		}
	}
}
