package verification

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 附加提示词：V17 实测、V4/V5/V7 扣减、探针预算与成本、finalize 写回、变大暂停、变更不提前写生效值、回填。

func TestOverheadHelpers(t *testing.T) {
	p := defaultParams()
	b := int64(22000)
	cases := []struct {
		base *int64
		x    int64
		want bool
	}{
		{nil, 99999, false},             // 首次实测不判变大
		{&b, 26400, false},              // 恰好 20%：不算
		{&b, 26401, true},               // 超 20% 且多出 ≥ 1000
		{&b, 23000, false},              // 小幅上调
		{ptr(int64(1000)), 1500, false}, // 超 20% 但多出不足 1000
		{ptr(int64(1000)), 2000, true},  // 恰好多出 1000
		{ptr(int64(0)), 1000, true},     // 原来纯净，现在出现 1000
	}
	for _, c := range cases {
		if got := overheadIncreased(c.base, c.x, p); got != c.want {
			t.Errorf("increased(%v, %d) = %v", c.base, c.x, got)
		}
	}
	r := &run{p: p}
	if !isMinimal(r.minimal(true)) || isMinimal(ProbeRequest{Messages: []Message{{Role: "user", Content: "hi"}}}) ||
		isMinimal(ProbeRequest{System: "x", Messages: []Message{{Role: "user", Content: okPrompt}}}) {
		t.Fatal("isMinimal")
	}
	// 扣减按单价从贵到便宜：缓存读便宜，先扣输入
	u := deductUsage(engine.Usage{InputTokens: 100, CacheReadTokens: 50, OutputTokens: 7}, 120, money.Prices{In: 2, CacheRead: 1, CacheWrite: 2})
	if u.InputTokens != 0 || u.CacheReadTokens != 30 || u.OutputTokens != 7 {
		t.Fatalf("deduct %+v", u)
	}
	// 范围：凡含 V1 的都有 V17，且排在 V4/V5/V7 之前（执行时在流式组之后）
	for _, sc := range []Scope{ScopeFull, ScopeQuick, ScopeQuickIdentity, ScopeIdentity, ScopeMeter} {
		cs := scopeChecks(sc, false, true)
		i := slices.Index(cs, CheckOverhead)
		if i < 0 || i < slices.Index(cs, CheckStream) {
			t.Fatalf("scope %s: %v", sc.Code(), cs)
		}
		for _, later := range []string{CheckMeter, CheckTokenizer, CheckLongCtx} {
			if j := slices.Index(cs, later); j >= 0 && j < i {
				t.Fatalf("scope %s: %s before V17", sc.Code(), later)
			}
		}
		if !slices.Contains(groupsOf(cs), GroupMetering) {
			t.Fatalf("scope %s: V17 归计量组", sc.Code())
		}
	}
	if slices.Contains(scopeChecks(ScopeOfficialToken, true, false), CheckOverhead) {
		t.Fatal("official tokenizer scope has no V17")
	}
}

// O3：没实测过的在售中转挂牌只在自己散列到的那个整点排计量抽检；其他到期的抽检优先（它们也测附加量）。
func TestDueScopeOverheadBackfill(t *testing.T) {
	p := defaultParams()
	id := ids.New()
	h := backfillHour(id)
	at := time.Date(2026, 11, 12, h, 5, 0, 0, time.UTC)
	recent := at.Add(-time.Minute)
	c := sampleCand{id: id, listedAt: at.Add(-40 * 24 * time.Hour), lastFull: &recent, lastIdentity: &recent, lastMeter: &recent, overheadUnmeasured: true}
	if s, nb := dueScope(c, p, at); s != ScopeMeter || nb.Before(at) || nb.After(at.Add(time.Hour)) {
		t.Fatalf("backfill slot: %v %v", s, nb)
	}
	if s, _ := dueScope(c, p, at.Add(time.Hour)); s != 0 {
		t.Fatalf("other hour: %v", s)
	}
	h13 := at.Add(-13 * time.Hour)
	c.lastIdentity = &h13
	if s, _ := dueScope(c, p, at.Add(time.Hour)); s != ScopeIdentity {
		t.Fatalf("identity due first: %v", s)
	}
	c.lastIdentity, c.overheadUnmeasured = &recent, false
	if s, _ := dueScope(c, p, at); s != 0 {
		t.Fatalf("measured: %v", s)
	}
	// 散列分布到 24 个整点
	seen := map[int]bool{}
	for i := 0; i < 2000; i++ {
		seen[backfillHour(ids.New())] = true
	}
	if len(seen) < 20 {
		t.Fatalf("hours %d", len(seen))
	}
}

type ohListing struct {
	bearer                   int16
	in, base, last, reportID *int64
	measuredAt               *time.Time
	status                   int16
	pauseReason              string
}

func readOverhead(t *testing.T, f *fixture) ohListing {
	t.Helper()
	var o ohListing
	if err := f.pool.QueryRow(context.Background(), `SELECT overhead_bearer, overhead_in_tokens, overhead_baseline_tokens, overhead_last_tokens, overhead_report_id,
		overhead_measured_at, status, COALESCE(pause_reason, '') FROM listings WHERE id = $1`, f.listingID).
		Scan(&o.bearer, &o.in, &o.base, &o.last, &o.reportID, &o.measuredAt, &o.status, &o.pauseReason); err != nil {
		t.Fatal(err)
	}
	return o
}

func checkOf(r *reportRow, code string) *CheckResult {
	for _, g := range r.Items.Groups {
		for i := range g.Checks {
			if g.Checks[i].Code == code {
				return &g.Checks[i]
			}
		}
	}
	return nil
}

func num(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	}
	return -1
}

func eq(p *int64, v int64) bool { return p != nil && *p == v }

func reportOverhead(t *testing.T, f *fixture, id int64) *int64 {
	t.Helper()
	var v *int64
	if err := f.pool.QueryRow(context.Background(), `SELECT overhead_tokens FROM verification_reports WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// 上架验真：上游每次注入 22000 token。V17 测出 22000；V4/V5 扣减后通过；V7 目标长度减去附加量；
// token 预算与探针成本按扣除后计（10 次最短请求原始量 22 万 > 单次上限 20 万，仍不触发预算不足）；finalize 写生效值与基线。
func TestOverheadListingVerification(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, ptr(40000))
	baselineForFake(t, pool, f.model, 0, 100000)
	pr := &fakeProber{prices: f.prices, overhead: 22000, echoPass: true}
	s, _ := newTestService(t, pool, pr)
	s.OverrideParams = func(p *params) { p.RateProbeSeconds = 1; p.IDUniquenessN = 5 }
	rid, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r := latestReport(t, pool, f.listingID)
	if r.ID != rid || r.Verdict == nil || *r.Verdict != enum.VerdictPass {
		t.Fatalf("verdict %v error %v groups %+v", r.Verdict, r.ErrorCode, r.Items.Groups)
	}
	v17 := checkOf(r, CheckOverhead)
	if v17 == nil || v17.Status != StPass || num(v17.Metrics["overhead_input_tokens"]) != 22000 || num(v17.Metrics["overhead_samples"]) != int64(10+len(overheadPrompts)) ||
		num(v17.Metrics["overhead_extra_calls"]) != int64(len(overheadPrompts)) || num(v17.Metrics["overhead_min"]) != 22000 ||
		num(v17.Metrics["overhead_median"]) != 22000 || v17.Metrics["overhead_unstable"] != false || num(v17.Metrics["overhead_prompts"]) != int64(1+len(overheadPrompts)) {
		t.Fatalf("V17 %+v", v17)
	}
	if !slices.ContainsFunc(r.Items.Groups[GroupMetering].Checks, func(c CheckResult) bool { return c.Code == CheckOverhead }) {
		t.Fatal("V17 归计量组")
	}
	v4 := checkOf(r, CheckMeter)
	if v4 == nil || v4.Status != StPass || num(v4.Metrics["overhead_deducted"]) != 22000*num(v4.Metrics["samples"]) || num(v4.Metrics["in_deviation_ppm"]) != 0 {
		t.Fatalf("V4 %+v", v4)
	}
	if v5 := checkOf(r, CheckTokenizer); v5 == nil || v5.Status != StPass {
		t.Fatalf("V5 %+v", v5)
	}
	v7 := checkOf(r, CheckLongCtx)
	if v7 == nil || v7.Status != StPass || num(v7.Metrics["target_tokens"]) != 40000*8/10-22000 {
		t.Fatalf("V7 %+v", v7)
	}
	if r.TokensUsed > 60_000 {
		t.Fatalf("tokens used %d（预算应按扣除后计）", r.TokensUsed)
	}
	// 探针明细：存上游原始 usage 与扣除量；成本按扣除后计
	rows, err := pool.Query(ctx, `SELECT check_code, in_tokens, out_tokens, overhead_tokens, cost_micros FROM verification_probe_calls WHERE report_id = $1`, rid)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	var cost int64
	for rows.Next() {
		var code string
		var in, out, oh, c int64
		if err := rows.Scan(&code, &in, &out, &oh, &c); err != nil {
			t.Fatal(err)
		}
		n++
		cost += c
		if oh != 22000 || in < 22000 {
			t.Errorf("%s: in=%d overhead=%d", code, in, oh)
		}
		want, _ := money.Cost(money.Tokens{In: in - oh, Out: out}, f.prices)
		if c != int64(want) {
			t.Errorf("%s: cost %d want %d", code, c, want)
		}
	}
	rows.Close()
	if n == 0 || cost != r.CostMicros {
		t.Fatalf("calls %d cost %d report %d", n, cost, r.CostMicros)
	}
	o := readOverhead(t, f)
	if !eq(o.in, 22000) || !eq(o.base, 22000) || !eq(o.last, 22000) || !eq(o.reportID, rid) || o.measuredAt == nil || o.bearer != enum.OverheadSeller {
		t.Fatalf("listing %+v", o)
	}
	if !eq(reportOverhead(t, f, rid), 22000) {
		t.Fatal("report overhead_tokens")
	}
	b, err := Badges(ctx, pool, []int64{f.listingID})
	if err != nil || num(b[f.listingID].Metering["overhead_tokens"]) != 22000 {
		t.Fatalf("badge %+v %v", b[f.listingID], err)
	}
	// 卖家视图带上 V17 的实测值，不带原始样本
	gvs, _ := groupViews(r, false)
	for _, g := range gvs {
		if g.Code == GroupMetering && num(g.Metrics["overhead_input_tokens"]) != 22000 {
			t.Fatalf("seller metrics %+v", g.Metrics)
		}
	}
}

// 审查修正：已有基线的挂牌（下架、驳回后重新提交）走上架验真，不重置基线；明显变大时 V17 仍通过但带前后数值与说明，
// 生效值 = 最近实测、基线不动（由 review 打风险标签 overhead_increased 转人工，运营通过时才认可新值）。
func TestOverheadRelistKeepsBaseline(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		overhead  int64
		increased bool
	}{{"increased", 30000, true}, {"small_rise", 23000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
			mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 22000,
				overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
			baselineForFake(t, pool, f.model, 0, 100000)
			s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: tc.overhead, echoPass: true})
			s.OverrideParams = func(p *params) { p.RateProbeSeconds = 1; p.IDUniquenessN = 5 }
			rid, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
			if err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r := latestReport(t, pool, f.listingID)
			if r.ID != rid || r.Verdict == nil || *r.Verdict != enum.VerdictPass {
				t.Fatalf("verdict %v error %v", r.Verdict, r.ErrorCode)
			}
			v17 := checkOf(r, CheckOverhead)
			if v17 == nil || v17.Status != StPass || num(v17.Metrics["overhead_baseline"]) != 22000 ||
				num(v17.Metrics["overhead_input_tokens"]) != tc.overhead || (v17.Metrics["overhead_increased"] == true) != tc.increased {
				t.Fatalf("V17 %+v", v17)
			}
			noted := slices.ContainsFunc(r.Items.Notes, func(n string) bool { return strings.Contains(n, "22000") && strings.Contains(n, "30000") })
			if noted != tc.increased {
				t.Fatalf("notes %v", r.Items.Notes)
			}
			o := readOverhead(t, f)
			if !eq(o.in, tc.overhead) || !eq(o.base, 22000) || !eq(o.last, tc.overhead) || o.status != enum.ListingPendingReview {
				t.Fatalf("listing %+v", o)
			}
			if got := OverheadIncreased(ctx, nil, o.base, *o.in); got != tc.increased {
				t.Fatalf("OverheadIncreased %v", got)
			}
		})
	}
}

// 没有扣减时同样的上游会因为 10 次最短请求超出单次验真 token 上限（对照：证明预算确实按扣除后计）。
func TestOverheadBudgetControl(t *testing.T) {
	r := &run{p: defaultParams(), l: &listingCtx{}}
	raw := engine.Usage{InputTokens: 22007, OutputTokens: 1}
	if adj := r.callAdj(r.minimal(false), raw.InputTotal()); adj != 22007-r.platformIn(r.minimal(false)) {
		t.Fatalf("pre-V17 minimal adj %d", adj)
	}
	if adj := r.callAdj(ProbeRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, 30000); adj != 0 {
		t.Fatalf("pre-V17 non-minimal without registered value: %d", adj)
	}
	r.l.OverheadIn = ptr(int64(20000))
	if adj := r.callAdj(ProbeRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, 30000); adj != 20000 {
		t.Fatalf("registered fallback: %d", adj)
	}
	if adj := r.callAdj(r.minimal(true), r.platformIn(r.minimal(true))+50); adj != 0 {
		t.Fatalf("below overhead_min_tokens: %d", adj)
	}
	r.overhead, r.overheadKnown = 22000, true
	if adj := r.callAdj(ProbeRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, 30000); adj != 22000 {
		t.Fatalf("after V17: %d", adj)
	}
}

// buyer 挂牌：实测为 0 时按 seller 计费与展示并在报告 notes 说明；实测 > 0 时保持 buyer。
func TestOverheadBuyerListing(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, c := range []struct {
		name       string
		overhead   int64
		wantBearer int16
		wantIn     int64
	}{{"zero", 0, enum.OverheadSeller, 0}, {"measured", 3000, enum.OverheadBuyer, 3000}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
			mustExec(t, pool, `UPDATE listings SET overhead_bearer = 2 WHERE id = $1`, f.listingID)
			baselineForFake(t, pool, f.model, 0, 100000)
			s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: c.overhead})
			if _, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID); err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r := latestReport(t, pool, f.listingID)
			if r.Verdict == nil || *r.Verdict != enum.VerdictPass {
				t.Fatalf("verdict %v %+v", r.Verdict, r.Items.Groups[GroupMetering])
			}
			o := readOverhead(t, f)
			if o.bearer != c.wantBearer || !eq(o.in, c.wantIn) || o.status != enum.ListingPendingReview {
				t.Fatalf("listing %+v", o)
			}
			hasNote := slices.Contains(r.Items.Notes, overheadNote)
			if hasNote != (c.overhead == 0) {
				t.Fatalf("notes %v", r.Items.Notes)
			}
			v17 := checkOf(r, CheckOverhead)
			if (v17.Metrics["overhead_bearer_effective"] == "seller") != (c.overhead == 0) {
				t.Fatalf("V17 %+v", v17.Metrics)
			}
		})
	}
}

// 抽检复测：最近实测 > 基线 ×1.2 且多出 ≥1000 → 暂停（overhead），生效值不动、发站内信；小幅上调只更新生效值，基线不动。
// ScopeIdentity 只有 V1、V2 两个样本：补发一次最短请求，也写回附加量（回填复用）。
func TestOverheadSamplingRecheck(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	preset := func(f *fixture) {
		mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 22000,
			overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
	}

	t.Run("increased", func(t *testing.T) {
		f := newFixture(t, pool, enum.ListingListed, nil, nil)
		preset(f)
		baselineForFake(t, pool, f.model, 0, 100000)
		s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: 27000})
		rid, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter})
		if err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		r := latestReport(t, pool, f.listingID)
		if r.Verdict == nil || *r.Verdict != enum.VerdictFail || r.Items.Groups[GroupMetering].Reason != ReasonOverheadIncreased {
			t.Fatalf("verdict %v metering %+v", r.Verdict, r.Items.Groups[GroupMetering])
		}
		if v4 := checkOf(r, CheckMeter); v4 == nil || v4.Status != StPass {
			t.Fatalf("V4 不应误判 %+v", v4)
		}
		o := readOverhead(t, f)
		if o.status != enum.ListingPaused || o.pauseReason != enum.PauseOverhead || !eq(o.in, 22000) || !eq(o.base, 22000) || !eq(o.last, 27000) || !eq(o.reportID, rid) {
			t.Fatalf("listing %+v", o)
		}
		var body string
		if err := pool.QueryRow(ctx, `SELECT body FROM messages WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1`, f.sellerID).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, "22000") || !strings.Contains(body, "27000") {
			t.Fatalf("notice %q", body)
		}
		// 本次暂停的时间必须有效。无人工接管或其他例外时，附加量回落且全量验真通过可恢复。
		var started time.Time
		if err := pool.QueryRow(ctx, "SELECT paused_at FROM listings WHERE id=$1", f.listingID).Scan(&started); err != nil || started.IsZero() {
			t.Fatalf("missing pause timestamp: %v", err)
		}
		s2, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: 22000})
		if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerManual, Scope: ScopeFull, RequestedByType: enum.ActorUser,
			RequestedBy: f.sellerID}); err != nil {
			t.Fatal(err)
		}
		runAll(t, s2)
		if r := latestReport(t, pool, f.listingID); r.State != StateFinished || r.Verdict == nil || *r.Verdict != enum.VerdictPass {
			t.Fatalf("failed to complete overhead recheck, state=%d verdict=%v", r.State, r.Verdict)
		}
		if o := readOverhead(t, f); o.status != enum.ListingListed || o.pauseReason != "" {
			t.Fatalf("normal overhead not restored %+v", o)
		}
		var fresh bool
		if err := pool.QueryRow(ctx, "SELECT paused_at IS NULL AND status_changed_at >= $2 FROM listings WHERE id=$1", f.listingID, started).Scan(&fresh); err != nil || !fresh {
			t.Fatalf("restored listing inherited stale cycle: %v", err)
		}
	})

	t.Run("small_rise", func(t *testing.T) {
		f := newFixture(t, pool, enum.ListingListed, nil, nil)
		preset(f)
		baselineForFake(t, pool, f.model, 0, 100000)
		s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: 23000})
		if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		o := readOverhead(t, f)
		if o.status != enum.ListingListed || !eq(o.in, 23000) || !eq(o.base, 22000) || !eq(o.last, 23000) {
			t.Fatalf("listing %+v", o)
		}
	})

	t.Run("identity_backfill", func(t *testing.T) {
		f := newFixture(t, pool, enum.ListingListed, nil, nil)
		baselineForFake(t, pool, f.model, 0, 100000)
		pr := &fakeProber{prices: f.prices, overhead: 22000}
		s, _ := newTestService(t, pool, pr)
		if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeIdentity}); err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		r := latestReport(t, pool, f.listingID)
		v17 := checkOf(r, CheckOverhead)
		// V1、V2 两个最短请求样本 + 6 条短提示词，已够 3 个，不再补发最短请求
		if v17 == nil || num(v17.Metrics["overhead_samples"]) != int64(2+len(overheadPrompts)) || num(v17.Metrics["overhead_extra_calls"]) != int64(len(overheadPrompts)) {
			t.Fatalf("V17 %+v", v17)
		}
		o := readOverhead(t, f)
		if o.status != enum.ListingListed || !eq(o.in, 22000) || !eq(o.base, 22000) || o.measuredAt == nil {
			t.Fatalf("listing %+v", o)
		}
		var extra int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM verification_probe_calls WHERE report_id = $1 AND check_code = $2`, r.ID, CheckOverhead).Scan(&extra)
		if extra != len(overheadPrompts) {
			t.Fatalf("extra probe calls %d", extra)
		}
	})
}

// F5：变更验真只写最近实测，不提前写生效值；明显变大时变更验真不通过，挂牌照常在售。
func TestOverheadChangeVerification(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		overhead int64
		verdict  int16
	}{{"within", 25000, enum.VerdictPass}, {"increased", 30000, enum.VerdictFail}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, pool, enum.ListingListed, nil, nil)
			mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 22000, overhead_baseline_tokens = 22000, overhead_last_tokens = 22000 WHERE id = $1`, f.listingID)
			vid := ids.New()
			mustExec(t, pool, `INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, 2, '{}')`, vid, f.assetID)
			baselineForFake(t, pool, f.model, 0, 100000)
			s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overhead: c.overhead})
			rid, err := StartChangeVerification(ctx, pool, f.listingID, vid, f.sellerID, ChangeKeyOrLimit)
			if err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r := latestReport(t, pool, f.listingID)
			if r.ID != rid || r.Verdict == nil || *r.Verdict != c.verdict {
				t.Fatalf("verdict %v groups %+v", r.Verdict, r.Items.Groups[GroupMetering])
			}
			o := readOverhead(t, f)
			if o.status != enum.ListingListed || !eq(o.in, 22000) || !eq(o.base, 22000) || !eq(o.last, c.overhead) || o.measuredAt != nil || o.reportID != nil {
				t.Fatalf("listing %+v", o)
			}
			m, ok, err := ChangeOverhead(ctx, pool, f.listingID, vid)
			if err != nil || !ok || m.Max != c.overhead || m.Min != c.overhead || m.Median != c.overhead || m.ReportID != rid {
				t.Fatalf("ChangeOverhead %+v %v %v", m, ok, err)
			}
			if _, ok, _ := ChangeOverhead(ctx, pool, f.listingID, ids.New()); ok {
				t.Fatal("other version")
			}
		})
	}
}
