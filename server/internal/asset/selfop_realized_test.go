package asset

import "testing"

// 近 7 天实际经营——上游成本 = (计费输入 + 扣除的附加量) × 输入成本 + 输出 × 输出成本 + 缓存读 / 写；
// 缓存成本缺失按输入成本；成本单价取不到只给收入。
func TestRealizedOf(t *testing.T) {
	p := func(v int64) *int64 { return &v }
	u := usage7d{req: 10, revenue: 5_000_000, in: 100_000, out: 50_000, cr: 400_000, cw: 0, overhead: 200_000}
	// 成本：输入 ¥2 / 百万、输出 ¥8 / 百万、缓存读 ¥0.5 / 百万
	r := realizedOf(u, true, &cost4DTO{In: p(2_000_000), Out: p(8_000_000), CacheRead: p(500_000)})
	// (100k+200k)×2 + 50k×8 + 400k×0.5 = 0.6 + 0.4 + 0.2 = ¥1.2 → 1_200_000 微元；附加量 200k×2 = ¥0.4
	if r == nil || *r.CostMicros != 1_200_000 || *r.OverheadMicros != 400_000 || *r.MarginMicros != 3_800_000 || *r.MarginPPM != 760_000 {
		t.Fatalf("realized %+v", r)
	}
	if r2 := realizedOf(u, true, nil); r2 == nil || r2.CostMicros != nil || r2.RevenueMicros != 5_000_000 {
		t.Fatalf("no cost %+v", r2)
	}
	if realizedOf(usage7d{}, false, nil) != nil {
		t.Fatal("no usage must be nil")
	}
	// 亏损：收入 0.5、成本 1.2
	u.revenue = 500_000
	if r3 := realizedOf(u, true, &cost4DTO{In: p(2_000_000), Out: p(8_000_000), CacheRead: p(500_000)}); *r3.MarginMicros != -700_000 {
		t.Fatalf("loss %+v", r3)
	}
}
