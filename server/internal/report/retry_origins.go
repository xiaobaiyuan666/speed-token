package report

import (
	"net/http"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 用最终记录上的首轮快照查起点。最终成交、首轮异常可在不同卖家和模型，
// 不能按最终挂牌过滤，也不能拿路由意向、后备挂牌或本次计费记录推断首轮来源。
const retryCalls = `WITH retries AS (
 SELECT u.attempts->0 AS first, u.listing_id, u.seller_id, u.model_code,
        ` + billing.DeliveryOutcomeSQL + ` AS outcome
 FROM usage_records u
 WHERE u.request_time >= $1 AND u.request_time < $2
   AND ` + billing.RetriedSQL + ` AND ` + billing.FinalDeliverySQL

const retrySummary = `
), classified AS (
 SELECT r.*, CASE
  WHEN first->>'status_code'='429' OR lower(first->>'error_code')='rate_limit_exceeded' THEN 'limited'
  WHEN first->>'status_code' ~ '^5[0-9]{2}$' OR first->>'status_code'='408'
    OR lower(first->>'error_code')='upstream_error' OR lower(first->>'error_code') LIKE '%timeout%' THEN 'service'
  ELSE 'other' END AS reason
 FROM retries r WHERE outcome<>'blocked'
)
SELECT count(*), count(*) FILTER (WHERE reason='limited'), count(*) FILTER (WHERE reason='service'),
       count(*) FILTER (WHERE reason='other'), count(*) FILTER (WHERE outcome='delivered')`

type retryCounts struct {
	Retried   int64 `json:"retried"`
	Limited   int64 `json:"limited"`
	Service   int64 `json:"service_errors"`
	Other     int64 `json:"other"`
	Recovered int64 `json:"recovered"`
}

type retryReport[T any] struct {
	deliveryRange
	Items []T `json:"items"`
}

// 卖家只能查看自己挂牌的汇总，不返回最终卖家、模型及其他挂牌的信息。
type sellerOrigin struct {
	retryCounts
	Model   string `json:"model_code"`
	Listing string `json:"listing_id"`
	Short   string `json:"short_code"`
}

func (h *handlers) sellerRetryOrigins(w http.ResponseWriter, r *http.Request) error {
	t, err := h.sellerDeliveryRange(r, true)
	if err != nil {
		return err
	}
	const query = retryCalls + `
      AND u.attempts->0->>'listing_short_code'=$3 AND u.attempts->0->>'model_code'=$4` +
		retrySummary + ` FROM classified`
	v := sellerOrigin{Model: t.span.Model, Short: t.short, Listing: ids.Format(ids.Listing, t.id)}
	err = h.d.DB.QueryRow(r.Context(), query, t.span.From, t.span.AsOf, t.short, t.span.Model).
		Scan(&v.Retried, &v.Limited, &v.Service, &v.Other, &v.Recovered)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, retryReport[sellerOrigin]{t.span, []sellerOrigin{v}})
	return nil
}

type adminOrigin struct {
	retryCounts
	Model    *string             `json:"model_code"`
	Listing  *string             `json:"listing_id"`
	Short    *string             `json:"short_code"`
	Status   *enum.ListingStatus `json:"status"`
	Same     int64               `json:"same_listing"`
	Switched int64               `json:"switched_listing"`
	Unknown  int64               `json:"unknown_destination"`
}

func (h *handlers) adminRetryOrigins(w http.ResponseWriter, r *http.Request) error {
	span, err := h.adminDeliveryRange(r)
	if err != nil {
		return err
	}
	// 运营按最终模型与调用结果对齐。任一端无法核对时，不推断是否切换。
	const query = retryCalls + ` AND u.model_code=$3` + retrySummary + `,
        src.id,src.model_code,src.short_code,src.status,
        count(*) FILTER (WHERE outcome='delivered' AND src.id=dst.id),
        count(*) FILTER (WHERE outcome='delivered' AND src.id<>dst.id)
      FROM classified c
      LEFT JOIN listings src ON src.short_code=c.first->>'listing_short_code'
        AND src.model_code=c.first->>'model_code'
      LEFT JOIN listings dst ON dst.id=c.listing_id AND dst.seller_id=c.seller_id AND dst.model_code=c.model_code
      GROUP BY src.id,src.model_code,src.short_code,src.status ORDER BY count(*) DESC,src.id`
	rows, err := h.d.DB.Query(r.Context(), query, span.From, span.AsOf, span.Model)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := retryReport[adminOrigin]{span, []adminOrigin{}}
	for rows.Next() {
		var v adminOrigin
		var id *int64
		var status *int16
		if err := rows.Scan(&v.Retried, &v.Limited, &v.Service, &v.Other, &v.Recovered, &id, &v.Model, &v.Short, &status, &v.Same, &v.Switched); err != nil {
			return err
		}
		if id != nil && status != nil {
			key, st := ids.Format(ids.Listing, *id), enum.ListingStatus(*status)
			v.Listing, v.Status = &key, &st
		}
		v.Unknown = v.Recovered - v.Same - v.Switched
		out.Items = append(out.Items, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, out)
	return nil
}
