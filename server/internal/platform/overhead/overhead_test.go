package overhead

import "testing"

func TestAdj(t *testing.T) {
	cases := []struct {
		name                string
		snap, upIn, meterIn int64
		want                int64
	}{
		{"快照为 0（未实测 / NULL）", 0, 22015, 15, 0},
		{"快照为负按 0", -5, 22015, 15, 0},
		{"上游低于计数", 22000, 10, 15, 0},
		{"上游等于计数", 22000, 15, 15, 0},
		{"差值小于快照（本次没注满）", 22000, 10015, 15, 10000},
		{"差值等于快照", 22000, 22015, 15, 22000},
		{"差值大于快照（另有虚报）", 22000, 30015, 15, 22000},
		{"没有计数：等于快照", 22000, 22015, 0, 22000},
		{"没有计数且上游不足快照：截到上游", 22000, 500, 0, 500},
		{"部分计数下限（F1）", 22000, 22500, 1000, 21500},
	}
	for _, c := range cases {
		if got := Adj(c.snap, c.upIn, c.meterIn); got != c.want {
			t.Errorf("%s: Adj(%d, %d, %d) = %d, want %d", c.name, c.snap, c.upIn, c.meterIn, got, c.want)
		}
	}
}

func TestOrder(t *testing.T) {
	cases := []struct {
		name string
		p    Prices
		want [3]int
	}{
		{"常见：缓存写 > 输入 > 缓存读", Prices{Input: 3_000_000, CacheRead: 300_000, CacheWrite: 3_750_000}, [3]int{bucketCacheWrite, bucketInput, bucketCacheRead}},
		{"缓存写比输入便宜", Prices{Input: 2_500_000, CacheRead: 250_000, CacheWrite: 1_000_000}, [3]int{bucketInput, bucketCacheWrite, bucketCacheRead}},
		{"全部同价：缓存写 → 输入 → 缓存读", Prices{Input: 1, CacheRead: 1, CacheWrite: 1}, [3]int{bucketCacheWrite, bucketInput, bucketCacheRead}},
		{"全为 0（未配价）", Prices{}, [3]int{bucketCacheWrite, bucketInput, bucketCacheRead}},
		{"输入与缓存写同价、缓存读更贵", Prices{Input: 5, CacheRead: 9, CacheWrite: 5}, [3]int{bucketCacheRead, bucketCacheWrite, bucketInput}},
		{"输入与缓存读同价、缓存写便宜", Prices{Input: 5, CacheRead: 5, CacheWrite: 1}, [3]int{bucketInput, bucketCacheRead, bucketCacheWrite}},
	}
	for _, c := range cases {
		if got := Order(c.p); got != c.want {
			t.Errorf("%s: Order = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDeduct(t *testing.T) {
	std := Prices{Input: 3_000_000, CacheRead: 300_000, CacheWrite: 3_750_000}
	cases := []struct {
		name string
		b    Buckets
		adj  int64
		p    Prices
		want Buckets
	}{
		{"adj 为 0 原样返回", Buckets{Input: 100, CacheRead: 50, CacheWrite: 10}, 0, std, Buckets{Input: 100, CacheRead: 50, CacheWrite: 10}},
		{"adj 为负原样返回", Buckets{Input: 100}, -3, std, Buckets{Input: 100}},
		{"只有非缓存输入", Buckets{Input: 22015}, 22000, std, Buckets{Input: 15}},
		// plan-A 的例子 CR=20000、Input=3000、adj=22000：F3 改为先扣贵的输入，再扣缓存读
		{"输入先扣完再扣缓存读", Buckets{Input: 3000, CacheRead: 20000}, 22000, std, Buckets{Input: 0, CacheRead: 1000}},
		{"缓存写最贵先扣", Buckets{Input: 500, CacheRead: 100, CacheWrite: 22000}, 22000, std, Buckets{Input: 500, CacheRead: 100, CacheWrite: 0}},
		{"缓存写不够扣，接着扣输入", Buckets{Input: 500, CacheRead: 100, CacheWrite: 21800}, 22000, std, Buckets{Input: 300, CacheRead: 100}},
		{"缓存桶不够扣，扣到 0 为止", Buckets{Input: 10, CacheRead: 5, CacheWrite: 5}, 100, std, Buckets{}},
		{"单价相同：缓存写 → 输入 → 缓存读", Buckets{Input: 10, CacheRead: 10, CacheWrite: 10}, 15, Prices{Input: 7, CacheRead: 7, CacheWrite: 7},
			Buckets{Input: 5, CacheRead: 10, CacheWrite: 0}},
		{"缓存读最贵（罕见）先扣缓存读", Buckets{Input: 10, CacheRead: 10, CacheWrite: 10}, 15, Prices{Input: 1, CacheRead: 9, CacheWrite: 2},
			Buckets{Input: 10, CacheRead: 0, CacheWrite: 5}},
	}
	for _, c := range cases {
		got := Deduct(c.b, c.adj, c.p)
		if got != c.want {
			t.Errorf("%s: Deduct = %+v, want %+v", c.name, got, c.want)
		}
		if c.adj > 0 && c.b.Total()-got.Total() != min(c.adj, c.b.Total()) {
			t.Errorf("%s: 扣减总量 %d，want %d", c.name, c.b.Total()-got.Total(), min(c.adj, c.b.Total()))
		}
	}
}

func TestPerRequestMicros(t *testing.T) {
	cases := []struct{ tokens, price, want int64 }{
		{22000, 2_500_000, 55_000}, // 2.2 万 token × 2.5 元/M = 0.055 元
		{1, 1, 1},                  // 向上取整
		{3, 333_333, 1},            // 0.999999 → 1
		{0, 2_500_000, 0},
		{22000, 0, 0},
		{-1, 5, 0},
		{1_000_000, 1_000_001, 1_000_001},
	}
	for _, c := range cases {
		if got := PerRequestMicros(c.tokens, c.price); got != c.want {
			t.Errorf("PerRequestMicros(%d, %d) = %d, want %d", c.tokens, c.price, got, c.want)
		}
	}
	if got := PerRequestMicros(1<<62, 1<<40); got != 1<<63-1 {
		t.Errorf("溢出应截到最大值，got %d", got)
	}
}

func TestEffectiveComposite(t *testing.T) {
	// 22000 × 2.5 元/M ÷ 4000 = 13.75 元/M = 13,750,000 微元/M
	if got := EffectiveComposite(10_000_000, 22000, 2_500_000, 4000); got != 23_750_000 {
		t.Fatalf("EffectiveComposite = %v", got)
	}
	if got := EffectiveComposite(10.5, 0, 2_500_000, 4000); got != 10.5 {
		t.Fatalf("附加量 0 应原样返回，got %v", got)
	}
	if got := EffectiveComposite(10.5, 22000, 2_500_000, 0); got != 10.5 {
		t.Fatalf("ref 0 应原样返回，got %v", got)
	}
}

func TestMedian(t *testing.T) {
	cases := []struct {
		xs   []int64
		want int64
	}{
		{nil, 0},
		{[]int64{7}, 7},
		{[]int64{3, 1, 2}, 2},
		{[]int64{22010, 22000, 22030, 21990}, 22005},
		{[]int64{1, 2}, 1},
	}
	for _, c := range cases {
		in := append([]int64(nil), c.xs...)
		if got := Median(c.xs); got != c.want {
			t.Errorf("Median(%v) = %d, want %d", c.xs, got, c.want)
		}
		for i := range in {
			if in[i] != c.xs[i] {
				t.Fatalf("Median 修改了入参")
			}
		}
	}
}

// 分布按提示词分组算；astra 实测三档（约 4100 / 18300 / 22860）判不固定。
func TestSummarizeAndUnstable(t *testing.T) {
	// 最短请求 10 个样本都是 22860，另外 6 条提示词各一次：中位数按提示词算，不被最短请求压过
	ok10 := make([]int64, 10)
	for i := range ok10 {
		ok10[i] = 22860
	}
	groups := [][]int64{ok10, {4100}, {18300}, {18300}, {4100}, {22860}, {18290}, nil}
	d, per, ok := Summarize(groups, 100)
	if !ok || d.Min != 4100 || d.Max != 22860 || d.Median != 18300 || len(per) != 7 {
		t.Fatalf("dist %+v per %v ok %v", d, per, ok)
	}
	if !Unstable(d, 1000, 100_000) {
		t.Fatal("astra 三档应判不固定")
	}
	// 固定附加量（luna 一类，只差几个 token）：稳定
	if d, _, _ := Summarize([][]int64{{22000, 22003}, {21998}, {22001}}, 100); Unstable(d, 1000, 100_000) || d.Median != 22001 {
		t.Fatalf("fixed %+v", d)
	}
	// 阈值：max − min ≥ max(1000, 10%×max)
	if Unstable(Dist{Min: 21000, Max: 22999}, 1000, 100_000) || !Unstable(Dist{Min: 19800, Max: 22000}, 1000, 100_000) || Unstable(Dist{Min: 19801, Max: 22000}, 1000, 100_000) {
		t.Fatal("10% 边界")
	}
	if Unstable(Dist{Min: 100, Max: 1099}, 1000, 100_000) || !Unstable(Dist{Min: 100, Max: 1100}, 1000, 100_000) {
		t.Fatal("1000 下限")
	}
	if Unstable(Dist{}, 1000, 100_000) {
		t.Fatal("纯净不算不固定")
	}
	// max 低于 overhead_min_tokens：整组为 0；负数（平台多数）按 0
	if d, _, ok := Summarize([][]int64{{-3, 40}, {99}}, 100); !ok || d != (Dist{}) {
		t.Fatalf("pure %+v", d)
	}
	// min、中位数低于下限按 0，max 照常
	if d, _, _ := Summarize([][]int64{{5}, {3}, {3000}}, 100); d.Min != 0 || d.Median != 0 || d.Max != 3000 {
		t.Fatalf("partial %+v", d)
	}
	if _, _, ok := Summarize([][]int64{nil, {}}, 100); ok {
		t.Fatal("empty")
	}
}

// 探活观测合进分布：上限不动，min 可下调，中位数夹在区间内；纯净挂牌不受探活噪声影响。
func TestMergeLive(t *testing.T) {
	eff := Dist{Min: 18300, Median: 22860, Max: 22860}
	got := MergeLive(eff, []int64{22860, 22860, 18300}, []int64{4100, 4100, 18300, 30000}, 100)
	if got.Max != 22860 || got.Min != 4100 || got.Median != 18300 {
		t.Fatalf("merged %+v", got)
	}
	// 探活全部超过上限：中位数封顶为 max
	if got := MergeLive(eff, nil, []int64{40000, 40000}, 100); got.Median != 22860 || got.Max != 22860 {
		t.Fatalf("capped %+v", got)
	}
	if got := MergeLive(Dist{}, nil, []int64{500}, 100); got != (Dist{}) {
		t.Fatalf("pure %+v", got)
	}
	if got := MergeLive(eff, nil, nil, 100); got != eff {
		t.Fatalf("no live %+v", got)
	}
	// 一次偏低（某次没注入，观测 0）不下调 min；同一低值至少出现两次才采用
	if got := MergeLive(eff, []int64{22860}, []int64{0, 22860, 22860}, 100); got.Min != 18300 {
		t.Fatalf("single low %+v", got)
	}
	if got := MergeLive(eff, []int64{22860}, []int64{0, 0, 22860}, 100); got.Min != 0 {
		t.Fatalf("repeated low %+v", got)
	}
}

// 每次期望成本按缓存命中比例折算；全价上限 = max × 输入价。
func TestCacheBlend(t *testing.T) {
	if CachePPM(21120, 22000) != 960_000 || CachePPM(50000, 22000) != 1_000_000 || CachePPM(0, 22000) != 0 || CachePPM(10, 0) != -1 {
		t.Fatal("CachePPM")
	}
	// luna 一类：96% 命中，缓存读价为输入价的 1/10 → 折算单价 = 0.96×0.25 + 0.04×2.5 = 0.34 元 / 百万
	if p := BlendedInPrice(960_000, 2_500_000, 250_000); p != 340_000 {
		t.Fatalf("blended %d", p)
	}
	full := PerRequestMicros(22000, 2_500_000)                // 55,000 微元
	exp := ExpectedMicros(22000, 960_000, 2_500_000, 250_000) // 7,480 微元
	if full != 55_000 || exp != 7_480 {
		t.Fatalf("full %d exp %d", full, exp)
	}
	// 未知（-1）按 0：等于全价
	if ExpectedMicros(22000, -1, 2_500_000, 250_000) != full || BlendedInPrice(2_000_000, 100, 10) != 10 {
		t.Fatal("unknown / clamp")
	}
}

func TestClampUncal(t *testing.T) {
	for _, c := range []struct{ adj, lo, hi, up, want int64 }{
		{0, 1000, 1000, 4000, 1000},
		{500, 1000, 22860, 4000, 1000},
		{7300, 4100, 22860, 24100, 7300},
		{30000, 4100, 22860, 40000, 22860},
		{0, 1000, 1000, 600, 600},
		{0, 0, 1000, 4000, 0},
		{0, 5000, 1000, 9000, 1000}, // lo > hi：按 hi
		{100, 50, 0, 4000, 0},
	} {
		if got := ClampUncal(c.adj, c.lo, c.hi, c.up); got != c.want {
			t.Errorf("ClampUncal(%d,%d,%d,%d) = %d, want %d", c.adj, c.lo, c.hi, c.up, got, c.want)
		}
	}
}
