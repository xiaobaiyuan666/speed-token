package review

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
)

// 审核队列一页的批量组装：原来每行调 buildReview，逐行查挂牌 DTO（约 16 条）、资产 DTO、卖家摘要、卖家历史、
// 同主机卖家数、价格版本、模型目录、市场最低价、验真报告、审核时间线、免审判断与抽查。现在按本页的挂牌 / 资产 / 卖家 / 模型
// 各查一次；返回结构不变，结果与原逐行实现逐条一致（list_batch_test.go 保留原实现做对比）。
// 仍逐行的只有待审核单的「能否通过」判断（approveBlock：卖家卖出能力、验真结论、模型基线），它依赖 verification 包的单条口径。
// 单条详情（GET /api/admin/reviews/{id}、审核动作返回）走同一套组装，只是一页只有一行。

type mmKey struct {
	model  string
	seller int64
}

type reviewPre struct {
	now        time.Time
	listings   map[int64]*asset.Listing
	listingDTO map[int64]asset.ListingDTO
	assets     map[int64]asset.AssetDTO
	sellers    map[int64]any
	history    map[int64]sellerHistory // 按卖家
	sameHost   map[int64]int           // 按资产
	versions   map[int64]*pricing.Version
	models     map[string]*pricing.Model
	marketMin  map[mmKey]*pricing.MarketMin
	reports    map[int64]*reportBrief
	timeline   map[int64][]timelineItem // 按挂牌
	autoRoute  map[int64][]byte         // 按审核单
	audits     map[int64]*AuditDTO      // 按审核单
}

func preloadReviews(ctx context.Context, d *app.Deps, rvs []*reviewdb.Review, now time.Time) (*reviewPre, error) {
	q := d.DB
	p := &reviewPre{now: now, history: map[int64]sellerHistory{}, sameHost: map[int64]int{}, models: map[string]*pricing.Model{},
		marketMin: map[mmKey]*pricing.MarketMin{}, reports: map[int64]*reportBrief{}, timeline: map[int64][]timelineItem{},
		autoRoute: map[int64][]byte{}, audits: map[int64]*AuditDTO{}}
	var lids, rids, reportIDs []int64
	seenL := map[int64]bool{}
	for _, rv := range rvs {
		if !seenL[rv.ListingID] {
			seenL[rv.ListingID] = true
			lids = append(lids, rv.ListingID)
		}
		rids = append(rids, rv.ID)
		if rv.ReportID != nil {
			reportIDs = append(reportIDs, *rv.ReportID)
		}
	}
	var err error
	if p.listings, p.listingDTO, err = asset.ListingViews(ctx, d, lids); err != nil {
		return nil, err
	}
	for _, lid := range lids {
		if _, ok := p.listings[lid]; !ok {
			return nil, asset.ErrNotFound
		}
	}
	var aids, sids, priceIDs []int64
	seenA, seenS := map[int64]bool{}, map[int64]bool{}
	for _, lid := range lids {
		l := p.listings[lid]
		if !seenA[l.AssetID] {
			seenA[l.AssetID] = true
			aids = append(aids, l.AssetID)
			sids = append(sids, l.SellerID) // 与 aids 一一对应（同主机统计用）
		}
		if !seenS[l.SellerID] {
			seenS[l.SellerID] = true
		}
		if l.CurrentPriceID != nil {
			priceIDs = append(priceIDs, *l.CurrentPriceID)
		}
	}
	if p.assets, err = asset.AdminAssetViews(ctx, d, aids); err != nil {
		return nil, err
	}
	for _, aid := range aids {
		if _, ok := p.assets[aid]; !ok {
			return nil, asset.ErrNotFound
		}
	}
	sellerList := make([]int64, 0, len(seenS))
	for id := range seenS {
		sellerList = append(sellerList, id)
	}
	briefs := asset.SellerBriefs(ctx, q, sellerList)
	p.sellers = make(map[int64]any, len(briefs))
	for id, b := range briefs {
		p.sellers[id] = b
	}
	// 卖家历史（与原逐行同一组子查询，按卖家一次）；出错时各项为 0（原实现忽略错误）
	if rows, err := q.Query(ctx, `SELECT s.id,
		(SELECT count(*) FROM listings WHERE seller_id = s.id AND status = $2),
		(SELECT count(*) FROM listing_reviews rv JOIN listings x ON x.id = rv.listing_id WHERE x.seller_id = s.id),
		(SELECT count(*) FROM listing_reviews rv JOIN listings x ON x.id = rv.listing_id WHERE x.seller_id = s.id AND rv.status = $3),
		(SELECT count(*) FROM listings WHERE seller_id = s.id AND ((status = $5 AND paused_by <> $6) OR delist_violation)),
		(SELECT count(*) FROM listings WHERE seller_id = s.id AND pause_reason = $4)
		FROM unnest($1::bigint[]) AS s(id)`,
		sellerList, enum.ListingListed, enum.ReviewRejected, enum.PauseFingerprint, enum.ListingPaused, enum.PausedBySeller); err == nil {
		for rows.Next() {
			var id int64
			var h sellerHistory
			if rows.Scan(&id, &h.Listed, &h.Submissions, &h.Rejections, &h.Pauses, &h.Fingerprint) == nil {
				p.history[id] = h
			}
		}
		rows.Close()
	}
	// 同主机的其他卖家数（按资产）
	if rows, err := q.Query(ctx, `SELECT x.aid, (SELECT count(DISTINCT a.seller_id) FROM assets a
		WHERE a.base_host = (SELECT base_host FROM assets WHERE id = x.aid) AND a.seller_id <> x.sid AND a.deleted_at IS NULL)
		FROM unnest($1::bigint[], $2::bigint[]) AS x(aid, sid)`, aids, sids); err == nil {
		for rows.Next() {
			var aid int64
			var n int
			if rows.Scan(&aid, &n) == nil {
				p.sameHost[aid] = n
			}
		}
		rows.Close()
	}
	// 价格：版本一次批量；模型目录按模型、市场最低价按（模型, 卖家）各查一次
	if p.versions, err = pricing.GetVersions(ctx, q, priceIDs); err != nil {
		p.versions = map[int64]*pricing.Version{} // 原实现读不到价格版本时不出价格行
	}
	modelErr := map[string]bool{}
	for _, lid := range lids {
		l := p.listings[lid]
		if l.CurrentPriceID == nil || p.versions[*l.CurrentPriceID] == nil {
			continue
		}
		if _, ok := p.models[l.ModelCode]; !ok && !modelErr[l.ModelCode] {
			m, err := pricing.LoadModel(ctx, q, l.ModelCode)
			if err != nil {
				modelErr[l.ModelCode] = true
				continue
			}
			p.models[l.ModelCode] = m
		}
		if p.models[l.ModelCode] == nil {
			continue
		}
		k := mmKey{l.ModelCode, l.SellerID}
		if _, ok := p.marketMin[k]; !ok {
			mm, err := pricing.MarketMinPrice(ctx, q, d.Settings, now, l.ModelCode, l.SellerID)
			if err != nil {
				mm = nil
			}
			p.marketMin[k] = mm
		}
	}
	// 验真报告摘要
	if len(reportIDs) > 0 {
		if rows, err := q.Query(ctx, `SELECT id, verdict, COALESCE(gray_flag, false), suspicion_score, finished_at, items FROM verification_reports WHERE id = ANY ($1)`,
			reportIDs); err == nil {
			for rows.Next() {
				var id int64
				var rb reportBrief
				var verdict *int16
				var items []byte
				var gray bool
				if rows.Scan(&id, &verdict, &gray, &rb.SuspicionScore, &rb.FinishedAt, &items) != nil {
					continue
				}
				rb.ID, rb.GrayFlag, rb.Items = ids.Format(ids.VerifyReport, id), gray, items
				if verdict != nil {
					v := enum.Verdict(*verdict)
					rb.Verdict = &v
				}
				p.reports[id] = &rb
			}
			rows.Close()
		}
	}
	// 审核时间线（同一挂牌的全部审核单）
	if len(lids) > 0 {
		rows, err := q.Query(ctx, `SELECT `+reviewdb.Cols+` FROM listing_reviews rv WHERE rv.listing_id = ANY ($1) ORDER BY rv.listing_id, rv.submitted_at, rv.id`, lids)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			x, err := reviewdb.Scan(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			p.timeline[x.ListingID] = append(p.timeline[x.ListingID], timelineItem{ReviewID: ids.Format(ids.ListingReview, x.ID), Type: enum.ReviewType(x.Type),
				Status: enum.ReviewStatus(x.Status), SubmittedAt: x.SubmittedAt, DecidedAt: x.DecidedAt, Opinion: x.Opinion})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if err := p.loadAuto(ctx, q, rids); err != nil {
		return nil, err
	}
	return p, nil
}

// loadAuto 批量读免审判断与免审抽查（listing_audits 以审核单为主键，一张单最多一条）。
func (p *reviewPre) loadAuto(ctx context.Context, q db.Querier, rids []int64) error {
	if len(rids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id, auto_route FROM listing_reviews WHERE id = ANY ($1)`, rids)
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for rows.Next() {
		var id int64
		var route []byte
		if err := rows.Scan(&id, &route); err != nil {
			rows.Close()
			return err
		}
		seen[id] = true
		p.autoRoute[id] = route
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range rids {
		if !seen[id] {
			return pgx.ErrNoRows
		}
	}
	rows, err = q.Query(ctx, `SELECT la.review_id, la.reason, la.created_at, la.due_at, la.result, (SELECT s.username FROM staff s WHERE s.id = la.handled_by),
		la.handled_at, la.note FROM listing_audits la WHERE la.review_id = ANY ($1)`, rids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var a AuditDTO
		var reason int16
		var result *int16
		if err := rows.Scan(&id, &reason, &a.CreatedAt, &a.DueAt, &result, &a.HandledBy, &a.HandledAt, &a.Note); err != nil {
			return err
		}
		a.ReviewID, a.Reason = ids.Format(ids.ListingReview, id), auditReasonCodes[reason]
		if result != nil {
			c := auditResultCodes[*result]
			a.Result = &c
		}
		p.audits[id] = &a
	}
	return rows.Err()
}

// assemble 与原 buildReview 的组装逐项对应（数据从 reviewPre 里取）。
func (p *reviewPre) assemble(ctx context.Context, d *app.Deps, rv *reviewdb.Review) (ReviewDTO, error) {
	q := d.DB
	now := p.now
	o := ReviewDTO{ID: ids.Format(ids.ListingReview, rv.ID), No: "A" + rv.SubmittedAt.In(time.FixedZone("CST", 8*3600)).Format("20060102") + "-" + ids.Encode(rv.ID)[8:],
		Type: enum.ReviewType(rv.Type), Status: enum.ReviewStatus(rv.Status), RiskTags: rv.RiskTags, SubmittedAt: rv.SubmittedAt,
		WaitedMinutes: int64(now.Sub(rv.SubmittedAt) / time.Minute), DecidedAt: rv.DecidedAt, Opinion: rv.Opinion, ReusedReport: rv.ReusedReport,
		Statements: rv.SellerStatements, Timeline: []timelineItem{}, Pricing: []priceRow{}}
	if rv.DecidedAt != nil {
		o.WaitedMinutes = int64(rv.DecidedAt.Sub(rv.SubmittedAt) / time.Minute)
	}
	if rv.ReviewerID != nil {
		s := ids.Format(ids.Staff, *rv.ReviewerID)
		o.ReviewerID = &s
	}
	if rv.AssetVersionID != nil {
		s := ids.Format(ids.AssetVersion, *rv.AssetVersionID)
		o.AssetVersion = &s
	}
	l := p.listings[rv.ListingID]
	o.Listing = p.listingDTO[rv.ListingID]
	o.Asset = p.assets[l.AssetID]
	o.Seller = p.sellers[l.SellerID]
	o.SellerHistory = p.history[l.SellerID]
	o.SameHostOtherSellers = p.sameHost[l.AssetID]
	if l.CurrentPriceID != nil {
		v, m := p.versions[*l.CurrentPriceID], p.models[l.ModelCode]
		if v != nil && m != nil {
			b := m.Bounds()
			var mmIn, mmOut *int64
			if mm := p.marketMin[mmKey{l.ModelCode, l.SellerID}]; mm != nil {
				a, b := int64(mm.In), int64(mm.Out)
				mmIn, mmOut = &a, &b
			}
			ratio := func(p, ref int64) int64 {
				if ref == 0 {
					return 0
				}
				return p * 1_000_000 / ref
			}
			ci, co, fi, fo := int64(b.CapIn), int64(b.CapOut), int64(b.FloorIn), int64(b.FloorOut)
			o.Pricing = []priceRow{
				{Item: "in", Listing: int64(v.Prices.In), Ref: int64(m.Ref.In), RatioPPM: ratio(int64(v.Prices.In), int64(m.Ref.In)), Cap: &ci, Floor: &fi, MarketMin: mmIn},
				{Item: "out", Listing: int64(v.Prices.Out), Ref: int64(m.Ref.Out), RatioPPM: ratio(int64(v.Prices.Out), int64(m.Ref.Out)), Cap: &co, Floor: &fo, MarketMin: mmOut},
				{Item: "cache_read", Listing: int64(v.Prices.CacheRead), Ref: int64(m.Ref.CacheRead), RatioPPM: ratio(int64(v.Prices.CacheRead), int64(m.Ref.CacheRead))},
				{Item: "cache_write", Listing: int64(v.Prices.CacheWrite), Ref: int64(m.Ref.CacheWrite), RatioPPM: ratio(int64(v.Prices.CacheWrite), int64(m.Ref.CacheWrite))},
			}
		}
	}
	if rv.ReportID != nil {
		if rb := p.reports[*rv.ReportID]; rb != nil {
			c := *rb
			o.Report = &c
		}
	}
	o.Timeline = append(o.Timeline, p.timeline[rv.ListingID]...)
	if rv.Status == enum.ReviewPending {
		if msg := approveBlock(ctx, q, rv, l); msg != "" {
			o.ApproveBlock = &msg
			o.GrayDecidable = sellerBlock(ctx, q, l) == "" && grayUndecided(ctx, q, l)
		} else {
			o.CanApprove = true
		}
	}
	o.AutoRoute = json.RawMessage("null")
	if route := p.autoRoute[rv.ID]; len(route) > 0 {
		o.AutoRoute = route
	}
	o.Audit = p.audits[rv.ID]
	return o, nil
}

// buildReviews 批量组装审核单 DTO（审核队列一页）。
func buildReviews(ctx context.Context, d *app.Deps, rvs []*reviewdb.Review, now time.Time) ([]ReviewDTO, error) {
	if len(rvs) == 0 {
		return nil, nil
	}
	p, err := preloadReviews(ctx, d, rvs, now)
	if err != nil {
		return nil, err
	}
	out := make([]ReviewDTO, 0, len(rvs))
	for _, rv := range rvs {
		o, err := p.assemble(ctx, d, rv)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// buildReview 组装单张审核单 DTO（详情、审核动作返回；与列表同一套组装）。
func buildReview(ctx context.Context, d *app.Deps, rv *reviewdb.Review, now time.Time) (ReviewDTO, error) {
	out, err := buildReviews(ctx, d, []*reviewdb.Review{rv}, now)
	if err != nil {
		return ReviewDTO{}, err
	}
	return out[0], nil
}
