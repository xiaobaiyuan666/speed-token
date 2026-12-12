package asset

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 挂牌、资产、管理端挂牌列表改批量查询后，结果必须与原来逐行查询一致。
// 下面 legacy* 是改动前的逐行实现（原样保留），对同一批数据比较 JSON。
func TestBatchDTOsMatchLegacy(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := testfx.Deps(t, now)
	ctx := context.Background()
	p := d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v: %s", err, sql)
		}
	}
	testfx.Model(t, p, "gpt-4o", "OpenAI", enum.OriginOverseas, 18_000_000, 72_000_000)
	testfx.Model(t, p, "qwen-max", "阿里云", enum.OriginDomestic, 2_400_000, 9_600_000)
	s1 := testfx.Seller(t, p, enum.KYCEnterprise, false)
	s2 := testfx.Seller(t, p, enum.KYCIndividual, false)
	a1 := testfx.Asset(t, p, s1, "云栈", "relay-b1.example.com", false)
	a2 := testfx.Asset(t, p, s1, "官方", "api.openai.com", true)
	a3 := testfx.Asset(t, p, s2, "第二家", "relay-b2.example.com", false)
	a4 := testfx.Asset(t, p, s1, "云栈二号", "relay-b4.example.com", false)
	a5 := testfx.Asset(t, p, s2, "第二家二号", "relay-b5.example.com", false)
	mk := func(a int64, o testfx.ListingOpt) int64 { id, _ := testfx.Listing(t, p, a, o); return id }
	l1 := mk(a1, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 60_000_000})
	l2 := mk(a2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 12_000_000, PriceOut: 48_000_000})
	l3 := mk(a3, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 10_000_000, PriceOut: 40_000_000}) // 买家承担附加量：不进别人的报价表
	l4 := mk(a1, testfx.ListingOpt{Model: "qwen-max", Status: enum.ListingPaused, PriceIn: 2_000_000, PriceOut: 8_000_000})
	l5 := mk(a4, testfx.ListingOpt{Model: "qwen-max", Status: enum.ListingRejected, PriceIn: 2_000_000, PriceOut: 8_000_000})
	l6 := mk(a3, testfx.ListingOpt{Model: "qwen-max", Status: enum.ListingRejected, PriceIn: 2_100_000, PriceOut: 8_000_000})
	l7 := mk(a4, testfx.ListingOpt{Model: "gpt-4o", Status: enum.ListingDraft, PriceIn: 20_000_000, PriceOut: 80_000_000})
	l8 := mk(a5, testfx.ListingOpt{Model: "qwen-max", Status: enum.ListingPendingReview, PriceIn: 2_200_000, PriceOut: 9_000_000})
	l9 := mk(a5, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 9_000_000, PriceOut: 30_000_000, Verify: enum.VerifyRechecking})
	exec(`UPDATE listings SET overhead_bearer = $2 WHERE id = $1`, l3, enum.OverheadBuyer)
	exec(`UPDATE listings SET overhead_in_tokens = 120, overhead_median_tokens = 110, overhead_min_tokens = 100, overhead_cache_ppm = 300000 WHERE id = $1`, l1)
	exec(`UPDATE listings SET activation_requested_at = now() WHERE id = $1`, l8)
	// 指标（1h 样本够、24h 样本不够）、24h 统计、7 天指标
	for _, x := range []struct {
		id int64
		w  int16
		n  int
	}{{l1, enum.Window1h, 500}, {l1, enum.Window24h, 10}, {l2, enum.Window1h, 80}, {l4, enum.Window24h, 900}, {l1, enum.Window7d, 3000}, {l2, enum.Window7d, 5}} {
		exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, rate_429_ppm, sample_n) VALUES ($1, $2, 990000, 400, 2000, $3)`, x.id, x.w, x.n)
	}
	testfx.Stats(t, p, l1, testfx.Stat{Bucket: now.Add(-time.Hour).Truncate(5 * time.Minute), Req: 10, Success: 9, In: 1000, Out: 500, Gross: 12345})
	testfx.Stats(t, p, l1, testfx.Stat{Bucket: now.Add(-2 * time.Hour).Truncate(5 * time.Minute), Req: 4, Success: 4, In: 100, Out: 50, Gross: 555})
	testfx.Stats(t, p, l2, testfx.Stat{Bucket: now.Add(-30 * time.Hour).Truncate(5 * time.Minute), Req: 4, Success: 4, In: 100, Out: 50, Gross: 999}) // 超出 24h
	// 改价：l1 有一次已提交的改价和一个尚未生效的预告；l2 改了 3 次（用完）
	exec(`UPDATE listing_prices SET effective_to = $2 WHERE listing_id = $1`, l1, now.Add(48*time.Hour))
	exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, cache_supported, effective_from, change_kind)
		VALUES ($1, $2, 14000000, 56000000, 14000000, 14000000, true, $3, 2)`, ids.New(), l1, now.Add(48*time.Hour))
	for i := 0; i < 3; i++ {
		exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, cache_supported, effective_from, canceled_at, change_kind)
			VALUES ($1, $2, 13000000, 52000000, 13000000, 13000000, true, $3, $3, 1)`, ids.New(), l2, now.Add(-time.Hour))
	}
	// 审核单：l5 驳回带意见；l6 驳回无意见 + 验真失败报告；l7 待补充；l8 待审核（进行中）+ 更早一张通过的
	rv := func(lid int64, st int16, opinion any, at time.Time) {
		exec(`INSERT INTO listing_reviews (id, listing_id, type, status, opinion, submitted_at) VALUES ($1, $2, 1, $3, $4, $5)`, ids.New(), lid, st, opinion, at)
	}
	rv(l5, enum.ReviewRejected, "名称不合规", now.Add(-time.Hour))
	rv(l6, enum.ReviewRejected, nil, now.Add(-time.Hour))
	rv(l7, enum.ReviewNeedMore, "补材料", now.Add(-time.Hour))
	rv(l8, enum.ReviewApproved, nil, now.Add(-48*time.Hour))
	rv(l8, enum.ReviewPending, nil, now.Add(-time.Minute))
	exec(`INSERT INTO verification_reports (id, listing_id, trigger, verdict, items, error_code, created_at) VALUES
		($1, $3, 1, 2, '{}', 'upstream_auth', now() - interval '2 hours'), ($2, $3, 1, 2, '{}', NULL, now() - interval '3 hours')`, ids.New(), ids.New(), l6)
	// 抽检结论（管理端 last_sample）
	exec(`INSERT INTO verification_reports (id, listing_id, trigger, verdict, items, started_at, finished_at) VALUES
		($1, $3, 2, 1, '{"groups":{"metering":{"checks":[{"code":"V4","metrics":{"in_deviation_ppm":1200,"out_deviation_ppm":-300}}]}}}', now() - interval '3 hours', now() - interval '2 hours'),
		($2, $3, 2, 2, '{}', now() - interval '2 days', now() - interval '2 days')`, ids.New(), ids.New(), l1)
	// 资产：探测任务两条（取最新）
	exec(`INSERT INTO asset_probe_tasks (id, asset_id, seller_id, status, result, finished_at, created_at) VALUES
		($1, $3, $4, 3, '{"connectivity":"ok"}', now(), now()), ($2, $3, $4, 4, NULL, now(), now() - interval '1 hour')`, ids.New(), ids.New(), a1, s1)
	exec(`UPDATE assets SET responses_native = true WHERE id = $1`, a3)

	all := []int64{l1, l2, l3, l4, l5, l6, l7, l8, l9}
	var ls []*Listing
	var names []string
	for _, id := range all {
		l, err := GetListing(ctx, p, id, false)
		if err != nil {
			t.Fatal(err)
		}
		var name string
		if err := p.QueryRow(ctx, `SELECT name FROM assets WHERE id = $1`, l.AssetID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		ls, names = append(ls, l), append(names, name)
	}
	got, err := buildListingDTOs(ctx, d, ls, names)
	if err != nil {
		t.Fatal(err)
	}
	asJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for i, l := range ls {
		want, err := legacyBuildListingDTO(ctx, d, l, names[i])
		if err != nil {
			t.Fatal(err)
		}
		if w, g := asJSON(want), asJSON(got[i]); w != g {
			t.Fatalf("listing %d differs\nlegacy: %s\nbatch:  %s", i+1, w, g)
		}
	}
	// 抽查几个关键字段确实被覆盖到（不是两边都空）
	if got[0].Price == nil || got[0].ScheduledPrice == nil || got[0].PriceRank == 0 || got[0].Stats24h.Requests != 14 || got[0].Metrics1h.SuccessRatePPM == nil ||
		got[4].RejectReason == nil || got[5].RejectReason == nil || got[6].SubStatus == nil || got[7].ActiveReview == nil || got[1].PriceChangesLeft != 0 || got[0].PriceChangesLeft == 0 {
		t.Fatalf("fixture does not exercise the fields: %+v", got[0])
	}

	// 资产（卖家视角与管理端）
	var as []*Asset
	for _, id := range []int64{a1, a2, a3, a4, a5} {
		a, err := GetAsset(ctx, p, id, false)
		if err != nil {
			t.Fatal(err)
		}
		as = append(as, a)
	}
	for _, admin := range []bool{false, true} {
		gotA, err := buildAssetDTOs(ctx, d, as, admin)
		if err != nil {
			t.Fatal(err)
		}
		for i, a := range as {
			want, err := legacyBuildAssetDTO(ctx, d, a, admin)
			if err != nil {
				t.Fatal(err)
			}
			if w, g := asJSON(want), asJSON(gotA[i]); w != g {
				t.Fatalf("asset %d admin=%v differs\nlegacy: %s\nbatch:  %s", i+1, admin, w, g)
			}
		}
	}

	// 管理端挂牌列表的补充字段
	items, err := adminListingItems(ctx, d, got)
	if err != nil {
		t.Fatal(err)
	}
	minN := settingInt(ctx, d.Settings, "market_min_samples", 50)
	for i, it := range got {
		lid := all[i]
		var sid int64
		var url, host string
		if err := p.QueryRow(ctx, `SELECT a.seller_id, a.base_url, a.base_host FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, lid).
			Scan(&sid, &url, &host); err != nil {
			t.Fatal(err)
		}
		want := adminListingDTO{ListingDTO: it, Seller: SellerBrief(ctx, p, sid), BaseURL: url, BaseHost: host}
		want.Metrics7d, want.LastSample = adminQuality(ctx, d, lid, minN)
		if w, g := asJSON(want), asJSON(items[i]); w != g {
			t.Fatalf("admin listing %d differs\nlegacy: %s\nbatch:  %s", i+1, w, g)
		}
	}
	if items[0].LastSample == nil || items[0].Metrics7d.SuccessRatePPM == nil {
		t.Fatal("fixture does not exercise admin fields")
	}
}

// ---- 改动前的逐行实现（只用于对比，勿在业务代码里调用） ----

// legacyBuildListingDTO 是改动前的 buildListingDTO：组装挂牌 DTO（只读：价格、行情、统计、审核单）。
func legacyBuildListingDTO(ctx context.Context, d *app.Deps, l *Listing, assetName string) (ListingDTO, error) {
	q := d.DB
	now := nowOf(d)
	o := ListingDTO{
		ID: ids.Format(ids.Listing, l.ID), AssetID: ids.Format(ids.Asset, l.AssetID), AssetName: assetName, SellerID: ids.Format(ids.User, l.SellerID),
		ModelCode: l.ModelCode, UpstreamModel: l.UpstreamModel, Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason, PauseNote: l.PauseNote,
		PausedAt: l.PausedAt, VerifyStatus: enum.VerifyStatus(l.VerifyStatus), LastVerifiedAt: l.LastVerifiedAt,
		LastReportID: fmtIDPtr(ids.VerifyReport, l.LastReportID), Protocol: enum.Protocol(l.Protocol), SourceTag: enum.SourceTag(l.SourceTag),
		RPMLimit: l.RPM, TPMLimit: l.TPM, Weight: l.Weight, WeightOverride: l.WeightOverride, RouteTier: enum.RouteTier(l.RouteTier),
		RouteScorePPM: l.RouteScorePPM, EngineState: enum.EngineState(l.EngineState), AutoApproved: l.AutoApproved, DelistViolation: l.DelistViolation,
		LowPriceWatchUntil: l.LowPriceWatchUntil, ListedAt: l.ListedAt, StatusChangedAt: l.StatusChangedAt, CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt,
	}
	if l.PausedBy != nil {
		pb := enum.PausedBy(*l.PausedBy)
		o.PausedBy = &pb
	}
	fillOverhead(&o, l)
	fillDataPolicy(&o, l, now)
	o.capsDTO = loadCaps(ctx, q, l.ID)
	abs, ppm := d.Settings.OverheadUnstableParams(ctx)
	o.OverheadUnstable = overhead.Unstable(overheadDist(l), abs, ppm)
	if l.ListedAt != nil {
		sc := l.ShortCode
		o.ShortCode = &sc
	}
	_ = q.QueryRow(ctx, `SELECT display_name FROM models_catalog WHERE model_code = $1`, l.ModelCode).Scan(&o.ModelName)
	if l.CurrentPriceID != nil {
		if v, err := pricing.GetVersion(ctx, q, *l.CurrentPriceID); err == nil {
			dto := v.ToDTO()
			o.Price = &dto
			if l.OverheadIn != nil {
				d := overheadDist(l)
				c := overhead.ExpectedMicros(d.Median, cachePPMOr(l.OverheadCachePPM), int64(v.Prices.In), int64(v.Prices.CacheRead))
				full := overhead.PerRequestMicros(d.Max, int64(v.Prices.In))
				o.OverheadCostMicros, o.OverheadCostMaxMicros = &c, &full
			}
			if m, err := pricing.LoadModel(ctx, q, l.ModelCode); err == nil {
				b := m.Bounds()
				o.BelowFloor = v.Prices.In < b.FloorIn || v.Prices.Out < b.FloorOut
				o.AboveCap = v.Prices.In > b.CapIn || v.Prices.Out > b.CapOut
			}
		}
	}
	if sch, err := pricing.Scheduled(ctx, q, l.ID, now); err == nil && sch != nil {
		dto := sch.ToDTO()
		o.ScheduledPrice = &dto
	}
	if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
		left, err := pricing.ChangesLeft(ctx, q, d.Settings, l.ID, now)
		if err != nil {
			return o, err
		}
		o.PriceChangesLeft = left
		if o.PriceChangesSystem, err = pricing.ChangesBySystem(ctx, q, l.ID, now); err != nil { // 系统代提交的改价次数
			return o, err
		}
	}
	w := pricing.CompositeWeights(ctx, d.Settings)
	if mm, err := pricing.MarketMinPrice(ctx, q, d.Settings, now, l.ModelCode, 0); err == nil && mm != nil {
		o.MarketMin = &pricePair{int64(mm.In), int64(mm.Out)}
		o.IsMarketMin = mm.ListingID == l.ID
	}
	if r, t, err := pricing.PriceRank(ctx, q, w, l.ID); err == nil {
		o.PriceRank, o.PriceRankTotal = r, t
	}
	minN := settingInt(ctx, d.Settings, "market_min_samples", 50)
	o.Metrics1h = loadMetrics(ctx, q, l.ID, enum.Window1h, minN)
	o.QualityTier = quality1h(l.RouteTier, o.Metrics1h, minN)
	o.Metrics24h = loadMetrics(ctx, q, l.ID, enum.Window24h, minN)
	_ = q.QueryRow(ctx, `SELECT COALESCE(sum(req_n), 0), COALESCE(sum(success_n), 0), COALESCE(sum(in_tokens + out_tokens), 0), COALESCE(sum(gross_amount), 0)
		FROM listing_stats_5m WHERE listing_id = $1 AND bucket_start >= $2`, l.ID, now.Add(-24*time.Hour)).
		Scan(&o.Stats24h.Requests, &o.Stats24h.Successes, &o.Stats24h.VolumeTokens, &o.Stats24h.GrossMicros)
	if r, err := reviewdb.Active(ctx, q, l.ID, false); err == nil {
		o.ActiveReview = brief(r)
	}
	if r, err := reviewdb.Latest(ctx, q, l.ID); err == nil {
		o.LatestReview = brief(r)
		if l.Status == enum.ListingDraft && r.Status == enum.ReviewNeedMore {
			s := "need_more"
			o.SubStatus = &s
		}
		if l.Status == enum.ListingRejected && r.Status == enum.ReviewRejected && r.Opinion != nil && strings.TrimSpace(*r.Opinion) != "" {
			src := "review"
			o.RejectReason, o.RejectSource = r.Opinion, &src
		}
	}
	if l.Status == enum.ListingRejected && o.RejectReason == nil {
		var code *string
		if err := q.QueryRow(ctx, `SELECT error_code FROM verification_reports WHERE listing_id = $1 AND verdict = $2 ORDER BY created_at DESC LIMIT 1`,
			l.ID, enum.VerdictFail).Scan(&code); err == nil {
			txt := "验真未通过"
			if code != nil && *code != "" {
				txt += "：" + verification.ReasonText(*code)
			}
			src := "verification"
			o.RejectReason, o.RejectSource = &txt, &src
		}
	}
	if l.Status == enum.ListingPendingReview && l.ActivationRequestedAt != nil {
		s := "activating"
		o.SubStatus = &s
	}
	if l.PendingVersionID != nil {
		o.PendingChange = &pendingDTO{Kind: enum.ReviewType(enum.ReviewConfigChange), AssetVersionID: ids.Format(ids.AssetVersion, *l.PendingVersionID),
			RPMLimit: l.PendingRPM, TPMLimit: l.PendingTPM, UpstreamModel: l.PendingUpstreamModel}
	}
	return o, nil
}

// legacyBuildAssetDTO 是改动前的 buildAssetDTO。
func legacyBuildAssetDTO(ctx context.Context, d *app.Deps, a *Asset, admin bool) (AssetDTO, error) {
	q := d.DB
	o := AssetDTO{ID: ids.Format(ids.Asset, a.ID), SellerID: ids.Format(ids.User, a.SellerID), Type: enum.AssetType(a.Type), Name: a.Name,
		Summary: a.Summary, SourceNote: a.SourceNote, BaseHost: a.BaseHost, Protocol: enum.Protocol(a.Protocol), SourceTag: enum.SourceTag(a.SourceTag),
		KeyMasked: maskKey(a.KeyFingerprint), KeyDestroyed: a.KeyDestroyedAt != nil, TimeoutSec: a.TimeoutSec, StreamTimeoutSec: a.StreamTimeoutSec,
		CurrentVersionID: fmtIDPtr(ids.AssetVersion, a.CurrentVersionID), Counts: map[string]int{}, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
	if admin {
		u := a.BaseURL
		o.BaseURL, o.ResolvedIPs = &u, a.ResolvedIPs
	}
	if a.EndpointID != nil {
		var v string
		if err := q.QueryRow(ctx, `SELECT vendor FROM official_endpoints WHERE id = $1`, *a.EndpointID).Scan(&v); err == nil {
			o.EndpointVendor = &v
			o.ResponsesNativeAuto = strings.EqualFold(v, "openai") && a.Protocol == enum.ProtocolOpenAI && a.SourceTag == enum.SourceOfficial
		}
	}
	_ = q.QueryRow(ctx, `SELECT responses_native FROM assets WHERE id = $1`, a.ID).Scan(&o.ResponsesNative)
	// 卖家视角不含平台采购挂牌（主体是平台）；管理端全部计入
	poCond := ` AND po_item_id IS NULL`
	if admin {
		poCond = ``
	}
	rows, err := q.Query(ctx, `SELECT status, count(*) FROM listings WHERE asset_id = $1`+poCond+` GROUP BY status`, a.ID)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var st int16
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return o, err
		}
		o.Counts[enum.ListingStatus(st).Code()] = n
	}
	rows.Close()
	_ = q.QueryRow(ctx, `SELECT COALESCE(sum(s.gross_amount), 0) FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id
		WHERE l.asset_id = $1 AND s.bucket_start >= $2`+strings.ReplaceAll(poCond, "po_item_id", "l.po_item_id"), a.ID, nowOf(d).Add(-24*time.Hour)).Scan(&o.Gross24hMicros)
	if !admin {
		o.AssetPlatformRef = loadPlatformRef(ctx, q, a.ID)
		rs, err := POReservationsOfAsset(ctx, q, a.ID)
		if err != nil {
			return o, err
		}
		o.POReservations = rs
	}
	if a.PendingKind != nil && a.PendingVersionID != nil {
		p := &pendingDTO{Kind: enum.ReviewType(*a.PendingKind), AssetVersionID: ids.Format(ids.AssetVersion, *a.PendingVersionID),
			BaseHost: a.PendingBaseHost, FullReview: a.PendingFull, RequestedAt: a.PendingRequestedAt}
		if a.PendingKeyFingerprint != nil {
			m := maskKey(*a.PendingKeyFingerprint)
			p.KeyMasked = &m
		}
		if *a.PendingKind == enum.ReviewProxyChange {
			p.Proxy = proxyViewOf(a.PendingProxyScheme, a.PendingProxyHost, a.PendingProxyPort, a.PendingProxyUserSet)
			p.ProxyCleared = a.PendingProxyClear
		}
		o.PendingChange = p
	}
	o.Proxy = proxyViewOf(a.ProxyScheme, a.ProxyHost, a.ProxyPort, a.ProxyUserSet)
	var pb probeBrief
	var tid int64
	var st int16
	var res []byte
	if err := q.QueryRow(ctx, `SELECT id, status, finished_at, result FROM asset_probe_tasks WHERE asset_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, a.ID).
		Scan(&tid, &st, &pb.FinishedAt, &res); err == nil {
		pb.TaskID, pb.Status = ids.Format(ProbeTaskKind, tid), probeStatusCode[st]
		var dr DiscoveryResult
		if len(res) > 0 && jsonUnmarshal(res, &dr) == nil && dr.Connectivity != "" {
			c := dr.Connectivity
			pb.Connectivity = &c
		}
		o.LatestProbe = &pb
	}
	return o, nil
}
