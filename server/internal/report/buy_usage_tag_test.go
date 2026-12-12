package report

import (
	"context"
	"fmt"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
)

// 按用量标签分组 / 筛选读 usage_records 明细，口径与汇总表一致（不打标签时合计相同）。
func TestBuyUsageByTag(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	p := f.d.DB
	ctx := context.Background()
	// 今天前两条（30,000 + 15,000）打 alpha；昨天那条（10,000）打 beta；其余不打
	if _, err := p.Exec(ctx, `UPDATE usage_records SET usage_tag = 'alpha' WHERE user_id = $1 AND buyer_cost IN (30000, 15000)`, f.buyer); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE usage_records SET usage_tag = 'beta' WHERE user_id = $1 AND buyer_cost = 10000`, f.buyer); err != nil {
		t.Fatal(err)
	}
	uctx := testfx.UserCtx(context.Background(), f.buyer)
	base := call(t, f.h.buyUsage, uctx, "/x?group_by=model")
	r := call(t, f.h.buyUsage, uctx, "/x?group_by=tag")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	// 合计与汇总表一致
	if fmt.Sprint(r.Body["summary"]) != fmt.Sprint(base.Body["summary"]) {
		t.Fatalf("summary mismatch:\n tag %v\n roll %v", r.Body["summary"], base.Body["summary"])
	}
	items := r.Body["items"].([]any)
	type row struct {
		tag  string
		cost int64
		req  int64
	}
	want := []row{{"alpha", 45_000, 2}, {"beta", 10_000, 1}, {"", 8_200, 4}}
	if len(items) != len(want) {
		t.Fatalf("by tag %s", r.Raw)
	}
	for i, w := range want {
		it := items[i].(map[string]any)
		if it["tag"] != w.tag || num(it["cost_micros"]) != w.cost || num(it["req_n"]) != w.req {
			t.Fatalf("item %d: %v want %+v", i, it, w)
		}
	}
	// 按标签筛选（按天）：今天 alpha 两条
	r = call(t, f.h.buyUsage, uctx, "/x?tag=alpha")
	days := r.Body["items"].([]any)
	if len(days) != 7 {
		t.Fatalf("days %s", r.Raw)
	}
	if last := days[6].(map[string]any); last["day"] != f.today.Format(time.DateOnly) || num(last["req_n"]) != 2 || num(last["cost_micros"]) != 45_000 {
		t.Fatalf("alpha today %v", last)
	}
	// 只看没打标签的 + 按模型
	r = call(t, f.h.buyUsage, uctx, "/x?group_by=model&untagged=true")
	if s := r.Body["summary"].(map[string]any); num(s["req_n"]) != 4 || num(s["cost_micros"]) != 8_200 {
		t.Fatalf("untagged %s", r.Raw)
	}
	for _, q := range []string{"/x?tag=a&untagged=true", "/x?group_by=tags"} {
		if r := call(t, f.h.buyUsage, uctx, q); r.Code != 400 {
			t.Fatalf("%s: %d", q, r.Code)
		}
	}
	// 其他用户看不到
	other := testfx.User(t, p)
	if r := call(t, f.h.buyUsage, testfx.UserCtx(context.Background(), other), "/x?group_by=tag"); len(r.Body["items"].([]any)) != 0 {
		t.Fatalf("isolation %s", r.Raw)
	}
}

func TestCapTagItems(t *testing.T) {
	rows := map[string]metrics{}
	var items []UsageItem
	var total metrics
	for i := 0; i < tagGroupLimit+5; i++ {
		k := fmt.Sprintf("t%03d", i)
		m := metrics{ReqN: 1, BuyerCost: int64(1000 - i)}
		rows[k] = m
		total.add(m)
		kk := k
		items = append(items, UsageItem{Tag: &kk, BuyStat: buyStat(m)})
	}
	out := capTagItems(items, rows, total)
	if len(out) != tagGroupLimit+1 || !out[tagGroupLimit].Other || out[tagGroupLimit].Tag != nil || out[tagGroupLimit].ReqN != 5 {
		t.Fatalf("cap: len=%d last=%+v", len(out), out[len(out)-1])
	}
	if got := capTagItems(items[:3], rows, total); len(got) != 3 {
		t.Fatal("no cap under limit")
	}
}
