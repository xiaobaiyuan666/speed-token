package review_test

import (
	"strings"
	"testing"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review"
)

// 卖家审核记录、挂牌驳回原因、管理端单条审核单 / 挂牌 / 资产。
func TestSellerReviewsAndRejectReason(t *testing.T) {
	k := testkit.New(t, asset.Register, review.Register, pricing.Register)
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	s := k.Seller(enum.KYCEnterprise)
	other := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "rr.example.com", "gpt-4o", enum.ListingPendingReview, 10_000_000, 40_000_000, k.Clock.Now())
	rv := ids.New()
	k.Exec(`INSERT INTO listing_reviews (id, listing_id, type, status) VALUES ($1, $2, $3, $4)`, rv, f.ListingID, enum.ReviewNew, enum.ReviewPending)
	ops := k.Staff(enum.RoleOperator)
	rvID := ids.Format(ids.ListingReview, rv)
	if r := ops.Do("GET", "/api/admin/reviews/"+rvID, nil); r.Status != 200 || r.M(t)["id"] != rvID || r.M(t)["status"] != "pending" {
		t.Fatalf("admin get review %d %s", r.Status, r.Body)
	}
	if r := ops.Do("GET", "/api/admin/reviews/"+ids.Format(ids.ListingReview, ids.New()), nil); r.Status != 404 {
		t.Fatalf("missing review %d", r.Status)
	}
	if r := ops.Do("POST", "/api/admin/reviews/"+rvID+"/reject", map[string]any{"opinion": "价格异常"}); r.Status != 200 {
		t.Fatalf("reject %d %s", r.Status, r.Body)
	}
	aid := ids.Format(ids.Asset, f.AssetID)
	r := s.Do("GET", "/api/console/sell/assets/"+aid+"/reviews", nil)
	if r.Status != 200 {
		t.Fatalf("seller reviews %d %s", r.Status, r.Body)
	}
	items := r.M(t)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items %s", r.Body)
	}
	it := items[0].(map[string]any)
	if it["status"] != "rejected" || it["opinion"] != "价格异常" || it["decided_by"] != "operator" || it["model_code"] != "gpt-4o" {
		t.Fatalf("item %v", it)
	}
	if b := string(r.Body); strings.Contains(b, "risk_tags") || strings.Contains(b, "reviewer_id") || strings.Contains(b, "stf_") {
		t.Fatalf("seller view leaks reviewer: %s", r.Body)
	}
	if r := other.Do("GET", "/api/console/sell/assets/"+aid+"/reviews", nil); r.Status != 404 {
		t.Fatalf("other seller %d", r.Status)
	}
	// 挂牌 DTO 带驳回原因（人工驳回 → 审核意见）
	lid := ids.Format(ids.Listing, f.ListingID)
	r = ops.Do("GET", "/api/admin/listings/"+lid, nil)
	if r.Status != 200 {
		t.Fatalf("admin listing %d %s", r.Status, r.Body)
	}
	m := r.M(t)
	if m["status"] != "rejected" || m["reject_reason"] != "价格异常" || m["reject_source"] != "review" || m["base_host"] == nil || m["seller"] == nil {
		t.Fatalf("listing %v", m)
	}
	if r := ops.Do("GET", "/api/admin/assets/"+aid, nil); r.Status != 200 || r.M(t)["id"] != aid {
		t.Fatalf("admin asset %d %s", r.Status, r.Body)
	}
	if r := ops.Do("GET", "/api/admin/listings/"+ids.Format(ids.Listing, ids.New()), nil); r.Status != 404 {
		t.Fatalf("missing listing %d", r.Status)
	}
	// 验真未通过且没有人工意见：原因来自验真报告
	g := k.Listing(s.ID, "rv.example.com", "gpt-4o", enum.ListingRejected, 10_000_000, 40_000_000, k.Clock.Now())
	k.Exec(`INSERT INTO verification_reports (id, listing_id, trigger, state, scope, verdict, error_code, finished_at) VALUES ($1, $2, 1, 3, 1, 2, 'model_not_found', now())`,
		ids.New(), g.ListingID)
	r = ops.Do("GET", "/api/admin/listings/"+ids.Format(ids.Listing, g.ListingID), nil)
	if m := r.M(t); m["reject_source"] != "verification" || !strings.HasPrefix(m["reject_reason"].(string), "验真未通过：") {
		t.Fatalf("verification reason %v", m)
	}
	// 在售挂牌没有驳回原因
	h := k.Listing(s.ID, "rl.example.com", "gpt-4o", enum.ListingListed, 10_000_000, 40_000_000, k.Clock.Now())
	r = ops.Do("GET", "/api/admin/listings/"+ids.Format(ids.Listing, h.ListingID), nil)
	if m := r.M(t); m["reject_reason"] != nil || m["reject_source"] != nil {
		t.Fatalf("listed listing has no reject reason: %v", m)
	}
}
