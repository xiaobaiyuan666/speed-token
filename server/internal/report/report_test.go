package report

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type resp struct {
	Code int
	Body map[string]any
	Raw  string
}

func call(t *testing.T, h httpx.HandlerFunc, ctx context.Context, path string) resp {
	t.Helper()
	req := httptest.NewRequest("GET", path, bytes.NewReader(nil)).WithContext(ctx)
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	out := resp{Code: rec.Code, Raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

type fixture struct {
	d                     *app.Deps
	h                     *handlers
	ru                    *Rollup
	now                   time.Time
	today, yday           time.Time // 北京时间 0 点
	buyer, seller, selfOp int64
	key, key2             int64
	lA, lB                int64
}

func setup(t *testing.T) *fixture {
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := testfx.Deps(t, now)
	f := &fixture{d: d, h: &handlers{d: d}, ru: &Rollup{DB: d.DB, Clock: d.Clock}, now: now}
	f.today = bjDay(now)
	f.yday = f.today.AddDate(0, 0, -1)
	p := d.DB
	testfx.Model(t, p, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	testfx.Model(t, p, "qwen-max", "阿里云", enum.OriginDomestic, 2_400_000, 9_600_000)
	f.buyer = testfx.User(t, p)
	f.seller = testfx.Seller(t, p, enum.KYCEnterprise, false)
	f.selfOp = testfx.Seller(t, p, enum.KYCEnterprise, true)
	f.key = testfx.APIKey(t, p, f.buyer, "生产", enum.KeyEnabled, nil, nil)
	f.key2 = testfx.APIKey(t, p, f.buyer, "测试", enum.KeyEnabled, nil, nil)
	f.lA, _ = testfx.Listing(t, p, testfx.Asset(t, p, f.seller, "云栈", "relay.example.com", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	f.lB, _ = testfx.Listing(t, p, testfx.Asset(t, p, f.selfOp, "自营", "dashscope.aliyuncs.com", true), testfx.ListingOpt{Model: "qwen-max", PriceIn: 2_400_000, PriceOut: 9_600_000})
	return f
}

// 今天：3 条成功（一条估算、一条按平台计数）+ 1 条失败 + 1 条拦截（没有挂牌，另一个模型）；昨天 1 条；3 天前 1 条。
func (f *fixture) seed(t *testing.T) {
	p := f.d.DB
	at := f.now.Add(-time.Minute)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 1000, Out: 200, BuyerCost: 30_000, Fee: 2_400, Income: 27_600, DurationMS: 1000, TTFTMS: 300, At: at})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 500, Out: 100, CacheRead: 50, BuyerCost: 15_000, Fee: 1_200, Income: 13_800, DurationMS: 3000, UsageSource: enum.UsageEstimated, At: at})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key2, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max",
		In: 100, Out: 100, BuyerCost: 1_200, Fee: 0, Income: 1_200, UsageSource: enum.UsagePlatform, At: at})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		BillingState: enum.BillingFailed, StatusCode: 502, At: at})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, Model: "qwen-max", BillingState: enum.BillingBlocked, StatusCode: 402, At: at})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 100, Out: 10, BuyerCost: 10_000, Fee: 800, Income: 9_200, At: f.yday.Add(30 * time.Minute)})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 100, Out: 10, BuyerCost: 7_000, Fee: 560, Income: 6_440, At: f.today.AddDate(0, 0, -3).Add(2 * time.Hour)})
}

func (f *fixture) rollAll(t *testing.T) {
	ctx := context.Background()
	if err := f.ru.RollupHours(ctx, f.today.AddDate(0, 0, -5), f.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.ru.RollupDays(ctx, f.today.AddDate(0, 0, -5), f.now); err != nil {
		t.Fatal(err)
	}
}

func TestRollupIdempotentAndLate(t *testing.T) {
	f := setup(t)
	f.seed(t)
	ctx := context.Background()
	f.rollAll(t)
	var rowsH, req, succ, cost, est, plat, dur, durN int64
	q := `SELECT count(*), sum(req_n), sum(success_n), sum(buyer_cost), sum(estimated_n), sum(platform_billed_n), sum(duration_ms_sum), sum(duration_n) FROM usage_hourly`
	if err := f.d.DB.QueryRow(ctx, q).Scan(&rowsH, &req, &succ, &cost, &est, &plat, &dur, &durN); err != nil {
		t.Fatal(err)
	}
	if req != 7 || succ != 5 || cost != 63_200 || est != 1 || plat != 1 || dur != 4000 || durN != 2 {
		t.Fatalf("hourly sums: req=%d succ=%d cost=%d est=%d plat=%d dur=%d/%d", req, succ, cost, est, plat, dur, durN)
	}
	// 今天同一小时、同一买家、同一 Key、没有挂牌的拦截请求是单独一行（主键含 model_code）
	var blocked int64
	_ = f.d.DB.QueryRow(ctx, `SELECT count(*) FROM usage_hourly WHERE listing_id = 0 AND seller_id = 0 AND model_code = 'qwen-max'`).Scan(&blocked)
	if blocked != 1 {
		t.Fatalf("blocked row %d", blocked)
	}
	// 重跑结果不变
	f.rollAll(t)
	var rowsH2, req2 int64
	_ = f.d.DB.QueryRow(ctx, `SELECT count(*), sum(req_n) FROM usage_hourly`).Scan(&rowsH2, &req2)
	if rowsH2 != rowsH || req2 != req {
		t.Fatalf("not idempotent: %d/%d vs %d/%d", rowsH2, req2, rowsH, req)
	}
	// 日表与小时表一致（北京时间切日）
	var dReq, dCost, days int64
	_ = f.d.DB.QueryRow(ctx, `SELECT sum(req_n), sum(buyer_cost), count(DISTINCT day) FROM usage_daily`).Scan(&dReq, &dCost, &days)
	if dReq != 7 || dCost != 63_200 || days != 3 {
		t.Fatalf("daily: req=%d cost=%d days=%d", dReq, dCost, days)
	}
	var ydayReq int64
	_ = f.d.DB.QueryRow(ctx, `SELECT sum(req_n) FROM usage_daily WHERE day = $1::date`, f.yday.Format(time.DateOnly)).Scan(&ydayReq)
	if ydayReq != 1 {
		t.Fatalf("yesterday %d", ydayReq)
	}
	// 迟到的补录记录：report.hourly 的回看窗口能补上
	testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 1, Out: 1, BuyerCost: 100, Fee: 8, Income: 92, At: f.now.Add(-2 * time.Hour)})
	if err := f.ru.Hourly(ctx); err != nil {
		t.Fatal(err)
	}
	_ = f.d.DB.QueryRow(ctx, `SELECT sum(req_n) FROM usage_hourly`).Scan(&req2)
	if req2 != 8 {
		t.Fatalf("late record: %d", req2)
	}
	if err := f.ru.Daily(ctx); err != nil {
		t.Fatal(err)
	}
	_ = f.d.DB.QueryRow(ctx, `SELECT sum(req_n) FROM usage_daily`).Scan(&dReq)
	if dReq != 8 {
		t.Fatalf("daily after late: %d", dReq)
	}
}

// 并发重算同一区间（两个任务重叠、多副本）：advisory lock 串行，不报主键冲突，结果一致。
func TestRollupConcurrent(t *testing.T) {
	f := setup(t)
	f.seed(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				err = f.ru.Hourly(ctx)
			} else {
				err = f.ru.Daily(ctx)
			}
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent rollup: %v", err)
	}
	var req int64
	_ = f.d.DB.QueryRow(ctx, `SELECT sum(req_n) FROM usage_hourly WHERE bucket_start >= $1`, f.now.Add(-3*time.Hour)).Scan(&req)
	if req != 5 {
		t.Fatalf("today hourly req %d", req)
	}
}

func TestBuyUsage(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	r := call(t, f.h.buyUsage, ctx, "/api/console/buy/usage")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	items := r.Body["items"].([]any)
	if len(items) != 7 {
		t.Fatalf("7 days zero-filled: %d", len(items))
	}
	last := items[6].(map[string]any)
	if last["day"] != f.today.Format(time.DateOnly) || num(last["req_n"]) != 5 || num(last["cost_micros"]) != 46_200 || num(last["success_n"]) != 3 {
		t.Fatalf("today %v", last)
	}
	// 3 天前的数据来自日表
	if d3 := items[3].(map[string]any); num(d3["req_n"]) != 1 || num(d3["cost_micros"]) != 7_000 {
		t.Fatalf("3 days ago %v", d3)
	}
	sum := r.Body["summary"].(map[string]any)
	if num(sum["req_n"]) != 7 || num(sum["cost_micros"]) != 63_200 || num(sum["avg_duration_ms"]) != 2000 || num(sum["total_tokens"]) != 2270 {
		t.Fatalf("summary %v", sum)
	}
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=model")
	items = r.Body["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["model_code"] != "gpt-4o" || num(items[0].(map[string]any)["share_ppm"]) != 62_000*1_000_000/63_200 {
		t.Fatalf("by model %s", r.Raw)
	}
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=key")
	items = r.Body["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["key_name"] != "生产" || items[0].(map[string]any)["api_key_id"] != ids.Format(ids.APIKey, f.key) {
		t.Fatalf("by key %s", r.Raw)
	}
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=listing&model=gpt-4o")
	items = r.Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["listing"].(map[string]any)["asset_name"] != "云栈" {
		t.Fatalf("by listing %s", r.Raw)
	}
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=model&key="+ids.Format(ids.APIKey, f.key2))
	if items = r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["model_code"] != "qwen-max" {
		t.Fatalf("key filter %s", r.Raw)
	}
	// 按挂牌、卖家筛选（用量趋势随「卖家（挂牌）」筛选联动）
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=model&listing_id="+ids.Format(ids.Listing, f.lA))
	if items = r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["model_code"] != "gpt-4o" {
		t.Fatalf("listing filter %s", r.Raw)
	}
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=model&seller_id="+ids.Format(ids.User, f.seller))
	if items = r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["model_code"] != "gpt-4o" {
		t.Fatalf("seller filter %s", r.Raw)
	}
	for _, p := range []string{"/x?listing_id=nope", "/x?seller_id=nope"} {
		if r := call(t, f.h.buyUsage, ctx, p); r.Code != 400 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}
	// 其他用户看不到
	other := testfx.User(t, f.d.DB)
	r = call(t, f.h.buyUsage, testfx.UserCtx(context.Background(), other), "/x?group_by=model")
	if len(r.Body["items"].([]any)) != 0 {
		t.Fatalf("isolation %s", r.Raw)
	}
	tomorrow := f.today.AddDate(0, 0, 1).Format(time.DateOnly)
	for _, p := range []string{"/x?group_by=foo", "/x?from=2026-01-01", "/x?to=" + tomorrow, "/x?from=bad", "/x?key=nope",
		"/x?from=" + f.today.Format(time.DateOnly) + "&to=" + f.yday.Format(time.DateOnly)} {
		if r := call(t, f.h.buyUsage, ctx, p); r.Code != 400 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}
	if r := call(t, f.h.buyUsage, context.Background(), "/x"); r.Code != 401 {
		t.Fatalf("anon %d", r.Code)
	}
}

func TestHallOverview(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	bg := context.Background()
	testfx.Wallet(t, f.d.DB, f.buyer, 5_000, 2_000) // 0.007 元 < min_balance 0.01 元
	exp := f.now.Add(48 * time.Hour)
	if _, err := f.d.DB.Exec(bg, `UPDATE api_keys SET expires_at = $2 WHERE id = $1`, f.key2, exp); err != nil {
		t.Fatal(err)
	}
	r := call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/api/console/hall/overview")
	if r.Code != 200 || r.Body["sell"] != nil || r.Body["can_sell"] != false {
		t.Fatalf("buyer %d %s", r.Code, r.Raw)
	}
	buy := r.Body["buy"].(map[string]any)
	today := buy["today"].(map[string]any)
	if num(buy["balance_micros"]) != 7_000 || buy["low_balance"] != true || num(today["cost_micros"]) != 46_200 || num(today["req_n"]) != 5 ||
		num(buy["yesterday"].(map[string]any)["cost_micros"]) != 10_000 {
		t.Fatalf("buy %v", buy)
	}
	types := map[string]int64{}
	for _, td := range r.Body["todos"].([]any) {
		m := td.(map[string]any)
		types[m["type"].(string)] = num(m["count"])
	}
	if types["low_balance"] != 1 || types["keys_expiring"] != 1 {
		t.Fatalf("todos %v", types)
	}
	// 卖家：今日成交额 = 服务费 + 应结（失败不计）；有服务费规则时返回费率
	if _, err := f.d.DB.Exec(bg, `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, effective_from, status) VALUES ($1, 1, 0, 80000, '2026-01-01', 2)`, ids.New()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO seller_balances (seller_id, pending, payable) VALUES ($1, 3152400000, 1204160000)`, f.seller); err != nil {
		t.Fatal(err)
	}
	a := testfx.Asset(t, f.d.DB, f.seller, "被驳回", "relay9.example.com", false)
	testfx.Listing(t, f.d.DB, a, testfx.ListingOpt{Model: "qwen-max", PriceIn: 2_000_000, PriceOut: 8_000_000, Status: enum.ListingRejected})
	a2 := testfx.Asset(t, f.d.DB, f.seller, "系统暂停", "relay8.example.com", false)
	testfx.Listing(t, f.d.DB, a2, testfx.ListingOpt{Model: "qwen-max", PriceIn: 2_000_000, PriceOut: 8_000_000, Status: enum.ListingPaused,
		PauseReason: enum.PauseUnavailable, PausedBy: enum.PausedBySystem})
	r = call(t, f.h.overview, testfx.UserCtx(bg, f.seller), "/x")
	sell := r.Body["sell"].(map[string]any)
	st := sell["today"].(map[string]any)
	if num(st["gross_micros"]) != 45_000 || num(st["income_micros"]) != 41_400 || num(st["req_n"]) != 3 || num(sell["fee_rate_ppm"]) != 80_000 ||
		num(sell["balances"].(map[string]any)["pending_micros"]) != 3_152_400_000 || num(sell["hold_days"]) != 8 {
		t.Fatalf("sell %v", sell)
	}
	types = map[string]int64{}
	for _, td := range r.Body["todos"].([]any) {
		m := td.(map[string]any)
		types[m["type"].(string)] = num(m["count"])
	}
	if types["listings_rejected"] != 1 || types["listings_paused_by_platform"] != 1 {
		t.Fatalf("seller todos %v", types)
	}
	// 卖家特殊费率优先
	if _, err := f.d.DB.Exec(bg, `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, effective_from, status) VALUES ($1, 2, $2, 50000, '2026-01-01', 2)`, ids.New(), f.seller); err != nil {
		t.Fatal(err)
	}
	if rate, _ := FeeRate(bg, f.d.DB, f.seller, f.now); rate == nil || *rate != 50_000 {
		t.Fatalf("seller fee %v", rate)
	}
}

func TestSellQualityAssetLink(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	var asset int64
	if err := f.d.DB.QueryRow(bg, `SELECT asset_id FROM listings WHERE id=$1`, f.lA).Scan(&asset); err != nil {
		t.Fatal(err)
	}
	// 在售主体与资产持有方不一致时，不能跳转到另一卖家的资产。
	if _, err := f.d.DB.Exec(bg, `UPDATE listings SET asset_id=$1 WHERE id=$2`, asset, f.lB); err != nil {
		t.Fatal(err)
	}
	for _, seller := range []int64{f.seller, f.selfOp} {
		r := call(t, f.h.sellQuality, testfx.UserCtx(bg, seller), "/api/console/sell/quality")
		if r.Code != 200 || len(r.Body["items"].([]any)) != 1 {
			t.Fatalf("quality: %d %s", r.Code, r.Raw)
		}
		got, ok := r.Body["items"].([]any)[0].(map[string]any)["asset_id"]
		if (seller == f.seller && got != ids.Format(ids.Asset, asset)) || (seller == f.selfOp && ok) {
			t.Fatalf("seller %d: unexpected asset link %v", seller, got)
		}
	}
}

func TestSellQualityAndRevenue(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	bg := context.Background()
	testfx.Stats(t, f.d.DB, f.lA, testfx.Stat{Bucket: f.now, Req: 100, Success: 90, E429: 0, TTFT: 800, In: 10, Out: 10, MeterDev: 3})
	agg := &market.Aggregator{DB: f.d.DB, Q: f.d.DB, Settings: f.d.Settings, Clock: f.d.Clock, Cache: &market.Cache{}}
	if err := agg.Run(bg); err != nil {
		t.Fatal(err)
	}
	sctx := testfx.UserCtx(bg, f.seller)
	r := call(t, f.h.sellQuality, sctx, "/api/console/sell/quality")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	items := r.Body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("quality items %d", len(items))
	}
	it := items[0].(map[string]any)
	errs := it["errors_24h"].([]any)
	med := it["model_median_24h"].(map[string]any)
	if it["quality_tier"] != "degraded" || len(it["metrics"].([]any)) != 5 || len(errs) != 1 || num(errs[0].(map[string]any)["status_code"]) != 502 ||
		num(med["success_rate_ppm"]) != 900_000 || num(med["listings"]) != 1 {
		t.Fatalf("quality item %v", it)
	}
	// 收入：按日，含当日冲正
	urID := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", BuyerCost: 1000, Fee: 80, Income: 920, At: f.now.Add(-time.Hour)})
	entID := ids.New()
	if _, err := f.d.DB.Exec(bg, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income)
		VALUES ($1, $2, 1, $3, $4, 1000, 80, 920)`, entID, f.seller, urID, f.buyer); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO settlement_entries (id, seller_id, type, buyer_id, gross_amount, platform_fee, seller_income, reverses_entry_id, reversal_seq, reversal_reason)
		VALUES ($1, $2, 3, $3, -1000, -80, -920, $4, 1, 2)`, ids.New(), f.seller, f.buyer, entID); err != nil {
		t.Fatal(err)
	}
	r = call(t, f.h.sellRevenue, sctx, "/api/console/sell/revenue")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	days := r.Body["items"].([]any)
	td := days[len(days)-1].(map[string]any)
	if len(days) != 7 || num(td["gross_micros"]) != 45_000 || num(td["reversal_micros"]) != -1000 {
		t.Fatalf("revenue today %v", td)
	}
	if s := r.Body["summary"].(map[string]any); num(s["gross_micros"]) != 45_000+10_000+7_000 {
		t.Fatalf("revenue summary %v", s)
	}
	r = call(t, f.h.sellRevenue, sctx, "/x?group_by=listing")
	if items := r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["listing"].(map[string]any)["model_code"] != "gpt-4o" {
		t.Fatalf("by listing %s", r.Raw)
	}
	if r := call(t, f.h.sellRevenue, sctx, "/x?group_by=key"); r.Code != 400 {
		t.Fatal(r.Raw)
	}
}

// 新增买方 = 区间内首次产生计费调用的用户；只有失败（未计费）调用的不算；阈值随配置返回。
func TestAdminOverviewNewBuyers(t *testing.T) {
	f := setup(t)
	f.seed(t)
	p := f.d.DB
	b2 := testfx.User(t, p)
	k2 := testfx.APIKey(t, p, b2, "新买方", enum.KeyEnabled, nil, nil)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: b2, KeyID: k2, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		In: 100, Out: 10, BuyerCost: 5_000, Fee: 400, Income: 4_600, At: f.now.Add(-time.Minute)})
	b3 := testfx.User(t, p)
	k3 := testfx.APIKey(t, p, b3, "只失败", enum.KeyEnabled, nil, nil)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: b3, KeyID: k3, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
		BillingState: enum.BillingFailed, StatusCode: 502, At: f.now.Add(-time.Minute)})
	f.rollAll(t)
	bg := context.Background()
	ctx := testfx.StaffCtx(bg, 1, enum.RoleSuper)
	// 今天：b2 首次计费；原买家 3 天前已计费，不算新增
	r := call(t, f.h.adminOverview, ctx, "/x")
	c := r.Body["cards"].(map[string]any)
	if r.Code != 200 || num(c["new_buyers"]) != 1 || num(c["new_users"]) != 5 { // 新增用户含两个卖家：注册数不等于新增买方
		t.Fatalf("today %s", r.Raw)
	}
	if num(r.Body["buyer_concentration_max_ppm"]) <= 0 {
		t.Fatalf("threshold %v", r.Body["buyer_concentration_max_ppm"])
	}
	// 近 7 天：原买家首次计费在 3 天前，也在区间内
	if r := call(t, f.h.adminOverview, ctx, "/x?range=7d"); num(r.Body["cards"].(map[string]any)["new_buyers"]) != 2 {
		t.Fatalf("7d %s", r.Raw)
	}
	// 昨天：原买家 3 天前已计费，b2 昨天没有调用
	if r := call(t, f.h.adminOverview, ctx, "/x?range=yesterday"); num(r.Body["cards"].(map[string]any)["new_buyers"]) != 0 {
		t.Fatalf("yesterday %s", r.Raw)
	}
}

func TestAdminOverviewRoles(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	bg := context.Background()
	if _, err := f.d.DB.Exec(bg, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at) VALUES
		($1, 'RC1', $3, 100000000, 1, 2, $4), ($2, 'RC2', $3, 50000000, 3, 1, NULL)`, ids.New(), ids.New(), f.buyer, f.now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `UPDATE recharge_orders SET voucher_key = 'k', confirm_submitted_at = now(), confirmed_by = 9 WHERE order_no = 'RC2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action) VALUES ($1, 'metering_mismatch', 3, $2, 2)`, ids.New(), f.lA); err != nil {
		t.Fatal(err)
	}
	// 告警类（action=2）只通知运营、不进待办；暂停挂牌类（action=3）进待办
	if _, err := f.d.DB.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action) VALUES ($1, 'fingerprint_gray', 3, $2, 3)`, ids.New(), f.lA); err != nil {
		t.Fatal(err)
	}
	// 每日核对不平推给财务（「每日核对不平」），不进运营的风控待办
	if _, err := f.d.DB.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action) VALUES ($1, 'acct_invariant', 1, $2, 1)`, ids.New(), f.seller); err != nil {
		t.Fatal(err)
	}
	// 采购单台账不平、疑似重复退回各一条，单独成项、各有直达
	if _, err := f.d.DB.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action) VALUES ($1, 'po_invariant', 1, $2, 1)`, ids.New(), f.seller); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, action, evidence) VALUES ($1, 'recharge_double_return', 1, $2, 2,
		'{"amount_micros": 60000000}')`, ids.New(), f.seller); err != nil {
		t.Fatal(err)
	}
	fin := call(t, f.h.adminOverview, testfx.StaffCtx(bg, 1, enum.RoleFinance), "/api/admin/overview")
	if fin.Code != 200 {
		t.Fatalf("%d %s", fin.Code, fin.Raw)
	}
	c := fin.Body["cards"].(map[string]any)
	// 今日成交额 = 买家实付 46,200；第三方 = 剔除自营 qwen-max 的 1,200；服务费只算第三方
	if num(c["gross_micros"]) != 46_200 || num(c["third_party_gross_micros"]) != 45_000 || num(c["platform_fee_micros"]) != 3_600 ||
		num(c["recharge_micros"]) != 100_000_000 || num(c["active_buyers"]) != 1 || num(c["active_sellers"]) != 2 || num(c["req_n"]) != 5 {
		t.Fatalf("finance cards %v", c)
	}
	if fin.Body["health"] != nil || fin.Body["verification"] != nil || len(fin.Body["top_sellers"].([]any)) != 2 {
		t.Fatalf("finance view %s", fin.Raw)
	}
	// 近 7 天带 with_today=1 时附带今天的卡片，与 range=today 的卡片一致
	wk := call(t, f.h.adminOverview, testfx.StaffCtx(bg, 1, enum.RoleFinance), "/api/admin/overview?range=7d&todos=0&with_today=1")
	if wk.Code != 200 {
		t.Fatalf("%d %s", wk.Code, wk.Raw)
	}
	tc, ok := wk.Body["today_cards"].(map[string]any)
	if !ok || num(tc["gross_micros"]) != num(c["gross_micros"]) || num(tc["req_n"]) != num(c["req_n"]) || num(tc["active_buyers"]) != num(c["active_buyers"]) {
		t.Fatalf("today_cards %v vs %v", wk.Body["today_cards"], c)
	}
	if _, has := fin.Body["today_cards"]; has {
		t.Fatalf("today_cards without with_today: %s", fin.Raw)
	}
	top := fin.Body["top_sellers"].([]any)[0].(map[string]any)
	if top["seller_id"] != ids.Format(ids.User, f.seller) || num(top["top_buyer_share_ppm"]) != 1_000_000 || num(top["gross_micros"]) != 45_000 {
		t.Fatalf("top seller %v", top)
	}
	todoTypes := func(b map[string]any) map[string]int64 {
		out := map[string]int64{}
		for _, td := range b["todos"].([]any) {
			m := td.(map[string]any)
			out[m["type"].(string)] = num(m["count"])
		}
		return out
	}
	if tt := todoTypes(fin.Body); tt["offline_recharge_review"] != 1 || tt["risk_events"] != 0 || tt["invariant_mismatches"] != 1 ||
		tt["po_invariant_mismatches"] != 1 || tt["recharge_double_returns"] != 1 {
		t.Fatalf("finance todos %v", tt)
	}
	for _, td := range fin.Body["todos"].([]any) {
		m := td.(map[string]any)
		switch m["type"] {
		case "invariant_mismatches":
			if m["target"] != "/admin/accounting?tab=days" {
				t.Fatalf("acct target %v", m)
			}
		case "po_invariant_mismatches":
			if m["target"] != "/admin/risk?tab=events&status=pending&rule_code=po_invariant&human=false" {
				t.Fatalf("po target %v", m)
			}
		case "recharge_double_returns":
			if num(m["amount_micros"]) != 60_000_000 || m["target"] != "/admin/risk?tab=events&status=pending&rule_code=recharge_double_return&human=false" {
				t.Fatalf("double return %v", m)
			}
		}
	}
	op := call(t, f.h.adminOverview, testfx.StaffCtx(bg, 2, enum.RoleOperator), "/x?range=7d")
	c = op.Body["cards"].(map[string]any)
	if op.Code != 200 || c["gross_micros"] != nil || c["recharge_micros"] != nil || op.Body["top_sellers"] != nil || op.Body["health"] == nil {
		t.Fatalf("operator view %s", op.Raw)
	}
	if num(c["req_n"]) != 7 || len(op.Body["trend"].([]any)) != 7 || op.Body["trend"].([]any)[6].(map[string]any)["gross_micros"] != nil {
		t.Fatalf("operator 7d %v", c)
	}
	// 告警类（疑似重复退回、计量告警）只通知运营、不进待办；暂停挂牌类进待办。每日核对不平不算
	if tt := todoTypes(op.Body); tt["risk_events"] != 1 || tt["offline_recharge_review"] != 0 {
		t.Fatalf("operator todos %v", tt)
	}
	if v := op.Body["verification"].(map[string]any); num(v["meter_alerts"]) != 1 || num(v["platform_billed_n"]) != 1 {
		t.Fatalf("verification %v", v)
	}
	sup := call(t, f.h.adminOverview, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/x?range=custom&from="+f.yday.Format(time.DateOnly)+"&to="+f.today.Format(time.DateOnly))
	if sup.Code != 200 || sup.Body["health"] == nil || sup.Body["top_models"] == nil || num(sup.Body["cards"].(map[string]any)["gross_micros"]) != 56_200 {
		t.Fatalf("super %s", sup.Raw)
	}
	if r := call(t, f.h.adminOverview, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/x?range=1y"); r.Code != 400 {
		t.Fatal(r.Raw)
	}
}

func TestSpanArgs(t *testing.T) {
	now := time.Date(2026, 11, 12, 1, 30, 0, 0, time.UTC) // 北京 09:30
	s, err := parseSpan("", "", now, 7, 31)
	if err != nil || s.From.Format(time.DateOnly) != "2026-11-06" || s.To.Format(time.DateOnly) != "2026-11-12" {
		t.Fatalf("%v %v", s, err)
	}
	a := s.args(now)
	// 日表 [11-06, 11-11)，小时表 [11-11 00:00 北京, 11-13 00:00 北京)
	if a[0] != "2026-11-06" || a[1] != "2026-11-11" || !a[2].(time.Time).Equal(time.Date(2026, 11, 10, 16, 0, 0, 0, time.UTC)) ||
		!a[3].(time.Time).Equal(time.Date(2026, 11, 12, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("args %v", a)
	}
	if _, err := parseSpan("2026-10-01", "2026-11-12", now, 7, 31); err == nil {
		t.Fatal("too long")
	}
	if ceilHour(time.Date(2026, 1, 1, 1, 0, 1, 0, time.UTC)).Hour() != 2 || ceilHour(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)).Hour() != 1 {
		t.Fatal("ceilHour")
	}
}

// 验真补偿（探针按挂牌价结给卖家、平台承担）在卖家概览的待结算、卖出收入区间合计里单独拆出。
func TestSellProbeSplit(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	at := f.now.Add(-time.Minute)
	urID := testfx.UsageRecord(t, f.d.DB, testfx.Usage{SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", In: 100, Out: 10,
		Income: 1_036_753, BillingState: enum.BillingPlatformPaid, At: at})
	if _, err := f.d.DB.Exec(bg, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, gross_amount, platform_fee, seller_income)
		VALUES ($1, $2, 2, $3, 1036753, 0, 1036753)`, ids.New(), f.seller, urID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO seller_balances (seller_id, pending) VALUES ($1, 1036753)`, f.seller); err != nil {
		t.Fatal(err)
	}
	f.rollAll(t)
	sctx := testfx.UserCtx(bg, f.seller)
	r := call(t, f.h.overview, sctx, "/api/console/hall/overview")
	bal := r.Body["sell"].(map[string]any)["balances"].(map[string]any)
	if num(bal["pending_micros"]) != 1_036_753 || num(bal["probe_pending_micros"]) != 1_036_753 {
		t.Fatalf("overview balances %v", bal)
	}
	r = call(t, f.h.sellRevenue, sctx, "/api/console/sell/revenue")
	if s := r.Body["summary"].(map[string]any); num(s["income_micros"]) != 1_036_753 || num(r.Body["probe_income_micros"]) != 1_036_753 {
		t.Fatalf("revenue %s", r.Raw)
	}
	if num(r.Body["balances"].(map[string]any)["probe_pending_micros"]) != 1_036_753 {
		t.Fatalf("revenue balances %s", r.Raw)
	}
	// 别的卖家没有探针：拆分为 0
	r = call(t, f.h.sellRevenue, testfx.UserCtx(bg, f.selfOp), "/api/console/sell/revenue")
	if num(r.Body["probe_income_micros"]) != 0 {
		t.Fatalf("other seller %s", r.Raw)
	}
}

// 卖出能力冻结（can_sell = false、seller_profiles.status = FROZEN）时卖家概览仍返回 sell（只读展示），买家不返回。
func TestHallOverviewFrozenSeller(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	bg := context.Background()
	if _, err := f.d.DB.Exec(bg, `INSERT INTO seller_balances (seller_id, pending) VALUES ($1, 123456)`, f.seller); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `UPDATE users SET can_sell = false WHERE id = $1`, f.seller); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DB.Exec(bg, `UPDATE seller_profiles SET status = $2 WHERE user_id = $1`, f.seller, enum.SellerFrozen); err != nil {
		t.Fatal(err)
	}
	r := call(t, f.h.overview, testfx.UserCtx(bg, f.seller), "/api/console/hall/overview")
	sell, ok := r.Body["sell"].(map[string]any)
	if r.Code != 200 || !ok || r.Body["can_sell"] != false {
		t.Fatalf("frozen seller %d %s", r.Code, r.Raw)
	}
	if num(sell["balances"].(map[string]any)["pending_micros"]) != 123_456 || num(sell["today"].(map[string]any)["req_n"]) != 3 {
		t.Fatalf("frozen sell %v", sell)
	}
	if r := call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/x"); r.Body["sell"] != nil {
		t.Fatalf("buyer sell %s", r.Raw)
	}
}

// 方案：待办直达地址与页面页签对齐（争议、结算按有单的子页签）；/admin/todos 只返回待办，带总数与超期。
func TestAdminTodosTargetsAndDue(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	old := f.now.Add(-50 * time.Hour) // 上架审核时限 24 小时：已超期
	if _, err := p.Exec(bg, `INSERT INTO listing_reviews (id, listing_id, type, status, submitted_at) VALUES ($1, $2, 1, $3, $4)`,
		ids.New(), f.lA, enum.ReviewPending, old); err != nil {
		t.Fatal(err)
	}
	// 审查修正：时限从进入当前队列算。结算申请 20 天前发起、1 小时前才传发票 → 不超期；待付款按审核通过时间；
	// 待裁决的争议 3 天前发起，按 dispute_decide_days（5 个工作日）算，不按初筛 1 个工作日 → 不超期
	recent := f.now.Add(-time.Hour)
	longAgo := f.now.AddDate(0, 0, -20)
	srReview, srPay, inv := ids.New(), ids.New(), ids.New()
	for _, x := range []struct {
		id     int64
		status int16
	}{{srReview, enum.SettleReviewing}, {srPay, enum.SettleApproved}} {
		if _, err := p.Exec(bg, `INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot, status, created_at, updated_at)
			VALUES ($1::bigint, 'SR-T-'||$1::text, $2, '{1}', 10000, '{}', $3, $4, $5)`, x.id, f.seller, x.status, longAgo, recent); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Exec(bg, `INSERT INTO seller_invoices (id, seller_id, settlement_request_id, invoice_no, amount, file_key, created_at) VALUES ($1, $2, $3, 'T1', 10000, 'k', $4)`,
		inv, f.seller, srReview, recent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `UPDATE settlement_requests SET invoice_id = $2, updated_at = $3 WHERE id = $1`, srReview, inv, recent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, created_at) VALUES ($1::bigint, 'DP-T-'||$1::text, $2, $3, 1, $4, $5)`,
		ids.New(), f.buyer, f.seller, enum.DisputeArbitrating, f.now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	fin := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/todos")
	seen := 0
	for _, td := range fin.Body["items"].([]any) {
		m := td.(map[string]any)
		switch m["type"] {
		case "settlement_reviews", "settlement_payouts", "disputes":
			seen++
			if m["overdue"] == true || m["due_at"] == nil {
				t.Fatalf("%s must count from entering the queue %v", m["type"], m)
			}
		}
	}
	if seen != 3 {
		t.Fatalf("expected settlement review / payout / dispute todos %s", fin.Raw)
	}
	op := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, 2, enum.RoleOperator), "/api/admin/todos")
	if op.Code != 200 || num(op.Body["total"]) < 1 || num(op.Body["overdue_types"]) != 1 {
		t.Fatalf("todos %d %s", op.Code, op.Raw)
	}
	for _, td := range op.Body["items"].([]any) {
		m := td.(map[string]any)
		if m["type"] == "listing_reviews" && (m["target"] != "/admin/reviews?tab=pending" || m["overdue"] != true || m["due_at"] == nil) {
			t.Fatalf("listing review todo %v", m)
		}
	}
	if r := call(t, f.h.adminTodosOnly, context.Background(), "/api/admin/todos"); r.Code != 401 {
		t.Fatalf("anonymous %d", r.Code)
	}
}

func TestMarkDue(t *testing.T) {
	now := time.Date(2026, 11, 18, 4, 0, 0, 0, time.UTC) // 周三 12:00 北京时间
	at := func(h int) *time.Time { x := now.Add(-time.Duration(h) * time.Hour); return &x }
	items := []AdminTodo{
		{Type: "listing_reviews", OldestAt: at(25)}, // 超 24 小时
		{Type: "listing_reviews", OldestAt: at(20)}, // 剩 4 小时 ≤ 6 小时：快到期
		{Type: "listing_reviews", OldestAt: at(2)},
		{Type: "kyc_reviews", OldestAt: at(100)}, // 没有时限
		{Type: "settlement_reviews", OldestAt: at(30)},
	}
	markDue(items, now)
	if !items[0].Overdue || items[0].DueSoon || !items[1].DueSoon || items[1].Overdue || items[2].Overdue || items[2].DueSoon {
		t.Fatalf("listing %+v", items[:3])
	}
	if items[3].DueAt != nil || items[3].Overdue {
		t.Fatalf("no limit %+v", items[3])
	}
	if items[4].DueAt == nil || items[4].Overdue || items[4].DueSoon { // 3 个工作日：周二 06:00 起算，周五 06:00 到期
		t.Fatalf("settlement %+v", items[4])
	}
}

// 方案，待开票的结算申请写剩余天数、只有一张时直达上传发票；实名证件 30 天内到期进待办，已提交换证的不再算。
func TestSellerTodoDeadlines(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	srID := ids.New()
	if _, err := p.Exec(bg, `INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot, status, created_at)
		VALUES ($1, 'SR-T1', $2, '{1}', 1000000, '{}', $3, $4)`, srID, f.seller, enum.SettleInvoicePending, f.now.Add(-25*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	until := bjDay(f.now).AddDate(0, 0, 6) // 还剩 7 天（valid_until 当天有效）
	if _, err := p.Exec(bg, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, valid_until, submitted_at)
		VALUES ($1, $2, 2, '测试科技', '\x00', '0000', 'h-todo', $3, $4, $5)`, ids.New(), f.seller, enum.KYCApproved, until.Format(time.DateOnly), f.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	todos := func() map[string]map[string]any {
		r := call(t, f.h.overview, testfx.UserCtx(bg, f.seller), "/x")
		if r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Raw)
		}
		out := map[string]map[string]any{}
		for _, td := range r.Body["todos"].([]any) {
			m := td.(map[string]any)
			out[m["type"].(string)] = m
		}
		return out
	}
	tt := todos()
	inv := tt["settlement_invoice_pending"]
	if inv == nil || num(inv["days_left"]) != 5 || inv["target"] != "/sell/statements?tab=requests&invoice="+ids.Format(ids.SettlementRequest, srID) || inv["ref"] != "SR-T1" {
		t.Fatalf("invoice todo %v", inv)
	}
	k := tt["kyc_expiring"]
	if k == nil || num(k["days_left"]) != 7 || k["target"] != "/account?tab=kyc" {
		t.Fatalf("kyc todo %v", k)
	}
	// 已提交换证（审核中）：不再提醒
	if _, err := p.Exec(bg, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, submitted_at)
		VALUES ($1, $2, 2, '测试科技', '\x00', '0000', 'h-todo', $3, $4)`, ids.New(), f.seller, enum.KYCPending, f.now); err != nil {
		t.Fatal(err)
	}
	if tt := todos(); tt["kyc_expiring"] != nil {
		t.Fatalf("renewal pending still todo %v", tt["kyc_expiring"])
	}
}

// 买家待办补全——欠款与退款等待期标红放最前，争议有结果 / 卖家已回应、接近未实名上限、对公订单未传凭证。
func TestBuyerTodosTB13(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(bg, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	testfx.Wallet(t, p, f.buyer, -3_000_000, 0)
	paidID, offID := ids.New(), ids.New()
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at) VALUES ($1, 'RC-T-PAID', $2, 850000000, 1, 2, now())`, paidID, f.buyer)
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at) VALUES ($1, 'RC-T-OFF', $2, 100000000, 3, 1, $3)`, offID, f.buyer, f.now.Add(48*time.Hour))
	exec(`INSERT INTO recharge_refunds (id, refund_no, order_id, user_id, requested_amount, status, settle_wait_until) VALUES ($1, 'RF-T', $2, $3, 10000000, 1, $4)`,
		ids.New(), paidID, f.buyer, f.now.Add(30*time.Hour))
	decided := ids.New()
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, decision_basis, decided_at) VALUES ($1, 'DP-DEC', $2, $3, 1, $4, '证据不足', $5)`,
		decided, f.buyer, f.seller, enum.DisputeRejected, f.now.Add(-time.Hour))
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, decision_basis, decided_at) VALUES ($1, 'DP-OLD', $2, $3, 1, $4, '证据不足', $5)`,
		ids.New(), f.buyer, f.seller, enum.DisputeRejected, f.now.AddDate(0, 0, -12))
	replied := ids.New()
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, seller_reply, seller_replied_at) VALUES ($1, 'DP-REP', $2, $3, 1, $4, '已核对', $5)`,
		replied, f.buyer, f.seller, enum.DisputeArbitrating, f.now.Add(-time.Hour))

	r := call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/x")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	list := r.Body["todos"].([]any)
	tt := map[string]map[string]any{}
	for _, x := range list {
		m := x.(map[string]any)
		tt[m["type"].(string)] = m
	}
	if list[0].(map[string]any)["type"] != "arrears" || list[1].(map[string]any)["type"] != "refund_settling" {
		t.Fatalf("danger first %v", list)
	}
	if a := tt["arrears"]; a["level"] != "danger" || num(a["amount_micros"]) != 3_000_000 {
		t.Fatalf("arrears %v", a)
	}
	if rf := tt["refund_settling"]; rf["level"] != "danger" || num(rf["days_left"]) != 2 || rf["target"] != "/wallet?tab=orders" {
		t.Fatalf("refund %v", rf)
	}
	if d := tt["dispute_decided"]; d == nil || num(d["count"]) != 1 || d["ref"] != "DP-DEC" || d["target"] != "/buy/disputes?id="+ids.Format(ids.Dispute, decided) {
		t.Fatalf("decided %v", d)
	}
	if d := tt["dispute_seller_replied"]; d == nil || d["target"] != "/buy/disputes?id="+ids.Format(ids.Dispute, replied) {
		t.Fatalf("replied %v", d)
	}
	if k := tt["kyc_cap_near"]; k == nil || num(k["amount_micros"]) != 150_000_000 || k["target"] != "/account?tab=kyc" {
		t.Fatalf("kyc cap %v", k)
	}
	if o := tt["offline_voucher_missing"]; o == nil || o["ref"] != "RC-T-OFF" {
		t.Fatalf("voucher %v", o)
	}
	// 凭证传了、申请过复核、已实名：对应待办消失
	exec(`UPDATE recharge_orders SET voucher_key = 'v/x' WHERE id = $1`, offID)
	exec(`UPDATE disputes SET buyer_appeal = '{}' WHERE id = $1`, decided)
	exec(`UPDATE users SET kyc_type = $2 WHERE id = $1`, f.buyer, enum.KYCIndividual)
	r = call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/x")
	for _, x := range r.Body["todos"].([]any) {
		switch typ := x.(map[string]any)["type"]; typ {
		case "offline_voucher_missing", "dispute_decided", "kyc_cap_near":
			t.Fatalf("%s should be gone", typ)
		}
	}
}

// 审查修正：买家待办各项与对应页面同口径——欠款金额同钱包页、还能充同充值弹窗、已复核的争议不提醒申请复核、
// 财务已提交入账的对公单不提醒传凭证、「卖家已回应」补过材料 / 补满 / 过了 3 天就不算待办。
func TestBuyerTodosReviewA154(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(bg, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	todos := func() map[string]map[string]any {
		t.Helper()
		r := call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/x")
		if r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Raw)
		}
		out := map[string]map[string]any{}
		for _, x := range r.Body["todos"].([]any) {
			m := x.(map[string]any)
			out[m["type"].(string)] = m
		}
		return out
	}
	// 可退现金 −30、转入 +10：欠款按钱包页口径显示 30 元
	testfx.Wallet(t, p, f.buyer, -30_000_000, 0)
	exec(`UPDATE wallets SET cash_transferred = 10000000 WHERE user_id = $1`, f.buyer)
	// 已付 800、在线待支付 150（未过期）
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, paid_at) VALUES ($1, 'RC-A154-PAID', $2, 800000000, 1, 2, now())`, ids.New(), f.buyer)
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at) VALUES ($1, 'RC-A154-PEND', $2, 150000000, 1, 1, $3)`, ids.New(), f.buyer, f.now.Add(time.Hour))
	// 对公单没传凭证，但财务已按流水认领、提交入账等复核
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at, confirm_submitted_at) VALUES ($1, 'RC-A154-OFF', $2, 100000000, 3, 1, $3, $4)`,
		ids.New(), f.buyer, f.now.Add(48*time.Hour), f.now)
	// 争议已裁决、卖家申请的复核超管已做完
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, decision_basis, decided_at, seller_appeal, appeal_decision, appeal_decided_at)
		VALUES ($1, 'DP-A154-APL', $2, $3, 1, $4, '部分属实', $5, '{}', '维持', $6)`, ids.New(), f.buyer, f.seller, enum.DisputePartialRefund, f.now.Add(-2*time.Hour), f.now.Add(-time.Hour))
	// 卖家 1 小时前回应、买家只在回应前补过材料
	rep := ids.New()
	before := f.now.Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, seller_reply, seller_replied_at, buyer_supplements)
		VALUES ($1, 'DP-A154-REP', $2, $3, 1, $4, '已核对', $5, jsonb_build_array(jsonb_build_object('at', $6::text, 'note', 'x')))`,
		rep, f.buyer, f.seller, enum.DisputeArbitrating, f.now.Add(-time.Hour), before)
	// 4 天前回应的、补满 5 次的：都不算
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, seller_reply, seller_replied_at) VALUES ($1, 'DP-A154-OLD', $2, $3, 1, $4, '已核对', $5)`,
		ids.New(), f.buyer, f.seller, enum.DisputeArbitrating, f.now.AddDate(0, 0, -4))
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, seller_reply, seller_replied_at, buyer_supplements)
		VALUES ($1, 'DP-A154-FULL', $2, $3, 1, $4, '已核对', $5, (SELECT jsonb_agg(jsonb_build_object('at', $6::text)) FROM generate_series(1, 5)))`,
		ids.New(), f.buyer, f.seller, enum.DisputeArbitrating, f.now.Add(-time.Hour), before)

	// 新单关旧单是内置规则（原 auto_recharge_supersede 已删除），待支付的在线单不占额度
	tt := todos()
	if a := tt["arrears"]; a == nil || num(a["amount_micros"]) != 30_000_000 {
		t.Fatalf("arrears %v", a)
	}
	if k := tt["kyc_cap_near"]; k == nil || num(k["amount_micros"]) != 200_000_000 { // 1000 − 800，待支付的 150 不占额度
		t.Fatalf("kyc cap %v", k)
	}
	if tt["offline_voucher_missing"] != nil {
		t.Fatalf("submitted offline order still todo %v", tt["offline_voucher_missing"])
	}
	if tt["dispute_decided"] != nil {
		t.Fatalf("appeal-decided dispute still todo %v", tt["dispute_decided"])
	}
	if d := tt["dispute_seller_replied"]; d == nil || num(d["count"]) != 1 || d["ref"] != "DP-A154-REP" {
		t.Fatalf("replied %v", d)
	}
	// 回应后补过一次材料：不再算待办
	exec(`UPDATE disputes SET buyer_supplements = buyer_supplements || jsonb_build_array(jsonb_build_object('at', $2::text)) WHERE id = $1`,
		rep, f.now.UTC().Format(time.RFC3339))
	// 实名已提交、正在审核：不再提醒去实名
	exec(`INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, status, submitted_at)
		VALUES ($1, $2, 1, '张三', '\x00', '0000', 'h-a154', $3, $4)`, ids.New(), f.buyer, enum.KYCPending, f.now)
	tt = todos()
	if tt["dispute_seller_replied"] != nil || tt["kyc_cap_near"] != nil {
		t.Fatalf("should be gone: replied %v kyc %v", tt["dispute_seller_replied"], tt["kyc_cap_near"])
	}
}

// 方案：三步上手按事实判断；建过 Key 且有过计费成功的调用即完成，之后把 Key 全删了也不再弹回。
func TestOnboardingSteps(t *testing.T) {
	f := setup(t)
	f.seed(t)
	bg := context.Background()
	fresh := testfx.User(t, f.d.DB)
	if o, err := onboardingOf(bg, f.d.DB, fresh); err != nil || o.Recharged || o.HasKey || o.Called || o.Done {
		t.Fatalf("fresh %+v %v", o, err)
	}
	o, err := onboardingOf(bg, f.d.DB, f.buyer)
	if err != nil || !o.HasKey || !o.Called || !o.Done {
		t.Fatalf("buyer %+v %v", o, err)
	}
	if _, err := f.d.DB.Exec(bg, `UPDATE api_keys SET status = $2 WHERE user_id = $1`, f.buyer, enum.KeyDeleted); err != nil {
		t.Fatal(err)
	}
	if o, err := onboardingOf(bg, f.d.DB, f.buyer); err != nil || !o.HasKey || !o.Done {
		t.Fatalf("after deleting all keys %+v %v", o, err)
	}
	r := call(t, f.h.overview, testfx.UserCtx(bg, f.buyer), "/x")
	if ob := r.Body["buy"].(map[string]any)["onboarding"].(map[string]any); ob["done"] != true || ob["has_key"] != true {
		t.Fatalf("overview onboarding %v", ob)
	}
}

func TestRollupPartialDelivery(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	at := f.yday.Add(12 * time.Hour)
	for i := range 4 {
		id := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA,
			Model: "gpt-4o", In: 100, Out: 10, BuyerCost: 7000, Fee: 560, Income: 6440, At: at, StatusCode: 200})
		if _, err := f.d.DB.Exec(ctx, `UPDATE usage_records SET is_stream=true, client_disconnected=$2,
			error_code=CASE WHEN $3 THEN 'stream_error' END, status_code=CASE WHEN $4 THEN 502 ELSE 200 END WHERE id=$1`,
			id, i == 1, i == 2, i == 3); err != nil {
			t.Fatal(err)
		}
	}
	f.rollAll(t)
	for _, table := range []string{"usage_hourly", "usage_daily", rawUsageSource("user_id=$5")} {
		var args []any
		if table != "usage_hourly" && table != "usage_daily" {
			args = []any{f.yday, f.today, nil, nil, f.buyer}
		}
		var n, success, cost, income int64
		err := f.d.DB.QueryRow(ctx, `SELECT sum(req_n),sum(success_n),sum(buyer_cost),sum(seller_income) FROM `+table, args...).Scan(&n, &success, &cost, &income)
		if err != nil || n != 4 || success != 1 || cost != 28000 || income != 25760 {
			t.Fatalf("n=%d success=%d cost=%d income=%d err=%v", n, success, cost, income, err)
		}
	}
}
