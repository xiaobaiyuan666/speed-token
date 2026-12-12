package pricing_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// （内置规则，没有开关）：自动调价规则——跟前一日收盘的市场最低价（不含自己）、每天最多一次、
// 系统代提交写审计与站内信；低于限价下限照常代调、进低价观察期；不再按「7 天内已代调 3 次」转卖家确认。
func TestAutoPriceRule(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("m-auto", "测试厂商", 2_000_000, 8_000_000)
	a := k.Seller(enum.KYCEnterprise)
	b := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	fa := k.Listing(a.ID, "a.auto.example.com", "m-auto", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-48*time.Hour))
	k.Listing(b.ID, "b.auto.example.com", "m-auto", enum.ListingListed, 1_500_000, 6_000_000, now.Add(-48*time.Hour))
	lid := ids.Format(ids.Listing, fa.ListingID)
	path := "/api/console/sell/listings/" + lid + "/price-rule"

	// 校验：底价高于限价上限、比例超范围、别人的挂牌
	if r := a.Do("PUT", path, map[string]any{"mode": "market", "ratio_ppm": 10_000, "floor_in_micros_per_m": 2_100_000, "floor_out_micros_per_m": 4_000_000}); r.Status != 400 {
		t.Fatalf("floor above cap %d %s", r.Status, r.Body)
	}
	if r := a.Do("PUT", path, map[string]any{"mode": "guide", "ratio_ppm": 100_000, "floor_in_micros_per_m": 1_000_000, "floor_out_micros_per_m": 4_000_000}); r.Status != 400 {
		t.Fatalf("guide ratio %d", r.Status)
	}
	if r := b.Do("PUT", path, map[string]any{"mode": "market", "ratio_ppm": 10_000, "floor_in_micros_per_m": 1_000_000, "floor_out_micros_per_m": 4_000_000}); r.Status != 404 {
		t.Fatalf("other seller %d", r.Status)
	}
	if r := a.Do("PUT", path, map[string]any{"mode": "market", "ratio_ppm": 10_000, "floor_in_micros_per_m": 1_000_000, "floor_out_micros_per_m": 4_000_000}); r.Status != 200 {
		t.Fatalf("put rule %d %s", r.Status, r.Body)
	}
	if r := a.Do("GET", "/api/console/sell/assets/"+ids.Format(ids.Asset, fa.AssetID)+"/price-rules", nil); r.Status != 200 || len(r.M(t)["rules"].([]any)) != 1 {
		t.Fatalf("list rules %d %s", r.Status, r.Body)
	}

	// 跟市场最低价减 1%：1.5 × 0.99 = 1.485、6 × 0.99 = 5.94
	if err := pricing.RunAutoRules(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	var in, out int64
	var createdBy *int64
	if err := k.D.DB.QueryRow(ctx, `SELECT price_in, price_out, created_by FROM listing_prices WHERE listing_id = $1 AND change_kind = 1 AND canceled_at IS NULL`,
		fa.ListingID).Scan(&in, &out, &createdBy); err != nil {
		t.Fatal(err)
	}
	if in != 1_485_000 || out != 5_940_000 || createdBy != nil {
		t.Fatalf("auto price %d %d %v", in, out, createdBy)
	}
	if n := k.Count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing_price.auto_adjust' AND outcome = 1 AND object_id = $1`, lid); n != 1 {
		t.Fatalf("auto_actions %d", n)
	}
	var basis []byte
	if err := k.D.DB.QueryRow(ctx, `SELECT auto_basis FROM audit_logs WHERE action = 'listing.price_change' AND auto_rule = 'listing_price.auto_adjust' AND object_id = $1`, lid).
		Scan(&basis); err != nil {
		t.Fatalf("audit: %v", err)
	}
	var bm map[string]any
	_ = json.Unmarshal(basis, &bm)
	if bm["reference_in"].(float64) != 1_500_000 || bm["mode"] != "market" {
		t.Fatalf("basis %s", basis)
	}
	if n := k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '系统已按自动调价规则改价%'`, a.ID); n != 1 {
		t.Fatalf("seller message %d", n)
	}
	// 同一天再跑：不再代调
	_ = pricing.RunAutoRules(ctx, k.D)
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, fa.ListingID); n != 1 {
		t.Fatalf("once a day %d", n)
	}

	// 第二天：市场最低价没变，价格不变
	k.Clock.Advance(24 * time.Hour)
	_ = pricing.RunApplyScheduled(ctx, k.D)
	_ = pricing.RunAutoRules(ctx, k.D)
	if n := k.Count(`SELECT count(*) FROM listing_price_rules WHERE listing_id = $1 AND last_outcome = 2`, fa.ListingID); n != 1 {
		t.Fatal("unchanged outcome")
	}

	// 按指导价 30%：低于限价下限（指导价设低）→ 照常代调（与卖家手动改到下限以下同一口径），进 14 天低价观察期
	k.Exec(`UPDATE models_catalog SET guide_price_in = 1000000, guide_price_out = 4000000 WHERE model_code = 'm-auto'`)
	if r := a.Do("PUT", path, map[string]any{"mode": "guide", "ratio_ppm": 300_000, "floor_in_micros_per_m": 100_000, "floor_out_micros_per_m": 100_000}); r.Status != 200 {
		t.Fatalf("put guide %d %s", r.Status, r.Body)
	}
	k.Clock.Advance(24 * time.Hour)
	_ = pricing.RunAutoRules(ctx, k.D)
	var oc int16
	if err := k.D.DB.QueryRow(ctx, `SELECT last_outcome FROM listing_price_rules WHERE listing_id = $1`, fa.ListingID).Scan(&oc); err != nil {
		t.Fatal(err)
	}
	if oc != pricing.RuleChanged {
		t.Fatalf("below floor must still adjust: %d", oc)
	}
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind > 0`, fa.ListingID); n != 2 {
		t.Fatalf("below floor submitted %d", n)
	}
	var watch *time.Time
	if err := k.D.DB.QueryRow(ctx, `SELECT low_price_watch_until FROM listings WHERE id = $1`, fa.ListingID).Scan(&watch); err != nil {
		t.Fatal(err)
	}
	if watch == nil || watch.Before(k.Clock.Now().Add(13*24*time.Hour)) {
		t.Fatalf("below floor goes into the 14-day low price watch: %v", watch)
	}

	// 不再按「7 天内已代调 3 次」转卖家确认——第 4 次照常代调（每天最多一次、受每日改价次数与卖家底价约束）
	if r := a.Do("PUT", path, map[string]any{"mode": "guide", "ratio_ppm": 900_000, "floor_in_micros_per_m": 100_000, "floor_out_micros_per_m": 100_000}); r.Status != 200 {
		t.Fatal("put guide 90%")
	}
	k.Clock.Advance(24 * time.Hour)
	_ = pricing.RunAutoRules(ctx, k.D)
	if err := k.D.DB.QueryRow(ctx, `SELECT last_outcome FROM listing_price_rules WHERE listing_id = $1`, fa.ListingID).Scan(&oc); err != nil || oc != pricing.RuleChanged {
		t.Fatalf("no 7-day repeat gate: %d %v", oc, err)
	}
	// 删除规则
	if r := a.Do("DELETE", path, nil); r.Status != 200 {
		t.Fatalf("delete %d", r.Status)
	}
}

// 审查修复：还在公示的涨价（系统上次代调的、卖家自己挂的）不会被第二天的代调作废重排，涨价能如期生效。
func TestAutoPriceRuleKeepsPendingRaise(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("m-raise", "测试厂商", 2_000_000, 8_000_000)
	k.Exec(`UPDATE models_catalog SET guide_price_in = 1000000, guide_price_out = 4000000 WHERE model_code = 'm-raise'`)
	k.Setting("price_raise_notice_hours", "48") // 公示期长于一天：第二天执行时上次的涨价还没生效
	a := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	fa := k.Listing(a.ID, "a.raise.example.com", "m-raise", enum.ListingListed, 1_000_000, 4_000_000, now.Add(-48*time.Hour))
	lid := ids.Format(ids.Listing, fa.ListingID)
	if r := a.Do("PUT", "/api/console/sell/listings/"+lid+"/price-rule", map[string]any{"mode": "guide", "ratio_ppm": 1_200_000,
		"floor_in_micros_per_m": 500_000, "floor_out_micros_per_m": 2_000_000}); r.Status != 200 {
		t.Fatalf("put rule %d %s", r.Status, r.Body)
	}
	pending := func() (n, canceled int) {
		return k.Count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2`, fa.ListingID, k.Clock.Now()),
			k.Count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND canceled_at IS NOT NULL`, fa.ListingID)
	}
	outcome := func() (int16, string) {
		var oc int16
		var note string
		if err := k.D.DB.QueryRow(ctx, `SELECT last_outcome, last_note FROM listing_price_rules WHERE listing_id = $1`, fa.ListingID).Scan(&oc, &note); err != nil {
			t.Fatal(err)
		}
		return oc, note
	}
	if err := pricing.RunAutoRules(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if n, c := pending(); n != 1 || c != 0 {
		t.Fatalf("day1 raise scheduled %d canceled %d", n, c)
	}
	// 第二天：指导价略变（目标价和公示中的不一样），涨价还没生效 → 不再提交、不作废
	k.Exec(`UPDATE models_catalog SET guide_price_in = 1050000, guide_price_out = 4200000 WHERE model_code = 'm-raise'`)
	k.Clock.Advance(24 * time.Hour)
	_ = pricing.RunApplyScheduled(ctx, k.D)
	_ = pricing.RunAutoRules(ctx, k.D)
	if n, c := pending(); n != 1 || c != 0 {
		t.Fatalf("day2 must keep pending raise: pending %d canceled %d", n, c)
	}
	if oc, note := outcome(); oc != pricing.RuleUnchanged || note == "" {
		t.Fatalf("day2 outcome %d %s", oc, note)
	}
	if n := k.Count(`SELECT count(*) FROM auto_actions WHERE rule = 'listing_price.auto_adjust' AND outcome = 1 AND object_id = $1`, lid); n != 1 {
		t.Fatalf("no extra auto action %d", n)
	}
	// 涨价到点生效
	k.Clock.Advance(25 * time.Hour)
	_ = pricing.RunApplyScheduled(ctx, k.D)
	cur, err := pricing.PriceAt(ctx, k.D.DB, fa.ListingID, k.Clock.Now())
	if err != nil || cur.Prices.In != 1_200_000 || cur.Prices.Out != 4_800_000 {
		t.Fatalf("raise effective %v %v", cur, err)
	}
	// 当天的规则已在前面跑过（第 3 天北京日内首次）；卖家自己挂涨价，第二天代调不能把它作废
	_ = pricing.RunAutoRules(ctx, k.D)
	if r := a.Do("POST", "/api/console/sell/listings/"+lid+"/price-changes", map[string]any{"price_in_micros_per_m": 1_600_000, "price_out_micros_per_m": 6_000_000}); r.Status != 200 {
		t.Fatalf("manual raise %d %s", r.Status, r.Body)
	}
	_, c0 := pending()
	k.Clock.Advance(24 * time.Hour)
	_ = pricing.RunAutoRules(ctx, k.D)
	var sin int64
	if err := k.D.DB.QueryRow(ctx, `SELECT price_in FROM listing_prices WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2`, fa.ListingID, k.Clock.Now()).
		Scan(&sin); err != nil || sin != 1_600_000 {
		t.Fatalf("seller's pending raise must stay %d %v", sin, err)
	}
	if _, c := pending(); c != c0 {
		t.Fatalf("seller's pending raise canceled %d -> %d", c0, c)
	}
}

// 批量改价先预览后提交、逐行结果；降到上限。
func TestBatchPriceAndCap(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("m-b1", "测试厂商", 2_000_000, 8_000_000)
	k.Model("m-b2", "测试厂商", 1_000_000, 4_000_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(s.ID, "batch.example.com", "m-b1", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-time.Hour))
	l2, p2 := ids.New(), ids.New()
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, listed_at)
		VALUES ($1, $2, $3, 'm-b2', 'm-b2', 1, 2, 'bt2abc', $4, $5, $6)`, l2, f.AssetID, s.ID, enum.ListingListed, enum.VerifyVerified, now.Add(-time.Hour))
	k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES ($1, $2, 900000, 3600000, 900000, 900000, $3)`,
		p2, l2, now.Add(-time.Hour))
	k.Exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, l2, p2)
	path := "/api/console/sell/assets/" + ids.Format(ids.Asset, f.AssetID) + "/price-batch"

	if r := s.Do("POST", path, map[string]any{"basis": "ref", "ratio_ppm": 50_000}); r.Status != 400 {
		t.Fatalf("ratio range %d", r.Status)
	}
	r := s.Do("POST", path, map[string]any{"basis": "ref", "ratio_ppm": 800_000, "dry_run": true})
	if r.Status != 200 {
		t.Fatalf("dry run %d %s", r.Status, r.Body)
	}
	m := r.M(t)
	rows := m["rows"].([]any)
	if len(rows) != 2 || m["succeeded"].(float64) != 2 {
		t.Fatalf("preview %s", r.Body)
	}
	first := rows[0].(map[string]any)
	if first["target_in_micros_per_m"].(float64) != 1_600_000 || first["effective_at"] == nil || first["changes_left"].(float64) != 3 {
		t.Fatalf("preview row %v", first)
	}
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE change_kind > 0`); n != 0 {
		t.Fatal("dry run must not write")
	}
	// 市场最低价（排除自己）没有：逐行写原因
	r = s.Do("POST", path, map[string]any{"basis": "market", "ratio_ppm": 1_000_000, "dry_run": true})
	if r.Status != 200 || r.M(t)["failed"].(float64) != 2 {
		t.Fatalf("market none %s", r.Body)
	}
	r = s.Do("POST", path, map[string]any{"basis": "ref", "ratio_ppm": 800_000})
	if r.Status != 200 || r.M(t)["succeeded"].(float64) != 2 {
		t.Fatalf("batch %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE change_kind > 0 AND created_by = $1`, s.ID); n != 2 {
		t.Fatalf("batch versions %d", n)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change'`); n != 2 {
		t.Fatalf("batch audit %d", n)
	}

	// 降到上限：限价上限下调到参考价 70%（1.4 / 5.6），超出的两项降到上限
	k.Clock.Advance(2 * time.Minute)
	_ = pricing.RunApplyScheduled(ctx, k.D)
	k.Exec(`UPDATE models_catalog SET cap_ratio_ppm = 700000 WHERE model_code = 'm-b1'`)
	cp := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/price-to-cap"
	r = s.Do("POST", cp, nil)
	if r.Status != 200 {
		t.Fatalf("to cap %d %s", r.Status, r.Body)
	}
	v := r.M(t)["version"].(map[string]any)
	if v["price_in_micros_per_m"].(float64) != 1_400_000 || v["price_out_micros_per_m"].(float64) != 5_600_000 {
		t.Fatalf("to cap version %v", v)
	}
	k.Clock.Advance(2 * time.Minute)
	_ = pricing.RunApplyScheduled(ctx, k.D)
	if r := s.Do("POST", cp, nil); r.Status != 400 {
		t.Fatalf("within cap %d", r.Status)
	}
}
