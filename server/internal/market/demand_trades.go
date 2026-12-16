package market

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// DemandChargeWhere 是三端共用的扣费核对条件。调用方提供需求 d（until_at 为关闭或到期的较早者）、
// 回应 o、用量 u，以及统计窗口 (@start,@now]。仅能说明该报价发生过扣费，不能推断买家从哪个入口下单。
const DemandChargeWhere = `o.id IS NOT NULL AND u.user_id=d.buyer_id AND u.model_code=d.model_code AND u.seller_id=o.seller_id
          AND u.listing_id=o.listing_id AND u.price_id=o.price_id
          AND u.request_time>@start AND u.request_time<=@now
          AND u.request_time>=o.created_at AND u.request_time<least(d.until_at,o.superseded_at)
          AND u.billing_state=@charged AND u.buyer_cost>0
          AND NOT EXISTS (SELECT 1 FROM assets a WHERE a.id=u.asset_id AND a.seller_id=d.buyer_id)`

type demandCharge struct {
	Request string    `json:"request_id"`
	At      time.Time `json:"request_time"`
	Short   string    `json:"short_code"`
	Cost    int64     `json:"cost_micros"`
}

// 买家按需求回看本人原扣费。关闭需求和更换报价都不抹去当时生效的记录。
func (h *handlers) demandCharges(w http.ResponseWriter, r *http.Request) error {
	uid, err := demandUser(w, r)
	if err != nil {
		return err
	}
	key, err := demandKey(r)
	if err != nil {
		return err
	}
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var created time.Time
	err = h.d.DB.QueryRow(ctx, `SELECT created_at FROM market_demands WHERE id=$1 AND buyer_id=$2`, key, uid).Scan(&created)
	if db.IsNoRows(err) {
		return httpx.NotFound("需求不存在")
	}
	if err != nil {
		return err
	}
	now := h.now().UTC()
	start := now.Add(-30 * 24 * time.Hour)
	if created.After(start) {
		start = created.Add(-time.Microsecond)
	}
	rows, err := h.d.DB.Query(ctx, `WITH owned AS (
        SELECT id,buyer_id,model_code,created_at,least(expires_at,closed_at) AS until_at
          FROM market_demands WHERE id=@key AND buyer_id=@buyer
    ) SELECT coalesce(u.base_request_id,u.litellm_call_id),u.request_time,l.short_code,u.buyer_cost,count(*) OVER()
        FROM owned d JOIN market_demand_offers o ON o.demand_id=d.id AND o.seller_id<>d.buyer_id
          AND o.created_at>=d.created_at AND o.created_at<d.until_at
        JOIN listings l ON l.id=o.listing_id
        JOIN usage_records u ON `+DemandChargeWhere+`
        ORDER BY u.request_time DESC,u.id DESC LIMIT @size OFFSET @offset`,
		pgx.NamedArgs{"key": key, "buyer": uid, "start": start, "now": now, "charged": enum.BillingCharged,
			"size": page.PageSize, "offset": page.Offset()})
	if err != nil {
		return err
	}
	var total int
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (demandCharge, error) {
		var item demandCharge
		err := row.Scan(&item.Request, &item.At, &item.Short, &item.Cost, &total)
		return item, err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items, "page": page.Page, "page_size": page.PageSize, "total": total})
	return nil
}

type demandOutcomes struct {
	Responded int64 `json:"responded"`
	Charged   int64 `json:"charged"`
}

// 只给卖家汇总值，不返回买家身份、具体请求或金额。按所选北京日期间的回应计，每条求购只算一次。
func (h *handlers) sellerDemandOutcomes(ctx context.Context, seller int64, model string, from, now time.Time) (demandOutcomes, error) {
	var out demandOutcomes
	err := h.d.DB.QueryRow(ctx, `WITH demands AS (
        SELECT id,buyer_id,model_code,created_at,least(expires_at,closed_at) AS until_at FROM market_demands
    ) SELECT count(DISTINCT d.id),count(DISTINCT d.id) FILTER(WHERE EXISTS (
        SELECT 1 FROM usage_records u WHERE `+DemandChargeWhere+`))
        FROM market_demand_offers o JOIN demands d ON d.id=o.demand_id
        WHERE o.seller_id=@seller AND d.buyer_id<>@seller AND (@model='' OR d.model_code=@model)
          AND o.created_at>=d.created_at AND o.created_at<d.until_at AND o.created_at>@start AND o.created_at<=@now`,
		pgx.NamedArgs{"seller": seller, "model": model, "start": from.Add(-time.Microsecond), "now": now, "charged": enum.BillingCharged}).Scan(&out.Responded, &out.Charged)
	return out, err
}
