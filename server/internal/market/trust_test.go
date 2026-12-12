package market

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// post 调用一个写接口（不经过路由中间件，鉴权信息放在 ctx 里）。
func post(t *testing.T, h httpx.HandlerFunc, ctx context.Context, pv map[string]string, body any) resp {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(b)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	out := resp{Code: rec.Code, Header: rec.Header(), Raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

type trustWorld struct {
	h       *handlers
	now     time.Time
	seller  int64
	l, lNew int64
	sh, shN string
}

func mustExec(t *testing.T, w *trustWorld, sql string, args ...any) {
	t.Helper()
	if _, err := w.h.d.DB.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// itemsJSON 拼一份 verification_reports.items（只含本包读的字段）。
func itemsJSON(identity string, checks map[string]map[string]any) []byte {
	type chk struct {
		Code    string         `json:"code"`
		Status  string         `json:"status"`
		Metrics map[string]any `json:"metrics,omitempty"`
	}
	groups := map[string]any{}
	g := map[string][]chk{}
	for code, m := range checks {
		st, _ := m["_status"].(string)
		delete(m, "_status")
		grp := "metering"
		switch code {
		case "V3":
			grp = "streaming"
		case "V9":
			grp = "connectivity"
		}
		g[grp] = append(g[grp], chk{Code: code, Status: st, Metrics: m})
	}
	for k, v := range g {
		groups[k] = map[string]any{"status": "pass", "checks": v}
	}
	if identity != "" {
		groups["identity"] = map[string]any{"status": identity, "checks": []chk{}}
	}
	b, _ := json.Marshal(map[string]any{"groups": groups})
	return b
}

func insertReport(t *testing.T, w *trustWorld, listing int64, trigger, scope, verdict int16, decision *int16, at time.Time, items []byte) int64 {
	t.Helper()
	id := ids.New()
	var dnote, dby any
	if decision != nil {
		dnote, dby = "ok", 1
	}
	mustExec(t, w, `INSERT INTO verification_reports (id, listing_id, trigger, scope, state, verdict, decision, decision_note, decided_by, items,
		started_at, finished_at, created_at) VALUES ($1, $2, $3, $4, 3, $5, $6, $7, $8, $9, $10, $10, $10)`,
		id, listing, trigger, scope, verdict, decision, dnote, dby, items, at)
	return id
}

func buildTrust(t *testing.T) *trustWorld {
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := testfx.Deps(t, now)
	c := &Cache{R: testfx.Redis(t), Prefix: "t" + ids.ShortCode()}
	d.Redis = c.R
	agg := &Aggregator{DB: d.DB, Q: d.DB, Settings: d.Settings, Clock: d.Clock, Cache: c}
	w := &trustWorld{h: &handlers{d: d, cache: c, agg: agg}, now: now}
	p := d.DB
	testfx.Partitions(t, p, 40)
	testfx.Model(t, p, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	w.seller = testfx.Seller(t, p, enum.KYCEnterprise, false)
	a := testfx.Asset(t, p, w.seller, "云栈-主", "relay1.example.com", false)
	a2 := testfx.Asset(t, p, w.seller, "云栈-备", "relay2.example.com", false)
	w.l, w.sh = testfx.Listing(t, p, a, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	w.lNew, w.shN = testfx.Listing(t, p, a2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 16_000_000, PriceOut: 76_000_000})
	return w
}

func dev(rep *TrustReport) []string {
	var out []string
	for _, d := range rep.Deviations {
		out = append(out, d.Rule)
	}
	return out
}

func notes(rep *TrustReport) []string {
	var out []string
	for _, d := range rep.Notes {
		out = append(out, d.Rule)
	}
	return out
}

// 基线由上架 / 变更验真自动合并；报告四组的指标、样本门槛、偏差项；平台计数只记录；容量未达成；缓存与「我的」标记。
func TestTrustReport(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	now := w.now
	approved := enum.ApprovalApproved
	// 上架验真：V3（首字 P95 800ms、吞吐 50）、V4 通过、V9 通过；身份通过
	insertReport(t, w, w.l, enum.TriggerListing, 1, enum.VerdictPass, nil, now.Add(-10*24*time.Hour), itemsJSON("pass", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p50_ms": 400, "ttft_p95_ms": 800, "non_stream_p95_ms": 1500, "tokens_per_sec_p50": 50, "samples": 10, "failed": 0},
		"V4": {"_status": "pass", "in_deviation_ppm": 1000, "out_deviation_ppm": 2000},
		"V9": {"_status": "pass", "declared_rpm": 1000, "target_rpm": 500, "rate_429_ppm": 0},
	}))
	// 换 Key 快速验真（只有 V3，首字 P95 900）：并入后 V4、V9 沿用上一版
	insertReport(t, w, w.l, enum.TriggerChange, 2, enum.VerdictPass, nil, now.Add(-5*24*time.Hour), itemsJSON("", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p50_ms": 450, "ttft_p95_ms": 900, "non_stream_p95_ms": 1600, "tokens_per_sec_p50": 50, "samples": 10, "failed": 0},
	}))
	// 人工复验（不进基线）
	insertReport(t, w, w.l, enum.TriggerManual, 1, enum.VerdictPass, nil, now.Add(-4*24*time.Hour), itemsJSON("pass", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p95_ms": 100, "samples": 10},
	}))
	// 例行抽检：3 次身份通过、1 次灰区待复核、1 次灰区已放行；最近一次计量抽检 V4 失败；一次抽检首字 P95 3000ms
	for i := 0; i < 3; i++ {
		insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictPass, nil, now.Add(-time.Duration(3+i)*24*time.Hour), itemsJSON("pass", nil))
	}
	insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictGray, nil, now.Add(-36*time.Hour), itemsJSON("gray", nil))
	insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictGray, &approved, now.Add(-30*time.Hour), itemsJSON("gray", nil))
	insertReport(t, w, w.l, enum.TriggerSample, 5, enum.VerdictPass, nil, now.Add(-26*time.Hour), itemsJSON("", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p95_ms": 3000, "non_stream_p95_ms": 4000, "samples": 10},
	}))
	insertReport(t, w, w.l, enum.TriggerSample, 5, enum.VerdictFail, nil, now.Add(-24*time.Hour), itemsJSON("", map[string]map[string]any{
		"V4": {"_status": "fail", "in_deviation_ppm": 90000, "out_deviation_ppm": 1000},
	}))
	mustExec(t, w, `UPDATE listings SET rpm_limit = 1000 WHERE id = $1`, w.l)

	n, err := CaptureBaselines(ctx, w.h.d.DB)
	if err != nil || n != 1 {
		t.Fatalf("capture %d %v", n, err)
	}
	if n, _ := CaptureBaselines(ctx, w.h.d.DB); n != 0 {
		t.Fatalf("second capture should be no-op, got %d", n)
	}
	var raw []byte
	var src []int64
	if err := w.h.d.DB.QueryRow(ctx, `SELECT metrics, source_reports FROM listing_trust_baselines WHERE listing_id = $1`, w.l).Scan(&raw, &src); err != nil {
		t.Fatal(err)
	}
	var bm BaselineMetrics
	_ = json.Unmarshal(raw, &bm)
	if len(src) != 2 || bm.TTFTP95MS == nil || *bm.TTFTP95MS != 900 || bm.MeterStatus == nil || *bm.MeterStatus != "pass" ||
		bm.RateLimitTargetRPM == nil || *bm.RateLimitTargetRPM != 500 || bm.IdentityStatus == nil || *bm.IdentityStatus != "pass" {
		t.Fatalf("baseline merge %s src=%v", raw, src)
	}

	// 真实流量：60 条成功（首字 2000ms、总耗时 3000ms；55 一致、3 改判、2 无法校验），5 条 504 失败，2 条 400（买家侧，不计）
	for i := 0; i < 60; i++ {
		testfx.UsageRecord(t, w.h.d.DB, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o",
			DurationMS: 3000, TTFTMS: 2000, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	mustExec(t, w, `UPDATE usage_records SET meter_state = 1 WHERE listing_id = $1`, w.l)
	mustExec(t, w, `UPDATE usage_records SET meter_state = 4 WHERE id IN (SELECT id FROM usage_records WHERE listing_id = $1 ORDER BY id LIMIT 2)`, w.l)
	mustExec(t, w, `UPDATE usage_records SET meter_state = 2 WHERE id IN (SELECT id FROM usage_records WHERE listing_id = $1 AND meter_state = 1 ORDER BY id LIMIT 3)`, w.l)
	for i := 0; i < 5; i++ {
		testfx.UsageRecord(t, w.h.d.DB, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", BillingState: enum.BillingFailed,
			StatusCode: 504, DurationMS: 1000, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	for i := 0; i < 2; i++ {
		testfx.UsageRecord(t, w.h.d.DB, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", BillingState: enum.BillingFailed,
			StatusCode: 400, DurationMS: 100000, At: now.Add(-time.Hour)})
	}
	// listing_metrics 7 天：成功率 99%、吞吐 20 token/s（基线 50 的 40%，标偏差）
	mustExec(t, w, `INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, rate_429_ppm, sample_n, out_tps_milli, tput_n)
		VALUES ($1, $2, 990000, 10000, 65, 20000, 60)`, w.l, enum.Window7d)
	// 容量：声明 1000 RPM，峰值桶 100 请求（20/分钟），30 次 429 → 声明值未达成
	testfx.Stats(t, w.h.d.DB, w.l, testfx.Stat{Bucket: now.Add(-2 * time.Hour), Req: 100, Success: 70, E429: 30})

	rep, err := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, w.sh)
	if err != nil || rep == nil {
		t.Fatalf("report %v %v", rep, err)
	}
	a := rep.Authenticity
	// 身份：3 通过 + 1 放行 + 上架 1 + 人工复验 1 = 6 次有结论、全部通过；1 次待复核不计
	if a.IdentityPass.Value == nil || *a.IdentityPass.Value != 1_000_000 || a.IdentityPass.SampleN != 6 || a.IdentityPendingN != 1 {
		t.Fatalf("identity %+v pending %d", a.IdentityPass, a.IdentityPendingN)
	}
	// 验真：10 份里 9 份有结论（1 份灰区待复核），8 份通过（V4 失败那份没通过）
	if a.VerifyPass.SampleN != 9 || a.VerifyPass.Value == nil || *a.VerifyPass.Value != 8*1_000_000/9 || !a.VerifyPass.Flagged {
		t.Fatalf("verify %+v", a.VerifyPass)
	}
	if a.LastSampleAt == nil || !a.LastSampleAt.Equal(now.Add(-24*time.Hour)) || a.LastSampleVerdict == nil || *a.LastSampleVerdict != enum.Verdict(enum.VerdictFail) {
		t.Fatalf("last sample %v %v", a.LastSampleAt, a.LastSampleVerdict)
	}
	m := rep.Metering
	// 判定 58 条（一致 55），无法校验 2 条
	if m.Consistency7d.SampleN != 58 || m.Consistency7d.Value == nil || *m.Consistency7d.Value != 55*1_000_000/58 || !m.Consistency7d.Flagged ||
		m.Unverifiable7dN != 2 || m.Rebilled7dN != 3 || m.RecordOnly {
		t.Fatalf("metering %+v", m)
	}
	if m.LastProbe == nil || m.LastProbe.Status != "fail" || m.Baseline == nil || *m.Baseline.InDevPPM != 1000 {
		t.Fatalf("meter probe %+v %+v", m.LastProbe, m.Baseline)
	}
	s := rep.Stability
	if s.TTFTP95.Value == nil || *s.TTFTP95.Value != 2000 || s.TTFTP95.Flagged {
		t.Fatalf("ttft %+v", s.TTFTP95)
	}
	// 与基线比的是短输入请求（这批都是短输入）
	if s.TTFTShortP95.Value == nil || *s.TTFTShortP95.Value != 2000 || s.TTFTShortP95.Baseline == nil || *s.TTFTShortP95.Baseline != 900 || !s.TTFTShortP95.Flagged {
		t.Fatalf("ttft short %+v", s.TTFTShortP95)
	}
	if s.LatencyP95.Value == nil || *s.LatencyP95.Value != 3000 {
		t.Fatalf("latency %+v", s.LatencyP95)
	}
	// 超时：5 条 504 ÷ 65 条有效（400 不计）
	if s.TimeoutRate.SampleN != 65 || s.TimeoutRate.Value == nil || *s.TimeoutRate.Value != 5*1_000_000/65 || !s.TimeoutRate.Flagged {
		t.Fatalf("timeout %+v", s.TimeoutRate)
	}
	if s.OutTPS.Value == nil || *s.OutTPS.Value != 20000 || s.OutTPS.Baseline == nil || *s.OutTPS.Baseline != 50000 || !s.OutTPS.Flagged {
		t.Fatalf("tps %+v", s.OutTPS)
	}
	// 基线成功率 = V3 成功样本 ÷（成功 + 失败）：两份基线报告都是 10 成功 0 失败
	if s.SuccessRate.Baseline == nil || *s.SuccessRate.Baseline != 1_000_000 {
		t.Fatalf("baseline success %+v", s.SuccessRate)
	}
	if s.SuccessRate.Value == nil || *s.SuccessRate.Value != 990000 || s.SuccessRate.Flagged {
		t.Fatalf("success %+v", s.SuccessRate)
	}
	if s.LastProbe == nil || !s.LastProbe.TTFTP95.Flagged {
		t.Fatalf("probe speed %+v", s.LastProbe)
	}
	c := rep.Capacity
	if c.DeclaredRPM != 1000 || c.PeakRPM.Value == nil || *c.PeakRPM.Value != 20 || c.Verdict != "below_declared" || c.ProbeStatus == nil || *c.ProbeStatus != "pass" {
		t.Fatalf("capacity %+v", c)
	}
	want := []string{RuleVerifyNotPassed, RuleMeterProbeFailed, RuleMeterMismatch, RuleProbeTTFTSlower, RuleTTFTSlower, RuleTPSSlower,
		RuleTimeoutHigh, RuleCapacityUnmet}
	got := dev(rep)
	for _, r := range want {
		if !slices.Contains(got, r) {
			t.Fatalf("missing deviation %s in %v", r, got)
		}
	}
	if slices.Contains(got, RuleSuccessLow) || slices.Contains(got, RuleIdentityNotPassed) {
		t.Fatalf("unexpected deviation %v", got)
	}
	if !slices.Contains(notes(rep), RuleIdentityPendingNote) {
		t.Fatalf("notes %v", notes(rep))
	}
	if rep.Overhead != nil {
		t.Fatal("seller 挂牌没有实测附加量时不显示附加提示词组")
	}
	if rep.SellerGrade.Grade != GradeNormal || !rep.SellerGrade.IsNew {
		t.Fatalf("grade badge %+v", rep.SellerGrade)
	}

	// 没有数据的挂牌：全部样本不足、没有基线
	rn, err := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, w.shN)
	if err != nil {
		t.Fatal(err)
	}
	if rn.Baseline != nil || !rn.Stability.SuccessRate.Insufficient || rn.Stability.SuccessRate.Value != nil || !rn.Authenticity.IdentityPass.Insufficient ||
		!rn.Metering.Consistency7d.Insufficient || rn.Capacity.Verdict != "insufficient" || len(rn.Deviations) != 0 {
		t.Fatalf("empty report %+v", rn)
	}
	if !slices.Contains(notes(rn), RuleBaselineMissing) || !slices.Contains(notes(rn), RuleNoTraffic) {
		t.Fatalf("empty notes %v", notes(rn))
	}

	// 只记录的模型：已计费的全部「无法校验」
	mustExec(t, w, `UPDATE usage_records SET meter_state = 4 WHERE listing_id = $1`, w.l)
	rep2, _ := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, w.sh)
	if !rep2.Metering.RecordOnly || !rep2.Metering.Consistency7d.Insufficient || !slices.Contains(notes(rep2), RuleMeterRecordOnly) {
		t.Fatalf("record only %+v", rep2.Metering)
	}

	// 附加提示词：buyer 挂牌显示区间，复测比基线大 > 20% 且 ≥ 1000 标偏差
	mustExec(t, w, `UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 3000, overhead_min_tokens = 1000, overhead_median_tokens = 2000,
		overhead_baseline_tokens = 1500, overhead_last_tokens = 3000, overhead_measured_at = $2 WHERE id = $1`, w.l, now)
	mustExec(t, w, `INSERT INTO listing_overhead_stats (listing_id, window_days, live_n, live_min, live_max, traffic_n, traffic_adj_median, traffic_adj_p90, traffic_adj_max)
		VALUES ($1, 7, 5, 1000, 3000, 40, 2100, 2800, 3000)`, w.l)
	rep3, _ := BuildTrustReport(ctx, w.h.d.DB, w.h.d.Settings, now, w.sh)
	o := rep3.Overhead
	if o == nil || *o.Min != 1000 || *o.Max != 3000 || !o.LastMeasured.Flagged || o.TrafficMedian.Value == nil || *o.TrafficMedian.Value != 2100 ||
		!slices.Contains(dev(rep3), RuleOverheadIncreased) || !o.Unstable {
		t.Fatalf("overhead %+v", o)
	}

	// HTTP：游客 200、mine=false；卖家本人 mine=true；不合法短码 404；草稿 404
	r := call(t, w.h.trustReport, ctx, "/", map[string]string{"short_code": w.sh}, nil)
	if r.Code != 200 || r.Body["mine"] != false || r.Body["short_code"] != w.sh {
		t.Fatalf("http %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.trustReport, testfx.UserCtx(ctx, w.seller), "/", map[string]string{"short_code": w.sh}, nil)
	if r.Code != 200 || r.Body["mine"] != true {
		t.Fatalf("mine %d %v", r.Code, r.Body["mine"])
	}
	if r := call(t, w.h.trustReport, ctx, "/", map[string]string{"short_code": "BAD!!"}, nil); r.Code != 404 {
		t.Fatalf("bad short %d", r.Code)
	}
	mustExec(t, w, `UPDATE listings SET status = $2 WHERE id = $1`, w.lNew, enum.ListingDraft)
	if r := call(t, w.h.trustReport, ctx, "/", map[string]string{"short_code": w.shN}, nil); r.Code != 404 {
		t.Fatalf("draft %d", r.Code)
	}
	if r := call(t, w.h.methodology, ctx, "/", nil, nil); r.Code != 200 || r.Body["params"] == nil || r.Body["grade_rules"] == nil {
		t.Fatalf("methodology %d %s", r.Code, r.Raw)
	}
}

func TestTrustParamsDefaults(t *testing.T) {
	p := LoadTrustParams(context.Background(), nil)
	if p != DefaultTrustParams() {
		t.Fatalf("%+v", p)
	}
	base := int64(1000)
	v := int64(1500)
	if slower(&v, &base, p) {
		t.Fatal("正好 +50% 不算慢")
	}
	v = 1501
	if !slower(&v, &base, p) {
		t.Fatal("+501ms 且 > 50%")
	}
	base, v = 100, 400 // +300%，但只多 300ms < 500ms
	if slower(&v, &base, p) {
		t.Fatal("绝对值门槛")
	}
	if m := metric(i64p(5), 10, 50, UnitPPM); !m.Insufficient || m.Value != nil {
		t.Fatalf("gate %+v", m)
	}
}

// 平台采购挂牌的报告用供应商开放挂牌的基线与验真记录，但不出现供应商资产名；供货方未同意展示时 supplier 为 null。
func TestTrustReportProcurement(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	p := w.h.d.DB
	now := w.now
	insertReport(t, w, w.l, enum.TriggerListing, 1, enum.VerdictPass, nil, now.Add(-3*24*time.Hour), itemsJSON("pass", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p50_ms": 400, "ttft_p95_ms": 800, "non_stream_p95_ms": 1500, "tokens_per_sec_p50": 50, "samples": 10, "failed": 0},
	}))
	platform := testfx.Seller(t, p, enum.KYCEnterprise, true)
	mustExec(t, w, `UPDATE users SET nickname = '平台自营' WHERE id = $1`, platform)
	var assetID int64
	if err := p.QueryRow(ctx, `SELECT asset_id FROM listings WHERE id = $1`, w.l).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	poID, itemID := ids.New(), ids.New()
	mustExec(t, w, `INSERT INTO purchase_orders (id, po_no, supplier_id, supplier_type, status, payment_terms, valid_from, valid_to, created_by)
		VALUES ($1, 'PO-T1', $2, 2, 6, 3, now() - interval '1 day', now() + interval '1 day', 1)`, poID, w.seller)
	mustExec(t, w, `INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm) VALUES ($1, $2, $3, 'gpt-4o', $4, 100, 100, 100, 100, 100, 100, 100, 100, 1, 1)`,
		itemID, poID, assetID, w.l)
	lid, short := ids.New(), ids.ShortCode()
	mustExec(t, w, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, po_item_id)
		SELECT $1, asset_id, $2, model_code, upstream_model, protocol, source_tag, $3, 4, 1, $4 FROM listings WHERE id = $5`, lid, platform, short, itemID, w.l)
	r := call(t, w.h.trustReport, ctx, "/", map[string]string{"short_code": short}, nil)
	if r.Code != 200 {
		t.Fatalf("po report %d %s", r.Code, r.Raw)
	}
	if bytes.Contains([]byte(r.Raw), []byte("云栈")) || r.Body["asset_name"] != "平台自营" || r.Body["supplier"] != nil {
		t.Fatalf("po report leaks supplier asset: %s", r.Raw)
	}
	b, _ := r.Body["baseline"].(map[string]any)
	if b == nil || num(b["metrics"].(map[string]any)["ttft_p95_ms"]) != 800 {
		t.Fatalf("po baseline from source listing: %v", r.Body["baseline"])
	}
	if a, _ := r.Body["authenticity"].(map[string]any); a == nil || len(a["recent_checks"].([]any)) != 1 {
		t.Fatalf("po verify records: %v", r.Body["authenticity"])
	}
}

// 审查修正：首字只用短输入与基线比；超时率分母不含 429；买家没用到的版本验真失败只记信息项；
// 报告计算不跟第一个请求的 ctx 走；基线任务只回看 7 天。
func TestTrustReviewFixes(t *testing.T) {
	w := buildTrust(t)
	ctx := context.Background()
	p := w.h.d.DB
	now := w.now
	mustExec(t, w, `UPDATE listings SET listed_at = $2 WHERE id = $1`, w.l, now.Add(-5*24*time.Hour))
	// 上架前验真失败（填错 Key）→ 改正后通过上架；之后一次变更验真没通过（不切换版本）；上架后一次例行抽检通过
	insertReport(t, w, w.l, enum.TriggerListing, 1, enum.VerdictFail, nil, now.Add(-6*24*time.Hour), itemsJSON("fail", nil))
	insertReport(t, w, w.l, enum.TriggerListing, 1, enum.VerdictPass, nil, now.Add(-5*24*time.Hour-time.Minute), itemsJSON("pass", map[string]map[string]any{
		"V3": {"_status": "info", "ttft_p50_ms": 200, "ttft_p95_ms": 300, "non_stream_p95_ms": 900, "tokens_per_sec_p50": 50, "samples": 10, "failed": 0},
	}))
	insertReport(t, w, w.l, enum.TriggerChange, 2, enum.VerdictFail, nil, now.Add(-2*24*time.Hour), itemsJSON("fail", nil))
	insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictPass, nil, now.Add(-24*time.Hour), itemsJSON("pass", nil))

	// 长文档流量：60 条输入 50k、首字 1200ms（基线 300ms）
	for i := 0; i < 60; i++ {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", In: 50_000,
			DurationMS: 3000, TTFTMS: 1200, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	// 429 失败 60 条、超时（504）3 条
	for i := 0; i < 60; i++ {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", BillingState: enum.BillingFailed,
			StatusCode: 429, DurationMS: 50, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	for i := 0; i < 3; i++ {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", BillingState: enum.BillingFailed,
			StatusCode: 504, DurationMS: 1000, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	rep, err := BuildTrustReport(ctx, p, w.h.d.Settings, now, w.sh)
	if err != nil || rep == nil {
		t.Fatalf("report %v", err)
	}
	a := rep.Authenticity
	// 验真：只算通过的上架验真 + 上架后的抽检 = 2 份，全部通过；两份没通过的只记信息项
	if a.VerifyPass.SampleN != 2 || a.VerifyPass.Flagged || slices.Contains(dev(rep), RuleVerifyNotPassed) || slices.Contains(dev(rep), RuleIdentityNotPassed) {
		t.Fatalf("pre-listing failures must not be deviations: %+v %v", a.VerifyPass, dev(rep))
	}
	var nv *TrustDeviation
	for i := range rep.Notes {
		if rep.Notes[i].Rule == RuleVerifyPreListingNt {
			nv = &rep.Notes[i]
		}
	}
	if nv == nil || nv.Observed == nil || *nv.Observed != 2 {
		t.Fatalf("not-served note %+v", rep.Notes)
	}
	s := rep.Stability
	// 首字：全是长输入，短输入样本不足 → 不标偏差，只记信息项
	if s.TTFTP95.Value == nil || *s.TTFTP95.Value != 1200 || !s.TTFTShortP95.Insufficient || slices.Contains(dev(rep), RuleTTFTSlower) ||
		!slices.Contains(notes(rep), RuleTTFTLongInputNote) {
		t.Fatalf("long input ttft %+v %+v %v", s.TTFTP95, s.TTFTShortP95, dev(rep))
	}
	// 超时率：3 ÷（60 成功 + 3 超时）= 4.76%，429 不进分母
	if s.TimeoutRate.SampleN != 63 || s.TimeoutRate.Value == nil || *s.TimeoutRate.Value != 3*1_000_000/63 || !s.TimeoutRate.Flagged {
		t.Fatalf("timeout %+v", s.TimeoutRate)
	}
	// 上架后一次抽检没通过：照样是偏差
	insertReport(t, w, w.l, enum.TriggerSample, 4, enum.VerdictFail, nil, now.Add(-12*time.Hour), itemsJSON("pass", nil))
	// 短输入流量 60 条、首字 350ms：与基线比不慢
	for i := 0; i < 60; i++ {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: w.seller, SellerID: w.seller, ListingID: w.l, Model: "gpt-4o", In: 200,
			DurationMS: 800, TTFTMS: 350, At: now.Add(-time.Duration(i) * time.Hour)})
	}
	rep, _ = BuildTrustReport(ctx, p, w.h.d.Settings, now, w.sh)
	if !slices.Contains(dev(rep), RuleVerifyNotPassed) || rep.Authenticity.VerifyPass.SampleN != 3 {
		t.Fatalf("post-listing failure %+v %v", rep.Authenticity.VerifyPass, dev(rep))
	}
	if v := rep.Stability.TTFTShortP95; v.Value == nil || *v.Value != 350 || v.Flagged || slices.Contains(dev(rep), RuleTTFTSlower) {
		t.Fatalf("short ttft %+v", v)
	}

	// 请求 ctx 已取消（第一个访客关了页面）：合并计算照样完成并写缓存
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if r := call(t, w.h.trustReport, cctx, "/", map[string]string{"short_code": w.sh}, nil); r.Code != 200 {
		t.Fatalf("canceled first caller %d %s", r.Code, r.Raw)
	}
	if _, ok := w.h.cache.get(ctx, w.h.cache.trustKey(w.sh)); !ok {
		t.Fatal("report not cached")
	}

	// 基线任务：表为空时补齐全部；之后只看 7 天内结束的报告
	if n, err := CaptureBaselines(ctx, p); err != nil || n != 1 {
		t.Fatalf("first capture %d %v", n, err)
	}
	insertReport(t, w, w.lNew, enum.TriggerListing, 1, enum.VerdictPass, nil, now.Add(-10*24*time.Hour), itemsJSON("pass", nil))
	if n, _ := CaptureBaselines(ctx, p); n != 0 {
		t.Fatalf("old report must be outside the window, got %d", n)
	}
	if b, err := loadBaseline(ctx, p, w.lNew); err != nil || b == nil {
		t.Fatalf("page still merges old reports on read: %v %v", b, err)
	}
	insertReport(t, w, w.lNew, enum.TriggerChange, 1, enum.VerdictPass, nil, now.Add(-time.Hour), itemsJSON("pass", nil))
	if n, _ := CaptureBaselines(ctx, p); n != 1 {
		t.Fatalf("recent report captured, got %d", n)
	}
}
