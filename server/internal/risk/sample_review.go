package risk

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 样本试算只读。很短的正确答案、两家供应商互相采购都可能是正常业务。
// 只返回挂牌级的计数，不展示买家、请求、交易对或上游信息。
type samplePreview struct {
	Listing          string `json:"listing_id"`
	Model            string `json:"model_code"`
	Short            string `json:"short_code"`
	Requests         int64  `json:"requests"`
	Success          int64  `json:"success"`
	ShortCount       int64  `json:"short_count"`
	Reciprocal       int64  `json:"reciprocal"`
	Both             int64  `json:"both"`
	Volume           int64  `json:"volume"`
	ReciprocalTokens int64  `json:"reciprocal_tokens"`
}

// 只统计直接归属于挂牌的模型请求。互买以同窗反向成功交易为证，
// 同一笔同时命中短输出和互买只扣一次。短输出只影响成功率试算，不冲减成交量。
const samplePreviewSQL = `
WITH calls AS (
    SELECT u.listing_id, u.user_id, u.seller_id, u.billing_state=1 AS ok,
        u.out_tokens < 5 AS tiny, u.in_tokens + u.out_tokens AS tokens
    FROM usage_records u
    WHERE u.request_time >= $1 AND u.request_time < $2
        AND u.listing_id IS NOT NULL AND u.seller_id IS NOT NULL
        AND u.user_id<>u.seller_id AND u.po_item_id IS NULL
        AND u.billing_state IN (1,2) AND u.call_type IN (1,2,5)
        AND u.status_code IS DISTINCT FROM 429 AND NOT u.client_disconnected
        AND NOT EXISTS (SELECT 1 FROM account_group_trades a WHERE a.usage_record_id=u.id)
        AND NOT EXISTS (SELECT 1 FROM settlement_entries e WHERE e.type IN (1,2)
            AND e.usage_record_id=u.id AND e.status=4)
), sellers AS (
    SELECT DISTINCT user_id,seller_id FROM calls WHERE ok
), short_buyers AS (
    SELECT listing_id,user_id FROM calls WHERE ok
    GROUP BY listing_id,user_id HAVING count(*)>=$3 AND count(*) FILTER (WHERE tiny)*2>count(*)
), marked AS (
    SELECT c.*,c.ok AND c.tiny AND sb.user_id IS NOT NULL AS small,
        c.ok AND rev.user_id IS NOT NULL AS reciprocal
    FROM calls c LEFT JOIN short_buyers sb USING(listing_id,user_id)
    LEFT JOIN sellers rev ON rev.user_id=c.seller_id AND rev.seller_id=c.user_id
), stats AS (
    SELECT listing_id,count(*) AS requests,count(*) FILTER (WHERE ok) AS success,
        count(*) FILTER(WHERE small) AS short_n,count(*) FILTER(WHERE reciprocal) AS reverse_n,
        count(*) FILTER(WHERE small AND reciprocal) AS both_n,
        sum(tokens) FILTER (WHERE ok)::bigint AS volume, COALESCE(sum(tokens) FILTER (WHERE reciprocal),0)::bigint AS removed
    FROM marked GROUP BY listing_id HAVING bool_or(small OR reciprocal)
)
SELECT l.id,l.model_code,l.short_code,s.requests,s.success,s.short_n,s.reverse_n,s.both_n,s.volume,s.removed,count(*) OVER ()
FROM stats s JOIN listings l ON l.id=s.listing_id
ORDER BY s.short_n+s.reverse_n-s.both_n DESC,l.id LIMIT 100`

type sampleReport struct {
	Items      []samplePreview `json:"items"`
	Total      int64           `json:"total"`
	MinSamples int64           `json:"min_samples"`
	Until      time.Time       `json:"until"`
}

func (s *Service) previewSamples(ctx context.Context, duration time.Duration) (sampleReport, error) {
	report := sampleReport{Items: []samplePreview{}, Until: s.Clock.Now(), MinSamples: 50}
	if n, err := s.Settings.Int64(ctx, "market_min_samples"); err == nil && n > 0 {
		report.MinSamples = n
	}
	rows, err := s.DB.Query(ctx, samplePreviewSQL, report.Until.Add(-duration), report.Until, report.MinSamples)
	if err != nil {
		return report, err
	}
	defer rows.Close()
	for rows.Next() {
		var v samplePreview
		var id int64
		if err := rows.Scan(&id, &v.Model, &v.Short, &v.Requests, &v.Success, &v.ShortCount, &v.Reciprocal, &v.Both, &v.Volume, &v.ReciprocalTokens, &report.Total); err != nil {
			return report, err
		}
		v.Listing = ids.Format(ids.Listing, id)
		report.Items = append(report.Items, v)
	}
	return report, rows.Err()
}

func (s *Service) handleSamplePreview(w http.ResponseWriter, r *http.Request) error {
	d := time.Hour
	switch r.URL.Query().Get("window") {
	case "", "1h":
	case "24h":
		d = 24 * time.Hour
	default:
		return httpx.BadRequest("请选择最近 1 小时或 24 小时")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	v, err := s.previewSamples(ctx, d)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}
