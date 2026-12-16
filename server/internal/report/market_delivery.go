package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

type deliveryReport struct {
	From  time.Time       `json:"from"`
	AsOf  time.Time       `json:"as_of"`
	Items []modelDelivery `json:"items"`
}

type modelDelivery struct {
	Charges        deliveryCharges `json:"charge_review"`
	Code           string          `json:"model_code"`
	Name           string          `json:"display_name"`
	Delivered      int64           `json:"delivered"`
	Limited        int64           `json:"limited"`
	ServiceErrors  int64           `json:"service_errors"`
	StreamErrors   int64           `json:"stream_errors"`
	Disconnected   int64           `json:"disconnected"`
	Other          int64           `json:"other"`
	Blocked        int64           `json:"blocked"`
	NoChannel      int64           `json:"no_channel"`
	RouteMismatch  int64           `json:"route_mismatch"`
	AdmissionLimit int64           `json:"admission_limit"`
	AffectedBuyers int64           `json:"affected_buyers"`
	Retried        int64           `json:"retried"`
	Recovered      int64           `json:"recovered"`
	Sellers        int64           `json:"sellers"`
	UnknownSeller  int64           `json:"unknown_seller"`
}

// 按启用模型的最终用量记录统计。重试链保存在最终记录上。
// 挂牌维度的失败归因可能一对多，不能相加推算交付。部分输出、输出拦截也可能已计费。
func (h *handlers) adminMarketDelivery(w http.ResponseWriter, r *http.Request) error {
	if err := requireMarketOperator(r); err != nil {
		return err
	}
	duration, err := deliveryDuration(r.URL.Query().Get("window"))
	if err != nil {
		return err
	}
	now := h.now()
	out := deliveryReport{From: now.Add(-duration), AsOf: now, Items: []modelDelivery{}}
	rows, err := h.d.DB.Query(r.Context(), `
 WITH calls AS (
   SELECT DISTINCT ON (`+finalUsageKey+`) u.model_code, u.user_id, u.seller_id, u.id AS usage_id,
     CASE WHEN u.billing_state=$3 THEN u.buyer_cost END AS paid,
     `+billing.DeliveryOutcomeSQL+` AS outcome,
     CASE WHEN u.billing_state = $5 THEN
       CASE
         WHEN lower(u.error_code) = 'no_available_channel' THEN 'channel'
         WHEN lower(u.error_code) IN ('no_official_listing','no_native_listing','no_clean_listing','route_preference_conflict') THEN 'mismatch'
         WHEN u.status_code = 429 OR lower(u.error_code) = 'rate_limit_exceeded' THEN 'limit'
       END
     END AS rejection,
     `+billing.RetriedSQL+` AS retried
   FROM usage_records u
   WHERE u.request_time >= $1 AND u.request_time < $2
     AND u.user_id > 0 AND u.billing_state IN ($3,$4,$5)
   ORDER BY `+finalUsageOrder+`
 )`+deliveryChargeCTE+`
 SELECT m.model_code,m.display_name,
   count(*) FILTER (WHERE outcome = 'delivered'),
   count(*) FILTER (WHERE outcome = 'limited'),
   count(*) FILTER (WHERE outcome = 'service_errors'),
   count(*) FILTER (WHERE outcome = 'stream_errors'),
   count(*) FILTER (WHERE outcome = 'disconnected'),
   count(*) FILTER (WHERE outcome = 'other'),
   count(*) FILTER (WHERE outcome = 'blocked'),
   count(*) FILTER (WHERE rejection = 'channel'),
   count(*) FILTER (WHERE rejection = 'mismatch'),
   count(*) FILTER (WHERE rejection = 'limit'),
   count(DISTINCT user_id) FILTER (WHERE outcome IN ('limited','service_errors','stream_errors')),
   count(*) FILTER (WHERE retried AND outcome <> 'blocked'),
   count(*) FILTER (WHERE retried AND outcome = 'delivered'),
   count(DISTINCT seller_id) FILTER (WHERE outcome = 'delivered' AND seller_id > 0),
   count(*) FILTER (WHERE outcome = 'delivered' AND COALESCE(seller_id,0) <= 0)`+deliveryChargeCounts+`
 FROM calls c `+deliveryChargeJoin+` JOIN models_catalog m ON m.model_code = c.model_code
 WHERE m.status = $6 GROUP BY m.model_code,m.display_name`,
		out.From, now, enum.BillingCharged, enum.BillingFailed, enum.BillingBlocked, enum.CatalogEnabled)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item modelDelivery
		dest := []any{&item.Code, &item.Name, &item.Delivered, &item.Limited, &item.ServiceErrors,
			&item.StreamErrors, &item.Disconnected, &item.Other, &item.Blocked, &item.NoChannel,
			&item.RouteMismatch, &item.AdmissionLimit, &item.AffectedBuyers,
			&item.Retried, &item.Recovered, &item.Sellers, &item.UnknownSeller}
		if err := rows.Scan(append(dest, item.Charges.scan()...)...); err != nil {
			return err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, out)
	return nil
}
