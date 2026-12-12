package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
)

// 汇总表按官方参考价估算的成本（只算计费成功、有参考价的），总览「本月」与按卖家分组。
// seed 的参考价：gpt-4o 输入 18、输出 72、缓存读写同输入；qwen-max 输入 2.4、输出 9.6（元 / 百万 Token）。
//
//	今天：gpt-4o 1000/200 → 32,400；gpt-4o 500/100 + 缓存读 50 → 17,100；qwen-max 100/100 → 1,200；失败、拦截不计
//	昨天：gpt-4o 100/10 → 2,520（实付 10,000，多付）；3 天前同样 2,520（实付 7,000）
func TestRefCostMonthAndSellerGroup(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)

	r := call(t, f.h.buyUsage, ctx, "/x")
	items := r.Body["items"].([]any)
	today := items[6].(map[string]any)
	if num(today["ref_cost_micros"]) != 50_700 || num(today["ref_base_micros"]) != 46_200 {
		t.Fatalf("today ref %v", today)
	}
	if d3 := items[3].(map[string]any); num(d3["ref_cost_micros"]) != 2_520 || num(d3["ref_base_micros"]) != 7_000 {
		t.Fatalf("3 days ago (daily table) %v", d3)
	}
	sum := r.Body["summary"].(map[string]any)
	if num(sum["ref_cost_micros"]) != 50_700+2_520*2 || num(sum["ref_base_micros"]) != 46_200+10_000+7_000 {
		t.Fatalf("summary ref %v", sum)
	}

	// 按卖家分组：云栈（第三方）在前，自营卖家没设昵称时写「SpeedToken 自营」；拦截那条没有卖家
	r = call(t, f.h.buyUsage, ctx, "/x?group_by=seller")
	items = r.Body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("by seller %s", r.Raw)
	}
	first := items[0].(map[string]any)
	if first["seller_id"] != ids.Format(ids.User, f.seller) || num(first["cost_micros"]) != 62_000 {
		t.Fatalf("by seller first %v", first)
	}
	var self map[string]any
	for _, it := range items {
		if m := it.(map[string]any); m["seller_id"] == ids.Format(ids.User, f.selfOp) {
			self = m
		}
	}
	if self == nil || self["self_operated"] != true || self["seller_name"] == nil {
		t.Fatalf("self-operated seller %s", r.Raw)
	}

	// 总览「本月」：按本月 1 日起算，昨天、3 天前是否在本月看今天的日期
	r = call(t, f.h.overview, ctx, "/x")
	m := r.Body["buy"].(map[string]any)["month"].(map[string]any)
	monthStart := time.Date(f.today.Year(), f.today.Month(), 1, 0, 0, 0, 0, f.today.Location())
	wantCost, wantRef, wantRelay := int64(46_200), int64(50_700), int64(45_000)
	for _, d := range []struct {
		day       time.Time
		cost, ref int64
	}{{f.yday, 10_000, 2_520}, {f.today.AddDate(0, 0, -3), 7_000, 2_520}} {
		if !d.day.Before(monthStart) {
			wantCost, wantRef, wantRelay = wantCost+d.cost, wantRef+d.ref, wantRelay+d.cost
		}
	}
	src := m["by_source_cost_micros"].(map[string]any)
	if m["from"] != monthStart.Format(time.DateOnly) || num(m["cost_micros"]) != wantCost || num(m["ref_cost_micros"]) != wantRef ||
		num(m["seller_n"]) != 2 || num(m["listing_n"]) != 2 || num(src["self"]) != 1_200 || num(src["relay"]) != wantRelay || num(src["official"]) != 0 {
		t.Fatalf("month %v", m)
	}

	// 新用户：本月全 0，来源三项都在
	other := testfx.User(t, f.d.DB)
	r = call(t, f.h.overview, testfx.UserCtx(context.Background(), other), "/x")
	m = r.Body["buy"].(map[string]any)["month"].(map[string]any)
	if num(m["cost_micros"]) != 0 || num(m["seller_n"]) != 0 || len(m["by_source_cost_micros"].(map[string]any)) != 3 {
		t.Fatalf("empty month %v", m)
	}
}
