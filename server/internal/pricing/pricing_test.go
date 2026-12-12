package pricing_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

func f64(v float64) *float64 { return &v }

// 算例：A 2.00/8.00、99.5%、400ms；B 1.60/6.40、96%、600ms → 权重 77、68
// （按每个成功应答的期望成本比价：A 3.5 ÷ 0.995、B 2.8 ÷ 0.96，A 的价格分由 0.80 升到 0.829）。
func TestComputeWeightsExample(t *testing.T) {
	w := pricing.Weights{In: 3, Out: 1}
	in := []pricing.WeightInput{
		{ListingID: 1, Composite: float64(w.Composite(2_000_000, 8_000_000)), SR: f64(0.995), TTFTms: f64(400), Samples: 1000},
		{ListingID: 2, Composite: float64(w.Composite(1_600_000, 6_400_000)), SR: f64(0.96), TTFTms: f64(600), Samples: 1000},
	}
	got := pricing.ComputeWeights(in, pricing.WeightParams{MinSamples: 50})
	if got[0].Weight != 77 || got[1].Weight != 68 {
		t.Fatalf("weights %+v", got)
	}
	if got[0].Tier != enum.TierNormal || got[1].Tier != enum.TierNormal {
		t.Fatal("tier")
	}
}

func TestComputeWeightsRules(t *testing.T) {
	p := pricing.WeightParams{MinSamples: 50, MeterWarnPPM: 20_000, EstimatedMaxPPM: 50_000, NewShareCapPPM: 100_000}
	dev := int64(30_000)
	in := []pricing.WeightInput{
		{ListingID: 1, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
		{ListingID: 2, Composite: 100, SR: f64(0.90), TTFTms: f64(400), Samples: 100},                    // 80–95% 降权 × 0.3
		{ListingID: 3, Composite: 100, SR: f64(0.70), TTFTms: f64(400), Samples: 100},                    // < 80% 且样本 ≥ 50 → 兜底层
		{ListingID: 4, Composite: 100, SR: f64(0.70), TTFTms: f64(400), Samples: 10},                     // 样本不足：与基线混合，不进兜底层
		{ListingID: 5, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100, MeterDevPPM: &dev}, // 计量超容差占比降权
		{ListingID: 6, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100, New: true},         // 新挂牌份额上限 10%
	}
	ov := 7
	in = append(in, pricing.WeightInput{ListingID: 7, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100, Override: &ov})
	got := pricing.ComputeWeights(in, p)
	full := got[0].Weight
	if got[1].Weight >= full/2 || got[4].Weight >= full/2 {
		t.Fatalf("demotion not applied: %+v", got)
	}
	if got[2].Tier != enum.TierFallback || got[3].Tier != enum.TierNormal {
		t.Fatalf("tiers %+v", got)
	}
	var others float64
	for i, r := range got {
		if i != 5 && r.Tier == enum.TierNormal {
			others += float64(r.Weight)
		}
	}
	if share := float64(got[5].Weight) / (others + float64(got[5].Weight)); share > 0.10+1e-9 {
		t.Fatalf("new listing share %.3f", share)
	}
	if got[6].Weight != 7 {
		t.Fatal("override")
	}
	for _, r := range got {
		if r.Weight < 1 {
			t.Fatal("weight must be ≥ 1")
		}
	}
}

func TestValidate(t *testing.T) {
	m := &pricing.Model{Code: "m", Ref: money.Prices{In: 10_000_000, Out: 40_000_000, CacheRead: 1_000_000, CacheWrite: 10_000_000}, CapRatio: 1_000_000, FloorRatio: 200_000}
	c, err := pricing.Validate(m, pricing.PriceInput{In: 5_000_000, Out: 20_000_000})
	if err != nil || c.Prices.CacheRead != 5_000_000 || c.Prices.CacheWrite != 5_000_000 || !c.CacheSupported || c.BelowFloor {
		t.Fatalf("%+v %v", c, err)
	}
	no := false
	cr := int64(1_000_000)
	c, err = pricing.Validate(m, pricing.PriceInput{In: 5_000_000, Out: 20_000_000, CacheRead: &cr, CacheSupported: &no})
	if err != nil || c.Prices.CacheRead != 5_000_000 || c.CacheSupported {
		t.Fatalf("不支持缓存时缓存价存成输入价: %+v %v", c, err)
	}
	for _, bad := range []pricing.PriceInput{{In: 0, Out: 1_000_000}, {In: 1_000_050, Out: 2_000_000}, {In: 10_000_100, Out: 1_000_000}, {In: 1_000_000, Out: 40_000_100}} {
		if _, err := pricing.Validate(m, bad); err == nil {
			t.Fatalf("%+v should fail", bad)
		}
	}
	c, err = pricing.Validate(m, pricing.PriceInput{In: 1_000_000, Out: 20_000_000})
	if err != nil || !c.BelowFloor {
		t.Fatal("below floor allowed but flagged")
	}
}

func TestFeeRules(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	fin := k.Staff(enum.RoleFinance)
	sup := k.Staff(enum.RoleSuper)
	ops := k.Staff(enum.RoleOperator)
	seller := k.Seller(enum.KYCEnterprise)
	t0 := k.Clock.Now()
	k.PlatformFee(80_000, 30_000, t0.Add(-time.Hour))

	// 卖家特殊费率不得低于平台下限
	if r := fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 20_000}); r.Status != 400 {
		t.Fatalf("below min: %d %s", r.Status, r.Body)
	}
	// 运营不能发起
	if r := ops.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 50_000}); r.Status != 403 {
		t.Fatalf("ops create: %d", r.Status)
	}
	r := fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 50_000})
	if r.Status != 200 {
		t.Fatalf("create %d %s", r.Status, r.Body)
	}
	id := r.M(t)["id"].(string)
	if r.M(t)["status"] != "pending" {
		t.Fatal("must start pending")
	}
	// 同一范围同时只能有一个待复核
	if r := fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 60_000}); r.Status != 409 {
		t.Fatalf("second pending: %d", r.Status)
	}
	// 待复核不参与计费
	if fr, _ := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, t0); fr.RatePPM != 80_000 || fr.Special {
		t.Fatalf("pending must not apply: %+v", fr)
	}
	// 财务不能复核；超管复核（运营只读可以列表）
	if r := fin.Do("POST", "/api/admin/service-fee-rules/"+id+"/review", map[string]any{"approve": true}); r.Status != 403 {
		t.Fatalf("finance review: %d", r.Status)
	}
	if r := ops.Do("GET", "/api/admin/service-fee-rules?scope=seller", nil); r.Status != 200 {
		t.Fatalf("ops read: %d", r.Status)
	}
	k.Clock.Advance(time.Minute)
	if r := sup.Do("POST", "/api/admin/service-fee-rules/"+id+"/review", map[string]any{"approve": true, "opinion": "ok"}); r.Status != 200 {
		t.Fatalf("approve %d %s", r.Status, r.Body)
	} else if m := r.M(t); !strings.HasPrefix(fmt.Sprint(m["created_by_name"]), "staff_") || !strings.HasPrefix(fmt.Sprint(m["reviewed_by_name"]), "staff_") ||
		m["created_by_name"] == m["reviewed_by_name"] {
		t.Fatalf("staff names (web/README P20): %v", m)
	}
	if r := sup.Do("POST", "/api/admin/service-fee-rules/"+id+"/review", map[string]any{"approve": true}); r.Status != 409 {
		t.Fatal("double review")
	}
	if fr, _ := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, k.Clock.Now()); fr.RatePPM != 50_000 || !fr.Special {
		t.Fatalf("seller rule: %+v", fr)
	}
	// 请求开始时刻在新规则之前：快照仍是旧费率
	if fr, _ := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, t0); fr.RatePPM != 80_000 {
		t.Fatalf("snapshot at t0: %+v", fr)
	}
	// 平台下限上调到 60,000：卖家 50,000 被抬到下限
	r = fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "platform", "rate_ppm": 90_000, "min_rate_ppm": 60_000})
	pid := r.M(t)["id"].(string)
	k.Clock.Advance(time.Minute)
	if r := sup.Do("POST", "/api/admin/service-fee-rules/"+pid+"/review", map[string]any{"approve": true}); r.Status != 200 {
		t.Fatalf("approve platform %d %s", r.Status, r.Body)
	}
	if fr, _ := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, k.Clock.Now()); fr.RatePPM != 60_000 || fr.MinRatePPM != 60_000 {
		t.Fatalf("floor: %+v", fr)
	}
	if n := k.Count(`SELECT count(*) FROM service_fee_rules WHERE scope = 1 AND status = 2 AND effective_to IS NULL`); n != 1 {
		t.Fatalf("old platform rule must be closed: %d open", n)
	}
	// 复核人不得是发起人（超管自己发起的不能自己复核）
	r = sup.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "platform", "rate_ppm": 70_000, "min_rate_ppm": 30_000})
	if r.Status != 403 { // 超管不在财务角色里也能访问；发起后自己复核被拒
		if r.Status != 200 {
			t.Fatalf("super create %d", r.Status)
		}
		sid := r.M(t)["id"].(string)
		if r := sup.Do("POST", "/api/admin/service-fee-rules/"+sid+"/review", map[string]any{"approve": true}); r.Status != 403 {
			t.Fatalf("self review: %d", r.Status)
		}
		if r := sup.Do("POST", "/api/admin/service-fee-rules/"+sid+"/review", map[string]any{"approve": false}); r.Status != 400 {
			t.Fatal("reject needs opinion")
		}
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action LIKE 'fee_rule.%'`); n < 4 {
		t.Fatalf("audit %d", n)
	}
	// 单管理员模式下发起即生效（复核人记为发起人，另记 approval.one_step），校验照旧在发起时做
	if _, err := k.D.DB.Exec(ctx, `UPDATE system_settings SET value = 'true' WHERE key = 'approval_single_admin'`); err != nil {
		t.Fatal(err)
	}
	if r := fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 20_000}); r.Status != 400 {
		t.Fatalf("one-step still validates: %d %s", r.Status, r.Body)
	}
	k.Clock.Advance(time.Minute)
	r = fin.Do("POST", "/api/admin/service-fee-rules", map[string]any{"scope": "seller", "seller_id": ids.Format(ids.User, seller.ID), "rate_ppm": 75_000})
	if r.Status != 200 || r.M(t)["status"] != "approved" {
		t.Fatalf("one-step create %d %s", r.Status, r.Body)
	}
	if fr, _ := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, k.Clock.Now()); fr.RatePPM != 75_000 || !fr.Special {
		t.Fatalf("one-step rule applies: %+v", fr)
	}
	if n := k.Count(`SELECT count(*) FROM service_fee_rules WHERE scope = 2 AND status = 2 AND effective_to IS NULL`); n != 1 {
		t.Fatalf("previous seller rule must be closed: %d open", n)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_type = 'service_fee_rule'`); n != 1 {
		t.Fatalf("one-step audit %d", n)
	}
}

func TestPriceChangeAndApply(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("deepseek-chat", "DeepSeek", 2_000_000, 8_000_000)
	seller := k.Seller(enum.KYCEnterprise)
	other := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "a.example.com", "deepseek-chat", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-time.Hour))
	path := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/price-changes"

	if r := other.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 4_000_000}); r.Status != 404 {
		t.Fatalf("other seller: %d", r.Status)
	}
	if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 2_100_000, "price_out_micros_per_m": 4_000_000}); r.Status != 400 {
		t.Fatalf("above cap: %d", r.Status)
	}
	// 降价：下一个整分钟生效
	r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_500_000, "price_out_micros_per_m": 6_000_000})
	if r.Status != 200 {
		t.Fatalf("decrease %d %s", r.Status, r.Body)
	}
	var resp struct {
		Version     pricing.VersionDTO `json:"version"`
		ChangesLeft int64              `json:"changes_left"`
	}
	r.Decode(t, &resp)
	if !resp.Version.EffectiveFrom.Equal(now.Truncate(time.Minute).Add(time.Minute)) || resp.Version.ChangeKind != "decrease" || resp.ChangesLeft != 2 {
		t.Fatalf("decrease: %+v", resp)
	}
	// 未生效前计价仍是旧价
	if v, _ := pricing.PriceAt(ctx, k.D.DB, f.ListingID, now); v.ID != f.PriceID {
		t.Fatal("old price before effective_from")
	}
	// 涨价：72 小时后生效，并作废尚未生效的降价
	r = seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_900_000, "price_out_micros_per_m": 7_000_000})
	if r.Status != 200 {
		t.Fatalf("increase %d %s", r.Status, r.Body)
	}
	r.Decode(t, &resp)
	if !resp.Version.EffectiveFrom.Equal(now.Add(72*time.Hour)) || resp.Version.ChangeKind != "increase" {
		t.Fatalf("increase: %+v", resp)
	}
	if n := k.Count(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND canceled_at IS NOT NULL`, f.ListingID); n != 1 {
		t.Fatalf("pending decrease must be canceled: %d", n)
	}
	// 第 3 次可以，第 4 次超过每日上限
	if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_700_000, "price_out_micros_per_m": 7_000_000}); r.Status != 200 {
		t.Fatalf("third %d", r.Status)
	}
	if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_600_000, "price_out_micros_per_m": 7_000_000}); r.Status != 429 {
		t.Fatalf("daily max: %d %s", r.Status, r.Body)
	}
	// 生效：到点后 apply_scheduled 切 current_price_id、入队 deployment.upsert
	k.Clock.Advance(2 * time.Minute)
	if err := pricing.RunApplyScheduled(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	v, err := pricing.PriceAt(ctx, k.D.DB, f.ListingID, k.Clock.Now())
	if err != nil || v.Prices.In != 1_700_000 {
		t.Fatalf("applied %+v %v", v, err)
	}
	var cur int64
	_ = k.D.DB.QueryRow(ctx, `SELECT current_price_id FROM listings WHERE id = $1`, f.ListingID).Scan(&cur)
	if cur != v.ID {
		t.Fatal("current_price_id not switched")
	}
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'deployment.upsert' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatalf("upsert tasks %d", n)
	}
	// 再跑一次不重复入队（幂等）
	_ = pricing.RunApplyScheduled(ctx, k.D)
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1`, ids.Format(ids.Listing, f.ListingID)); n != 1 {
		t.Fatalf("idempotent apply %d", n)
	}
	// 低余额阈值 = 16384 × 最高在售输出价
	var th int64
	_ = k.D.DB.QueryRow(ctx, `SELECT low_balance_threshold FROM models_catalog WHERE model_code = 'deepseek-chat'`).Scan(&th)
	if th != (16384*7_000_000+999_999)/1_000_000 {
		t.Fatalf("low balance threshold %d", th)
	}
	// 草稿不能走改价
	d2 := k.Listing(seller.ID, "b.example.com", "deepseek-chat", enum.ListingDraft, 1_000_000, 4_000_000, now)
	if r := seller.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, d2.ListingID)+"/price-changes",
		map[string]any{"price_in_micros_per_m": 900_000, "price_out_micros_per_m": 4_000_000}); r.Status != 409 {
		t.Fatalf("draft price change %d", r.Status)
	}
}

// 并发改价：同一挂牌两个请求同时提交，价格版本区间不能交叠（排他约束 + 行锁），次数正确计数。
func TestPriceChangeConcurrent(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	k.Model("qwen-max", "阿里云", 2_400_000, 9_600_000)
	seller := k.Seller(enum.KYCEnterprise)
	f := k.Listing(seller.ID, "c.example.com", "qwen-max", enum.ListingListed, 2_000_000, 8_000_000, k.Clock.Now().Add(-time.Hour))
	path := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/price-changes"
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = seller.Do("POST", path, map[string]any{"price_in_micros_per_m": 1_000_000 + int64(i)*100_000, "price_out_micros_per_m": 8_000_000}).Status
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		} else if c != 429 && c != 409 && c != 500 {
			t.Fatalf("unexpected %v", codes)
		}
	}
	if ok != 3 {
		t.Fatalf("exactly 3 changes per day: %v", codes)
	}
	if n := k.Count(`SELECT count(*) FROM listing_prices a JOIN listing_prices b ON a.listing_id = b.listing_id AND a.id < b.id
		AND a.canceled_at IS NULL AND b.canceled_at IS NULL AND tstzrange(a.effective_from, a.effective_to) && tstzrange(b.effective_from, b.effective_to)
		WHERE a.listing_id = $1`, f.ListingID); n != 0 {
		t.Fatal("overlap")
	}
}

func TestSellHintExcludesSelf(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	me := k.Seller(enum.KYCEnterprise)
	other := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	k.PlatformFee(80_000, 30_000, now.Add(-time.Hour))
	k.Listing(me.ID, "me.example.com", "gpt-4o", enum.ListingListed, 10_000_000, 40_000_000, now.Add(-time.Hour))
	k.Listing(other.ID, "o.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-time.Hour))
	k.Listing(other.ID, "o2.example.com", "gpt-4o", enum.ListingPaused, 1_000_000, 4_000_000, now.Add(-time.Hour)) // 暂停的不算
	r := me.Do("GET", "/api/console/hall/sell-hint?model=gpt-4o", nil)
	if r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	var h pricing.Hint
	r.Decode(t, &h)
	if h.MarketMin == nil || h.MarketMin.In != 12_000_000 || h.MarketMin.Out != 48_000_000 {
		t.Fatalf("market min must exclude own listing: %+v", h.MarketMin)
	}
	if h.Cap.In != 18_000_000 || h.Floor.In != 3_600_000 || !h.Listable || h.FeeRatePPM == nil || *h.FeeRatePPM != 80_000 {
		t.Fatalf("hint %+v", h)
	}
	if r := me.Do("GET", "/api/console/hall/sell-hint?model=nope", nil); r.Status != 404 {
		t.Fatal("unknown model")
	}
}

func TestWeightsJobAndAdminPatch(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("glm-4-plus", "智谱", 5_000_000, 5_000_000)
	s1 := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s1.ID, "w1.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	b := k.Listing(s1.ID, "w2.example.com", "glm-4-plus", enum.ListingListed, 1_600_000, 4_800_000, now.Add(-30*24*time.Hour))
	k.Exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, sample_n) VALUES ($1, 2, 700000, 400, 200), ($2, 2, 990000, 500, 200)`, a.ListingID, b.ListingID)
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	var tier int16
	var w int
	_ = k.D.DB.QueryRow(ctx, `SELECT route_tier, weight FROM listings WHERE id = $1`, a.ListingID).Scan(&tier, &w)
	if tier != enum.TierFallback {
		t.Fatalf("low success must go fallback: %d", tier)
	}
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'deployment.upsert'`); n != 2 {
		t.Fatalf("upserts %d", n)
	}
	// 再跑一次没有变化：不入队（写回节流）
	_ = pricing.RunWeights(ctx, k.D)
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks`); n != 2 {
		t.Fatalf("throttle: %d", n)
	}
	var score *int
	_ = k.D.DB.QueryRow(ctx, `SELECT route_score FROM listing_metrics WHERE listing_id = $1 AND time_window = 2`, b.ListingID).Scan(&score)
	if score == nil || *score <= 0 {
		t.Fatal("route_score written back")
	}
	ops := k.Staff(enum.RoleOperator)
	path := "/api/admin/listings/" + ids.Format(ids.Listing, b.ListingID)
	if r := ops.Do("PATCH", path, map[string]any{"weight_override": 5, "price_in_micros_per_m": 1}); r.Status != 400 {
		t.Fatalf("cannot change price: %d", r.Status)
	}
	if r := ops.Do("PATCH", path, map[string]any{"weight_override": 5}); r.Status != 200 {
		t.Fatalf("override %d %s", r.Status, r.Body)
	}
	_ = pricing.RunWeights(ctx, k.D)
	_ = k.D.DB.QueryRow(ctx, `SELECT weight FROM listings WHERE id = $1`, b.ListingID).Scan(&w)
	if w != 5 {
		t.Fatalf("override kept by job: %d", w)
	}
	if r := ops.Do("PATCH", path, map[string]any{"weight_override": nil}); r.Status != 200 {
		t.Fatalf("clear override %d", r.Status)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.weight_override'`); n != 2 {
		t.Fatalf("audit %d", n)
	}
}

func TestGuidePrice(t *testing.T) {
	k := testkit.New(t)
	ctx := context.Background()
	k.Model("deepseek-chat", "DeepSeek", 2_000_000, 8_000_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "g1.example.com", "deepseek-chat", enum.ListingListed, 1_000_000, 4_000_000, now.Add(-48*time.Hour))
	b := k.Listing(s.ID, "g2.example.com", "deepseek-chat", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-48*time.Hour))
	k.Setting("market_min_samples", "2")
	ins := func(f testkit.Fixture, in, out int64) {
		k.Exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, listing_id, model_code, price_id, in_tokens, out_tokens, usage_source, call_type,
			billing_state, request_time, source) VALUES ($1, $2, 1, $3, 'deepseek-chat', $4, $5, $6, 1, 1, 1, $7, 1)`,
			ids.New(), ids.NewRequestID(), f.ListingID, f.PriceID, in, out, now.Add(-time.Hour))
	}
	ins(a, 3000, 1000)
	ins(b, 1000, 1000)
	if err := pricing.RunGuidePrice(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	var gi, gout int64
	_ = k.D.DB.QueryRow(ctx, `SELECT guide_price_in, guide_price_out FROM models_catalog WHERE model_code = 'deepseek-chat'`).Scan(&gi, &gout)
	if gi != 1_250_000 || gout != 6_000_000 {
		t.Fatalf("guide %d %d", gi, gout)
	}
}

// 每个成功应答的期望成本、按模型缓存命中率折算的输入价
func TestCostPerGoodAnswerAndCacheBlend(t *testing.T) {
	if got := pricing.CostPerGoodAnswer(100, 0.8); got != 125 {
		t.Fatalf("0.8 → %v", got)
	}
	if got := pricing.CostPerGoodAnswer(100, 0.2); got != 200 { // 成功率下限 0.5
		t.Fatalf("0.2 → %v", got)
	}
	if got := pricing.CostPerGoodAnswer(100, 0); got != 100 {
		t.Fatalf("0 → %v", got)
	}
	// 命中率 60%：输入 10、缓存读 1 → 0.4×10 + 0.6×1 = 4.6
	if got := pricing.CacheBlendedIn(10_000_000, 1_000_000, true, 600_000); got != 4_600_000 {
		t.Fatalf("blend %d", got)
	}
	if got := pricing.CacheBlendedIn(10_000_000, 1_000_000, false, 600_000); got != 10_000_000 {
		t.Fatalf("不支持缓存按输入价：%d", got)
	}
	if got := pricing.CacheBlendedIn(10_000_000, 1_000_000, true, 0); got != 10_000_000 {
		t.Fatalf("命中率 0 不折算：%d", got)
	}
	// 便宜但成功率低的挂牌不再靠价格排第一：A 价 100、成功率 99%；B 价 90、成功率 82%（样本够）
	got := pricing.ComputeWeights([]pricing.WeightInput{
		{ListingID: 1, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
		{ListingID: 2, Composite: 90, SR: f64(0.82), TTFTms: f64(400), Samples: 100},
	}, pricing.WeightParams{MinSamples: 50})
	if !(got[0].Score > got[1].Score) || got[0].Weight <= got[1].Weight {
		t.Fatalf("成功率低的便宜挂牌不应排前：%+v", got)
	}
}
