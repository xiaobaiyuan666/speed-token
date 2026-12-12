package asset_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// （实施细则 2.5）：只读接口地址拼接；upstream_cost 暂停 / 恢复只动自己的原因；卖家可自己恢复 upstream_cost 暂停。
func TestUpstreamAccessPauseResume(t *testing.T) {
	for _, c := range []struct {
		base, path, want string
		con              bool
	}{
		{"https://h.example.com/v1", "/v1/sub2api/billing", "https://h.example.com/v1/sub2api/billing", false},
		{"https://h.example.com", "/v1/usage", "https://h.example.com/v1/usage", false},
		{"https://h.example.com:8443/api/openai/v1", "/v1/usage", "https://h.example.com:8443/v1/usage", true},
		{"ftp://h.example.com", "/v1/usage", "", false},
	} {
		if u, con := asset.UpstreamReadURL(c.base, c.path); u != c.want || con != c.con {
			t.Fatalf("%s → %s %v", c.base, u, con)
		}
	}

	k := testkit.New(t, asset.Register)
	ctx := context.Background()
	k.Model("uc-model", "Vendor", 2_000_000, 8_000_000)
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "uc.example.com", "uc-model", enum.ListingListed, 1_000_000, 4_000_000, now)
	tx := func(fn func(pgx.Tx) (bool, error)) bool {
		var ok bool
		if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
			var err error
			ok, err = fn(tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !tx(func(q pgx.Tx) (bool, error) {
		return asset.PauseUpstreamCost(ctx, q, f.ListingID, "上游成本高于净收入", now)
	}) {
		t.Fatal("pause")
	}
	if n := k.Count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND pause_reason = 'upstream_cost' AND paused_by = $3`,
		f.ListingID, enum.ListingPaused, enum.PausedBySystem); n != 1 {
		t.Fatal("paused row")
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.system_pause' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatal("pause audit")
	}
	// 已暂停：再暂停不动
	if tx(func(q pgx.Tx) (bool, error) { return asset.PauseUpstreamCost(ctx, q, f.ListingID, "x", now) }) {
		t.Fatal("double pause")
	}
	// 卖家手动恢复：放行（建恢复检测任务）
	if r := seller.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID)+"/resume", nil); r.Status != 200 && r.Status != 202 {
		t.Fatalf("seller resume %d %s", r.Status, r.Body)
	}
	if !tx(func(q pgx.Tx) (bool, error) { return asset.ResumeUpstreamCost(ctx, q, f.ListingID, now) }) {
		t.Fatal("resume")
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.system_resume' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatal("resume audit")
	}
	// 其他原因的暂停：不恢复
	k.Exec(`UPDATE listings SET status = $2, pause_reason = 'seller', paused_by = 1 WHERE id = $1`, f.ListingID, enum.ListingPaused)
	if tx(func(q pgx.Tx) (bool, error) { return asset.ResumeUpstreamCost(ctx, q, f.ListingID, now) }) {
		t.Fatal("must not resume other reason")
	}
}
