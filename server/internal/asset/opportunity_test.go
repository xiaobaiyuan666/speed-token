package asset_test

import (
	"testing"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
)

// 市场机会走 PATCH，更新或新增选中模型时，不应覆盖、丢弃或连带提交其他草稿。
func TestOpportunityPreservesDrafts(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, devHost(t, fakeUpstream(t, "sk-local-demo")), "sk-local-demo")
	path := "/api/console/sell/assets/" + p.AssetID
	save := func(method, model string, rpm int) map[string]asset.ListingDTO {
		t.Helper()
		r := s.Do(method, path+"/listings", map[string]any{"listings": []any{
			map[string]any{"model_code": model, "upstream_model": model, "price_in_micros_per_m": 12_600_000,
				"price_out_micros_per_m": 50_400_000, "rpm_limit": rpm}}})
		if r.Status != 200 {
			t.Fatalf("%s %d %s", method, r.Status, r.Body)
		}
		var detail asset.AssetDTO
		r.Decode(t, &detail)
		out := map[string]asset.ListingDTO{}
		for _, l := range detail.Listings {
			out[l.ModelCode] = l
		}
		return out
	}
	first := save("PUT", "gpt-4o", 39)["gpt-4o"]
	next := save("PATCH", "claude-sonnet-4", 47)
	last := save("PATCH", "claude-sonnet-4", 48)
	for _, drafts := range []map[string]asset.ListingDTO{next, last} {
		if len(drafts) != 2 || drafts["gpt-4o"].ID != first.ID || drafts["gpt-4o"].RPMLimit != 39 {
			t.Fatalf("误改未选草稿 %+v", drafts)
		}
	}
	id := last["claude-sonnet-4"].ID
	if id != next["claude-sonnet-4"].ID || last["claude-sonnet-4"].RPMLimit != 48 {
		t.Fatal(last)
	}
	r := s.Do("POST", path+"/submit", map[string]any{"accept_terms": true, "terms_version": "v1", "listing_ids": []string{id}})
	if r.Status != 200 || k.Count(`SELECT count(*) FROM listings WHERE id=$1 AND status=$2`, lid(t, first.ID), enum.ListingDraft) != 1 ||
		k.Count(`SELECT count(*) FROM listings WHERE id=$1 AND status=$2`, lid(t, id), enum.ListingVerifying) != 1 ||
		k.Count(`SELECT count(*) FROM listing_reviews`) != 1 {
		t.Fatalf("提交范围错误 %d %s", r.Status, r.Body)
	}
}
