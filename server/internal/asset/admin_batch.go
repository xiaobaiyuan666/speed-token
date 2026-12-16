package asset

import (
	"context"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/verification"
)

// 管理端挂牌列表的批量补充字段：原来每行再查资产地址、卖家摘要、7 天指标、最近抽检 4 条以上，现在按本页一次查出。
// 结果与逐行的 SellerBrief / adminQuality 一致（admin_batch_test.go 对比）。

// sellerBriefs 是 SellerBrief 的批量版。
func sellerBriefs(ctx context.Context, q db.Querier, sellerIDs []int64) map[int64]sellerBrief {
	out := make(map[int64]sellerBrief, len(sellerIDs))
	for _, id := range sellerIDs {
		out[id] = sellerBrief{ID: ids.Format(ids.User, id), PhoneMasked: maskPhone("")}
	}
	if len(sellerIDs) == 0 {
		return out
	}
	rows, err := q.Query(ctx, `SELECT u.id, u.phone, u.kyc_type, u.kyc_verified_at, `+sellerpolicy.SelfOperatedSQL("u.id")+`,
		(SELECT iv.real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = $2 ORDER BY iv.decided_at DESC NULLS LAST LIMIT 1)
		FROM users u WHERE u.id = ANY ($1)`, sellerIDs, enum.KYCApproved)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var phone string
		var kyc int16
		b := sellerBrief{}
		if rows.Scan(&id, &phone, &kyc, &b.SellerSince, &b.SelfOperated, &b.RealName) != nil {
			continue
		}
		b.ID, b.KYCType, b.PhoneMasked = ids.Format(ids.User, id), enum.KYCType(kyc), maskPhone(phone)
		out[id] = b
	}
	return out
}

// adminQualities 是 adminQuality 的批量版：近 7 天指标与最近一次已出结论的抽检。
func adminQualities(ctx context.Context, q db.Querier, lids []int64, minN int64) (map[int64]metricsDTO, map[int64]*lastSampleDTO) {
	ms, ss := map[int64]metricsDTO{}, map[int64]*lastSampleDTO{}
	if len(lids) == 0 {
		return ms, ss
	}
	if rows, err := q.Query(ctx, `SELECT listing_id, success_rate_ppm, ttft_p50_ms, rate_429_ppm, sample_n FROM listing_metrics
		WHERE listing_id = ANY ($1) AND time_window = $2`, lids, enum.Window7d); err == nil {
		for rows.Next() {
			var id int64
			var sr, ttft, r429 *int
			var n int64
			if rows.Scan(&id, &sr, &ttft, &r429, &n) != nil {
				continue
			}
			m := metricsDTO{SampleN: n}
			if n >= minN {
				m.SuccessRatePPM, m.TTFTP50ms, m.Rate429PPM = sr, ttft, r429
			}
			ms[id] = m
		}
		rows.Close()
	}
	if rows, err := q.Query(ctx, `SELECT DISTINCT ON (r.listing_id) r.listing_id, r.id, COALESCE(r.finished_at, r.started_at), r.verdict,
			(c->'metrics'->>'in_deviation_ppm')::numeric::bigint, (c->'metrics'->>'out_deviation_ppm')::numeric::bigint
		FROM verification_reports r
		LEFT JOIN LATERAL (SELECT c FROM jsonb_array_elements(COALESCE(r.items->'groups'->$3->'checks', '[]'::jsonb)) c
			WHERE c->>'code' = $4 LIMIT 1) mc ON true
		WHERE r.listing_id = ANY ($1) AND r.trigger = $2 AND r.verdict IS NOT NULL
		ORDER BY r.listing_id, r.started_at DESC`,
		lids, enum.TriggerSample, string(verification.GroupMetering), verification.CheckMeter); err == nil {
		for rows.Next() {
			var lid, id int64
			var verdict int16
			var s lastSampleDTO
			if rows.Scan(&lid, &id, &s.At, &verdict, &s.InDeviationPPM, &s.OutDeviationPPM) != nil {
				continue
			}
			s.ReportID, s.At, s.Verdict = ids.Format(ids.VerifyReport, id), s.At.UTC(), enum.Verdict(verdict)
			ss[lid] = &s
		}
		rows.Close()
	}
	return ms, ss
}

type listingAssetRef struct {
	assetID, sellerID int64
	url, host         string
}

// adminListingItems 给一页挂牌补管理端字段（资产地址、卖家摘要、7 天指标、最近抽检）。
func adminListingItems(ctx context.Context, d *app.Deps, base []ListingDTO) ([]adminListingDTO, error) {
	items := make([]adminListingDTO, 0, len(base))
	if len(base) == 0 {
		return items, nil
	}
	lids := make([]int64, len(base))
	for i, it := range base {
		lids[i], _ = ids.Parse(ids.Listing, it.ID)
	}
	refs := map[int64]listingAssetRef{}
	rows, err := d.DB.Query(ctx, `SELECT l.id, a.id, a.seller_id, a.base_url, a.base_host FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = ANY ($1)`, lids)
	if err != nil {
		return nil, err
	}
	var sellers []int64
	seen := map[int64]bool{}
	for rows.Next() {
		var lid int64
		var r listingAssetRef
		if err := rows.Scan(&lid, &r.assetID, &r.sellerID, &r.url, &r.host); err != nil {
			rows.Close()
			return nil, err
		}
		refs[lid] = r
		if !seen[r.sellerID] {
			seen[r.sellerID] = true
			sellers = append(sellers, r.sellerID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	briefs := sellerBriefs(ctx, d.DB, sellers)
	minN := settingInt(ctx, d.Settings, "market_min_samples", 50)
	m7, last := adminQualities(ctx, d.DB, lids, minN)
	for i, it := range base {
		r, ok := refs[lids[i]]
		if !ok {
			return nil, pgx.ErrNoRows // 与逐行查询一致：挂牌或资产不存在时整页报错
		}
		items = append(items, adminListingDTO{ListingDTO: it, Seller: briefs[r.sellerID], BaseURL: r.url, BaseHost: r.host,
			Metrics7d: m7[lids[i]], LastSample: last[lids[i]]})
	}
	return items, nil
}
