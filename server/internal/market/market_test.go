package market

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type resp struct {
	Code   int
	Header http.Header
	Body   map[string]any
	Raw    string
}

func (r resp) errCode() string {
	if e, ok := r.Body["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

func call(t *testing.T, h httpx.HandlerFunc, ctx context.Context, path string, pv map[string]string, hdr map[string]string) resp {
	t.Helper()
	req := httptest.NewRequest("GET", path, bytes.NewReader(nil)).WithContext(ctx)
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	out := resp{Code: rec.Code, Header: rec.Header(), Raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

type world struct {
	d                  *app.Deps
	h                  *handlers
	agg                *Aggregator
	now                time.Time
	s1, s2, s3, buyer  int64
	lA, lB, lC, lD, lE int64
	shA, shB, shC, shD string
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

// 构造：gpt-4o 五个挂牌（A、B 中转、C 官方直连、D 复验中、E 已暂停），qwen-max 没有挂牌。
func build(t *testing.T) *world {
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := testfx.Deps(t, now)
	rdb := testfx.Redis(t)
	d.Redis = rdb
	c := &Cache{R: rdb, Prefix: "t" + ids.ShortCode()}
	w := &world{d: d, now: now}
	w.agg = &Aggregator{DB: d.DB, Q: d.DB, Settings: d.Settings, Clock: d.Clock, Cache: c}
	w.h = &handlers{d: d, cache: c, agg: w.agg}
	p := d.DB
	testfx.Partitions(t, p, 40)
	testfx.Model(t, p, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	testfx.Model(t, p, "qwen-max", "阿里云", enum.OriginDomestic, 2_400_000, 9_600_000)
	w.s1 = testfx.Seller(t, p, enum.KYCEnterprise, false)
	w.s2 = testfx.Seller(t, p, enum.KYCIndividual, false)
	w.s3 = testfx.Seller(t, p, enum.KYCEnterprise, true)
	w.buyer = testfx.User(t, p)
	a1 := testfx.Asset(t, p, w.s1, "云栈-主", "relay1.example.com", false)
	a2 := testfx.Asset(t, p, w.s2, "小站", "relay2.example.com", false)
	a3 := testfx.Asset(t, p, w.s3, "官方", "api.openai.com", true)
	a4 := testfx.Asset(t, p, w.s2, "小站-2", "relay3.example.com", false)
	a5 := testfx.Asset(t, p, w.s1, "云栈-备", "relay4.example.com", false)
	w.lA, w.shA = testfx.Listing(t, p, a1, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000, CacheRead: 1_500_000})
	w.lB, w.shB = testfx.Listing(t, p, a2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_800_000, PriceOut: 79_000_000, NoCache: true})
	w.lC, w.shC = testfx.Listing(t, p, a3, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 20_500_000, PriceOut: 102_500_000, Protocol: enum.ProtocolOpenAI})
	w.lD, w.shD = testfx.Listing(t, p, a4, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 10_000_000, PriceOut: 40_000_000, Verify: enum.VerifyRechecking})
	w.lE, _ = testfx.Listing(t, p, a5, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 1_000_000, PriceOut: 1_000_000, Status: enum.ListingPaused, PauseReason: enum.PauseLowSuccess, PausedBy: enum.PausedBySystem})
	ctx := context.Background()
	// B 有一个尚未生效的涨价版本（明天才生效），不能参与当前价格
	if _, err := p.Exec(ctx, `UPDATE listing_prices SET effective_to = $2 WHERE listing_id = $1`, w.lB, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 100, 100, 100, 100, $3)`, ids.New(), w.lB, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// A：当前桶 60 请求（1 小时窗口）、3 小时前 40 请求，3 天前 200 请求（只在 7 天窗口）
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: now, Req: 60, Success: 57, E429: 2, TTFT: 400, In: 6000, Out: 2000})
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: now.Add(-3 * time.Hour), Req: 40, Success: 38, E429: 1, TTFT: 600, In: 4000, Out: 1000,
		ReversedN: 2, ReversedTokens: 500, MeterDev: 1, Estimated: 2})
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: now.Add(-72 * time.Hour), Req: 200, Success: 200, TTFT: 500, In: 1, Out: 1})
	// B：近 1 小时成功率 90%（降权）
	testfx.Stats(t, p, w.lB, testfx.Stat{Bucket: now.Add(-10 * time.Minute), Req: 100, Success: 90, TTFT: 1000, In: 100, Out: 100})
	// E 已暂停：有流量但不计入行情
	testfx.Stats(t, p, w.lE, testfx.Stat{Bucket: now, Req: 1000, Success: 0, In: 1, Out: 1})
	// 40 天前的数据不在任何窗口
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: now.Add(-38 * 24 * time.Hour), Req: 999, Success: 999})
	return w
}

func TestAggregateAndTicker(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// listing_metrics：A 的 1 小时 / 24 小时 / 7 天
	type mrow struct {
		sr, ttft, r429, est, dev *int64
		vol, n                   int64
	}
	get := func(lid int64, win int16) mrow {
		var m mrow
		if err := w.d.DB.QueryRow(ctx, `SELECT success_rate_ppm, ttft_p50_ms, rate_429_ppm, estimated_usage_ratio_ppm, meter_dev_ratio_ppm, volume_tokens, sample_n
			FROM listing_metrics WHERE listing_id = $1 AND time_window = $2`, lid, win).Scan(&m.sr, &m.ttft, &m.r429, &m.est, &m.dev, &m.vol, &m.n); err != nil {
			t.Fatalf("metrics %d/%d: %v", lid, win, err)
		}
		return m
	}
	m1 := get(w.lA, enum.Window1h)
	if m1.n != 60 || *m1.sr != 57*1_000_000/58 || *m1.ttft != 400 || *m1.r429 != 2*1_000_000/60 || m1.vol != 8000 {
		t.Fatalf("A 1h: n=%d sr=%d ttft=%d r429=%d vol=%d", m1.n, *m1.sr, *m1.ttft, *m1.r429, m1.vol)
	}
	m24 := get(w.lA, enum.Window24h)
	// 有效请求 = 100 − 2（冲正）= 98；有效成功 = 95 − 2 = 93；分母 = 98 − 3（429）= 95
	// 首字延迟 = (400×60 + 600×40) ÷ 100 = 480；成交量 = 13000 − 500
	if m24.n != 98 || *m24.sr != 93*1_000_000/95 || *m24.ttft != 480 || m24.vol != 12500 || *m24.est != 2*1_000_000/95 || *m24.dev != 1_000_000/95 {
		t.Fatalf("A 24h: n=%d sr=%d ttft=%d vol=%d est=%d dev=%d", m24.n, *m24.sr, *m24.ttft, m24.vol, *m24.est, *m24.dev)
	}
	if m7 := get(w.lA, enum.Window7d); m7.n != 298 {
		t.Fatalf("A 7d n=%d", m7.n)
	}
	if m30 := get(w.lA, enum.Window30d); m30.n != 298 {
		t.Fatalf("A 30d n=%d (38 天前的数据不该算)", m30.n)
	}
	if mc := get(w.lC, enum.Window24h); mc.n != 0 || mc.sr != nil {
		t.Fatalf("C no data: %+v", mc)
	}

	// market_model_stats：最低价取 A（D 复验中、E 已暂停都不算）；在售 4（含 D），官方 1
	var minIn, minOut, minL int64
	var cnt, off, sample int32
	var sr *int32
	var vol int64
	if err := w.d.DB.QueryRow(ctx, `SELECT min_price_in, min_price_out, min_price_listing_id, listing_count, official_count, success_rate_24h_ppm, volume_24h_tokens, sample_n_24h
		FROM market_model_stats WHERE model_code = 'gpt-4o'`).Scan(&minIn, &minOut, &minL, &cnt, &off, &sr, &vol, &sample); err != nil {
		t.Fatal(err)
	}
	if minIn != 15_000_000 || minOut != 75_000_000 || minL != w.lA || cnt != 4 || off != 1 {
		t.Fatalf("stats: %d %d %d %d %d", minIn, minOut, minL, cnt, off)
	}
	// 24h：A 98 + B 100 = 198；成功 93 + 90 = 183；分母 198 − 3 = 195
	if sample != 198 || sr == nil || *sr != 183*1_000_000/195 || vol != 12500+200 {
		t.Fatalf("stats quality: n=%d sr=%v vol=%d", sample, sr, vol)
	}
	// 低余额阈值 = 16384 × 最高在售输出价 102.5
	var th int64
	_ = w.d.DB.QueryRow(ctx, `SELECT low_balance_threshold FROM models_catalog WHERE model_code = 'gpt-4o'`).Scan(&th)
	if th != 16384*102_500_000/1_000_000 {
		t.Fatalf("low balance %d", th)
	}

	// ticker：只含有在售挂牌的模型；ETag / 304
	r := call(t, w.h.ticker, ctx, "/api/market/ticker", nil, nil)
	if r.Code != 200 {
		t.Fatalf("ticker %d %s", r.Code, r.Raw)
	}
	items := r.Body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("ticker items %d", len(items))
	}
	row := items[0].(map[string]any)
	if num(row["listing_count"]) != 4 || num(row["seller_count"]) != 3 {
		t.Fatalf("四条在售报价来自三家卖家，实际 %v", row)
	}
	if row["model_code"] != "gpt-4o" || num(row["min_price_in_micros_per_m"]) != 15_000_000 || row["min_price_listing"] != w.shA ||
		num(row["relay_count"]) != 3 || row["origin"] != "overseas" || num(row["ref_price_out_micros_per_m"]) != 72_000_000 {
		t.Fatalf("ticker row %v", row)
	}
	if row["responses_native"] != false { // 没有挂牌原生支持 Responses
		t.Fatalf("responses_native %v", row["responses_native"])
	}
	if row["kind"] != "chat" { // 行情行带模型类型
		t.Fatalf("ticker kind %v", row)
	}
	// 上下文长度（买家端简洁化 4.1）：目录未填为 null；填了跟着目录走（行情缓存清掉后重读）
	if v, ok := row["context_length"]; !ok || v != nil {
		t.Fatalf("ticker context_length 未填应为 null: %v", row)
	}
	sum := r.Body["summary"].(map[string]any)
	if num(sum["model_count"]) != 1 || num(sum["listing_count"]) != 4 || num(sum["success_rate_24h_ppm"]) != 183*1_000_000/195 {
		t.Fatalf("summary %v", sum)
	}
	if w.d.Redis != nil {
		if n, _ := w.d.Redis.Exists(ctx, w.h.cache.tickerKey()).Result(); n != 1 {
			t.Fatal("ticker should be cached in redis")
		}
	}
	etag := r.Header.Get("ETag")
	if etag == "" || r.Header.Get("X-ST-Computed-At") == "" {
		t.Fatal("etag headers")
	}
	if r2 := call(t, w.h.ticker, ctx, "/api/market/ticker", nil, map[string]string{"If-None-Match": etag}); r2.Code != 304 {
		t.Fatalf("304: %d", r2.Code)
	}
	// 样本门槛提高到 1000：质量列变 null（不显示 100%）；同时给目录填上下文长度，重算后行情跟着带出
	if _, err := w.d.DB.Exec(ctx, `UPDATE models_catalog SET context_length = 128000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	// 一个在售挂牌验真实测支持 Responses → 行情带 responses_native
	if _, err := w.d.DB.Exec(ctx, `UPDATE listings SET cap_responses = 2 WHERE short_code = $1`, w.shA); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.DB.Exec(ctx, `UPDATE system_settings SET value = '1000' WHERE key = 'market_min_samples'`); err != nil {
		t.Fatal(err)
	}
	w.d.Settings.Invalidate()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.ticker, ctx, "/api/market/ticker", nil, map[string]string{"If-None-Match": etag})
	if r.Code != 200 || r.Header.Get("ETag") == etag {
		t.Fatalf("changed data must not be 304: %d", r.Code)
	}
	row = r.Body["items"].([]any)[0].(map[string]any)
	if row["success_rate_24h_ppm"] != nil || row["ttft_p50_24h_ms"] != nil || num(row["sample_n_24h"]) != 198 {
		t.Fatalf("gated row %v", row)
	}
	if num(row["context_length"]) != 128000 {
		t.Fatalf("ticker context_length %v", row["context_length"])
	}
	if row["responses_native"] != true {
		t.Fatalf("responses_native %v", row["responses_native"])
	}
	// 模型详情「支持的接口」带原生支持 Responses 的挂牌数
	if r := call(t, w.h.model, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil); num(r.Body["interfaces"].(map[string]any)["responses_native_listings"]) != 1 {
		t.Fatalf("model interfaces %v", r.Body["interfaces"])
	}

	// 即时重算：暂停 A 后最低价换成 B；行情缓存被清
	if _, err := w.d.DB.Exec(ctx, `UPDATE listings SET status = $2, pause_reason = 'seller', paused_by = 1 WHERE id = $1`, w.lA, enum.ListingPaused); err != nil {
		t.Fatal(err)
	}
	if err := w.agg.RefreshModel(ctx, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.ticker, ctx, "/api/market/ticker", nil, nil)
	row = r.Body["items"].([]any)[0].(map[string]any)
	if row["min_price_listing"] != w.shB || num(row["listing_count"]) != 3 {
		t.Fatalf("after pause: %v", row)
	}
	// MarketMin：排除本人挂牌
	in, _, lid, ok, err := MarketMin(ctx, w.d.DB, w.d.Settings, w.now, "gpt-4o", w.s2)
	if err != nil || !ok || lid != w.lC || in != 20_500_000 {
		t.Fatalf("market min excl s2: %d %d %v %v", in, lid, ok, err)
	}
	if _, _, _, ok, _ := MarketMin(ctx, w.d.DB, w.d.Settings, w.now, "qwen-max", 0); ok {
		t.Fatal("qwen-max has no listing")
	}
}

func TestQuotesAndListing(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.DB.Exec(ctx, `UPDATE users SET nickname = '星河算力' WHERE id = $1`, w.s1); err != nil {
		t.Fatal(err)
	}
	// 游客
	r := call(t, w.h.quotes, ctx, "/api/market/models/gpt-4o/quotes", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	items := r.Body["items"].([]any)
	if len(items) != 4 {
		t.Fatalf("quotes %d", len(items))
	}
	order := []string{}
	for _, it := range items {
		order = append(order, it.(map[string]any)["short_code"].(string))
	}
	if strings.Join(order, ",") != strings.Join([]string{w.shD, w.shA, w.shB, w.shC}, ",") {
		t.Fatalf("order %v", order)
	}
	qa, qb, qc := items[1].(map[string]any), items[2].(map[string]any), items[3].(map[string]any)
	if qa["is_lowest"] != true || items[0].(map[string]any)["is_lowest"] != false || qa["privacy_notice_code"] != "relay_privacy" ||
		qa["model_param"] != "gpt-4o@"+w.shA || num(qa["price_cache_read_micros_per_m"]) != 1_500_000 || qa["mine"] != false {
		t.Fatalf("A %v", qa)
	}
	if qa["seller_display_name"] != "星河算力" || qb["seller_display_name"] == nil || qb["seller_display_name"] == "" { // 未设展示名的卖家回落资产名
		t.Fatalf("seller_display_name A=%v B=%v", qa["seller_display_name"], qb)
	}
	if qb["price_cache_read_micros_per_m"] != nil || qb["quality_tier"] != "degraded" || num(qb["price_in_micros_per_m"]) != 15_800_000 {
		t.Fatalf("B %v", qb)
	}
	if qc["source_tag"] != "official" || qc["privacy_notice_code"] != nil || qc["fingerprint_exempt"] != true || qc["self_operated"] != true ||
		qc["seller_kyc_type"] != "enterprise" {
		t.Fatalf("C %v", qc)
	}
	for _, k := range []string{"base_url", "base_host", "seller_id", "seller_id_internal", "real_name"} {
		if _, ok := qa[k]; ok {
			t.Fatalf("quote leaks %s", k)
		}
	}
	// 卖家 s1 看：A 标「我的」不能买；智能路由区间排除 A
	r = call(t, w.h.quotes, testfx.UserCtx(ctx, w.s1), "/x", map[string]string{"code": "gpt-4o"}, nil)
	qa = r.Body["items"].([]any)[1].(map[string]any)
	sr := r.Body["smart_range"].(map[string]any)
	if qa["mine"] != true || qa["can_buy"] != false || num(sr["in_min_micros_per_m"]) != 10_000_000 || num(sr["listings"]) != 3 {
		t.Fatalf("mine %v %v", qa, sr)
	}
	r = call(t, w.h.quotes, ctx, "/x?source=official", map[string]string{"code": "gpt-4o"}, nil)
	if len(r.Body["items"].([]any)) != 1 {
		t.Fatalf("source filter %s", r.Raw)
	}
	r = call(t, w.h.quotes, ctx, "/x?hide_degraded=true", map[string]string{"code": "gpt-4o"}, nil)
	if len(r.Body["items"].([]any)) != 3 {
		t.Fatalf("hide degraded %s", r.Raw)
	}
	if r := call(t, w.h.quotes, ctx, "/x?source=bogus", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatal(r.Raw)
	}
	if r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "nope"}, nil); r.Code != 404 {
		t.Fatal(r.Raw)
	}

	// 模型详情
	r = call(t, w.h.model, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 || r.Body["interfaces"].(map[string]any)["chat_completions"] != true || num(r.Body["price_cap_in_micros_per_m"]) != 18_000_000 ||
		num(r.Body["stats"].(map[string]any)["listing_count"]) != 4 {
		t.Fatalf("model %s", r.Raw)
	}
	// 质量曲线
	r = call(t, w.h.metrics, ctx, "/x?range=24h&listings="+w.shA+","+w.shB, map[string]string{"code": "gpt-4o"}, nil)
	series := r.Body["series"].([]any)
	if r.Code != 200 || len(series) != 2 || len(series[0].(map[string]any)["points"].([]any)) != 24 {
		t.Fatalf("metrics %d %s", r.Code, r.Raw)
	}
	if r := call(t, w.h.metrics, ctx, "/x?range=1y", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatal(r.Raw)
	}
	r = call(t, w.h.metrics, ctx, "/x?range=7d", map[string]string{"code": "gpt-4o"}, nil)
	if len(r.Body["series"].([]any)) != 4 || len(r.Body["series"].([]any)[0].(map[string]any)["points"].([]any)) != 28 {
		t.Fatalf("7d %s", r.Raw)
	}

	// 单个挂牌：价格历史含涨价预告
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shB}, nil)
	if r.Code != 200 {
		t.Fatalf("listing %s", r.Raw)
	}
	prices := r.Body["prices"].([]any)
	if len(prices) != 2 || prices[0].(map[string]any)["scheduled"] != true || prices[1].(map[string]any)["current"] != true ||
		r.Body["quality_tier"] != "degraded" || r.Body["status"] != "listed" {
		t.Fatalf("listing body %s", r.Raw)
	}
	// 已暂停的挂牌可以打开详情，但不能买；草稿 404
	r = call(t, w.h.listing, testfx.UserCtx(ctx, w.buyer), "/x", map[string]string{"short_code": shortOf(t, w, w.lE)}, nil)
	if r.Code != 200 || r.Body["can_buy"] != false || r.Body["status"] != "paused" {
		t.Fatalf("paused listing %s", r.Raw)
	}
	if _, err := w.d.DB.Exec(ctx, `UPDATE listings SET status = $2 WHERE id = $1`, w.lD, enum.ListingDraft); err != nil {
		t.Fatal(err)
	}
	if r := call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shD}, nil); r.Code != 404 {
		t.Fatalf("draft listing %d", r.Code)
	}

	// 筛选项与披露
	r = call(t, w.h.filters, ctx, "/x", nil, nil)
	if v := r.Body["vendors"].([]any); len(v) != 1 || v[0].(map[string]any)["vendor"] != "OpenAI" {
		t.Fatalf("filters %s", r.Raw)
	}
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO disclosure_versions (id, code, version, content, effective_from) VALUES
		($1, 'relay_privacy', 'v1', '旧文案', '2026-01-01'), ($2, 'relay_privacy', 'v2', '新文案', $4), ($3, 'relay_privacy', 'v3', '未来文案', $5)`,
		ids.New(), ids.New(), ids.New(), w.now.Add(-time.Hour), w.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.notices, ctx, "/x", nil, nil)
	ns := r.Body["items"].([]any)
	if len(ns) != 1 || ns[0].(map[string]any)["version"] != "v2" {
		t.Fatalf("notices %s", r.Raw)
	}
}

func shortOf(t *testing.T, w *world, id int64) string {
	var s string
	if err := w.d.DB.QueryRow(context.Background(), `SELECT short_code FROM listings WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQuickBuy(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	bctx := testfx.UserCtx(ctx, w.buyer)
	path := func(q string) string { return "/api/console/hall/quick-buy?" + q }
	r := call(t, w.h.quickBuy, bctx, path("model=gpt-4o"), nil, nil)
	if r.Code != 200 || r.Body["mode"] != "smart" || r.Body["model_param"] != "gpt-4o" || r.Body["has_key"] != false ||
		r.Body["balance_enough"] != false || r.Body["privacy_notice_code"] != "relay_privacy" || !strings.HasPrefix(r.Body["base_url"].(string), "http://") {
		t.Fatalf("smart %d %s", r.Code, r.Raw)
	}
	ex := r.Body["examples"].(map[string]any)
	if !strings.Contains(ex["curl_openai"].(string), `"model": "gpt-4o"`) || !strings.Contains(ex["claude_code"].(string), "ANTHROPIC_BASE_URL") {
		t.Fatalf("examples %v", ex)
	}
	// Key：启用、范围覆盖；最近使用的默认
	old := w.now.Add(-time.Hour)
	recent := w.now.Add(-time.Minute)
	testfx.APIKey(t, w.d.DB, w.buyer, "旧", enum.KeyEnabled, nil, &old)
	k2 := testfx.APIKey(t, w.d.DB, w.buyer, "新", enum.KeyEnabled, []string{"gpt-4o"}, &recent)
	testfx.APIKey(t, w.d.DB, w.buyer, "停用", enum.KeyDisabled, nil, &recent)
	testfx.APIKey(t, w.d.DB, w.buyer, "范围外", enum.KeyEnabled, []string{"qwen-max"}, &recent)
	// 余额：充值 2 元 ≥ 阈值 16384 × 102.5 / 1e6 ≈ 1.68 元
	testfx.Wallet(t, w.d.DB, w.buyer, 2_000_000, 0)
	r = call(t, w.h.quickBuy, bctx, path("model=gpt-4o&listing="+w.shB+"&fallback=smart"), nil, nil)
	keys := r.Body["keys"].([]any)
	if r.Code != 200 || len(keys) != 2 || keys[0].(map[string]any)["id"] != ids.Format(ids.APIKey, k2) || keys[0].(map[string]any)["default"] != true ||
		r.Body["balance_enough"] != true || r.Body["mode"] != "pinned" || r.Body["model_param"] != "gpt-4o@"+w.shB {
		t.Fatalf("pinned %s", r.Raw)
	}
	if !strings.Contains(r.Body["examples"].(map[string]any)["curl_openai"].(string), "X-ST-Fallback: smart") {
		t.Fatal("fallback header in example")
	}
	if l := r.Body["listing"].(map[string]any); num(l["price_in_micros_per_m"]) != 15_800_000 {
		t.Fatalf("listing %v", l)
	}
	// 只有赠送余额、会命中第三方：提示赠送余额不可用
	testfx.Wallet(t, w.d.DB, w.buyer, 0, 5_000_000)
	r = call(t, w.h.quickBuy, bctx, path("model=gpt-4o"), nil, nil)
	if r.Body["balance_enough"] != false || r.Body["gift_only_warning"] != true {
		t.Fatalf("gift only %s", r.Raw)
	}
	// 指定自营挂牌 C：赠送余额可用
	r = call(t, w.h.quickBuy, bctx, path("model=gpt-4o&listing="+w.shC), nil, nil)
	if r.Body["balance_enough"] != true || r.Body["gift_only_warning"] != false || r.Body["privacy_notice_code"] != nil {
		t.Fatalf("self-operated %s", r.Raw)
	}
	// 账号级只用官方直连：区间按官方重算，指定中转挂牌冲突
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO routing_prefs (user_id, route_source) VALUES ($1, 2)`, w.buyer); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.quickBuy, bctx, path("model=gpt-4o"), nil, nil)
	if r.Body["official_only"] != true || num(r.Body["smart_range"].(map[string]any)["in_min_micros_per_m"]) != 20_500_000 || r.Body["privacy_notice_code"] != nil {
		t.Fatalf("official only %s", r.Raw)
	}
	if r := call(t, w.h.quickBuy, bctx, path("model=gpt-4o&listing="+w.shA), nil, nil); r.Code != 403 || r.errCode() != "route_preference_conflict" {
		t.Fatalf("conflict %d %s", r.Code, r.Raw)
	}
	// 卖家自己的挂牌
	if r := call(t, w.h.quickBuy, testfx.UserCtx(ctx, w.s1), path("model=gpt-4o&listing="+w.shA), nil, nil); r.Code != 403 || r.errCode() != "self_listing_not_allowed" {
		t.Fatalf("self %d %s", r.Code, r.Raw)
	}
	for q, code := range map[string]int{"": 400, "model=nope": 404, "model=gpt-4o&listing=zzzzzz": 404} {
		if r := call(t, w.h.quickBuy, bctx, path(q), nil, nil); r.Code != code {
			t.Errorf("%q: %d", q, r.Code)
		}
	}
	if r := call(t, w.h.quickBuy, ctx, path("model=gpt-4o"), nil, nil); r.Code != 401 {
		t.Fatalf("anon %d", r.Code)
	}
}

func TestAdminMarketHistoryCleanup(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.adminMarket, testfx.StaffCtx(ctx, 1, enum.RoleOperator), "/api/admin/market", nil, nil)
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	items := r.Body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("admin models %d", len(items))
	}
	g := items[0].(map[string]any)
	if g["model_code"] != "gpt-4o" || num(g["listed"]) != 4 || num(g["paused"]) != 1 || num(g["degraded"]) != 1 || num(g["meter_dev_24h"]) != 1 {
		t.Fatalf("admin gpt-4o %v", g)
	}
	h := r.Body["health"].(map[string]any)
	if num(h["total"]) != 5 || num(h["paused"]) != 1 || num(h["degraded"]) != 1 || num(h["normal"]) != 3 || num(h["official"]) != 1 {
		t.Fatalf("health %v", h)
	}
	// 按天快照：同一天重复执行只保留一份
	for range 2 {
		if err := w.agg.MetricsHistory(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	_ = w.d.DB.QueryRow(ctx, `SELECT count(*) FROM listing_metrics_history WHERE listing_id = $1`, w.lA).Scan(&n)
	if n != 5 {
		t.Fatalf("history rows %d", n)
	}
	// 清理：只删整段早于 35 天的分区。以非属主角色执行（模拟生产 st_app，经 st_drop_partition 删）
	app := dbtest.NonOwner(t, w.d.DB)
	if _, err := app.Exec(ctx, `DROP TABLE IF EXISTS listing_stats_5m_`+w.now.Add(-38*24*time.Hour).Format("20060102")); err == nil {
		t.Fatal("non-owner direct DROP should be refused")
	}
	w.agg.Q = app
	dropped, err := w.agg.StatsCleanup(ctx)
	if err != nil || len(dropped) < 4 {
		t.Fatalf("cleanup %v %v", dropped, err)
	}
	var left int
	_ = w.d.DB.QueryRow(ctx, `SELECT count(*) FROM listing_stats_5m WHERE bucket_start < $1`, w.now.Add(-36*24*time.Hour)).Scan(&left)
	if left != 0 {
		t.Fatalf("old rows left %d", left)
	}
	_ = w.d.DB.QueryRow(ctx, `SELECT count(*) FROM listing_stats_5m WHERE listing_id = $1`, w.lA).Scan(&left)
	if left != 3 {
		t.Fatalf("recent rows %d", left)
	}
}

// 聚合任务与多个即时重算并发：不报错、结果一致（行锁顺序固定，死锁由 InTx 重试）。
func TestAggregateConcurrent(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				a := &Aggregator{DB: w.d.DB, Q: w.d.DB, Settings: w.d.Settings, Clock: w.d.Clock, Cache: w.agg.Cache}
				err = a.Run(ctx)
			} else {
				err = w.agg.RefreshModel(ctx, "gpt-4o")
			}
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent: %v", err)
	}
	var minL int64
	_ = w.d.DB.QueryRow(ctx, `SELECT min_price_listing_id FROM market_model_stats WHERE model_code = 'gpt-4o'`).Scan(&minL)
	if minL != w.lA {
		t.Fatalf("min listing %d", minL)
	}
}

func TestPureHelpers(t *testing.T) {
	if (Weights{3, 1}).Composite(15_000_000, 75_000_000) != 30_000_000 {
		t.Fatal("composite")
	}
	if (Weights{3, 1}).Composite(1, 2) != 1 { // (3+2)/4 = 1.25 → 1
		t.Fatal("composite round")
	}
	v := int32(900_000)
	if QualityTier(enum.TierNormal, &v, 100, 50) != TierDegraded || QualityTier(enum.TierNormal, &v, 10, 50) != TierNormal ||
		QualityTier(enum.TierFallback, nil, 0, 50) != TierFallback {
		t.Fatal("tier")
	}
	v = 700_000
	if QualityTier(enum.TierNormal, &v, 100, 50) != TierFallback {
		t.Fatal("tier fallback")
	}
	if !etagMatch(`W/"abc", "def"`, `"def"`) || etagMatch(`"x"`, `"y"`) {
		t.Fatal("etag")
	}
	now := time.Date(2026, 11, 12, 10, 7, 0, 0, time.UTC)
	if ws := windowStart(now, time.Hour); !ws.Equal(time.Date(2026, 11, 12, 9, 10, 0, 0, time.UTC)) {
		t.Fatalf("windowStart %v", ws)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "api.example.com"
	r.Header.Set("X-Forwarded-Proto", "https")
	if publicBase(r) != "https://api.example.com" {
		t.Fatal(publicBase(r))
	}
}

// 示例部分：API Key 弹窗的调用示例与快速买入同一生成函数；model 按参数 → 近 30 天最常用 → 在售挂牌最多。
func TestKeyExamples(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	bctx := testfx.UserCtx(ctx, w.buyer)
	path := func(q string) string { return "/api/console/hall/examples?" + q }
	r := call(t, w.h.keyExamples, bctx, path(""), nil, nil)
	if r.Code != 200 || r.Body["model"] != "gpt-4o" || r.Body["model_source"] != "popular" {
		t.Fatalf("popular %d %s", r.Code, r.Raw)
	}
	ex := r.Body["examples"].(map[string]any)
	if !strings.Contains(ex["curl_openai"].(string), KeyPlaceholder) || !strings.Contains(ex["claude_code"].(string), "claude --model gpt-4o") ||
		strings.Contains(ex["curl_openai"].(string), "X-ST-Fallback") {
		t.Fatalf("examples %v", ex)
	}
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO usage_daily (day, user_id, model_code, req_n) VALUES ((now() AT TIME ZONE 'Asia/Shanghai')::date, $1, 'qwen-max', 5)`, w.buyer); err != nil {
		t.Fatal(err)
	}
	if r := call(t, w.h.keyExamples, bctx, path(""), nil, nil); r.Body["model"] != "qwen-max" || r.Body["model_source"] != "recent" {
		t.Fatalf("recent %s", r.Raw)
	}
	if r := call(t, w.h.keyExamples, bctx, path("model=gpt-4o"), nil, nil); r.Body["model"] != "gpt-4o" || r.Body["model_source"] != "param" {
		t.Fatalf("param %s", r.Raw)
	}
	// 审查修正：Key 限定的模型下架 / 不存在不报 404，取范围里第一个仍在启用的；都不在了退回近 30 天最常用并标 scope_unavailable
	if r := call(t, w.h.keyExamples, bctx, path("model=nope,gpt-4o"), nil, nil); r.Code != 200 || r.Body["model"] != "gpt-4o" || r.Body["model_source"] != "param" || r.Body["scope_unavailable"] != false {
		t.Fatalf("scope skip missing %d %s", r.Code, r.Raw)
	}
	if r := call(t, w.h.keyExamples, bctx, path("model=nope"), nil, nil); r.Code != 200 || r.Body["model"] != "qwen-max" || r.Body["model_source"] != "recent" || r.Body["scope_unavailable"] != true {
		t.Fatalf("scope unavailable %d %s", r.Code, r.Raw)
	}
	if r := call(t, w.h.keyExamples, ctx, path(""), nil, nil); r.Code != 401 {
		t.Fatalf("anon %d", r.Code)
	}
}

// 方案：注册后的推荐模型只看在售的自营 / 官方直连挂牌；近 7 天有成交取成交最多的模型，
// 没有成交取这类挂牌最多的模型，都没有返回 none。第三方挂牌的成交不算。
func TestRecommendedModel(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	bctx := testfx.UserCtx(ctx, w.buyer)
	get := func() (string, string) {
		t.Helper()
		r := call(t, w.h.recommended, bctx, "/api/console/hall/recommended", nil, nil)
		if r.Code != 200 {
			t.Fatalf("recommended %d %s", r.Code, r.Raw)
		}
		m, _ := r.Body["model_code"].(string)
		return m, r.Body["source"].(string)
	}
	if _, err := p.Exec(ctx, `UPDATE listings SET status = $1 WHERE status = $2`, enum.ListingDraft, enum.ListingListed); err != nil {
		t.Fatal(err)
	}
	if m, s := get(); m != "" || s != "none" {
		t.Fatalf("none: %q %s", m, s)
	}
	self := testfx.Seller(t, p, enum.KYCEnterprise, true)
	sa := testfx.Asset(t, p, self, "自营-推荐", "relay-rec.example.com", false)
	testfx.Listing(t, p, sa, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 1_000_000, PriceOut: 1_000_000})
	sa2 := testfx.Asset(t, p, self, "自营-推荐-2", "relay-rec2.example.com", false)
	testfx.Listing(t, p, sa2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 1_100_000, PriceOut: 1_100_000})
	lq, _ := testfx.Listing(t, p, sa, testfx.ListingOpt{Model: "qwen-max", PriceIn: 1_000_000, PriceOut: 1_000_000})
	third := testfx.Seller(t, p, enum.KYCEnterprise, false)
	ta := testfx.Asset(t, p, third, "第三方-推荐", "relay-rec3.example.com", false)
	lt, _ := testfx.Listing(t, p, ta, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 900_000, PriceOut: 900_000})
	if m, s := get(); m != "gpt-4o" || s != "listed" {
		t.Fatalf("listed: %q %s", m, s)
	}
	day := `(now() AT TIME ZONE 'Asia/Shanghai')::date`
	if _, err := p.Exec(ctx, `INSERT INTO usage_daily (day, user_id, listing_id, seller_id, model_code, req_n, success_n)
		VALUES (`+day+`, $1, $2, $3, 'qwen-max', 12, 10), (`+day+`, $1, $4, $5, 'gpt-4o', 500, 500)`, w.buyer, lq, self, lt, third); err != nil {
		t.Fatal(err)
	}
	if m, s := get(); m != "qwen-max" || s != "volume" {
		t.Fatalf("volume: %q %s", m, s)
	}
	// 只推荐对话模型——qwen-max 改成向量模型后不再推荐它
	if _, err := p.Exec(ctx, `UPDATE models_catalog SET kind = $1 WHERE model_code = 'qwen-max'`, enum.ModelEmbedding); err != nil {
		t.Fatal(err)
	}
	if m, s := get(); m != "gpt-4o" || s != "listed" {
		t.Fatalf("chat only: %q %s", m, s)
	}
}
