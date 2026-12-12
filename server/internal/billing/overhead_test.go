package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
)

// 附加提示词计费。

// deepseek-chat 夹具价：输入 2.00、缓存读 0.50、缓存写 2.00、输出 8.00（缓存写与输入同价 → 先扣缓存写，再输入，最后缓存读）
var dsPrices = overhead.Prices{Input: 2_000_000, CacheRead: 500_000, CacheWrite: 2_000_000}

func TestCrossCheckOverhead(t *testing.T) {
	tol := DefaultTolerance
	seller := func(snap int64) Overhead {
		return Overhead{Snapshot: snap, Bearer: enum.OverheadSeller, Prices: dsPrices}
	}
	buyer := func(snap int64) Overhead {
		return Overhead{Snapshot: snap, Bearer: enum.OverheadBuyer, Prices: dsPrices}
	}
	type want struct {
		state    int16
		src      int16
		billed   engine.Usage
		overhead int64
		deducted bool
		devIn    bool
	}
	cases := []struct {
		name           string
		up             engine.Usage
		meterIn        *int64
		meterOut       *int64
		skipped, rebil bool
		ov             Overhead
		w              want
	}{
		{"seller 22000 + 平台计数 15：一致，计费 15", engine.Usage{InputTokens: 22_015, OutputTokens: 100}, i64(15), i64(100), false, true, seller(22_000),
			want{enum.MeterConsistent, enum.UsageUpstream, engine.Usage{InputTokens: 15, OutputTokens: 100}, 22_000, true, false}},
		{"buyer 同样的数：一致，按全额计费", engine.Usage{InputTokens: 22_015, OutputTokens: 100}, i64(15), i64(100), false, true, buyer(22_000),
			want{enum.MeterConsistent, enum.UsageUpstream, engine.Usage{InputTokens: 22_015, OutputTokens: 100}, 22_000, false, false}},
		{"没有快照：附加量被判为高报并改判（旧行为）", engine.Usage{InputTokens: 22_015, OutputTokens: 100}, i64(15), i64(100), false, true, Overhead{},
			want{enum.MeterRebilled, enum.UsagePlatform, engine.Usage{InputTokens: 15, OutputTokens: 100}, 0, false, true}},
		{"本次没注满：只扣实际多出的部分", engine.Usage{InputTokens: 10_015, OutputTokens: 100}, i64(15), i64(100), false, true, seller(22_000),
			want{enum.MeterConsistent, enum.UsageUpstream, engine.Usage{InputTokens: 15, OutputTokens: 100}, 10_000, true, false}},
		{"上游低于计数：不扣，少报", engine.Usage{InputTokens: 10, OutputTokens: 100}, i64(15), i64(100), false, true, seller(22_000),
			want{enum.MeterUnderReport, enum.UsageUpstream, engine.Usage{InputTokens: 10, OutputTokens: 100}, 0, false, false}},
		// 附加量之外另有 300 虚报：seller 改判为平台计数，buyer 改判为平台计数 + adj（adj 留在原桶，其余按比例缩小）
		{"seller 真实虚报超出附加量：改判为 meterIn", engine.Usage{InputTokens: 300, CacheReadTokens: 20_000, CacheWriteTokens: 2_100, OutputTokens: 100},
			i64(100), i64(100), false, true, seller(22_000),
			want{enum.MeterRebilled, enum.UsagePlatform, engine.Usage{InputTokens: 0, CacheReadTokens: 100, OutputTokens: 100}, 22_000, true, true}},
		{"buyer 真实虚报超出附加量：改判为 meterIn + adj", engine.Usage{InputTokens: 300, CacheReadTokens: 20_000, CacheWriteTokens: 2_100, OutputTokens: 100},
			i64(100), i64(100), false, true, buyer(22_000),
			want{enum.MeterRebilled, enum.UsagePlatform, engine.Usage{InputTokens: 300, CacheReadTokens: 19_700, CacheWriteTokens: 2_100, OutputTokens: 100}, 22_000, false, true}},
		{"seller 虚报但不改判：偏差未改判，计费仍扣附加量", engine.Usage{InputTokens: 22_400, OutputTokens: 100}, i64(100), i64(100), false, false, seller(22_000),
			want{enum.MeterDeviationRaw, enum.UsageUpstream, engine.Usage{InputTokens: 400, OutputTokens: 100}, 22_000, true, true}},
		// F1：计数不完整（工具无系数、图片等）时用已计入的部分计数作下限
		{"seller 跳过计数、部分计数 1000", engine.Usage{InputTokens: 23_500, OutputTokens: 100}, i64(1_000), i64(100), true, true, seller(22_000),
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 1_500, OutputTokens: 100}, 22_000, true, false}},
		{"seller 跳过计数、部分计数已接近上游：只扣差值", engine.Usage{InputTokens: 23_500, OutputTokens: 100}, i64(20_000), i64(100), true, true, seller(22_000),
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 20_000, OutputTokens: 100}, 3_500, true, false}},
		{"seller 完全没有计数：扣快照", engine.Usage{InputTokens: 23_500, OutputTokens: 100}, nil, nil, true, true, seller(22_000),
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 1_500, OutputTokens: 100}, 22_000, true, false}},
		{"buyer 跳过计数：不扣，照常计入", engine.Usage{InputTokens: 23_500, OutputTokens: 100}, i64(1_000), i64(100), true, true, buyer(22_000),
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 23_500, OutputTokens: 100}, 22_000, false, false}},
		// F2：探针强制扣减，两种方式都扣；超过上游时截断
		{"探针强制扣减（buyer 挂牌也扣）", engine.Usage{InputTokens: 22_015, OutputTokens: 16}, nil, nil, true, true,
			Overhead{Snapshot: 99_999, Bearer: enum.OverheadBuyer, Forced: i64(22_000), Prices: dsPrices},
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 15, OutputTokens: 16}, 22_000, true, false}},
		{"探针强制扣减超过上游：截到 0", engine.Usage{InputTokens: 500, OutputTokens: 16}, nil, nil, true, true,
			Overhead{Bearer: enum.OverheadSeller, Forced: i64(22_000), Prices: dsPrices},
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{OutputTokens: 16}, 500, true, false}},
		{"探针强制扣减为 0：原样", engine.Usage{InputTokens: 500, OutputTokens: 16}, nil, nil, true, true,
			Overhead{Bearer: enum.OverheadSeller, Forced: i64(0), Prices: dsPrices},
			want{enum.MeterUnverifiable, enum.UsageUpstream, engine.Usage{InputTokens: 500, OutputTokens: 16}, 0, false, false}},
		// F3：缓存桶不够扣时按单价从贵到便宜依次扣
		{"seller 缓存桶：先扣缓存写、输入，再扣缓存读", engine.Usage{InputTokens: 300, CacheReadTokens: 20_000, CacheWriteTokens: 1_715, OutputTokens: 100},
			i64(15), i64(100), false, true, seller(22_000),
			want{enum.MeterConsistent, enum.UsageUpstream, engine.Usage{CacheReadTokens: 15, OutputTokens: 100}, 22_000, true, false}},
	}
	for _, c := range cases {
		r := CrossCheck(c.up, false, c.meterIn, c.meterOut, enum.CountTokenizer, c.skipped, c.rebil, tol, c.ov)
		if r.MeterState != c.w.state || r.UsageSource != c.w.src || r.Billed != c.w.billed || r.Overhead != c.w.overhead ||
			r.Deducted != c.w.deducted || r.DevIn != c.w.devIn {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, r, c.w)
		}
	}
}

// 快照为 0 或没有快照时与旧口径逐字段相同（回归）。
func TestCrossCheckOverheadZeroRegression(t *testing.T) {
	ups := []engine.Usage{
		{InputTokens: 900, CacheReadTokens: 100, OutputTokens: 500},
		{InputTokens: 1080, CacheReadTokens: 120, OutputTokens: 500},
		{InputTokens: 1000, OutputTokens: 900, ReasoningTokens: 200},
		{InputTokens: 800, OutputTokens: 500},
		{InputTokens: 22_015, CacheWriteTokens: 33, OutputTokens: 1},
	}
	for _, up := range ups {
		for _, skipped := range []bool{false, true} {
			for _, rebill := range []bool{false, true} {
				base := CrossCheck(up, false, i64(1000), i64(500), enum.CountTokenizer, skipped, rebill, DefaultTolerance, Overhead{})
				for _, ov := range []Overhead{{Bearer: enum.OverheadSeller, Prices: dsPrices}, {Bearer: enum.OverheadBuyer, Prices: dsPrices},
					{Snapshot: -1, Bearer: enum.OverheadSeller}} {
					if got := CrossCheck(up, false, i64(1000), i64(500), enum.CountTokenizer, skipped, rebill, DefaultTolerance, ov); got != base {
						t.Errorf("%+v skipped=%v rebill=%v ov=%+v:\n got %+v\nwant %+v", up, skipped, rebill, ov, got, base)
					}
				}
			}
		}
	}
}

// ---- 入账集成 ----

type ohRecord struct {
	in, cr, cw, out, upIn, cost, fee, income, overhead int64
	bearer                                             *int16
	src, state                                         int16
}

func (f *fixture) ohRecord(callID string) ohRecord {
	f.t.Helper()
	var r ohRecord
	var st *int16
	if err := f.pool.QueryRow(f.ctx, `SELECT in_tokens, cache_read_tokens, cache_write_tokens, out_tokens, COALESCE(upstream_in_tokens, 0),
		buyer_cost, platform_fee, seller_income, overhead_tokens, overhead_bearer, usage_source, meter_state
		FROM usage_records WHERE litellm_call_id = $1`, callID).
		Scan(&r.in, &r.cr, &r.cw, &r.out, &r.upIn, &r.cost, &r.fee, &r.income, &r.overhead, &r.bearer, &r.src, &st); err != nil {
		f.t.Fatalf("usage_records %s: %v", callID, err)
	}
	if st != nil {
		r.state = *st
	}
	return r
}

func (f *fixture) entryGross(callID string) int64 {
	f.t.Helper()
	return f.scalar(`SELECT COALESCE(sum(e.gross_amount), 0) FROM settlement_entries e JOIN usage_records u ON u.id = e.usage_record_id
		WHERE u.litellm_call_id = $1`, callID)
}

func (f *fixture) setListingOverhead(lst int64, bearer int16, tokens any) {
	f.exec(`UPDATE listings SET overhead_bearer = $2, overhead_in_tokens = $3 WHERE id = $1`, lst, bearer, tokens)
}

func cost(t *testing.T, tok money.Tokens) int64 {
	t.Helper()
	c, err := money.Cost(tok, money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 500_000, CacheWrite: 2_000_000})
	if err != nil {
		t.Fatal(err)
	}
	return int64(c)
}

// ohMeter：上游每次注入 22,000（全部在非缓存输入），买家自己的输入 15、输出 100。
func (f *fixture) ohMeter(bearer int16) Meter {
	m := f.meter(f.listing)
	m.Usage = engine.Usage{InputTokens: 22_015, OutputTokens: 100}
	m.MeterIn, m.MeterOut = i64(15), i64(100)
	m.EngineCostRaw = "0.044830" // 引擎按原始 usage：22015×2 + 100×8 = 44,830 微元
	m.OverheadIn, m.OverheadBearer = i64(22_000), bearer
	return m
}

func TestIngestOverheadGateway(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	sm := f.ohMeter(enum.OverheadSeller)
	bm := f.ohMeter(enum.OverheadBuyer)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sm, bm}); err != nil {
		t.Fatal(err)
	}
	sCost := cost(t, money.Tokens{In: 15, Out: 100})     // 830
	bCost := cost(t, money.Tokens{In: 22_015, Out: 100}) // 44,830
	s := f.ohRecord(sm.RequestID)
	if s.in != 15 || s.upIn != 22_015 || s.overhead != 22_000 || s.bearer == nil || *s.bearer != enum.OverheadSeller ||
		s.cost != sCost || s.state != enum.MeterConsistent || s.src != enum.UsageUpstream || s.fee+s.income != sCost {
		t.Fatalf("seller record %+v", s)
	}
	b := f.ohRecord(bm.RequestID)
	if b.in != 22_015 || b.upIn != 22_015 || b.overhead != 22_000 || b.bearer == nil || *b.bearer != enum.OverheadBuyer ||
		b.cost != bCost || b.state != enum.MeterConsistent {
		t.Fatalf("buyer record %+v", b)
	}
	if g := f.entryGross(sm.RequestID); g != sCost {
		t.Fatalf("seller entry gross %d", g)
	}
	if g := f.entryGross(bm.RequestID); g != bCost {
		t.Fatalf("buyer entry gross %d", g)
	}
	w := f.wallet(f.buyer)
	if w.TotalConsumed != sCost+bCost || w.CashRefundable != 1_000_000-sCost-bCost {
		t.Fatalf("wallet %+v", w)
	}
	// seller 方式引擎成本高于买家成本，差额进 drift D（F4）
	if w.EngineDrift != 44_830-sCost {
		t.Fatalf("drift %d", w.EngineDrift)
	}
	// 扣减后一致：不记偏差、不记风控；listing_stats_5m.in_tokens 是扣减后口径
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'metering_mismatch'`); n != 0 {
		t.Fatalf("metering_mismatch %d", n)
	}
	if n := f.scalar(`SELECT in_tokens * 10 + meter_dev_n FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != (15+22_015)*10 {
		t.Fatalf("stats %d", n)
	}
	// 回调随后到达（原始 usage、引擎原始成本）：seller 扣减过的记录不判 token 不一致，也不记金额差
	for _, m := range []Meter{sm, bm} {
		ev := callbackFor(m, f.listing, 22_015, 100)
		ev.EngineCost = "0.044830"
		if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs`); n != 0 {
		t.Fatalf("diffs %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE hold_flags <> 0`); n != 0 {
		t.Fatalf("holds %d", n)
	}
	// 重复提交不双扣
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sm, bm}); err != nil {
		t.Fatal(err)
	}
	if w2 := f.wallet(f.buyer); w2.TotalConsumed != w.TotalConsumed {
		t.Fatalf("double charged %d", w2.TotalConsumed)
	}
}

// seller 方式按单价从贵到便宜扣（F3）：缓存写 → 输入 → 缓存读；回调比对只比缓存之和。
func TestIngestOverheadBuckets(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.ohMeter(enum.OverheadSeller)
	m.Usage = engine.Usage{InputTokens: 300, CacheReadTokens: 20_000, CacheWriteTokens: 1_715, OutputTokens: 100}
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	r := f.ohRecord(m.RequestID)
	if r.in != 0 || r.cw != 0 || r.cr != 15 || r.upIn != 300 || r.overhead != 22_000 || r.cost != cost(t, money.Tokens{CacheRead: 15, Out: 100}) {
		t.Fatalf("record %+v", r)
	}
	ev := callbackFor(m, f.listing, 300, 100)
	ev.Usage.CacheReadTokens, ev.Usage.CacheWriteTokens = 20_000, 1_715
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind = 1`); n != 0 {
		t.Fatalf("token mismatch on deducted record")
	}
	// 回调与网关真的不一致（缓存读多 1）仍能发现
	m2 := f.ohMeter(enum.OverheadSeller)
	m2.Usage = m.Usage
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m2}); err != nil {
		t.Fatal(err)
	}
	ev2 := callbackFor(m2, f.listing, 300, 100)
	ev2.Usage.CacheReadTokens, ev2.Usage.CacheWriteTokens = 20_001, 1_715
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{ev2}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM reconcile_diffs WHERE kind = 1 AND litellm_call_id = $1`, m2.RequestID); n != 1 {
		t.Fatalf("real mismatch not detected")
	}
}

// 跳过计数（F1）：seller 用部分计数作下限扣，buyer 照常计入。
func TestIngestOverheadSkipped(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	sm := f.ohMeter(enum.OverheadSeller)
	sm.Usage.InputTokens, sm.MeterIn, sm.CountSkipped = 23_500, i64(1_000), true
	bm := f.ohMeter(enum.OverheadBuyer)
	bm.Usage.InputTokens, bm.MeterIn, bm.CountSkipped = 23_500, i64(1_000), true
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sm, bm}); err != nil {
		t.Fatal(err)
	}
	s := f.ohRecord(sm.RequestID)
	if s.in != 1_500 || s.overhead != 22_000 || s.state != enum.MeterUnverifiable || s.cost != cost(t, money.Tokens{In: 1_500, Out: 100}) {
		t.Fatalf("seller skipped %+v", s)
	}
	b := f.ohRecord(bm.RequestID)
	if b.in != 23_500 || b.overhead != 22_000 || b.state != enum.MeterUnverifiable || b.cost != cost(t, money.Tokens{In: 23_500, Out: 100}) {
		t.Fatalf("buyer skipped %+v", b)
	}
}

// 改判（meter_rebill）：seller 改判为平台计数，buyer 改判为平台计数 + adj；风控证据带附加量。
func TestIngestOverheadRebill(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	sm := f.ohMeter(enum.OverheadSeller)
	sm.Usage.InputTokens = 22_400
	sm.MeterIn = i64(100)
	bm := f.ohMeter(enum.OverheadBuyer)
	bm.Usage.InputTokens = 22_400
	bm.MeterIn = i64(100)
	bm.StartedAt = sm.StartedAt.Add(-48 * time.Hour) // 换一个北京日，两条各记一条风控事件
	bm.EndedAt = bm.StartedAt.Add(time.Second)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sm, bm}); err != nil {
		t.Fatal(err)
	}
	s := f.ohRecord(sm.RequestID)
	if s.in != 100 || s.upIn != 22_400 || s.overhead != 22_000 || s.state != enum.MeterRebilled || s.src != enum.UsagePlatform ||
		s.cost != cost(t, money.Tokens{In: 100, Out: 100}) {
		t.Fatalf("seller rebill %+v", s)
	}
	b := f.ohRecord(bm.RequestID)
	if b.in != 22_100 || b.overhead != 22_000 || b.state != enum.MeterRebilled || b.cost != cost(t, money.Tokens{In: 22_100, Out: 100}) {
		t.Fatalf("buyer rebill %+v", b)
	}
	var codes []string
	rows, err := f.pool.Query(f.ctx, `SELECT evidence->>'overhead_bearer' || ':' || (evidence->>'overhead_tokens') FROM risk_events
		WHERE rule_code = 'metering_mismatch' AND subject_id = $1 ORDER BY 1`, f.listing)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		codes = append(codes, c)
	}
	rows.Close()
	if len(codes) != 2 || codes[0] != "buyer:22000" || codes[1] != "seller:22000" {
		t.Fatalf("risk evidence %v", codes)
	}
}

// PollMeters 读 request_meters 的快照列（网关写），且以快照为准、不读挂牌当前值。
func TestPollMetersOverheadSnapshot(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	f.setListingOverhead(f.listing, enum.OverheadBuyer, 5_000) // 挂牌当前值已变：入账仍用请求时的快照
	m := f.ohMeter(enum.OverheadSeller)
	f.exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, count_method, count_skipped, upstream_in, upstream_out,
		created_at, call_type, is_stream, usage_seen, content_forwarded, client_disconnected, status_code, started_at, ended_at, user_id,
		base_request_id, attempt, pinned, overhead_in, overhead_bearer)
		VALUES ($1, $2, 'deepseek-chat', 15, 100, 1, false, 22015, 100, $3, 1, false, true, true, false, 200, $3, $4, $5, $1, 0, false, 22000, 1)`,
		m.RequestID, f.listing, m.StartedAt, m.EndedAt, f.buyer)
	old := f.meter(f.listing) // 迁移前的旧行：快照列为 NULL，结果与改动前一致
	f.insertMeterRow(old, old.RequestID, 0, 0)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 2 {
		t.Fatalf("poll %d %v", n, err)
	}
	r := f.ohRecord(m.RequestID)
	if r.in != 15 || r.overhead != 22_000 || r.bearer == nil || *r.bearer != enum.OverheadSeller {
		t.Fatalf("snapshot record %+v", r)
	}
	o := f.ohRecord(old.RequestID)
	if o.in != 12_345 || o.cr != 4_000 || o.overhead != 0 || o.bearer != nil || o.cost != 32_114 {
		t.Fatalf("old row %+v", o)
	}
}

// 补录（F1）：网关记录丢失、由回调合成的，按挂牌当前生效值兜底；待补录（网关没读到 usage）沿用网关快照。
func TestOverheadBackfill(t *testing.T) {
	for _, bearer := range []int16{enum.OverheadSeller, enum.OverheadBuyer} {
		t.Run(enum.OverheadBearer(bearer).Code(), func(t *testing.T) {
			f := newFixture(t)
			f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
			f.setListingOverhead(f.listing, bearer, 22_000)
			// 孤儿回调：没有网关记录
			orphan := f.meter(f.listing)
			if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{callbackFor(orphan, f.listing, 23_000, 100)}); err != nil {
				t.Fatal(err)
			}
			f.clk.Advance(OrphanGrace + time.Second)
			if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
				t.Fatal(err)
			}
			r := f.ohRecord(orphan.RequestID)
			wantIn := int64(1_000)
			if bearer == enum.OverheadBuyer {
				wantIn = 23_000
			}
			if r.in != wantIn || r.overhead != 22_000 || r.bearer == nil || *r.bearer != bearer || r.state != enum.MeterUnverifiable ||
				r.cost != cost(t, money.Tokens{In: wantIn, Out: 100}) {
				t.Fatalf("orphan %+v", r)
			}
			// 待补录：网关快照（seller 21,000）优先于挂牌当前值
			f.setListingOverhead(f.listing, enum.OverheadSeller, 9_999)
			p := f.disconnected()
			p.OverheadIn, p.OverheadBearer = i64(21_000), bearer
			if err := f.svc.SubmitMeters(f.ctx, []Meter{p}); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{callbackFor(p, f.listing, 37_345, 300)}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
				t.Fatal(err)
			}
			r = f.ohRecord(p.RequestID)
			wantIn = 37_345 - 21_000
			if bearer == enum.OverheadBuyer {
				wantIn = 37_345
			}
			if r.in != wantIn || r.overhead != 21_000 || r.state != enum.MeterConsistent {
				t.Fatalf("pending backfill %+v", r)
			}
		})
	}
}

// 平台估算（三处都没有 usage）：buyer 方式也不补加附加量（F6）。
func TestOverheadPlatformEstimate(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	p := f.disconnected()
	p.OverheadIn, p.OverheadBearer = i64(22_000), enum.OverheadBuyer
	if err := f.svc.SubmitMeters(f.ctx, []Meter{p}); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Hour)
	if _, err := f.svc.ProcessPending(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	r := f.ohRecord(p.RequestID)
	if r.in != 16_345 || r.overhead != 0 || r.src != enum.UsagePlatformEstimated {
		t.Fatalf("estimate %+v", r)
	}
}

// 探针（F2）：probe_calls 存原始 token 与 overhead_tokens，入账强制扣一次；两种承担方式都扣；结算明细按扣减后计。
func TestPollProbesOverhead(t *testing.T) {
	for _, bearer := range []int16{enum.OverheadSeller, enum.OverheadBuyer} {
		t.Run(enum.OverheadBearer(bearer).Code(), func(t *testing.T) {
			f := newFixture(t)
			f.setListingOverhead(f.listing, bearer, 30_000) // 挂牌当前值与探针记录不同：以探针记录为准
			probe := func(in, oh int64) string {
				id := ids.NewRequestID()
				f.exec(`INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, out_tokens,
					cost_micros, settle, duration_ms, created_at, overhead_tokens) VALUES ($1, $2, $3, $4, 2, 'V2', true, $5, 16, 1, true, 1500, $6, $7)`,
					ids.New(), id, f.listing, f.seller, in, f.clk.Now(), oh)
				return id
			}
			a := probe(22_015, 22_000)
			b := probe(500, 0) // 没有附加量：原样
			if n, err := f.svc.PollProbes(f.ctx, 100); err != nil || n != 2 {
				t.Fatalf("probes %d %v", n, err)
			}
			ra := f.ohRecord(a)
			wantA := cost(t, money.Tokens{In: 15, Out: 16})
			if ra.in != 15 || ra.upIn != 22_015 || ra.overhead != 22_000 || ra.bearer == nil || *ra.bearer != enum.OverheadSeller ||
				ra.cost != 0 || ra.income != wantA {
				t.Fatalf("probe a %+v", ra)
			}
			if g := f.entryGross(a); g != wantA {
				t.Fatalf("probe a gross %d want %d", g, wantA)
			}
			rb := f.ohRecord(b)
			if rb.in != 500 || rb.overhead != 0 || rb.bearer != nil {
				t.Fatalf("probe b %+v", rb)
			}
			// 再轮询不重复入账（不双扣）
			if n, _ := f.svc.PollProbes(f.ctx, 100); n != 0 {
				t.Fatalf("reingested %d", n)
			}
			if n := f.scalar(`SELECT count(*) FROM settlement_entries WHERE type = 2`); n != 2 {
				t.Fatalf("probe entries %d", n)
			}
		})
	}
}

// 调用日志：买家、卖家视角带 overhead_tokens / overhead_bearer；meter 里 seller 方式给 overhead_deducted、buyer 方式给 overhead_included，
// seller 方式的上游输入总量还原为「计费输入 + 附加量」。
func TestLogsOverhead(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	sm := f.ohMeter(enum.OverheadSeller)
	bm := f.ohMeter(enum.OverheadBuyer)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sm, bm}); err != nil {
		t.Fatal(err)
	}
	get := func(h func(http.ResponseWriter, *http.Request) error, path string, uid int64, id string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			req.SetPathValue("request_id", id)
		}
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(h).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body)
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	s := get(f.svc.handleBuyerLogDetail, "/api/console/buy/logs/"+sm.RequestID, f.buyer, sm.RequestID)
	mv := s["meter"].(map[string]any)
	if s["overhead_tokens"].(float64) != 22_000 || s["overhead_bearer"] != "seller" || s["input_tokens"].(float64) != 15 ||
		mv["overhead_deducted"].(float64) != 22_000 || mv["overhead_included"] != nil || mv["upstream_input_tokens"].(float64) != 22_015 {
		t.Fatalf("seller detail %v", s)
	}
	b := get(f.svc.handleBuyerLogDetail, "/api/console/buy/logs/"+bm.RequestID, f.buyer, bm.RequestID)
	mv = b["meter"].(map[string]any)
	if b["overhead_tokens"].(float64) != 22_000 || b["overhead_bearer"] != "buyer" || b["input_tokens"].(float64) != 22_015 ||
		mv["overhead_included"].(float64) != 22_000 || mv["overhead_deducted"] != nil || mv["upstream_input_tokens"].(float64) != 22_015 {
		t.Fatalf("buyer detail %v", b)
	}
	sl := get(f.svc.handleSellerLogs, "/api/console/sell/logs", f.seller, "")
	got := map[string]bool{}
	for _, it := range sl["items"].([]any) {
		m := it.(map[string]any)
		got[m["overhead_bearer"].(string)] = m["overhead_tokens"].(float64) == 22_000
	}
	if !got["seller"] || !got["buyer"] {
		t.Fatalf("seller logs %v", sl)
	}
}

// meterOf：没有附加量的旧行两项都是 null，上游输入总量照旧 = 非缓存 + 缓存读写。
func TestMeterOfNoOverhead(t *testing.T) {
	up := int64(100)
	mv := meterOf(logRow{UpIn: &up, In: 100, CR: 20, CW: 5})
	if mv.OverheadDeducted != nil || mv.OverheadIncluded != nil || *mv.UpstreamInput != 125 {
		t.Fatalf("%+v", mv)
	}
	one := enum.OverheadSeller
	reb := enum.MeterRebilled
	// 改判过的 seller 旧行（没有存上游缓存原值）：CR、CW 已按平台计数缩小，算不出上游总量，不给数
	mv = meterOf(logRow{UpIn: &up, In: 7, CR: 20, CW: 5, OverheadTokens: 50, OverheadBearer: &one, MeterState: &reb})
	if mv.UpstreamInput != nil || mv.OverheadDeducted == nil || *mv.OverheadDeducted != 50 {
		t.Fatalf("rebilled old row %+v", mv)
	}
	// 改判过、没有缓存的旧行：上游总量就是非缓存原值
	mv = meterOf(logRow{UpIn: &up, In: 7, OverheadTokens: 50, OverheadBearer: &one, MeterState: &reb})
	if mv.UpstreamInput == nil || *mv.UpstreamInput != 100 {
		t.Fatalf("rebilled no cache %+v", mv)
	}
	// 存了上游缓存原值的新行：一律按原值，与计费值无关
	ucr, ucw := int64(40_000), int64(0)
	mv = meterOf(logRow{UpIn: &up, In: 0, CR: 8_500, OverheadTokens: 22_000, OverheadBearer: &one, MeterState: &reb, UpCR: &ucr, UpCW: &ucw})
	if mv.UpstreamInput == nil || *mv.UpstreamInput != 40_100 {
		t.Fatalf("rebilled with raw cache %+v", mv)
	}
}

// 审查修正：seller 挂牌改判时，usage_records 存上游缓存读写原值，调用详情的上游输入总量 = 上游非缓存 + 原始缓存读写，
// 不是缩小后的计费缓存值（例：上游 500 + 缓存读 40,000，平台计数 8,500，快照 22,000）。
func TestIngestOverheadRebillUpstreamCache(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.ohMeter(enum.OverheadSeller)
	m.Usage = engine.Usage{InputTokens: 500, CacheReadTokens: 40_000, OutputTokens: 100}
	m.MeterIn = i64(8_500)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	r := f.ohRecord(m.RequestID)
	if r.state != enum.MeterRebilled || r.overhead != 22_000 || r.cr == 40_000 {
		t.Fatalf("rebill %+v", r)
	}
	var ucr, ucw *int64
	if err := f.pool.QueryRow(f.ctx, `SELECT upstream_cache_read_tokens, upstream_cache_write_tokens FROM usage_records WHERE litellm_call_id = $1`,
		m.RequestID).Scan(&ucr, &ucw); err != nil {
		t.Fatal(err)
	}
	if ucr == nil || *ucr != 40_000 || ucw == nil || *ucw != 0 {
		t.Fatalf("upstream cache %v %v", ucr, ucw)
	}
	x, err := scanLog(f.pool.QueryRow(f.ctx, `SELECT `+logCols+logFrom+` WHERE u.litellm_call_id = $1`, m.RequestID))
	if err != nil {
		t.Fatal(err)
	}
	mv := meterOf(x)
	if mv.UpstreamInput == nil || *mv.UpstreamInput != 40_500 {
		t.Fatalf("upstream input %+v", mv)
	}
}
