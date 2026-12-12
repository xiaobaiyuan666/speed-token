package market

// 「X 折」口径、market_price_hourly、折扣走势与实时价格页卡片。

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

func p64(v int64) *int64 { return &v }

func eqPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func TestDiscountTenths(t *testing.T) {
	w := Weights{In: 3, Out: 1}
	cases := []struct {
		name               string
		refIn, refOut, cmp int64
		want               *int64
	}{
		{"没有参考价", 0, 72_000_000, 1, nil},
		{"缺输出参考价", 18_000_000, 0, 1, nil},
		{"高于官方价", 18_000_000, 72_000_000, 40_000_000, nil},
		{"等于官方价", 18_000_000, 72_000_000, 31_500_000, nil},
		{"向上取整后到 10 折不显示", 100, 100, 99, p64(99)},
		{"99.5% 向上取整为 10 折，不显示", 1000, 1000, 995, nil},
		{"整 3.2 折", 100, 100, 32, p64(32)},
		{"3.201 折向上取整到 3.3 折", 10_000, 10_000, 3201, p64(33)},
		{"30 ÷ 31.5 = 9.52 → 9.6 折", 18_000_000, 72_000_000, 30_000_000, p64(96)},
		{"免费也至少 0.1 折", 100, 100, 0, p64(1)},
		{"负数比价单价不算", 100, 100, -1, nil},
	}
	for _, c := range cases {
		if got := DiscountTenths(w, c.refIn, c.refOut, c.cmp); !eqPtr(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestSummarizeAndRange(t *testing.T) {
	ref := p64(1000)
	pts := []PricePoint{
		{MinComposite: 300, RefComposite: ref},
		{MinComposite: 500, RefComposite: ref},
		{MinComposite: 401, RefComposite: ref}, // 4.01 → 4.1 折
		{MinComposite: 100, RefComposite: nil}, // 没有参考价的小时不计
	}
	s := summarize(pts)
	// 平均 (30 + 50 + 41) ÷ 3 = 40.33 → 向上取整 41
	if s.Hours != 3 || !eqPtr(s.Avg, p64(41)) || !eqPtr(s.Min, p64(30)) {
		t.Fatalf("summary %+v avg=%v min=%v", s, s.Avg, s.Min)
	}
	// 全部高于官方价：平均与最低都不给值
	s = summarize([]PricePoint{{MinComposite: 1200, RefComposite: ref}})
	if s.Hours != 1 || s.Avg != nil || s.Min != nil {
		t.Fatalf("above official %+v", s)
	}
	if s = summarize(nil); s.Hours != 0 || s.Avg != nil {
		t.Fatalf("empty %+v", s)
	}
	for in, want := range map[string]int{"": 48, "48h": 48, "7d": 168} {
		if _, h, err := historyRange(in); err != nil || h != want {
			t.Fatalf("range %q: %d %v", in, h, err)
		}
	}
	if _, _, err := historyRange("30d"); err == nil {
		t.Fatal("30d 应报错")
	}
	// 北京时间整点
	at := time.Date(2026, 11, 22, 15, 47, 3, 0, time.UTC)
	if h := bjHour(at); !h.Equal(time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC)) {
		t.Fatalf("bjHour %v", h)
	}
}

func TestPriceHourly(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	hour := bjHour(w.now)
	read := func() (comp, in int64, ref *int64) {
		t.Helper()
		if err := w.d.DB.QueryRow(ctx, `SELECT min_composite, min_price_in, ref_composite FROM market_price_hourly WHERE model_code = 'gpt-4o' AND hour = $1`, hour).
			Scan(&comp, &in, &ref); err != nil {
			t.Fatal(err)
		}
		return
	}
	// 最低价 A（15 / 75 → 30），官方参考价 18 / 72 → 31.5
	if c, in, ref := read(); c != 30_000_000 || in != 15_000_000 || !eqPtr(ref, p64(31_500_000)) {
		t.Fatalf("hourly %d %d %v", c, in, ref)
	}
	wts := LoadWeights(ctx, w.d.Settings)
	// 同一小时更高的价不覆盖
	if _, err := w.d.DB.Exec(ctx, `UPDATE market_model_stats SET min_price_in = 40000000, min_price_out = 80000000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	if err := UpsertPriceHourly(ctx, w.d.DB, w.now, wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := read(); c != 30_000_000 {
		t.Fatalf("更高的价不应覆盖：%d", c)
	}
	// 参考价变了同步更新（最低价不变）
	if _, err := w.d.DB.Exec(ctx, `UPDATE models_catalog SET ref_price_in = 20000000, ref_price_out = 80000000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	if err := UpsertPriceHourly(ctx, w.d.DB, w.now, wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	if c, _, ref := read(); c != 30_000_000 || !eqPtr(ref, p64(35_000_000)) {
		t.Fatalf("参考价应更新：%d %v", c, ref)
	}
	// 更低的价覆盖
	if _, err := w.d.DB.Exec(ctx, `UPDATE market_model_stats SET min_price_in = 10000000, min_price_out = 20000000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	if err := UpsertPriceHourly(ctx, w.d.DB, w.now, wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	if c, in, _ := read(); c != 12_500_000 || in != 10_000_000 {
		t.Fatalf("更低的价应覆盖：%d %d", c, in)
	}
	// 下一小时另起一行
	if err := UpsertPriceHourly(ctx, w.d.DB, w.now.Add(time.Hour), wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := w.d.DB.QueryRow(ctx, `SELECT count(*) FROM market_price_hourly WHERE model_code = 'gpt-4o'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows %d %v", n, err)
	}
	// 保留 90 天
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO market_price_hourly (model_code, hour, min_composite, min_price_in, min_price_out) VALUES
		('gpt-4o', $1, 1, 1, 1), ('gpt-4o', $2, 1, 1, 1)`, hour.Add(-91*24*time.Hour), hour.Add(-89*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	del, err := w.agg.PriceHourlyCleanup(ctx)
	if err != nil || del != 1 {
		t.Fatalf("cleanup %d %v", del, err)
	}
}

func TestPriceHistoryAndPricing(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	// 输出速度样本：A 60 条、10,000 token、200 秒 → 50 token/s（模型级合计，样本 ≥ 50 才显示）
	testfx.Stats(t, w.d.DB, w.lA, testfx.Stat{Bucket: w.now.Add(-15 * time.Minute), TputTokens: 10_000, TputMs: 200_000, TputN: 60})
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	hour := bjHour(w.now)
	// 前几个小时：3 小时前 3.2 折、10 小时前 5 折、60 小时前（只在 7 天里）2 折、20 小时前没有参考价
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO market_price_hourly (model_code, hour, min_composite, min_price_in, min_price_out, ref_composite) VALUES
		('gpt-4o', $1, 320, 1, 1, 1000), ('gpt-4o', $2, 500, 1, 1, 1000), ('gpt-4o', $3, 200, 1, 1, 1000), ('gpt-4o', $4, 100, 1, 1, NULL)`,
		hour.Add(-3*time.Hour), hour.Add(-10*time.Hour), hour.Add(-60*time.Hour), hour.Add(-20*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.priceHistory, ctx, "/api/market/models/gpt-4o/price-history?range=48h", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 {
		t.Fatalf("history %d %s", r.Code, r.Raw)
	}
	pts := r.Body["points"].([]any)
	if len(pts) != 4 { // 60 小时前不在 48 小时里
		t.Fatalf("points %v", pts)
	}
	// 按时间升序：20h（没有参考价，不出折扣）、10h、3h、当前小时
	if pts[0].(map[string]any)["discount_tenths"] != nil {
		t.Fatalf("没有参考价的小时不出折扣：%v", pts[0])
	}
	if second := pts[1].(map[string]any); num(second["discount_tenths"]) != 50 || num(second["min_composite"]) != 500 {
		t.Fatalf("second %v", second)
	}
	sum := r.Body["summary"].(map[string]any)
	// 当前 9.6 折（实时）；有参考价的 3 个小时：50、32、96 → 平均 59.33 → 60；最低 32
	if num(sum["current"]) != 96 || num(sum["avg"]) != 60 || num(sum["min"]) != 32 || num(sum["hours"]) != 3 {
		t.Fatalf("summary %v", sum)
	}
	r = call(t, w.h.priceHistory, ctx, "/api/market/models/gpt-4o/price-history?range=7d", map[string]string{"code": "gpt-4o"}, nil)
	if sum := r.Body["summary"].(map[string]any); r.Code != 200 || num(sum["min"]) != 20 || len(r.Body["points"].([]any)) != 5 {
		t.Fatalf("7d %d %v", r.Code, r.Body)
	}
	if r = call(t, w.h.priceHistory, ctx, "/?range=1y", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatalf("bad range %d", r.Code)
	}
	if r = call(t, w.h.priceHistory, ctx, "/", map[string]string{"code": "nope"}, nil); r.Code != 404 {
		t.Fatalf("unknown model %d", r.Code)
	}

	// 实时价格页：只有 gpt-4o 有在售挂牌（qwen-max 没有）
	pr := call(t, w.h.pricing, ctx, "/api/market/pricing", nil, nil)
	items := pr.Body["items"].([]any)
	if pr.Code != 200 || len(items) != 1 {
		t.Fatalf("pricing %d %v", pr.Code, pr.Raw)
	}
	c := items[0].(map[string]any)
	if c["model_code"] != "gpt-4o" || num(c["discount_tenths"]) != 96 || num(c["min_price_in_micros_per_m"]) != 15_000_000 ||
		num(c["ref_price_out_micros_per_m"]) != 72_000_000 || c["vendor"] != "OpenAI" || c["kind"] != "chat" {
		t.Fatalf("card %v", c)
	}
	// 再加一个成交量更低的模型：前 1 个只取 gpt-4o；标为精选后排在最前、另算
	p := w.d.DB
	testfx.Model(t, p, "deepseek-chat", "DeepSeek", enum.OriginDomestic, 2_000_000, 8_000_000)
	a := testfx.Asset(t, p, w.s1, "云栈-深", "relay9.example.com", false)
	testfx.Listing(t, p, a, testfx.ListingOpt{Model: "deepseek-chat", PriceIn: 600_000, PriceOut: 2_400_000})
	if _, err := p.Exec(ctx, `UPDATE system_settings SET value = '1' WHERE key = 'pricing_featured_count'`); err != nil {
		t.Fatal(err)
	}
	w.d.Settings.Invalidate()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	pr = call(t, w.h.pricing, ctx, "/api/market/pricing", nil, nil)
	if items = pr.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["model_code"] != "gpt-4o" {
		t.Fatalf("top 1 %v", pr.Raw)
	}
	if _, err := p.Exec(ctx, `UPDATE models_catalog SET featured = true WHERE model_code = 'deepseek-chat'`); err != nil {
		t.Fatal(err)
	}
	w.h.cache.InvalidateAll(ctx)
	pr = call(t, w.h.pricing, ctx, "/api/market/pricing", nil, nil)
	items = pr.Body["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["model_code"] != "deepseek-chat" || items[0].(map[string]any)["featured"] != true {
		t.Fatalf("featured %v", pr.Raw)
	}
	// 0.6 / 2.4 vs 2 / 8 → 3 折
	if num(items[0].(map[string]any)["discount_tenths"]) != 30 {
		t.Fatalf("deepseek %v", items[0])
	}
	// 行情表同口径带出折扣、缓存价
	tk := call(t, w.h.ticker, ctx, "/api/market/ticker", nil, nil)
	for _, x := range tk.Body["items"].([]any) {
		row := x.(map[string]any)
		if row["model_code"] == "gpt-4o" && (num(row["discount_tenths"]) != 96 || num(row["min_price_cache_read_micros_per_m"]) != 1_500_000 ||
			num(row["out_tps_24h_milli"]) != 50_000 || num(row["tput_n_24h"]) != 60) {
			t.Fatalf("ticker row %v", row)
		}
	}
}
