package market

// 卖家经营分析测试：纯函数（失败归类、价格位置、经营提示）+ 接口（份额、价格位置、质量、收入、失败分布、本人校验）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestFailClass(t *testing.T) {
	cases := []struct {
		st   int
		code string
		cd   bool
		want string
	}{
		{499, "client_disconnected", true, FailClientClosed},
		{502, "", true, FailClientClosed},
		{429, "rate_limit_exceeded", false, FailRateLimited},
		{504, "", false, FailTimeout},
		{502, "upstream_timeout", false, FailTimeout},
		{200, "upstream_error", false, FailStreamBroken},
		{502, "upstream_error", false, FailUpstream},
		{500, "", false, FailUpstream},
		{404, "model_not_found", false, FailRejected},
		{0, "", false, FailOther},
	}
	for _, c := range cases {
		if got := failClass(c.st, c.code, c.cd); got != c.want {
			t.Errorf("failClass(%d,%q,%v) = %s，期望 %s", c.st, c.code, c.cd, got, c.want)
		}
	}
	got := sortFails(map[string]int64{FailUpstream: 3, FailRateLimited: 5, FailTimeout: 3, FailOther: 0})
	if len(got) != 3 || got[0].Class != FailRateLimited || got[1].Class != FailTimeout || got[2].Class != FailUpstream || got[0].Label == "" {
		t.Fatalf("排序：%+v", got)
	}
}

func TestPricePosition(t *testing.T) {
	p := pricePosition(100, nil)
	if p.Band != "only" || p.PosPPM != nil || p.Total != 1 {
		t.Fatalf("只有自己：%+v", p)
	}
	p = pricePosition(100, []int64{200})
	if p.Band != "few" || *p.PosPPM != 0 {
		t.Fatalf("两家、自己便宜：%+v", p)
	}
	// 自己最便宜
	p = pricePosition(10, []int64{20, 30, 40, 50})
	if p.Band != "cheapest20" || p.Cheaper != 0 || *p.PosPPM != 0 || p.MinMicros != 10 || p.MedianMicros != 30 {
		t.Fatalf("最便宜：%+v", p)
	}
	// 自己最贵
	p = pricePosition(60, []int64{20, 30, 40, 50})
	if p.Band != "top30" || p.Cheaper != 4 || *p.PosPPM != 1_000_000 || p.Total != 5 {
		t.Fatalf("最贵：%+v", p)
	}
	// 中间：4 个比你便宜里 2 个 → 0.5 → upper
	p = pricePosition(35, []int64{20, 30, 40, 50})
	if p.Band != "upper" || p.Cheaper != 2 {
		t.Fatalf("中间：%+v", p)
	}
	// 同价不算比你便宜，但也不算「最便宜的 20%」：与别家同为最低价（同价算一半）
	p = pricePosition(30, []int64{30, 30, 40})
	if p.Cheaper != 0 || p.Same != 2 || p.Band != "tied_lowest" || p.BandLabel != "与 2 家同为最低价" || *p.PosPPM != 333_333 || p.MedianMicros != 30 {
		t.Fatalf("同价：%+v", p)
	}
	// 全市场同价：在正中间，不是「最便宜的 20%」
	p = pricePosition(50, []int64{50, 50, 50, 50})
	if p.Band != "tied_lowest" || *p.PosPPM != 500_000 {
		t.Fatalf("全同价：%+v", p)
	}
	// 有比你便宜的、也有同价的：标签带上同价家数
	p = pricePosition(40, []int64{10, 40, 50, 60, 70})
	if p.Band != "lower" || !strings.Contains(p.BandLabel, "与 1 家同价") || *p.PosPPM != 300_000 {
		t.Fatalf("部分同价：%+v", p)
	}
	// 两家同价
	if p = pricePosition(30, []int64{30}); p.Band != "few" || !strings.Contains(p.BandLabel, "同价") {
		t.Fatalf("两家同价：%+v", p)
	}
}

func TestBuildHints(t *testing.T) {
	has := func(hs []string, sub string) bool {
		for _, h := range hs {
			if strings.Contains(h, sub) {
				return true
			}
		}
		return false
	}
	// 不在售
	hs := BuildHints(HintInput{Listed: false})
	if len(hs) != 1 || !has(hs, "不在售") {
		t.Fatalf("不在售：%v", hs)
	}
	// 没有候选
	hs = BuildHints(HintInput{Listed: true, Days: 7})
	if !has(hs, "没有作为路由候选") {
		t.Fatalf("没有候选：%v", hs)
	}
	back := pricePosition(60, []int64{20, 30, 40, 50})
	front := pricePosition(10, []int64{20, 30, 40, 50})
	// 份额低（5% vs 平均 25%）+ 价格后 30% → 可考虑调价
	low := RouteShare{CandidateN: 1000, SelectedN: 50, SharePPM: i64p(50_000), ModelSharePPM: i64p(250_000)}
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: low, Price: &back})
	if !has(hs, "份额低于同模型平均，且价格在同模型在售挂牌的后 30%，可考虑调价") {
		t.Fatalf("低份额 + 价高：%v", hs)
	}
	for _, h := range hs {
		if strings.Contains(h, "保证") || strings.Contains(h, "一定") {
			t.Fatalf("提示不能承诺效果：%s", h)
		}
	}
	// 份额低 + 成功率低于中位数 + 首字延迟慢
	q := Quality{ReqN: 1000, SuccessRatePPM: i64p(900_000), ModelSuccessPPM: i64p(990_000), TTFTP50Ms: i64p(3000), ModelTTFTP50Ms: i64p(1000)}
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: low, Price: &front, Quality: q})
	if !has(hs, "成功率 90.0% 低于同模型中位数 99.0%") || !has(hs, "首字延迟 3000 毫秒") || has(hs, "可考虑调价") {
		t.Fatalf("低份额 + 质量差：%v", hs)
	}
	// 份额低但价格、质量都不落后
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: low, Price: &front})
	if !has(hs, "可继续观察") {
		t.Fatalf("低份额 + 无明显短板：%v", hs)
	}
	// 份额高且最便宜 20%
	high := RouteShare{CandidateN: 1000, SelectedN: 400, SharePPM: i64p(400_000), ModelSharePPM: i64p(250_000)}
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: high, Price: &front})
	if !has(hs, "再降价对份额的帮助可能有限") {
		t.Fatalf("高份额 + 最便宜：%v", hs)
	}
	// 份额高但与别家同为最低价：不说「再降价帮助有限」，改说略降可成唯一最低价
	tied := pricePosition(50, []int64{50, 50, 50, 50})
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: high, Price: &tied})
	if has(hs, "再降价对份额的帮助可能有限") || !has(hs, "同为同模型最低价") {
		t.Fatalf("高份额 + 同价最低：%v", hs)
	}
	// 候选少
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: RouteShare{CandidateN: 20, SelectedN: 1, SharePPM: i64p(50_000), ModelSharePPM: i64p(250_000)}, Price: &back})
	if !has(hs, "只作为候选 20 次") || !has(hs, "价格在同模型在售挂牌的后 30%") {
		t.Fatalf("候选少：%v", hs)
	}
	// 失败以 429 为主
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: high, Quality: Quality{ReqN: 100}, FailN: 20, TopFail: FailRateLimited, RPMLimit: 60})
	if !has(hs, "上游限速（429）为主") || !has(hs, "上限 60") {
		t.Fatalf("429：%v", hs)
	}
	// 失败少不提示
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: high, Quality: Quality{ReqN: 1000}, FailN: 20, TopFail: FailRateLimited})
	if has(hs, "429") {
		t.Fatalf("失败占比低于 5%% 不提示：%v", hs)
	}
	// 没有短板
	hs = BuildHints(HintInput{Listed: true, Days: 7, Route: RouteShare{CandidateN: 1000, SelectedN: 250, SharePPM: i64p(250_000), ModelSharePPM: i64p(250_000)}})
	if len(hs) != 1 || !has(hs, "没有明显短板") {
		t.Fatalf("无短板：%v", hs)
	}
}

func TestSellerAnalyticsAPI(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := testfx.Deps(t, now)
	h := &handlers{d: d, cache: &Cache{}}
	p := d.DB
	ctx := context.Background()
	testfx.Partitions(t, p, 10)
	testfx.Model(t, p, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	me := testfx.Seller(t, p, enum.KYCEnterprise, false)
	other := testfx.Seller(t, p, enum.KYCEnterprise, false)
	buyer := testfx.User(t, p)
	aMe := testfx.Asset(t, p, me, "我的站", "relay-me.example.com", false)
	aMe2 := testfx.Asset(t, p, me, "我的备用", "relay-me2.example.com", false)
	aO := testfx.Asset(t, p, other, "别家", "relay-o.example.com", false)
	// 我的挂牌最贵（综合单价 (3×30+90)/4 = 45）；别家 4 个都更便宜；我的另一个已暂停
	mine, _ := testfx.Listing(t, p, aMe, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 30_000_000, PriceOut: 90_000_000})
	paused, _ := testfx.Listing(t, p, aMe2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 1_000_000, PriceOut: 1_000_000, Status: enum.ListingPaused})
	var others []int64
	for i, pr := range []int64{10_000_000, 12_000_000, 14_000_000, 16_000_000} {
		a := aO
		if i > 0 {
			a = testfx.Asset(t, p, other, "别家"+ids.ShortCode(), "relay-o"+ids.ShortCode()+".example.com", false)
		}
		l, _ := testfx.Listing(t, p, a, testfx.ListingOpt{Model: "gpt-4o", PriceIn: pr, PriceOut: pr * 4})
		others = append(others, l)
	}
	today := now.In(clock.Shanghai).Format(time.DateOnly)
	yday := now.In(clock.Shanghai).AddDate(0, 0, -1).Format(time.DateOnly)
	old := now.In(clock.Shanghai).AddDate(0, 0, -20).Format(time.DateOnly)
	route := func(lid int64, day string, c, s int64) {
		if _, err := p.Exec(ctx, `INSERT INTO listing_route_daily (listing_id, day, candidate_n, selected_n) VALUES ($1, $2::date, $3, $4)`, lid, day, c, s); err != nil {
			t.Fatal(err)
		}
	}
	// 我：两天共候选 1000、选中 50（5%）；20 天前的不进 7 天
	route(mine, today, 600, 30)
	route(mine, yday, 400, 20)
	route(mine, old, 999, 999)
	// 别家合计：候选 4000、选中 950 → 全模型 Σselected 1000 ÷ Σcandidate 5000 = 20%
	for i, l := range others {
		route(l, today, 1000, []int64{400, 300, 150, 100}[i])
	}
	// 质量：今天 100 请求成功 90、429 有 5 → 90 / 95
	testfx.Stats(t, p, mine, testfx.Stat{Bucket: now.Add(-time.Minute), Req: 100, Success: 90, E429: 5, TTFT: 800})
	// 收入与失败
	testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: mine, Model: "gpt-4o", BuyerCost: 1000, Income: 900, At: now.Add(-time.Minute)})
	testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: mine, Model: "gpt-4o", BuyerCost: 2000, Income: 1800, At: now.Add(-2 * time.Minute)})
	for i := 0; i < 3; i++ {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: mine, Model: "gpt-4o", BillingState: enum.BillingFailed, StatusCode: 429, At: now.Add(-time.Minute)})
	}
	id := testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: mine, Model: "gpt-4o", BillingState: enum.BillingFailed, StatusCode: 502, At: now.Add(-time.Minute)})
	if _, err := p.Exec(ctx, `UPDATE usage_records SET error_code = 'upstream_error' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	// 买家侧 400 不计
	testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: mine, Model: "gpt-4o", BillingState: enum.BillingFailed, StatusCode: 400, At: now.Add(-time.Minute)})
	// 别人的收入不进我的
	testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: other, ListingID: others[0], Model: "gpt-4o", BuyerCost: 5000, Income: 4500, At: now.Add(-time.Minute)})

	uctx := testfx.UserCtx(ctx, me)
	r := call(t, h.sellerAnalytics, uctx, "/api/console/sell/analytics?days=7", nil, nil)
	if r.Code != 200 {
		t.Fatalf("概览：%d %s", r.Code, r.Raw)
	}
	ls := r.Body["listings"].([]any)
	if len(ls) != 2 {
		t.Fatalf("应列出在售与暂停的 2 个挂牌：%s", r.Raw)
	}
	var lm, lp map[string]any
	for _, x := range ls {
		m := x.(map[string]any)
		switch m["listing_id"] {
		case ids.Format(ids.Listing, mine):
			lm = m
		case ids.Format(ids.Listing, paused):
			lp = m
		}
	}
	if lm == nil || lp == nil {
		t.Fatalf("挂牌不对：%s", r.Raw)
	}
	rt := lm["route"].(map[string]any)
	if rt["candidate_n"].(float64) != 1000 || rt["selected_n"].(float64) != 50 || rt["share_ppm"].(float64) != 50_000 || rt["model_share_ppm"].(float64) != 200_000 {
		t.Fatalf("份额：%v", rt)
	}
	pr := lm["price"].(map[string]any)
	if pr["band"] != "top30" || pr["cheaper"].(float64) != 4 || pr["total"].(float64) != 5 {
		t.Fatalf("价格位置：%v", pr)
	}
	q := lm["quality"].(map[string]any)
	if q["req_n"].(float64) != 100 || q["success_rate_ppm"].(float64) != 947_368 || q["ttft_p50_ms"].(float64) != 800 {
		t.Fatalf("质量：%v", q)
	}
	if lm["income_micros"].(float64) != 2700 || lm["charged_n"].(float64) != 2 || lm["fail_n"].(float64) != 4 {
		t.Fatalf("收入与失败：%v %v %v", lm["income_micros"], lm["charged_n"], lm["fail_n"])
	}
	fs := lm["failures"].([]any)
	if len(fs) != 2 || fs[0].(map[string]any)["class"] != FailRateLimited || fs[0].(map[string]any)["n"].(float64) != 3 ||
		fs[1].(map[string]any)["class"] != FailUpstream {
		t.Fatalf("失败分布：%v", fs)
	}
	hints := lm["hints"].([]any)
	joined := ""
	for _, x := range hints {
		joined += x.(string) + "\n"
	}
	if !strings.Contains(joined, "可考虑调价") {
		t.Fatalf("应提示调价：%s", joined)
	}
	if !strings.Contains(lp["hints"].([]any)[0].(string), "不在售") {
		t.Fatalf("暂停挂牌提示：%v", lp["hints"])
	}
	// 暂停挂牌也给价格位置（按假如恢复在售比较）
	if lp["price"].(map[string]any)["band"] != "cheapest20" {
		t.Fatalf("暂停挂牌价格位置：%v", lp["price"])
	}
	// 按模型汇总：市场占比 = 50 ÷ 1000
	ms := r.Body["models"].([]any)
	if len(ms) != 1 {
		t.Fatalf("模型：%v", ms)
	}
	m0 := ms[0].(map[string]any)
	if m0["listing_n"].(float64) != 2 || m0["market_share_ppm"].(float64) != 50_000 || m0["income_micros"].(float64) != 2700 {
		t.Fatalf("模型汇总：%v", m0)
	}
	if m0["best_price"].(map[string]any)["band"] != "top30" {
		t.Fatalf("模型最好价格只看在售：%v", m0["best_price"])
	}
	// 趋势：7 天，最后一天是今天
	tr := r.Body["trend"].([]any)
	if len(tr) != 7 || tr[6].(map[string]any)["day"] != today {
		t.Fatalf("趋势：%v", tr)
	}
	var sumC, sumInc float64
	for _, x := range tr {
		sumC += x.(map[string]any)["candidate_n"].(float64)
		sumInc += x.(map[string]any)["income_micros"].(float64)
	}
	if sumC != 1000 || sumInc != 2700 {
		t.Fatalf("趋势合计：%v %v", sumC, sumInc)
	}
	if r.Body["notice"] == "" || len(r.Body["failures"].([]any)) != 2 {
		t.Fatalf("说明与总失败：%s", r.Raw)
	}
	// 30 天包含 20 天前的份额
	r = call(t, h.sellerAnalytics, uctx, "/api/console/sell/analytics?days=30", nil, nil)
	if r.Code != 200 || len(r.Body["trend"].([]any)) != 30 {
		t.Fatalf("30 天：%d %s", r.Code, r.Raw)
	}
	for _, x := range r.Body["listings"].([]any) {
		m := x.(map[string]any)
		if m["listing_id"] == ids.Format(ids.Listing, mine) && m["route"].(map[string]any)["candidate_n"].(float64) != 1999 {
			t.Fatalf("30 天份额：%v", m["route"])
		}
	}
	// 参数校验、模型过滤
	if r := call(t, h.sellerAnalytics, uctx, "/api/console/sell/analytics?days=31", nil, nil); r.Code != 400 {
		t.Fatalf("days=31 应 400：%d", r.Code)
	}
	if r := call(t, h.sellerAnalytics, uctx, "/api/console/sell/analytics?model=qwen-max", nil, nil); r.Code != 200 || len(r.Body["listings"].([]any)) != 0 {
		t.Fatalf("模型过滤：%d %s", r.Code, r.Raw)
	}
	// 单挂牌
	r = call(t, h.sellerAnalyticsListing, uctx, "/", map[string]string{"id": ids.Format(ids.Listing, mine)}, nil)
	if r.Code != 200 || r.Body["listing"].(map[string]any)["income_micros"].(float64) != 2700 || len(r.Body["trend"].([]any)) != 7 {
		t.Fatalf("单挂牌：%d %s", r.Code, r.Raw)
	}
	// 别人的挂牌 404；乱写的 ID 404
	if r := call(t, h.sellerAnalyticsListing, uctx, "/", map[string]string{"id": ids.Format(ids.Listing, others[0])}, nil); r.Code != 404 {
		t.Fatalf("别人的挂牌应 404：%d", r.Code)
	}
	if r := call(t, h.sellerAnalyticsListing, uctx, "/", map[string]string{"id": "bad"}, nil); r.Code != 404 {
		t.Fatalf("坏 ID 应 404：%d", r.Code)
	}
	// 别的卖家看不到我的数据
	r = call(t, h.sellerAnalytics, testfx.UserCtx(ctx, other), "/api/console/sell/analytics", nil, nil)
	for _, x := range r.Body["listings"].([]any) {
		if x.(map[string]any)["listing_id"] == ids.Format(ids.Listing, mine) {
			t.Fatal("看到了别人的挂牌")
		}
	}
}

func TestSellerQualityHints(t *testing.T) {
	in := HintInput{
		Listed: true, MinSamples: 50,
		Recent: &RecentQuality{Status: "attention", Ongoing: []OngoingIssue{{Issue: "failure", Trend: "worse"}}},
		Price:  &PricePos{Total: 5, PosPPM: i64p(900_000)},
		Route:  RouteShare{CandidateN: 400, SharePPM: i64p(10000), ModelSharePPM: i64p(300000)},
	}
	if hs := strings.Join(BuildHints(in), ""); !strings.Contains(hs, "连续两小时") || strings.Contains(hs, "调价") {
		t.Fatalf("优先排查持续异常，得到 %s", hs)
	}
	in.Recent, in.Price = nil, nil
	in.Quality = Quality{ReqN: 100, Err429N: 99, SuccessRatePPM: i64p(100_000), ModelSuccessPPM: i64p(990_000)}
	if hs := strings.Join(BuildHints(in), ""); !strings.Contains(hs, "样本不足") || strings.Contains(hs, "建议先看") {
		t.Fatalf("限流后样本不足，得到 %s", hs)
	}
	in.Quality.Err429N, in.ClientClosed = 0, 30
	if hs := strings.Join(BuildHints(in), ""); !strings.Contains(hs, "客户端断开") || strings.Contains(hs, "建议先看") {
		t.Fatalf("客户端断开，得到 %s", hs)
	}
}
