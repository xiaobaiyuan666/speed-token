package market

import (
	"context"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// AbnormalListing 是挂牌健康度里的非正常挂牌（降权、兜底或已暂停）。
type AbnormalListing struct {
	ListingID        string             `json:"listing_id"`
	ShortCode        string             `json:"short_code"`
	ModelCode        string             `json:"model_code"`
	AssetName        string             `json:"asset_name"`
	AssetID          string             `json:"asset_id"`
	SellerID         string             `json:"seller_id"`
	SellerName       *string            `json:"seller_name"` // 管理端卖方名称，见 AdminSellerNameSQL
	SellerKYCType    enum.KYCType       `json:"seller_kyc_type"`
	SourceTag        enum.SourceTag     `json:"source_tag"`
	Status           enum.ListingStatus `json:"status"`
	QualityTier      string             `json:"quality_tier"`
	PausedBy         *enum.PausedBy     `json:"paused_by"`
	PauseReason      *string            `json:"pause_reason"`
	SuccessRate1hPPM *int32             `json:"success_rate_1h_ppm"`
	SuccessRate7dPPM *int32             `json:"success_rate_7d_ppm"`
	TTFTP501hMS      *int32             `json:"ttft_p50_1h_ms"`
	LastVerdict      *enum.Verdict      `json:"last_verdict"`
	LastVerifiedAt   *time.Time         `json:"last_verified_at"`
}

// Health 是挂牌健康度（未下架、已上架过的挂牌：在售 = 正常 + 降权 + 兜底，另有已暂停）。
type Health struct {
	Total    int64             `json:"total"`
	Normal   int64             `json:"normal"`
	Degraded int64             `json:"degraded"` // 含兜底层
	Paused   int64             `json:"paused"`
	Official int64             `json:"official"`
	Relay    int64             `json:"relay"`
	Abnormal []AbnormalListing `json:"abnormal"`
}

// AdminSellerNameSQL 返回管理端展示卖方名称的 SQL 表达式（userID 为用户 ID 列）：
// 已通过实名的企业用企业名称、个人用脱敏姓名（张*），没有实名记录时用展示名 nickname，再没有用脱敏手机号（138****1234）。
func AdminSellerNameSQL(userID string) string {
	return `COALESCE((SELECT CASE WHEN iv.kind = 2 THEN iv.real_name
		ELSE left(iv.real_name, 1) || repeat('*', greatest(char_length(iv.real_name) - 1, 1)) END
		FROM identity_verifications iv WHERE iv.user_id = ` + userID + ` AND iv.status = 3
		ORDER BY iv.decided_at DESC NULLS LAST, iv.id DESC LIMIT 1),
		(SELECT COALESCE(NULLIF(nu.nickname, ''), left(nu.phone, 3) || '****' || right(nu.phone, 4)) FROM users nu WHERE nu.id = ` + userID + `))`
}

// AdminAccountNameSQL 返回管理端新页面（申诉处理、卖家等级、供应商入驻 / 采购）展示账号名称的 SQL 表达式（userID 为用户 ID 列）：
// 先用昵称；没有昵称用已通过实名的企业名称；再没有用脱敏手机号（138****1234，号码不足 7 位不展示）；都没有时为 NULL，
// 由调用方回退到账号 ID（AccountLabel）。个人实名姓名不在这里展示。
func AdminAccountNameSQL(userID string) string {
	return `(SELECT COALESCE(NULLIF(btrim(nu.nickname), ''),
		(SELECT NULLIF(btrim(iv.real_name), '') FROM identity_verifications iv WHERE iv.user_id = nu.id AND iv.kind = 2 AND iv.status = 3
		  ORDER BY iv.decided_at DESC NULLS LAST, iv.id DESC LIMIT 1),
		CASE WHEN char_length(nu.phone) >= 7 THEN left(nu.phone, 3) || '****' || right(nu.phone, 4) END)
		FROM users nu WHERE nu.id = ` + userID + `)`
}

// AccountLabel 把 AdminAccountNameSQL 的结果补成最终展示名：为空时用账号 ID（usr_…）。
func AccountLabel(name *string, userID int64) string {
	if name != nil && strings.TrimSpace(*name) != "" {
		return *name
	}
	return ids.Format(ids.User, userID)
}

// HealthSummary 统计挂牌健康度（运营总览、行情管理视图共用）。limit 是非正常挂牌表的行数上限。
func HealthSummary(ctx context.Context, q db.Querier, minSamples int64, limit int) (*Health, error) {
	rows, err := q.Query(ctx, `
		SELECT l.id, l.short_code, l.model_code, a.name, l.seller_id, u.kyc_type, l.source_tag, l.status, l.route_tier,
		       l.paused_by, l.pause_reason, m1.success_rate_ppm, COALESCE(m1.sample_n, 0), m1.ttft_p50_ms,
		       m7.success_rate_ppm, COALESCE(m7.sample_n, 0), v.verdict, l.last_verified_at, l.asset_id, `+AdminSellerNameSQL("l.seller_id")+`
		  FROM listings l
		  JOIN assets a ON a.id = l.asset_id
		  JOIN users u ON u.id = l.seller_id
		  LEFT JOIN listing_metrics m1 ON m1.listing_id = l.id AND m1.time_window = $3
		  LEFT JOIN listing_metrics m7 ON m7.listing_id = l.id AND m7.time_window = $4
		  LEFT JOIN LATERAL (SELECT verdict FROM verification_reports r WHERE r.listing_id = l.id AND r.verdict IS NOT NULL
		                      ORDER BY r.finished_at DESC NULLS LAST LIMIT 1) v ON true
		 WHERE l.status IN ($1, $2)
		 ORDER BY l.status DESC, l.id`, enum.ListingListed, enum.ListingPaused, enum.Window1h, enum.Window7d)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	h := &Health{Abnormal: []AbnormalListing{}}
	for rows.Next() {
		var x AbnormalListing
		var id, seller int64
		var kyc, tag, status, tier int16
		var pausedBy, verdict *int16
		var n1, n7 int32
		var assetID int64
		if err := rows.Scan(&id, &x.ShortCode, &x.ModelCode, &x.AssetName, &seller, &kyc, &tag, &status, &tier,
			&pausedBy, &x.PauseReason, &x.SuccessRate1hPPM, &n1, &x.TTFTP501hMS, &x.SuccessRate7dPPM, &n7, &verdict, &x.LastVerifiedAt,
			&assetID, &x.SellerName); err != nil {
			return nil, err
		}
		x.ListingID, x.SellerID, x.AssetID = ids.Format(ids.Listing, id), ids.Format(ids.User, seller), ids.Format(ids.Asset, assetID)
		x.SellerKYCType, x.SourceTag, x.Status = enum.KYCType(kyc), enum.SourceTag(tag), enum.ListingStatus(status)
		if pausedBy != nil {
			p := enum.PausedBy(*pausedBy)
			x.PausedBy = &p
		}
		if verdict != nil {
			v := enum.Verdict(*verdict)
			x.LastVerdict = &v
		}
		x.QualityTier = QualityTier(tier, x.SuccessRate1hPPM, n1, minSamples)
		x.SuccessRate1hPPM = gate(x.SuccessRate1hPPM, n1, minSamples)
		x.TTFTP501hMS = gate(x.TTFTP501hMS, n1, minSamples)
		x.SuccessRate7dPPM = gate(x.SuccessRate7dPPM, n7, minSamples)
		h.Total++
		if tag == enum.SourceOfficial {
			h.Official++
		} else {
			h.Relay++
		}
		switch {
		case status == enum.ListingPaused:
			h.Paused++
		case x.QualityTier == TierNormal:
			h.Normal++
			continue
		default:
			h.Degraded++
		}
		if len(h.Abnormal) < limit {
			h.Abnormal = append(h.Abnormal, x)
		}
	}
	return h, rows.Err()
}

// AdminModel 是行情管理视图的一行：含未在售、停用的模型，以及偏差与抽检异常数。
type AdminModel struct {
	TickerRow
	Status          enum.CatalogStatus `json:"status"`
	BaselineVersion *string            `json:"baseline_version"`
	Listed          int64              `json:"listed"`
	Paused          int64              `json:"paused"`
	PendingReview   int64              `json:"pending_review"`
	Verifying       int64              `json:"verifying"`
	Degraded        int64              `json:"degraded"`
	MeterDev24h     int64              `json:"meter_dev_24h"`        // 近 24 小时计量偏差条数
	Estimated24h    int64              `json:"estimated_24h"`        // 近 24 小时估算计费条数
	SampleFail24h   int64              `json:"sample_anomalies_24h"` // 近 24 小时抽检失败或灰区次数
	ComputedAt      *time.Time         `json:"computed_at"`
}

func (h *handlers) adminMarket(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	now := h.now()
	minS := MinSamples(ctx, h.d.Settings)
	from24 := windowStart(now, 24*time.Hour)
	rows, err := h.d.DB.Query(ctx, `
		SELECT mc.model_code, mc.display_name, mc.vendor, mc.origin, mc.status, mc.baseline_version, mc.ref_price_in, mc.ref_price_out,
		       s.min_price_in, s.min_price_out, ml.short_code, COALESCE(s.listing_count, 0), COALESCE(s.official_count, 0),
		       s.success_rate_24h_ppm, s.ttft_p50_24h_ms, COALESCE(s.volume_24h_tokens, 0), COALESCE(s.sample_n_24h, 0), s.computed_at,
		       COALESCE(c.listed, 0), COALESCE(c.paused, 0), COALESCE(c.pending, 0), COALESCE(c.verifying, 0),
		       COALESCE(dev.dev, 0), COALESCE(dev.est, 0), COALESCE(sf.n, 0), mc.context_length,
		       EXISTS (SELECT 1 FROM listings sl JOIN seller_profiles ssp ON ssp.user_id = sl.seller_id
		                WHERE sl.model_code = mc.model_code AND sl.status = $1 AND ssp.is_self_operated)
		  FROM models_catalog mc
		  LEFT JOIN market_model_stats s ON s.model_code = mc.model_code
		  LEFT JOIN listings ml ON ml.id = s.min_price_listing_id
		  LEFT JOIN (SELECT model_code, count(*) FILTER (WHERE status = $1) listed, count(*) FILTER (WHERE status = $2) paused,
		                    count(*) FILTER (WHERE status = $3) pending, count(*) FILTER (WHERE status = $4) verifying
		               FROM listings GROUP BY model_code) c ON c.model_code = mc.model_code
		  LEFT JOIN (SELECT l.model_code, sum(st.meter_dev_n)::bigint dev, sum(st.estimated_n)::bigint est
		               FROM listing_stats_5m st JOIN listings l ON l.id = st.listing_id
		              WHERE st.bucket_start >= $5 GROUP BY l.model_code) dev ON dev.model_code = mc.model_code
		  LEFT JOIN (SELECT l.model_code, count(*) n FROM verification_reports v JOIN listings l ON l.id = v.listing_id
		              WHERE v.trigger = $6 AND v.verdict IN ($7, $8) AND v.started_at >= $9 GROUP BY l.model_code) sf ON sf.model_code = mc.model_code
		 ORDER BY COALESCE(s.volume_24h_tokens, 0) DESC, mc.model_code`,
		enum.ListingListed, enum.ListingPaused, enum.ListingPendingReview, enum.ListingVerifying, from24,
		enum.TriggerSample, enum.VerdictFail, enum.VerdictGray, now.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	items := []AdminModel{}
	idx := map[string]int{}
	for rows.Next() {
		var x AdminModel
		var origin, status int16
		if err := rows.Scan(&x.ModelCode, &x.DisplayName, &x.Vendor, &origin, &status, &x.BaselineVersion, &x.RefPriceInMicrosPerM, &x.RefPriceOutMicrosPerM,
			&x.MinPriceInMicrosPerM, &x.MinPriceOutMicrosPerM, &x.MinPriceListing, &x.ListingCount, &x.OfficialCount,
			&x.SuccessRate24hPPM, &x.TTFTP5024hMS, &x.Volume24hTokens, &x.SampleN24h, &x.ComputedAt,
			&x.Listed, &x.Paused, &x.PendingReview, &x.Verifying, &x.MeterDev24h, &x.Estimated24h, &x.SampleFail24h, &x.ContextLength, &x.SelfOperated); err != nil {
			rows.Close()
			return err
		}
		x.Origin, x.Status = enum.Origin(origin), enum.CatalogStatus(status)
		x.RelayCount = x.ListingCount - x.OfficialCount
		x.SuccessRate24hPPM = gate(x.SuccessRate24hPPM, x.SampleN24h, minS)
		x.TTFTP5024hMS = gate(x.TTFTP5024hMS, x.SampleN24h, minS)
		idx[x.ModelCode] = len(items)
		items = append(items, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	health, err := HealthSummary(ctx, h.d.DB, minS, 1<<30)
	if err != nil {
		return err
	}
	for _, a := range health.Abnormal {
		if i, ok := idx[a.ModelCode]; ok && a.Status == enum.ListingStatus(enum.ListingListed) {
			items[i].Degraded++
		}
	}
	if len(health.Abnormal) > 50 {
		health.Abnormal = health.Abnormal[:50]
	}
	// 模型成交量 TOP 5（token 口径；成交额 TOP 5 在 /api/admin/overview，仅财务、超管可见）
	top := []map[string]any{}
	var totalVol int64
	for _, x := range items {
		totalVol += x.Volume24hTokens
	}
	for _, x := range items {
		if len(top) >= 5 || x.Volume24hTokens == 0 {
			break
		}
		share := int64(0)
		if totalVol > 0 {
			share = x.Volume24hTokens * 1_000_000 / totalVol
		}
		top = append(top, map[string]any{"model_code": x.ModelCode, "volume_24h_tokens": x.Volume24hTokens, "share_ppm": share})
	}
	httpx.OK(w, map[string]any{"computed_at": now, "min_samples": minS, "items": items, "health": health, "top_models_by_volume": top})
	return nil
}
