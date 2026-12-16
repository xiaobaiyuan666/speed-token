package report

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type deliveryRange struct {
	Model      string    `json:"model_code"`
	From       time.Time `json:"from"`
	AsOf       time.Time `json:"as_of"`
	MinSamples int64     `json:"min_samples"`
}

type listingReport struct {
	deliveryRange
	Items []listingDelivery `json:"items"`
}

type listingDelivery struct {
	Charges      *deliveryCharges    `json:"charge_review,omitempty"`
	Listing      *string             `json:"listing_id"`
	Short        *string             `json:"short_code"`
	Status       *enum.ListingStatus `json:"status"`
	Requests     int64               `json:"requests"`
	Delivered    int64               `json:"delivered"`
	Limited      int64               `json:"limited"`
	Service      int64               `json:"service_errors"`
	Stream       int64               `json:"stream_errors"`
	Disconnected int64               `json:"disconnected"`
	Other        int64               `json:"other"`
	Rate         *int64              `json:"delivery_rate_ppm"`
}

func deliveryDuration(s string) (time.Duration, error) {
	switch s {
	case "1h":
		return time.Hour, nil
	case "", "24h":
		return 24 * time.Hour, nil
	case "7d":
		return 7 * 24 * time.Hour, nil
	}
	return 0, httpx.BadRequest("请选择近 1 小时、24 小时或 7 天")
}

func (h *handlers) deliveryRange(ctx context.Context, model string, end time.Time, duration time.Duration) deliveryRange {
	return deliveryRange{Model: model, From: end.Add(-duration), AsOf: end, MinSamples: market.MinSamples(ctx, h.d.Settings)}
}

// 明细与对应汇总使用同一半开区间。as_of 固定请求时间范围，不冻结迟到的计量记录。
func deliveryQuery(r *http.Request, admin, allowAsOf bool) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, httpx.BadRequest("交付筛选条件无效")
	}
	for k, v := range q {
		if len(v) != 1 || k != "window" && !(admin && k == "model") && !(allowAsOf && k == "as_of") {
			return nil, httpx.BadRequest("交付筛选条件无效")
		}
	}
	return q, nil
}

func (h *handlers) enabledDeliveryModel(ctx context.Context, model string) error {
	if model == "" || len(model) > 200 || !utf8.ValidString(model) || strings.IndexByte(model, 0) >= 0 {
		return httpx.BadRequest("模型名无效")
	}
	var exists bool
	if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models_catalog WHERE model_code=$1 AND status=$2)`, model, enum.CatalogEnabled).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return httpx.NotFound("模型不存在")
	}
	return nil
}

func (h *handlers) deliveryWindow(q url.Values) (time.Duration, time.Time, error) {
	window, err := deliveryDuration(q.Get("window"))
	if err != nil {
		return 0, time.Time{}, err
	}
	now := h.now()
	end := now
	if q.Has("as_of") {
		end, err = time.Parse(time.RFC3339Nano, q.Get("as_of"))
		if err != nil || end.After(now) || end.Before(now.Add(-24*time.Hour)) {
			return 0, time.Time{}, httpx.BadRequest("请刷新调用结果后再查询")
		}
	}
	return window, end, nil
}

func (h *handlers) adminDeliveryRange(r *http.Request) (deliveryRange, error) {
	if err := requireMarketOperator(r); err != nil {
		return deliveryRange{}, err
	}
	q, err := deliveryQuery(r, true, true)
	if err != nil {
		return deliveryRange{}, err
	}
	window, end, err := h.deliveryWindow(q)
	if err != nil {
		return deliveryRange{}, err
	}
	model := strings.TrimSpace(q.Get("model"))
	if err = h.enabledDeliveryModel(r.Context(), model); err != nil {
		return deliveryRange{}, err
	}
	return h.deliveryRange(r.Context(), model, end, window), nil
}

func (h *handlers) adminListingDelivery(w http.ResponseWriter, r *http.Request) error {
	span, err := h.adminDeliveryRange(r)
	if err != nil {
		return err
	}
	items, err := h.listingResults(r.Context(), span, nil)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, listingReport{span, items})
	return nil
}

type sellerDeliveryTarget struct {
	span   deliveryRange
	id     int64
	short  string
	status enum.ListingStatus
}

func (h *handlers) sellerDeliveryRange(r *http.Request, allowAsOf bool) (sellerDeliveryTarget, error) {
	seller, err := userID(r)
	if err != nil {
		return sellerDeliveryTarget{}, err
	}
	q, err := deliveryQuery(r, false, allowAsOf)
	if err != nil {
		return sellerDeliveryTarget{}, err
	}
	window, end, err := h.deliveryWindow(q)
	if err != nil {
		return sellerDeliveryTarget{}, err
	}
	id, err := ids.Parse(ids.Listing, r.PathValue("id"))
	if err != nil || id <= 0 {
		return sellerDeliveryTarget{}, httpx.NotFound("挂牌不存在")
	}
	var model, short string
	var status int16
	err = h.d.DB.QueryRow(r.Context(), `SELECT model_code,short_code,status FROM listings WHERE id=$1 AND seller_id=$2`, id, seller).Scan(&model, &short, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return sellerDeliveryTarget{}, httpx.NotFound("挂牌不存在")
	}
	if err != nil {
		return sellerDeliveryTarget{}, err
	}
	return sellerDeliveryTarget{h.deliveryRange(r.Context(), model, end, window), id, short, enum.ListingStatus(status)}, nil
}

func (h *handlers) sellerListingDelivery(w http.ResponseWriter, r *http.Request) error {
	target, err := h.sellerDeliveryRange(r, false)
	if err != nil {
		return err
	}
	items, err := h.listingResults(r.Context(), target.span, []int64{target.id})
	if err != nil {
		return err
	}
	if len(items) == 0 {
		key := ids.Format(ids.Listing, target.id)
		items = append(items, listingDelivery{Listing: &key, Short: &target.short, Status: &target.status})
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, listingReport{target.span, items})
	return nil
}

// 仅运营查整模型，无法对应到同模型、同卖家挂牌的结果合并为「未归属」。
// 卖家与买家限定到已核对的挂牌 ID，借助 (listing_id,request_time) 索引缩小范围。
// 整组失败的 attributed_listing_ids 可能包含多个挂牌，在此不能重复计数。
func (h *handlers) listingResults(ctx context.Context, span deliveryRange, listings []int64) ([]listingDelivery, error) {
	const start = `WITH calls AS (
	  SELECT l.id,l.short_code,l.status,u.id AS usage_id,u.user_id,
        CASE WHEN u.billing_state=1 THEN u.buyer_cost END AS paid, ` + billing.DeliveryOutcomeSQL + ` AS outcome
	  FROM usage_records u LEFT JOIN listings l
	    ON l.id=u.listing_id AND l.seller_id=u.seller_id AND l.model_code=u.model_code
	  WHERE u.request_time >= $1 AND u.request_time < $2 AND u.model_code=$3
	    AND ` + billing.FinalDeliverySQL
	const counts = `
	SELECT id, short_code, status, count(*) FILTER (WHERE outcome<>'blocked'),
	  count(*) FILTER (WHERE outcome='delivered'),
	  count(*) FILTER (WHERE outcome='limited'),
	  count(*) FILTER (WHERE outcome='service_errors'),
	  count(*) FILTER (WHERE outcome='stream_errors'),
	  count(*) FILTER (WHERE outcome='disconnected'),
	  count(*) FILTER (WHERE outcome='other')
	`
	const group = ` GROUP BY id,short_code,status ORDER BY 4 DESC,id`
	query := start
	args := []any{span.From, span.AsOf, span.Model}
	if listings != nil {
		query += ` AND u.listing_id=ANY($4::bigint[]) AND l.id IS NOT NULL`
		args = append(args, listings)
		query += `)` + counts + ` FROM calls WHERE outcome<>'blocked'`
	} else {
		// 只给运营返回收费核对。单独保留仅有输出拦截扣费的挂牌，不计入交付分母。
		query += `)` + deliveryChargeCTE + counts + deliveryChargeCounts + ` FROM calls c ` + deliveryChargeJoin + ` WHERE outcome<>'blocked' OR r.usage_id IS NOT NULL`
	}
	rows, err := h.d.DB.Query(ctx, query+group, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []listingDelivery{}
	for rows.Next() {
		var v listingDelivery
		var id *int64
		var status *int16
		dest := []any{&id, &v.Short, &status, &v.Requests, &v.Delivered, &v.Limited, &v.Service, &v.Stream, &v.Disconnected, &v.Other}
		if listings == nil {
			v.Charges = &deliveryCharges{}
			dest = append(dest, v.Charges.scan()...)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if id != nil && status != nil {
			key, st := ids.Format(ids.Listing, *id), enum.ListingStatus(*status)
			v.Listing, v.Status = &key, &st
		}
		v.Rate = ratioPPM(v.Delivered, v.Requests)
		out = append(out, v)
	}
	return out, rows.Err()
}
