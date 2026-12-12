package asset_test

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 在售挂牌下架时通知近 7 天调用过它的买家（不含卖家本人、超过 7 天的）；已下架的再操作不重复发。
func TestDelistNotifiesRecentBuyers(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(s.ID, "dn.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	recent, old := k.User(), k.User()
	call := func(uid int64, at time.Time) {
		k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, request_time, source)
			VALUES ($1, $2, $3, $4, $5, 'gpt-4o', 1, 1, 1, $6, 1)`, ids.New(), "req_"+ids.Encode(ids.New()), uid, s.ID, f.ListingID, at)
	}
	call(recent.ID, now.Add(-24*time.Hour))
	call(old.ID, now.Add(-8*24*time.Hour))
	call(s.ID, now.Add(-time.Hour))
	if r := s.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID)+"/delist", nil); r.Status != 200 {
		t.Fatalf("delist %d %s", r.Status, r.Body)
	}
	q := `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 77 AND target = '/hall/gpt-4o'`
	if k.Count(q, recent.ID) != 1 || k.Count(q, old.ID) != 0 || k.Count(q, s.ID) != 0 {
		t.Fatalf("recipients recent=%d old=%d seller=%d", k.Count(q, recent.ID), k.Count(q, old.ID), k.Count(q, s.ID))
	}
}
