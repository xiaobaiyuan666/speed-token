package market

import (
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

// 某个桶买家请求少于探测次数时改用探测；买家请求不少于探测时不动
func TestOverlayProbe(t *testing.T) {
	t0 := time.Unix(3600*1000, 0).UTC()
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	pts := []Point{
		{T: t0, SampleN: 100, SuccessRatePPM: i64(900_000), TTFTP50MS: i64(800)},
		{T: t1, SampleN: 1, SuccessRatePPM: i64(0), Rate429PPM: i64(0)},
	}
	probes := map[int64]probeAgg{
		t0.Unix(): {n: 20, ok: 20},
		t1.Unix(): {n: 40, ok: 39, ttft: i64(1200), ttftN: 2},
		t2.Unix(): {n: 10, ok: 10},
	}
	out := overlayProbe(pts, probes)
	if len(out) != 3 {
		t.Fatalf("len = %d", len(out))
	}
	by := map[int64]Point{}
	for _, p := range out {
		by[p.T.Unix()] = p
	}
	if p := by[t0.Unix()]; p.Source != "" || *p.SuccessRatePPM != 900_000 || p.ProbeN != 20 {
		t.Errorf("买家样本多的桶不该改：%+v", p)
	}
	if p := by[t1.Unix()]; p.Source != SourceProbe || *p.SuccessRatePPM != 975_000 || *p.TTFTP50MS != 1200 || p.Rate429PPM != nil || p.SampleN != 1 {
		t.Errorf("买家样本少的桶应改用探测：%+v", p)
	}
	if p := by[t2.Unix()]; p.Source != SourceProbe || *p.SuccessRatePPM != 1_000_000 || p.TTFTP50MS != nil {
		t.Errorf("只有探测的桶：%+v", p)
	}
	if got := overlayProbe(pts[:1], nil); len(got) != 1 {
		t.Errorf("没有探测时原样返回")
	}
}

func TestUptimeLevelProbe(t *testing.T) {
	cases := []struct {
		p    Point
		want string
	}{
		{Point{}, UptimeNone},
		{Point{Source: SourceProbe, ProbeN: 30, SuccessRatePPM: i64(1_000_000)}, UptimeOK},
		{Point{Source: SourceProbe, ProbeN: 30, SuccessRatePPM: i64(900_000)}, UptimeDegraded},
		{Point{Source: SourceProbe, ProbeN: 30, SuccessRatePPM: i64(100_000)}, UptimeDown},
		{Point{SampleN: 5}, UptimeLimited},
		{Point{SampleN: 5, SuccessRatePPM: i64(990_000)}, UptimeOK},
	}
	for i, c := range cases {
		if got := uptimeLevel(c.p); got != c.want {
			t.Errorf("#%d got %s want %s", i, got, c.want)
		}
	}
}

func TestFillProbeAndListingProbe(t *testing.T) {
	a := probeAgg{n: 400, ok: 396, ttft: i64(1500), ttftN: 17}
	var avail, ttft *int64
	if src := fillProbe(&avail, &ttft, a, 50); src != SourceProbe || *avail != 990_000 || *ttft != 1500 {
		t.Errorf("样本不足时应改用探测：%v %v %v", src, avail, ttft)
	}
	have := i64(950_000)
	if src := fillProbe(&have, nil, a, 50); src != "" || *have != 950_000 {
		t.Errorf("已有买家口径时不动")
	}
	var none *int64
	if src := fillProbe(&none, nil, probeAgg{n: 10, ok: 10}, 50); src != "" || none != nil {
		t.Errorf("探测样本也不足时保持为空")
	}
	lp := listingProbe(probeAgg{n: 30, ok: 30, ttft: i64(900), ttftN: 3}, a, 50)
	if lp.ProbeSuccessRate24hPPM != nil || lp.ProbeTTFTP5024hMS != nil || lp.ProbeN24h != 30 {
		t.Errorf("24 小时样本不足：%+v", lp)
	}
	if lp.ProbeSuccessRate7dPPM == nil || *lp.ProbeSuccessRate7dPPM != 990_000 || *lp.ProbeTTFTP507dMS != 1500 || lp.ProbeN7d != 400 || lp.ProbeTTFTN7d != 17 {
		t.Errorf("7 天：%+v", lp)
	}
}

// 能力抽测的累加与对照
func TestCapAggAndRef(t *testing.T) {
	var c capAgg
	c.add(map[string]any{"asked": float64(6), "correct": float64(5), "by_category": map[string]any{
		"arith": map[string]any{"asked": float64(1), "correct": float64(1)},
		"fact":  map[string]any{"asked": float64(1), "correct": float64(0)},
	}})
	c.add(map[string]any{"asked": float64(6), "correct": float64(6), "by_category": map[string]any{
		"fact": map[string]any{"asked": float64(1), "correct": float64(1)},
	}})
	c.add(map[string]any{"asked": float64(0), "correct": float64(0)}) // 没答题的不计
	c.add(map[string]any{"asked": float64(3), "correct": float64(4)}) // 不合法的不计
	c.add(nil)
	if c.asked != 12 || c.correct != 11 || c.runs != 2 {
		t.Fatalf("agg = %+v", c)
	}
	cats := c.categories()
	if len(cats) != 2 || cats[0].Category != "arith" || cats[1].Category != "fact" || cats[1].Asked != 2 || cats[1].Correct != 1 {
		t.Fatalf("cats = %+v", cats)
	}
	if capBelowRef(900_000, 1_000_000, 100_000) {
		t.Fatal("恰好低 10 个百分点不算偏差")
	}
	if !capBelowRef(880_000, 1_000_000, 100_000) {
		t.Fatal("低 12 个百分点应算偏差")
	}
	if p := DefaultTrustParams(); p.CapMinAsked != 30 || p.CapBelowPPM != 100_000 {
		t.Fatalf("params = %+v", p)
	}
}

// 只因上游不可用而没通过的报告不进真实性通过率
func TestUpstreamUnavailable(t *testing.T) {
	parse := func(s string) reportItems {
		it, _ := parseReportItems([]byte(s))
		return it
	}
	yes := []string{
		`{"groups":{"connectivity":{"status":"fail","checks":[{"code":"V1","status":"fail","reason":"upstream_error"}]},"identity":{"status":"skipped","checks":[{"code":"V6","status":"skipped","reason":"prerequisite_failed"}]}}}`,
		`{"groups":{"connectivity":{"status":"pass","checks":[{"code":"V1","status":"pass"}]},"streaming":{"status":"fail","checks":[{"code":"V2","status":"fail","reason":"timeout"}]},"identity":{"status":"pass","checks":[{"code":"V6","status":"pass"}]}}}`,
	}
	no := []string{
		`{"groups":{"long_context":{"status":"fail","checks":[{"code":"V7","status":"fail","reason":"long_context_failed"}]}}}`,
		`{"groups":{"connectivity":{"status":"fail","checks":[{"code":"V1","status":"fail","reason":"auth_failed"}]}}}`,
		`{"groups":{"connectivity":{"status":"fail","checks":[{"code":"V1","status":"fail","reason":"model_not_found"}]}}}`,
		`{"groups":{"streaming":{"status":"fail","checks":[{"code":"V2","status":"fail","reason":"ttft_exceeded"}]}}}`,
		`{"groups":{"connectivity":{"status":"fail","checks":[{"code":"V1","status":"fail","reason":"timeout"}]},"metering":{"status":"fail","checks":[{"code":"V4","status":"fail","reason":"usage_inflated"}]}}}`,
		`{"groups":{"metering":{"status":"fail","checks":[{"code":"V4","status":"fail","reason":"timeout"}]}}}`,
		`{"groups":{"connectivity":{"status":"pass","checks":[{"code":"V1","status":"pass"}]}}}`,
		`{}`,
	}
	for _, s := range yes {
		if !upstreamUnavailable(parse(s)) {
			t.Errorf("应判为上游不可用：%s", s)
		}
	}
	for _, s := range no {
		if upstreamUnavailable(parse(s)) {
			t.Errorf("不应判为上游不可用：%s", s)
		}
	}
}
