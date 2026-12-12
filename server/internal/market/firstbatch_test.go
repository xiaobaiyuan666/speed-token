package market

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/ids"
)

func TestSaveVsRef(t *testing.T) {
	w := Weights{In: 3, Out: 1}
	// 官方 18 / 72 元每百万 → 综合 (54 + 72) ÷ 4 = 31.5 元
	cases := []struct {
		refIn, refOut, cmp int64
		want               *int64
	}{
		{18_000_000, 72_000_000, 30_000_000, ptr64(47_619)}, // (31.5 − 30) ÷ 31.5，向下取整
		{18_000_000, 72_000_000, 31_500_000, nil},           // 一样贵不显示
		{18_000_000, 72_000_000, 40_000_000, nil},           // 更贵不显示负数
		{18_000_000, 72_000_000, 31_300_000, nil},           // 省 0.63% 不显示「省 0%」
		{18_000_000, 72_000_000, 31_185_000, ptr64(10_000)}, // 正好 1%
		{0, 72_000_000, 1, nil},                             // 没有参考价
		{18_000_000, 0, 1, nil},
		{18_000_000, 72_000_000, 0, ptr64(1_000_000)},
	}
	for i, c := range cases {
		got := SaveVsRef(w, c.refIn, c.refOut, c.cmp)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Fatalf("case %d: got %v want %v", i, deref(got), deref(c.want))
		}
	}
	// buyer 挂牌用有效综合单价比价
	e := int64(33_000_000)
	if v := quoteCompareComposite(30_000_000, QuoteOverhead{EffectiveCompositeMicrosPerM: &e}); v != 33_000_000 {
		t.Fatalf("compare %d", v)
	}
	if v := quoteCompareComposite(30_000_000, QuoteOverhead{}); v != 30_000_000 {
		t.Fatalf("compare seller %d", v)
	}
	if v := OutTPSMilli(60_000, 1_200_000); v == nil || *v != 50_000 {
		t.Fatalf("tps %v", v)
	}
	if OutTPSMilli(10, 0) != nil || OutTPSMilli(0, 10) != nil {
		t.Fatal("tps empty")
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// 买家端展示：行情表 / 模型详情 / 报价表 / 挂牌详情的「较官方价省」，报价表与挂牌详情的吞吐、24 小时色条、数据政策，
// 模型 7 天趋势；平台采购挂牌没填数据政策时取采购单数据条款，不暴露供应商资产名。
func TestFirstBatchMarket(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// A 当前桶补吞吐样本：60 条、60000 token、1200 秒 → 50 token/s；3 小时前 10 条（样本合计 70 ≥ 50）
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: w.now, Req: 60, Success: 57, E429: 2, TTFT: 400, In: 6000, Out: 2000,
		TputTokens: 60_000, TputMs: 1_200_000, TputN: 60})
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: w.now.Add(-3 * time.Hour), Req: 40, Success: 38, E429: 1, TTFT: 600, In: 4000, Out: 1000,
		ReversedN: 2, ReversedTokens: 500, MeterDev: 1, Estimated: 2, TputTokens: 10_000, TputMs: 100_000, TputN: 10})
	// A 6 小时前整小时被限流：120 条全是 429（色条这一格是 limited，不是「没有请求」）
	testfx.Stats(t, p, w.lA, testfx.Stat{Bucket: w.now.Add(-6 * time.Hour), Req: 120, E429: 120})
	// B 只有 5 条吞吐样本：样本不足对外为 null
	testfx.Stats(t, p, w.lB, testfx.Stat{Bucket: w.now.Add(-10 * time.Minute), Req: 100, Success: 90, TTFT: 1000, In: 100, Out: 100,
		TputTokens: 5000, TputMs: 50_000, TputN: 5})
	// 数据政策：A 卖家自报；C（官方直连）公示中的更差变更
	exec(`UPDATE listings SET data_policy = '{"retention":"none","training":false,"region":"domestic"}', data_policy_updated_at = $2 WHERE id = $1`, w.lA, w.now.Add(-time.Hour))
	exec(`UPDATE listings SET data_policy = '{"policy_url":"https://openai.com/policies"}', data_policy_pending = '{}', data_policy_effective_at = $2 WHERE id = $1`,
		w.lC, w.now.Add(time.Hour))
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var tps *int64
	var tn int32
	if err := p.QueryRow(ctx, `SELECT out_tps_milli, tput_n FROM listing_metrics WHERE listing_id = $1 AND time_window = 3`, w.lA).Scan(&tps, &tn); err != nil {
		t.Fatal(err)
	}
	// (60000 + 10000) ÷ (1200 + 100) 秒 = 53.846 token/s
	if tps == nil || *tps != 53_846 || tn != 70 {
		t.Fatalf("A 24h tps %v n %d", deref(tps), tn)
	}

	// 行情表与模型详情：最低价 = A（15 / 75 → 综合 30）对官方 31.5 → 省 47619 ppm
	r := call(t, w.h.ticker, ctx, "/api/market/ticker", nil, nil)
	var tk Ticker
	if err := json.Unmarshal([]byte(r.Raw), &tk); err != nil {
		t.Fatal(err)
	}
	for _, it := range tk.Items {
		if it.ModelCode == "gpt-4o" && (it.SaveVsRefPPM == nil || *it.SaveVsRefPPM != 47_619) {
			t.Fatalf("ticker save %v", deref(it.SaveVsRefPPM))
		}
	}
	r = call(t, w.h.model, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	if st := r.Body["stats"].(map[string]any); num(st["save_vs_ref_ppm"]) != 47_619 {
		t.Fatalf("model save %v", st)
	}

	// 报价表
	r = call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	byShort := map[string]map[string]any{}
	for _, it := range r.Body["items"].([]any) {
		q := it.(map[string]any)
		byShort[q["short_code"].(string)] = q
	}
	qa, qb, qc := byShort[w.shA], byShort[w.shB], byShort[w.shC]
	if num(qa["save_vs_ref_ppm"]) != 47_619 || qc["save_vs_ref_ppm"] != nil { // C 20.5 / 102.5 比官方贵
		t.Fatalf("quote save A=%v C=%v", qa["save_vs_ref_ppm"], qc["save_vs_ref_ppm"])
	}
	if num(qa["out_tps_24h_milli"]) != 53_846 || num(qa["tput_n_24h"]) != 70 || qb["out_tps_24h_milli"] != nil || num(qb["tput_n_24h"]) != 5 {
		t.Fatalf("quote tps A=%v/%v B=%v/%v", qa["out_tps_24h_milli"], qa["tput_n_24h"], qb["out_tps_24h_milli"], qb["tput_n_24h"])
	}
	up := qa["uptime_24h"].([]any)
	if len(up) != 24 {
		t.Fatalf("uptime len %d", len(up))
	}
	last := up[23].(map[string]any) // 当前小时：A 当前桶 60 请求，57 ÷ 58
	if num(last["sample_n"]) < 60 || last["level"] != UptimeOK {
		t.Fatalf("uptime last %v", last)
	}
	levels := map[string]int{}
	for _, s := range up {
		levels[s.(map[string]any)["level"].(string)]++
	}
	if levels[UptimeNone] < 20 || levels[UptimeLimited] != 1 {
		t.Fatalf("uptime levels %v", levels)
	}
	for _, s := range up {
		sl := s.(map[string]any)
		switch sl["level"] {
		case UptimeLimited: // 全是 429：有请求、429 数 = 请求数、没有成功率
			if num(sl["sample_n"]) != 120 || num(sl["err_429_n"]) != 120 || sl["success_rate_ppm"] != nil {
				t.Fatalf("limited slot %v", sl)
			}
		case UptimeNone:
			if num(sl["sample_n"]) != 0 || num(sl["err_429_n"]) != 0 {
				t.Fatalf("none slot %v", sl)
			}
		}
	}
	if num(last["err_429_n"]) != 2 {
		t.Fatalf("uptime last 429 %v", last)
	}
	if bl := qb["uptime_24h"].([]any); func() bool {
		for _, s := range bl {
			if s.(map[string]any)["level"] == UptimeDegraded { // B 90%
				return true
			}
		}
		return false
	}() == false {
		t.Fatalf("B uptime %v", bl)
	}
	dp := qa["data_policy"].(map[string]any)
	if dp["retention"] != "none" || dp["training"] != false || dp["region"] != "domestic" || dp["retention_days"] != nil ||
		qa["data_policy_source"] != "seller" || qa["data_policy_updated_at"] == nil || qa["data_policy_pending"] != nil {
		t.Fatalf("A policy %v", qa)
	}
	if qb["data_policy"] != nil || qb["data_policy_source"] != nil { // 未声明
		t.Fatalf("B policy %v %v", qb["data_policy"], qb["data_policy_source"])
	}
	cp := qc["data_policy"].(map[string]any)
	if cp["policy_url"] != "https://openai.com/policies" || qc["data_policy_effective_at"] == nil {
		t.Fatalf("C policy %v", qc)
	}
	if pend, ok := qc["data_policy_pending"].(map[string]any); !ok || pend["policy_url"] != nil {
		t.Fatalf("C pending %v", qc["data_policy_pending"])
	}

	// 挂牌详情
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shA}, nil)
	if r.Code != 200 || num(r.Body["save_vs_ref_ppm"]) != 47_619 || len(r.Body["uptime_24h"].([]any)) != 24 || r.Body["data_policy_source"] != "seller" {
		t.Fatalf("listing %s", r.Raw)
	}
	found := false
	for _, m := range r.Body["metrics"].([]any) {
		mm := m.(map[string]any)
		if mm["window"] == "24h" {
			found = num(mm["out_tps_milli"]) == 53_846 && num(mm["tput_n"]) == 70
		}
	}
	if !found {
		t.Fatalf("listing metrics %v", r.Body["metrics"])
	}

	// 模型 7 天趋势：合计曲线 28 个点，含吞吐
	r = call(t, w.h.trend, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 || r.Body["range"] != "7d" || num(r.Body["step_seconds"]) != 6*3600 {
		t.Fatalf("trend %s", r.Raw)
	}
	pts := r.Body["points"].([]any)
	if len(pts) != 28 {
		t.Fatalf("trend points %d", len(pts))
	}
	var withTPS int
	for _, x := range pts {
		if x.(map[string]any)["out_tps_milli"] != nil {
			withTPS++
		}
	}
	if withTPS == 0 {
		t.Fatalf("trend no tps %s", r.Raw)
	}
	if r := call(t, w.h.trend, ctx, "/x?range=30d", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatalf("trend bad range %d", r.Code)
	}
	t24 := call(t, w.h.trend, ctx, "/x?range=24h", map[string]string{"code": "gpt-4o"}, nil)
	if t24.Code != 200 || len(t24.Body["points"].([]any)) != 24 {
		t.Fatalf("trend 24h %s", t24.Raw)
	}
	// 趋势走缓存：新写入的明细桶在 TrendTTL 内不进结果；缓存过期（这里直接删键）后才重算
	testfx.Stats(t, p, w.lB, testfx.Stat{Bucket: w.now.Add(-2 * time.Hour), Req: 30, Success: 30, TTFT: 300})
	if again := call(t, w.h.trend, ctx, "/x?range=24h", map[string]string{"code": "gpt-4o"}, nil); again.Raw != t24.Raw {
		t.Fatalf("trend not cached:\n%s\n%s", t24.Raw, again.Raw)
	}
	if ttl := w.h.cache.R.TTL(ctx, w.h.cache.trendKey("gpt-4o", "24h")).Val(); ttl <= 0 || ttl > TrendTTL {
		t.Fatalf("trend cache ttl %v", ttl)
	}
	w.h.cache.R.Del(ctx, w.h.cache.trendKey("gpt-4o", "24h"))
	if fresh := call(t, w.h.trend, ctx, "/x?range=24h", map[string]string{"code": "gpt-4o"}, nil); fresh.Raw == t24.Raw {
		t.Fatal("trend not recomputed after cache expiry")
	}
	// 逐挂牌曲线也带吞吐
	r = call(t, w.h.metrics, ctx, "/x?range=24h&listings="+w.shA, map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 {
		t.Fatalf("metrics %s", r.Raw)
	}
	series := r.Body["series"].([]any)[0].(map[string]any)["points"].([]any)
	if lastPt := series[len(series)-1].(map[string]any); num(lastPt["out_tps_milli"]) != 50_000 || num(lastPt["tput_n"]) != 60 {
		t.Fatalf("metrics last point %v", lastPt)
	}
}

// 平台采购挂牌没填数据政策时取采购单数据条款（data_policy_source = procurement），不出现供应商资产名。
func TestFirstBatchPODataTerms(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET nickname = '平台自营' WHERE id = $1`, w.s3)
	var assetID int64
	if err := p.QueryRow(ctx, `SELECT asset_id FROM listings WHERE id = $1`, w.lA).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	poID, itemID := ids.New(), ids.New()
	exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, supplier_type, status, payment_terms, valid_from, valid_to, created_by, data_terms)
		VALUES ($1, 'PO1', $2, 2, 6, 3, now() - interval '1 day', now() + interval '1 day', 1,
		'{"retention":"temporary","retention_days":7,"training":false,"region":"domestic","note":"供应商承诺 7 天内删除"}')`, poID, w.s1)
	exec(`INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm) VALUES ($1, $2, $3, 'gpt-4o', $4, 100, 100, 100, 100, 100, 100, 100, 100, 1, 1)`,
		itemID, poID, assetID, w.lA)
	lid, short := ids.New(), ids.ShortCode()
	exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, po_item_id)
		SELECT $1, asset_id, $2, model_code, upstream_model, protocol, source_tag, $3, 4, 1, $4 FROM listings WHERE id = $5`, lid, w.s3, short, itemID, w.lA)
	pid := ids.New()
	exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 16000000, 80000000, 16000000, 16000000, '2026-01-01')`, pid, lid)
	exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	var po map[string]any
	for _, it := range r.Body["items"].([]any) {
		if q := it.(map[string]any); q["short_code"] == short {
			po = q
		}
	}
	if po == nil || po["asset_name"] == "云栈-主" || po["data_policy_source"] != "procurement" {
		t.Fatalf("po quote %v", po)
	}
	dp := po["data_policy"].(map[string]any)
	if dp["retention"] != "temporary" || num(dp["retention_days"]) != 7 || dp["note"] != "供应商承诺 7 天内删除" {
		t.Fatalf("po policy %v", dp)
	}
	// (16 × 3 + 80) ÷ 4 = 32 > 31.5：不显示「省」
	if po["save_vs_ref_ppm"] != nil {
		t.Fatalf("po save %v", po["save_vs_ref_ppm"])
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": short}, nil)
	if r.Code != 200 || r.Body["data_policy_source"] != "procurement" || r.Body["asset_name"] == "云栈-主" {
		t.Fatalf("po listing %s", r.Raw)
	}
}

func TestDataPolicyLenient(t *testing.T) {
	// 库里不规范的值逐项按未声明处理，不报错
	p := datapolicy.Lenient([]byte(`{"retention":"forever","retention_days":30,"training":"yes","region":"overseas","policy_url":"ftp://x","note":"  "}`))
	if p == nil || p.Retention != nil || p.RetentionDays != nil || p.Training != nil || p.Region == nil || *p.Region != "overseas" || p.PolicyURL != nil || p.Note != nil {
		t.Fatalf("lenient %+v", p)
	}
	if datapolicy.Lenient([]byte(`{}`)) != nil || datapolicy.Lenient(nil) != nil || datapolicy.Lenient([]byte(`[1]`)) != nil {
		t.Fatal("lenient empty")
	}
}
