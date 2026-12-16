package asset_test

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminListingOwnership(t *testing.T) {
	k := newKit(t)
	ops := k.Staff(enum.RoleOperator)
	third, self := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	k.Exec(`UPDATE seller_profiles SET is_self_operated=true WHERE user_id=$1`, self.ID)
	for host, sid := range map[string]int64{"third.example.com": third.ID, "self.example.com": self.ID} {
		f := k.Listing(sid, host, "gpt-4o", enum.ListingPendingReview, 12_000_000, 48_000_000, k.Clock.Now())
		k.Exec(`INSERT INTO listing_reviews (id,listing_id,type,status,submitted_at) VALUES ($1,$2,$3,$4,$5)`, ids.New(), f.ListingID, enum.ReviewNew, enum.ReviewPending, k.Clock.Now())
	}
	for _, path := range []string{"/api/admin/listings?model=gpt-4o", "/api/admin/reviews?model=gpt-4o"} {
		for _, owner := range []string{"self", "third"} {
			r := ops.Do("GET", path+"&source=relay&ownership="+owner, nil)
			var out struct {
				Total int `json:"total"`
				Items []struct {
					Seller struct {
						Self *bool `json:"self_operated"`
					} `json:"seller"`
				} `json:"items"`
			}
			r.Decode(t, &out)
			if r.Status != 200 || out.Total != 1 || len(out.Items) != 1 || out.Items[0].Seller.Self == nil || *out.Items[0].Seller.Self != (owner == "self") {
				t.Fatalf("%s %s: %s", path, owner, r.Body)
			}
		}
		if r := ops.Do("GET", path+"&ownership=relay", nil); r.Status != 400 {
			t.Fatalf("accepted source as ownership %s", r.Body)
		}
	}
}
