package pricing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// LoadUpstreamCost 读平台挂牌的成本输入并算目标价；SuggestedInput 的缓存与降价规则；SubmitChange 的发起方与审计形状。
func TestUpstreamCostAndSubmit(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.PlatformFee(6_000, 6_000, k.Clock.Now().Add(-time.Hour))
	k.Model("claude-opus-5-5", "Anthropic", 108_000_000, 540_000_000)
	k.Exec(`UPDATE models_catalog SET cost_basis_usd_in = 15000000, cost_basis_usd_out = 75000000, cost_basis_source = 'x', cost_basis_date = '2026-11-20'
		WHERE model_code = 'claude-opus-5-5'`)
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "relay.example.com", "claude-opus-5-5", enum.ListingListed, 30_000_000, 150_000_000, now.Add(-time.Hour))

	// 不是平台资产：ErrNotUpstream
	if _, err := pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now); !errors.Is(err, pricing.ErrNotUpstream) {
		t.Fatalf("not upstream: %v", err)
	}
	if _, err := pricing.LoadUpstreamCostsByAsset(ctx, k.D.DB, f.AssetID, now); !errors.Is(err, pricing.ErrNotUpstream) {
		t.Fatalf("asset not upstream: %v", err)
	}
	pid := ids.New()
	k.Exec(`INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, recharge_fx_ppm, markup_ppm) VALUES ($1, $2, 'DemoCloud', 'https://relay.example.com', 'relay.example.com', 1000000, 100000)`,
		pid, seller.ID)
	k.Exec(`UPDATE assets SET platform_id = $2, group_name = 'Max', cost_mult_ppm = 1300000, cost_source = 2 WHERE id = $1`, f.AssetID, pid)

	u, err := pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
	if err != nil {
		t.Fatal(err)
	}
	// 方案 3.6.3 算例：Max 1.3 → 21.5795 / 107.8974
	if u.PlatformID != pid || u.FeePPM != 6_000 || !u.TargetOK || u.Target.Prices.In != 21_579_500 || u.Target.Prices.Out != 107_897_400 ||
		u.Target.CacheKnown || !u.Follow || u.RuleEnabled || u.Current == nil || u.Scheduled != nil || !u.BelowFloor { // 低于下限 21.6（方案示例同样标 below_floor）
		t.Fatalf("upstream cost %+v", u)
	}
	// 分组级加价（2026-11-24）：分组单独设 30% 时按分组的算，清掉回到平台的 10%
	k.Exec(`UPDATE assets SET cost_markup_ppm = 300000 WHERE id = $1`, f.AssetID)
	if g, _ := pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now); g.MarkupPPM != 300_000 || g.Target.Prices.In <= u.Target.Prices.In {
		t.Fatalf("group markup %d %d", g.MarkupPPM, g.Target.Prices.In)
	} else if want, _ := upcost.TargetPrice(19_500_000, 300_000, 6_000); g.Target.Prices.In != want {
		t.Fatalf("group markup target %d want %d", g.Target.Prices.In, want)
	}
	k.Exec(`UPDATE assets SET cost_markup_ppm = NULL WHERE id = $1`, f.AssetID)
	// 当前版本支持缓存（缓存价 = 30）而缓存成本未知：沿用当前缓存价与 cache_supported（输入、输出都下降时再取 min，仍是 30）
	in, ok := pricing.SuggestedInput(u)
	if !ok || in.In != 21_579_500 || *in.CacheRead != 30_000_000 || *in.CacheWrite != 30_000_000 || !*in.CacheSupported {
		t.Fatalf("suggested %+v %v %v", in, *in.CacheRead, *in.CacheSupported)
	}
	// 涨价（倍率 2.0）：缓存未知时沿用当前缓存价，不夹
	k.Exec(`UPDATE assets SET cost_mult_ppm = 2000000 WHERE id = $1`, f.AssetID)
	u, _ = pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
	in, _ = pricing.SuggestedInput(u)
	if in.In <= 30_000_000 || *in.CacheRead != 30_000_000 {
		t.Fatalf("raise %+v", in)
	}
	// 目标价超过限价上限：按上限并标 capped（倍率 6 → 输入成本 90 元，目标约 99.6 元 < 108；倍率 7 → 超）
	k.Exec(`UPDATE assets SET cost_mult_ppm = 7000000 WHERE id = $1`, f.AssetID)
	u, _ = pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
	if !u.TargetOK || u.Target.Prices.In != 108_000_000 || len(u.Target.Capped) != 2 {
		t.Fatalf("capped %+v", u.Target)
	}
	// 倍率未知：TargetOK = false，SuggestedInput 返回 false
	k.Exec(`UPDATE assets SET cost_mult_ppm = NULL WHERE id = $1`, f.AssetID)
	u, _ = pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
	if u.TargetOK {
		t.Fatal("unknown mult")
	}
	if _, ok := pricing.SuggestedInput(u); ok {
		t.Fatal("suggest with unknown cost")
	}
	// Recompute：改了加价后重算
	k.Exec(`UPDATE assets SET cost_mult_ppm = 1300000 WHERE id = $1`, f.AssetID)
	u, _ = pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
	u.MarkupPPM = 0
	u.Recompute()
	if want, _ := upcost.TargetPrice(19_500_000, 0, 6_000); u.Target.Prices.In != want {
		t.Fatalf("recompute %d", u.Target.Prices.In)
	}

	// SubmitChange：卖家带上游变动记录 → 审计 After 带 upstream_change_id；系统代提交 → created_by 为空、不写 price_change 审计
	in, _ = pricing.SuggestedInput(func() *pricing.UpstreamCost {
		u, _ := pricing.LoadUpstreamCost(ctx, k.D.DB, f.ListingID, now)
		return u
	}())
	ucc := ids.New()
	err = db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		_, err := pricing.SubmitChange(ctx, tx, k.D, f.ListingID, pricing.SubmitBy{Seller: seller.ID, UpstreamChangeID: ucc}, in, now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change' AND after->>'upstream_change_id' = $1 AND after->'version'->>'id' LIKE 'prc_%'`,
		ids.Format(ids.UpstreamCostChange, ucc)); n != 1 {
		t.Fatalf("seller audit %d", n)
	}
	// 别的卖家：404
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		_, err := pricing.SubmitChange(ctx, tx, k.D, f.ListingID, pricing.SubmitBy{Seller: ids.New(), System: true}, in, now)
		return err
	}); err == nil {
		t.Fatal("other seller must fail")
	}
	k.Clock.Advance(2 * time.Minute)
	in2 := in
	in2.In -= 100
	var res pricing.ChangeResult
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		var err error
		res, err = pricing.SubmitChange(ctx, tx, k.D, f.ListingID, pricing.SubmitBy{Seller: seller.ID, System: true}, in2, k.Clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pidN, _ := ids.Parse(ids.ListingPrice, res.Version.ID)
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE id = $1 AND created_by IS NULL`, pidN); n != 1 || res.ChangesLeft != 1 {
		t.Fatalf("system submit created_by %d left %d", n, res.ChangesLeft)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatalf("system submit must not write price_change audit: %d", n)
	}
	// 普通改价（不带变动记录）：审计形状不变（After 就是版本）
	k.Clock.Advance(2 * time.Minute)
	in3 := in2
	in3.In -= 100
	if err := db.InTx(ctx, k.D.DB, func(tx pgx.Tx) error {
		_, err := pricing.SubmitChange(ctx, tx, k.D, f.ListingID, pricing.SubmitBy{Seller: seller.ID}, in3, k.Clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change' AND object_id = $1 AND after->>'id' LIKE 'prc_%' AND after->'upstream_change_id' IS NULL`,
		ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatalf("plain audit shape %d", n)
	}
}
