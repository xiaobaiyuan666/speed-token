package asset

import (
	"context"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 挂牌 DTO 批量组装：原来 buildListingDTO 每行约 16 条查询，一页 20 条就是 300 多条。
// 现在按本页挂牌 ID 一次查出（价格版本、改价预告、剩余改价次数、价格名次、能力声明、1h / 24h 指标、24h 统计、审核单、验真失败原因），
// 按模型的（目录名称、限价区间、市场最低价）每个模型查一次。组装逻辑与原来逐行一致（listing_batch_test.go 对比旧实现）。

type metricsRaw struct {
	sr, ttft, r429 *int
	n              int64
}

// listingPre 是一页挂牌预先查好的数据。
type listingPre struct {
	now         time.Time
	minN        int64
	abs, ppm    int64
	modelName   map[string]string
	models      map[string]*pricing.Model
	marketMin   map[string]*pricing.MarketMin
	caps        map[int64]capsDTO
	versions    map[int64]*pricing.Version
	scheduled   map[int64]*pricing.Version
	changesLeft map[int64]int64
	changesSys  map[int64]int64 // 近 24 小时系统代提交的改价数
	ranks       map[int64]pricing.RankPair
	metrics     map[int64]map[int16]metricsRaw
	stats       map[int64]stats24hDTO
	active      map[int64]*reviewdb.Review
	latest      map[int64]*reviewdb.Review
	rejectCode  map[int64]*string // 有键 = 查到了验真失败报告
}

func preloadListings(ctx context.Context, d *app.Deps, ls []*Listing) (*listingPre, error) {
	q := d.DB
	now := nowOf(d)
	p := &listingPre{now: now, modelName: map[string]string{}, models: map[string]*pricing.Model{}, marketMin: map[string]*pricing.MarketMin{},
		caps: map[int64]capsDTO{}, metrics: map[int64]map[int16]metricsRaw{}, stats: map[int64]stats24hDTO{},
		active: map[int64]*reviewdb.Review{}, latest: map[int64]*reviewdb.Review{}, rejectCode: map[int64]*string{}}
	p.minN = settingInt(ctx, d.Settings, "market_min_samples", 50)
	p.abs, p.ppm = d.Settings.OverheadUnstableParams(ctx)
	if len(ls) == 0 {
		return p, nil
	}
	var lids, priceIDs, editable, rejected []int64
	var modelCodes []string
	seenModel := map[string]bool{}
	for _, l := range ls {
		lids = append(lids, l.ID)
		if l.CurrentPriceID != nil {
			priceIDs = append(priceIDs, *l.CurrentPriceID)
		}
		if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
			editable = append(editable, l.ID)
		}
		if l.Status == enum.ListingRejected {
			rejected = append(rejected, l.ID)
		}
		if !seenModel[l.ModelCode] {
			seenModel[l.ModelCode] = true
			modelCodes = append(modelCodes, l.ModelCode)
		}
	}

	// 按模型：目录名称、限价区间（LoadModel）、市场最低价
	if rows, err := q.Query(ctx, `SELECT model_code, display_name FROM models_catalog WHERE model_code = ANY ($1)`, modelCodes); err == nil {
		for rows.Next() {
			var c, n string
			if rows.Scan(&c, &n) == nil {
				p.modelName[c] = n
			}
		}
		rows.Close()
	}
	for _, m := range modelCodes {
		if md, err := pricing.LoadModel(ctx, q, m); err == nil {
			p.models[m] = md
		}
		if mm, err := pricing.MarketMinPrice(ctx, q, d.Settings, now, m, 0); err == nil && mm != nil {
			p.marketMin[m] = mm
		}
	}

	// 能力声明（读不到的用默认值，同 loadCaps）
	if rows, err := q.Query(ctx, `SELECT l.id, `+caps.Cols+`, mc.kind FROM listings l JOIN models_catalog mc ON mc.model_code = l.model_code WHERE l.id = ANY ($1)`,
		lids); err == nil {
		for rows.Next() {
			var id int64
			var raw caps.Raw
			var kind int16
			dest := append([]any{&id}, raw.Dest()...)
			dest = append(dest, &kind)
			if rows.Scan(dest...) == nil {
				p.caps[id] = capsDTO{ModelKind: enum.ModelKind(kind), Capabilities: raw.View()}
			}
		}
		rows.Close()
	}

	// 价格
	if v, err := pricing.GetVersions(ctx, q, priceIDs); err == nil {
		p.versions = v
	} else {
		p.versions = map[int64]*pricing.Version{}
	}
	if v, err := pricing.ScheduledMany(ctx, q, lids, now); err == nil {
		p.scheduled = v
	} else {
		p.scheduled = map[int64]*pricing.Version{}
	}
	cl, err := pricing.ChangesLeftMany(ctx, q, d.Settings, editable, now)
	if err != nil {
		return nil, err // 单条时这一步出错整条失败，保持一致
	}
	p.changesLeft = cl
	cs, err := pricing.ChangesBySystemMany(ctx, q, editable, now)
	if err != nil {
		return nil, err
	}
	p.changesSys = cs
	if r, err := pricing.PriceRanks(ctx, q, pricing.CompositeWeights(ctx, d.Settings), lids); err == nil {
		p.ranks = r
	} else {
		p.ranks = map[int64]pricing.RankPair{}
	}

	// 指标与统计
	if rows, err := q.Query(ctx, `SELECT listing_id, time_window, success_rate_ppm, ttft_p50_ms, rate_429_ppm, sample_n FROM listing_metrics
		WHERE listing_id = ANY ($1) AND time_window IN ($2, $3)`, lids, enum.Window1h, enum.Window24h); err == nil {
		for rows.Next() {
			var id int64
			var w int16
			var m metricsRaw
			if rows.Scan(&id, &w, &m.sr, &m.ttft, &m.r429, &m.n) == nil {
				if p.metrics[id] == nil {
					p.metrics[id] = map[int16]metricsRaw{}
				}
				p.metrics[id][w] = m
			}
		}
		rows.Close()
	}
	if rows, err := q.Query(ctx, `SELECT listing_id, COALESCE(sum(req_n), 0), COALESCE(sum(success_n), 0), COALESCE(sum(in_tokens + out_tokens), 0),
			COALESCE(sum(gross_amount), 0)
		FROM listing_stats_5m WHERE listing_id = ANY ($1) AND bucket_start >= $2 GROUP BY listing_id`, lids, now.Add(-24*time.Hour)); err == nil {
		for rows.Next() {
			var id int64
			var s stats24hDTO
			if rows.Scan(&id, &s.Requests, &s.Successes, &s.VolumeTokens, &s.GrossMicros) == nil {
				p.stats[id] = s
			}
		}
		rows.Close()
	}

	// 审核单：进行中的（每个挂牌至多一张，唯一索引 listing_reviews_active_uq）与最近一张
	if rows, err := q.Query(ctx, `SELECT `+reviewdb.Cols+` FROM listing_reviews rv WHERE rv.listing_id = ANY ($1) AND rv.status IN ($2, $3)`,
		lids, enum.ReviewAwaitVerify, enum.ReviewPending); err == nil {
		for rows.Next() {
			if r, err := reviewdb.Scan(rows); err == nil {
				if _, dup := p.active[r.ListingID]; !dup {
					p.active[r.ListingID] = r
				}
			}
		}
		rows.Close()
	}
	if rows, err := q.Query(ctx, `SELECT DISTINCT ON (rv.listing_id) `+reviewdb.Cols+` FROM listing_reviews rv WHERE rv.listing_id = ANY ($1)
		ORDER BY rv.listing_id, rv.submitted_at DESC, rv.id DESC`, lids); err == nil {
		for rows.Next() {
			if r, err := reviewdb.Scan(rows); err == nil {
				p.latest[r.ListingID] = r
			}
		}
		rows.Close()
	}
	if len(rejected) > 0 {
		if rows, err := q.Query(ctx, `SELECT DISTINCT ON (listing_id) listing_id, error_code FROM verification_reports
			WHERE listing_id = ANY ($1) AND verdict = $2 ORDER BY listing_id, created_at DESC`, rejected, enum.VerdictFail); err == nil {
			for rows.Next() {
				var id int64
				var code *string
				if rows.Scan(&id, &code) == nil {
					p.rejectCode[id] = code
				}
			}
			rows.Close()
		}
	}
	return p, nil
}

func (p *listingPre) metricsOf(id int64, window int16) metricsDTO {
	var m metricsDTO
	raw, ok := p.metrics[id][window]
	if !ok {
		return m
	}
	m.SampleN = raw.n
	if raw.n >= p.minN {
		m.SuccessRatePPM, m.TTFTP50ms, m.Rate429PPM = raw.sr, raw.ttft, raw.r429
	}
	return m
}

// buildListingDTOs 批量组装挂牌 DTO；names[i] 是 ls[i] 所属资产的名称。
func buildListingDTOs(ctx context.Context, d *app.Deps, ls []*Listing, names []string) ([]ListingDTO, error) {
	p, err := preloadListings(ctx, d, ls)
	if err != nil {
		return nil, err
	}
	out := make([]ListingDTO, 0, len(ls))
	for i, l := range ls {
		out = append(out, p.assemble(l, names[i]))
	}
	return out, nil
}

// buildListingDTO 组装单个挂牌 DTO（详情、审核单用；与列表同一套组装）。
func buildListingDTO(ctx context.Context, d *app.Deps, l *Listing, assetName string) (ListingDTO, error) {
	out, err := buildListingDTOs(ctx, d, []*Listing{l}, []string{assetName})
	if err != nil {
		return ListingDTO{}, err
	}
	return out[0], nil
}

// assemble 与原 buildListingDTO 的组装逻辑逐项对应（只是数据从 listingPre 里取）。
func (p *listingPre) assemble(l *Listing, assetName string) ListingDTO {
	now := p.now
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
	if c, ok := p.caps[l.ID]; ok {
		o.capsDTO = c
	} else {
		o.capsDTO = capsDTO{ModelKind: enum.ModelKind(enum.ModelChat), Capabilities: caps.Raw{}.View()}
	}
	o.OverheadUnstable = overhead.Unstable(overheadDist(l), p.abs, p.ppm)
	if l.ListedAt != nil {
		sc := l.ShortCode
		o.ShortCode = &sc
	}
	o.ModelName = p.modelName[l.ModelCode]
	if l.CurrentPriceID != nil {
		if v, ok := p.versions[*l.CurrentPriceID]; ok {
			dto := v.ToDTO()
			o.Price = &dto
			if l.OverheadIn != nil {
				dd := overheadDist(l)
				c := overhead.ExpectedMicros(dd.Median, cachePPMOr(l.OverheadCachePPM), int64(v.Prices.In), int64(v.Prices.CacheRead))
				full := overhead.PerRequestMicros(dd.Max, int64(v.Prices.In))
				o.OverheadCostMicros, o.OverheadCostMaxMicros = &c, &full
			}
			if m, ok := p.models[l.ModelCode]; ok {
				b := m.Bounds()
				o.BelowFloor = v.Prices.In < b.FloorIn || v.Prices.Out < b.FloorOut
				o.AboveCap = v.Prices.In > b.CapIn || v.Prices.Out > b.CapOut
			}
		}
	}
	if sch, ok := p.scheduled[l.ID]; ok {
		dto := sch.ToDTO()
		o.ScheduledPrice = &dto
	}
	if l.Status == enum.ListingListed || l.Status == enum.ListingPaused {
		o.PriceChangesLeft = p.changesLeft[l.ID]
		o.PriceChangesSystem = p.changesSys[l.ID]
	}
	if mm, ok := p.marketMin[l.ModelCode]; ok {
		o.MarketMin = &pricePair{int64(mm.In), int64(mm.Out)}
		o.IsMarketMin = mm.ListingID == l.ID
	}
	if r, ok := p.ranks[l.ID]; ok {
		o.PriceRank, o.PriceRankTotal = r.Rank, r.Total
	}
	o.Metrics1h = p.metricsOf(l.ID, enum.Window1h)
	o.QualityTier = quality1h(l.RouteTier, o.Metrics1h, p.minN)
	o.Metrics24h = p.metricsOf(l.ID, enum.Window24h)
	o.Stats24h = p.stats[l.ID]
	if r, ok := p.active[l.ID]; ok {
		o.ActiveReview = brief(r)
	}
	if r, ok := p.latest[l.ID]; ok {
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
		if code, ok := p.rejectCode[l.ID]; ok {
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
	return o
}
