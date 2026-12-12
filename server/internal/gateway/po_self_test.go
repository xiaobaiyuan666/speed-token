package gateway

import "testing"

// 平台采购挂牌的主体是平台内部卖家、资产是供应商的：供应商本人不能指定调用，也不会被智能路由选中（方案 12.3：
// 否则供应商可以用赠送余额买回自己的产能，把赠送余额换成平台付的采购款）。
func TestSupplierCannotBuyOwnPOListing(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-po"})
	supplier, secret, _ := w.buyerKey(rich, keySpec{})
	platform := w.user()
	po := w.listing(listingSpec{Model: "m-po", Seller: platform, SelfOp: true, AssetOwner: supplier})
	w.fe.add("m-po", po, "ok")
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-po@"+po.Short, nil), bearer(secret)); r.Status != 403 || r.code() != "self_listing_not_allowed" {
		t.Fatalf("pinned own PO listing: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-po", nil), bearer(secret)); r.Status != 503 || r.code() != "no_available_channel" {
		t.Fatalf("smart route to own PO listing: %d %s", r.Status, r.Body)
	}
	// 其他买家照常能买
	_, other, _ := w.buyerKey(rich, keySpec{})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-po@"+po.Short, nil), bearer(other)); r.Status != 200 {
		t.Fatalf("other buyer: %d %s", r.Status, r.Body)
	}
}
