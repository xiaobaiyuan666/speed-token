package market

// 全站状态页、事故公告、自选存账号、7 天最低价走势。

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func findModel(t *testing.T, body map[string]any, code string) map[string]any {
	t.Helper()
	for _, x := range body["models"].([]any) {
		m := x.(map[string]any)
		if m["model_code"] == code {
			return m
		}
	}
	t.Fatalf("状态页没有 %s：%v", code, body["models"])
	return nil
}

// 评估 G2：全部模型样本不足且没有进行中的事故时，全站档位是 unknown（前台「数据不足」），不是「全部服务正常」。
func TestOverallLevelUnknownWhenNoSamples(t *testing.T) {
	page := func(models []string, inc []Incident) *StatusPage {
		p := &StatusPage{Incidents: inc}
		for _, lv := range models {
			p.Models = append(p.Models, StatusModel{Level: lv})
		}
		return p
	}
	cases := []struct {
		name string
		p    *StatusPage
		want string
	}{
		{"没有模型", page(nil, nil), StatusUnknown},
		{"全部样本不足", page([]string{StatusUnknown, StatusUnknown}, nil), StatusUnknown},
		{"有一个正常", page([]string{StatusUnknown, StatusOK}, nil), StatusOK},
		{"有一个降级", page([]string{StatusOK, StatusDegraded, StatusUnknown}, nil), StatusDegraded},
		{"样本不足但有进行中的 minor 事故", page([]string{StatusUnknown}, []Incident{{Active: true, Impact: ImpactMinor}}), StatusDegraded},
		{"已结束的事故不算", page([]string{StatusUnknown}, []Incident{{Active: false, Impact: ImpactMinor}}), StatusUnknown},
	}
	for _, c := range cases {
		if got := overallLevel(c.p); got != c.want {
			t.Errorf("%s：got %s want %s", c.name, got, c.want)
		}
	}
}

func TestStatusPage(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.status, ctx, "/api/market/status", nil, nil)
	if r.Code != 200 {
		t.Fatalf("status %d %s", r.Code, r.Raw)
	}
	m := findModel(t, r.Body, "gpt-4o")
	// 24h：A 98 有效请求（100 − 2 冲正）+ B 100 = 198；成功 93 + 90 = 183；429 = 3 → 183 ÷ 195
	if num(m["sample_n_24h"]) != 198 || num(m["availability_24h_ppm"]) != 183*1_000_000/195 {
		t.Fatalf("24h: %v", m)
	}
	// 7 天再加 A 三天前的 200 / 200
	if num(m["sample_n_7d"]) != 398 || num(m["availability_7d_ppm"]) != 383*1_000_000/395 {
		t.Fatalf("7d: %v", m)
	}
	if m["level"] != StatusDegraded {
		t.Fatalf("93.8%% 应为降级：%v", m["level"])
	}
	if d := m["daily"].([]any); len(d) != StatusDays {
		t.Fatalf("daily %d", len(d))
	}
	// 分挂牌：在售的 A B C D，已暂停的 E 不出现
	ls := m["listings"].([]any)
	if len(ls) != 4 {
		t.Fatalf("listings %v", ls)
	}
	for _, x := range ls {
		l := x.(map[string]any)
		if l["short_code"] == w.shA && num(l["sample_n_24h"]) != 98 {
			t.Fatalf("A: %v", l)
		}
		if l["short_code"] == w.shC && l["availability_24h_ppm"] != nil {
			t.Fatalf("C 没有样本应为 null：%v", l)
		}
	}
	// qwen-max 没有挂牌，不出现
	for _, x := range r.Body["models"].([]any) {
		if x.(map[string]any)["model_code"] == "qwen-max" {
			t.Fatal("没有挂牌的模型不应出现")
		}
	}
}

func TestStatusLevelAndRate(t *testing.T) {
	p := func(v int64) *int64 { return &v }
	cases := []struct {
		in   *int64
		want string
	}{{nil, StatusUnknown}, {p(950_000), StatusOK}, {p(949_999), StatusDegraded}, {p(800_000), StatusDegraded}, {p(799_999), StatusPoor}}
	for _, c := range cases {
		if got := statusLevel(c.in); got != c.want {
			t.Fatalf("%v → %s want %s", c.in, got, c.want)
		}
	}
	// 样本不足给 null；全是 429 时可用率 null
	if a, _ := rate(10, 10, 0, nil, nil, 50); a != nil {
		t.Fatal("样本不足应为 null")
	}
	if a, _ := rate(60, 0, 60, nil, nil, 50); a != nil {
		t.Fatal("全 429 应为 null")
	}
	tw, tn := int64(1000*60), int64(60)
	if a, tt := rate(60, 58, 2, &tw, &tn, 50); a == nil || *a != 1_000_000 || tt == nil || *tt != 1000 {
		t.Fatalf("rate %v %v", a, tt)
	}
}

func TestIncidentsLifecycle(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO staff (id, username, password_hash, role) VALUES (61, 'op61', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	sc := testfx.StaffCtx(ctx, 61, enum.RoleOperator)

	// 校验
	if r := post(t, w.h.createIncident, sc, nil, map[string]any{"title": "x", "impact": "bad"}); r.Code != 400 {
		t.Fatalf("坏 impact 应 400：%d", r.Code)
	}
	if r := post(t, w.h.createIncident, sc, nil, map[string]any{"title": "x", "impact": "major", "models": []string{"nope"}}); r.Code != 400 {
		t.Fatalf("目录外模型应 400：%d", r.Code)
	}
	r := post(t, w.h.createIncident, sc, nil, map[string]any{"title": "gpt-4o 大面积超时", "impact": "major", "models": []string{"gpt-4o", "gpt-4o"}, "body": "排查中"})
	if r.Code != 201 {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	id, _ := r.Body["id"].(string)
	if r.Body["active"] != true || len(r.Body["models"].([]any)) != 1 {
		t.Fatalf("create body %v", r.Body)
	}

	// 前台：进行中、模型行带事故、全站降为 poor
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	st := call(t, w.h.status, ctx, "/api/market/status", nil, nil)
	if st.Body["level"] != StatusPoor || len(st.Body["incidents"].([]any)) != 1 {
		t.Fatalf("status %v", st.Body)
	}
	if ids := findModel(t, st.Body, "gpt-4o")["incident_ids"].([]any); len(ids) != 1 || ids[0] != id {
		t.Fatalf("incident_ids %v", ids)
	}
	act := call(t, w.h.incidents, ctx, "/api/market/incidents?active=1", nil, nil)
	if len(act.Body["items"].([]any)) != 1 {
		t.Fatalf("active %v", act.Body)
	}

	// 修改、进展、恢复
	put := post(t, w.h.updateIncident, sc, map[string]string{"id": id}, map[string]any{"title": "gpt-4o 部分超时", "impact": "minor", "models": []string{}})
	if put.Code != 200 || put.Body["impact"] != "minor" || len(put.Body["models"].([]any)) != 0 {
		t.Fatalf("update %d %v", put.Code, put.Body)
	}
	up := post(t, w.h.addIncidentUpdate, sc, map[string]string{"id": id}, map[string]any{"body": "已定位到上游限流"})
	if up.Code != 201 || len(up.Body["updates"].([]any)) != 1 {
		t.Fatalf("update add %d %v", up.Code, up.Body)
	}
	res := post(t, w.h.resolveIncident, sc, map[string]string{"id": id}, map[string]any{})
	if res.Code != 200 || res.Body["active"] != false || res.Body["resolved_at"] == nil || len(res.Body["updates"].([]any)) != 2 {
		t.Fatalf("resolve %d %v", res.Code, res.Body)
	}
	if again := post(t, w.h.resolveIncident, sc, map[string]string{"id": id}, map[string]any{}); again.Code != 409 {
		t.Fatalf("重复恢复应 409：%d", again.Code)
	}
	// 恢复后前台仍显示（近 14 天），但不在 active 里
	act = call(t, w.h.incidents, ctx, "/api/market/incidents?active=1", nil, nil)
	if len(act.Body["items"].([]any)) != 0 {
		t.Fatalf("恢复后不应 active：%v", act.Body)
	}
	all := call(t, w.h.incidents, ctx, "/api/market/incidents", nil, nil)
	if len(all.Body["items"].([]any)) != 1 {
		t.Fatalf("recent %v", all.Body)
	}
	// 撤下：前台消失，管理端还在；审计写了
	if h := post(t, w.h.hideIncident, sc, map[string]string{"id": id}, nil); h.Code != 200 {
		t.Fatalf("hide %d", h.Code)
	}
	all = call(t, w.h.incidents, ctx, "/api/market/incidents", nil, nil)
	if len(all.Body["items"].([]any)) != 0 {
		t.Fatalf("撤下后前台应为空：%v", all.Body)
	}
	adm := call(t, w.h.adminIncidents, sc, "/", nil, nil)
	if len(adm.Body["items"].([]any)) != 1 {
		t.Fatalf("admin %v", adm.Body)
	}
	var n int
	if err := w.d.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE object_type = 'status_incident' AND object_id = $1`, id).Scan(&n); err != nil || n != 5 {
		t.Fatalf("审计 %d %v", n, err)
	}
	if bad := post(t, w.h.updateIncident, sc, map[string]string{"id": ids.Format(IncidentKind, 1)}, map[string]any{"title": "x", "impact": "minor"}); bad.Code != 404 {
		t.Fatalf("不存在应 404：%d", bad.Code)
	}
}

func TestWatchlist(t *testing.T) {
	w := build(t)
	ctx := testfx.UserCtx(context.Background(), w.buyer)
	g := call(t, w.h.getWatchlist, ctx, "/", nil, nil)
	if g.Code != 200 || len(g.Body["model_codes"].([]any)) != 0 {
		t.Fatalf("empty %d %v", g.Code, g.Body)
	}
	// 替换：去重、丢掉目录外的
	p := post(t, w.h.putWatchlist, ctx, nil, map[string]any{"model_codes": []string{"gpt-4o", " gpt-4o ", "unknown-x"}})
	if p.Code != 200 || len(p.Body["model_codes"].([]any)) != 1 {
		t.Fatalf("put %d %v", p.Code, p.Body)
	}
	// 合并：已有的在前
	p = post(t, w.h.putWatchlist, ctx, nil, map[string]any{"model_codes": []string{"qwen-max", "gpt-4o"}, "merge": true})
	got := p.Body["model_codes"].([]any)
	if len(got) != 2 || got[0] != "gpt-4o" || got[1] != "qwen-max" {
		t.Fatalf("merge %v", got)
	}
	g = call(t, w.h.getWatchlist, ctx, "/", nil, nil)
	if len(g.Body["model_codes"].([]any)) != 2 {
		t.Fatalf("get %v", g.Body)
	}
	// 未登录
	if r := call(t, w.h.getWatchlist, context.Background(), "/", nil, nil); r.Code != 401 {
		t.Fatalf("未登录应 401：%d", r.Code)
	}
	if v := MergeWatch([]string{"a", "b"}, []string{"b", "c", ""}); len(v) != 3 || v[2] != "c" {
		t.Fatalf("MergeWatch %v", v)
	}
}

func TestPriceTrend(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	trend, err := LoadPriceTrend(ctx, w.d.DB, w.now)
	if err != nil {
		t.Fatal(err)
	}
	v := trend["gpt-4o"]
	// 最低价是 A（15 / 75，比例 3:1 → 30）
	if len(v) != PriceTrendDays || v[PriceTrendDays-1] == nil || *v[PriceTrendDays-1] != 30_000_000 {
		t.Fatalf("trend %v", v)
	}
	// 当天只有更低才覆盖
	wts := LoadWeights(ctx, w.d.Settings)
	if _, err := w.d.DB.Exec(ctx, `UPDATE market_model_stats SET min_price_in = 40000000, min_price_out = 80000000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	if err := UpsertPriceDaily(ctx, w.d.DB, w.now, wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	trend, _ = LoadPriceTrend(ctx, w.d.DB, w.now)
	if *trend["gpt-4o"][PriceTrendDays-1] != 30_000_000 {
		t.Fatalf("更高的价不应覆盖：%v", *trend["gpt-4o"][PriceTrendDays-1])
	}
	if _, err := w.d.DB.Exec(ctx, `UPDATE market_model_stats SET min_price_in = 10000000, min_price_out = 20000000 WHERE model_code = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	if err := UpsertPriceDaily(ctx, w.d.DB, w.now, wts, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	trend, _ = LoadPriceTrend(ctx, w.d.DB, w.now)
	if *trend["gpt-4o"][PriceTrendDays-1] != 12_500_000 {
		t.Fatalf("更低的价应覆盖：%v", *trend["gpt-4o"][PriceTrendDays-1])
	}
	// 前一天的数据落在倒数第二格
	yday := w.now.Add(-24 * time.Hour)
	if _, err := w.d.DB.Exec(ctx, `INSERT INTO market_price_daily (model_code, day, min_composite, min_price_in, min_price_out) VALUES ('gpt-4o', $1::date, 99, 1, 1)`, bjDay(yday)); err != nil {
		t.Fatal(err)
	}
	// ticker 每行带 7 个值
	tk := call(t, w.h.ticker, ctx, "/api/market/ticker", nil, nil)
	for _, x := range tk.Body["items"].([]any) {
		row := x.(map[string]any)
		if row["model_code"] != "gpt-4o" {
			continue
		}
		s := row["min_price_7d"].([]any)
		if len(s) != PriceTrendDays || num(s[PriceTrendDays-2]) != 99 {
			t.Fatalf("ticker min_price_7d %v", s)
		}
	}
}
