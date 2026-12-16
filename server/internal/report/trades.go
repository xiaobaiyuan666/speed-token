package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 活跃按期间内有分账的卖家去重。成交额则按买家原始扣款，含赠金，不扣后续退回。
const activeSellerCond = "u.seller_id <> 0 AND u.platform_fee + u.seller_income > 0"

type tradeSeller struct {
	SellerID   string  `json:"seller_id"`
	SellerName *string `json:"seller_name"`
	Ownership  string  `json:"ownership"`
	Listings   int64   `json:"listings"`
	Buyers     int64   `json:"buyers"`
	Gross      *int64  `json:"gross_micros"`
	Fee        *int64  `json:"platform_fee_micros"`
}

type tradeList[T any] struct {
	httpx.List[T]
	Gross *int64 `json:"gross_micros"`
}

// 两层明细都接收卡片实际起止日，避免跨零点后相对区间发生变化。
func tradeWindow(r *http.Request, now time.Time) (span, httpx.Page, error) {
	q := r.URL.Query()
	if q.Get("from") == "" || q.Get("to") == "" {
		return span{}, httpx.Page{}, httpx.BadRequest("请指定起止日期")
	}
	s, err := parseSpan(q.Get("from"), q.Get("to"), now, 7, 92)
	if err != nil {
		return span{}, httpx.Page{}, httpx.BadRequest(err.Error())
	}
	page, err := httpx.ParsePage(r)
	return s, page, err
}

func (h *handlers) adminTradeSellers(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	money := viewOf(ss.Role).money
	now := h.now()
	s, p, err := tradeWindow(r, now)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	active := q.Get("view") == "active"
	if !active && q.Get("view") != "gross" {
		return httpx.BadRequest("view 取 active 或 gross")
	}
	if !active && !money {
		return httpx.E(httpx.CodeForbidden, "仅限财务和超级管理员查看成交额")
	}
	owner := q.Get("ownership")
	if owner != "" && owner != "third" && owner != "self" {
		return httpx.BadRequest("ownership 取 self 或 third")
	}
	// 先按卖家聚合，再判经营归属。无卖家记录单列，不能把它归到自营或第三方。
	rows, err := h.d.DB.Query(r.Context(), `
 WITH grouped AS (
  SELECT u.seller_id, sum(u.buyer_cost)::bigint gross, sum(u.platform_fee)::bigint fee,
    count(DISTINCT NULLIF(u.listing_id,0)) listings, count(DISTINCT u.user_id) buyers
   FROM `+s.source("")+`
   WHERE u.buyer_cost <> 0 OR u.platform_fee <> 0 OR u.seller_income <> 0
   GROUP BY u.seller_id
   HAVING NOT $5::boolean OR bool_or(`+activeSellerCond+`)
 ), sellers AS (
  SELECT g.*, CASE WHEN g.seller_id=0 THEN 'unknown'
   WHEN `+sellerpolicy.SelfOperatedSQL("g.seller_id")+` THEN 'self' ELSE 'third' END AS owner
   FROM grouped g
 )
 SELECT s.seller_id, `+market.AdminSellerNameSQL("s.seller_id")+`, s.owner, s.listings, s.buyers,
     CASE WHEN $7 THEN s.gross END, CASE WHEN $7 AND s.owner='third' THEN s.fee END,
     count(*) OVER (), CASE WHEN $7 THEN (sum(s.gross) OVER ())::bigint END
 FROM sellers s WHERE $6::text='' OR s.owner=$6
 ORDER BY CASE WHEN $7 THEN s.gross ELSE s.buyers END DESC,s.seller_id LIMIT $8 OFFSET $9`,
		append(s.args(now), active, owner, money, p.PageSize, p.Offset())...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []tradeSeller
	var total, gross int64
	for rows.Next() {
		var x tradeSeller
		var sid int64
		var all *int64
		if err := rows.Scan(&sid, &x.SellerName, &x.Ownership, &x.Listings, &x.Buyers, &x.Gross, &x.Fee, &total, &all); err != nil {
			return err
		}
		if sid != 0 {
			x.SellerID = ids.Format(ids.User, sid)
		}
		if all != nil {
			gross = *all
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	out := tradeList[tradeSeller]{List: httpx.NewList(items, total, p)}
	if money {
		out.Gross = &gross
	}
	httpx.OK(w, out)
	return nil
}

type tradeCall struct {
	RequestID   string         `json:"request_id"`
	RequestTime time.Time      `json:"request_time"`
	Model       string         `json:"model_code"`
	Gross       int64          `json:"gross_micros"`
	Gift        int64          `json:"gift_micros"`
	Purchase    *tradePurchase `json:"purchase,omitempty"`
}

// 只认入账时记录的采购行。同一卖家、模型或来源资产也可以有非采购调用。
type tradePurchase struct {
	OrderID string `json:"order_id"`
	OrderNo string `json:"po_no"`
	UsageID string `json:"usage_id"`
	Cost    *int64 `json:"cost_micros"`
}

// 逐笔查原始调用，单列其合计。最新调用和补录有可能尚未进入小时或日汇总。
func (h *handlers) adminTradeCalls(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if !viewOf(ss.Role).money {
		return httpx.E(httpx.CodeForbidden, "仅限财务和超级管理员查看成交明细")
	}
	s, p, err := tradeWindow(r, h.now())
	if err != nil {
		return err
	}
	var sid int64
	cond := "u.seller_id=$3"
	if id := r.URL.Query().Get("seller_id"); id == "unknown" {
		cond = "COALESCE(u.seller_id,0)=$3"
	} else if sid, err = ids.Parse(ids.User, id); err != nil {
		return httpx.BadRequest("seller_id 格式不对")
	}
	rows, err := h.d.DB.Query(r.Context(), `
  WITH calls AS (
  SELECT COALESCE(u.base_request_id,u.litellm_call_id) AS request_id, u.request_time,u.model_code,u.buyer_cost,u.paid_by_gift,
         u.id,u.po_item_id,u.po_cost,count(*) OVER () AS total, (sum(u.buyer_cost) OVER ())::bigint AS gross
    FROM usage_records u
    WHERE u.request_time >= $1 AND u.request_time < $2 AND `+cond+`
      AND (u.buyer_cost<>0 OR u.platform_fee<>0 OR u.seller_income<>0)
    ORDER BY u.request_time DESC,u.id DESC LIMIT $4 OFFSET $5)
  SELECT c.request_id,c.request_time,c.model_code,c.buyer_cost,c.paid_by_gift,c.total,c.gross,
         c.id,c.po_cost,p.id,p.po_no
    FROM calls c LEFT JOIN purchase_order_items i ON i.id=c.po_item_id LEFT JOIN purchase_orders p ON p.id=i.po_id
    ORDER BY c.request_time DESC,c.id DESC`,
		s.From.UTC(), s.To.AddDate(0, 0, 1).UTC(), sid, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []tradeCall
	var total, gross int64
	for rows.Next() {
		var x tradeCall
		var usageID int64
		var cost, orderID *int64
		var orderNo *string
		if err := rows.Scan(&x.RequestID, &x.RequestTime, &x.Model, &x.Gross, &x.Gift, &total, &gross,
			&usageID, &cost, &orderID, &orderNo); err != nil {
			return err
		}
		if orderID != nil && orderNo != nil {
			x.Purchase = &tradePurchase{OrderID: ids.Format(ids.PurchaseOrder, *orderID), OrderNo: *orderNo,
				UsageID: ids.Format(ids.UsageRecord, usageID), Cost: cost}
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, tradeList[tradeCall]{List: httpx.NewList(items, total, p), Gross: &gross})
	return nil
}
