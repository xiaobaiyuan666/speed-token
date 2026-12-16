package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

type interruptedCharge struct {
	quoteCall
	Outcome  string     `json:"outcome"`
	Cost     string     `json:"cost_micros"`
	Returned string     `json:"returned_micros"`
	Net      string     `json:"net_micros"`
	Deadline *time.Time `json:"dispute_deadline,omitempty"`
	Dispute  string     `json:"dispute_id,omitempty"`
	Active   bool       `json:"dispute_active"`
	CanCheck bool       `json:"can_check"`
}

type interruptedCharges struct {
	AsOf  time.Time           `json:"as_of"`
	Items []interruptedCharge `json:"items"`
	Total int                 `json:"total"`
}

// 仅在展开指定报价时查争议。先按买家归并跨挂牌重试，再按同一份置顶归属或当前归属筛选。
// 与账单详情一致，优先展示进行中的案件。尚未发起争议且仍在窗口内的扣费按最早到期排序。
const quoteInterruptionsSQL = `WITH ` + buyerQuoteCallsSQL + `, charges AS (
    SELECT c.*,d.id AS dispute_id,coalesce(d.active,false) AS active,
           coalesce(c.ended_at<=@now AND c.ended_at>@cut AND c.net>0 AND e.status<>@reversed AND d.id IS NULL,false) AS can_check
    FROM accounted c JOIN listings l ON l.id=c.listing_id JOIN assets a ON a.id=l.asset_id
    LEFT JOIN pins p ON p.listing_id=c.listing_id
    LEFT JOIN settlement_entries e ON e.usage_record_id=c.id AND e.type=1 AND e.buyer_id=@uid
    LEFT JOIN LATERAL (
        SELECT d.id,i.active FROM dispute_items i JOIN disputes d ON d.id=i.dispute_id
        WHERE i.usage_record_id=c.id AND d.buyer_id=@uid
        ORDER BY i.active DESC,d.created_at DESC,d.id DESC LIMIT 1
    ) d ON true
    WHERE c.interrupted AND c.seller_id<>@uid
      AND c.seller_id=coalesce(p.seller_id,l.seller_id) AND c.model_code=coalesce(p.model_code,l.model_code)
      AND (p.listing_id IS NOT NULL OR a.seller_id<>@uid)
)
SELECT request_id,request_time,outcome,buyer_cost::text,returned::text,net::text,ended_at,
       dispute_id,active,can_check,count(*) OVER ()
FROM charges
ORDER BY can_check DESC, CASE WHEN can_check THEN ended_at END,active DESC,request_time DESC,id DESC
LIMIT @limit OFFSET @offset`

func (h *handlers) buyerQuoteInterruptions(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if id <= 0 || page.Page > 1_000_000 {
		return httpx.BadRequest("请核对挂牌编号和页码")
	}
	now := h.now()
	days := int64(7)
	if h.d.Settings != nil {
		if v, err := h.d.Settings.Int64(r.Context(), settings.DisputeWindowDays); err == nil {
			days = v
		}
	}
	window := time.Duration(days) * 24 * time.Hour
	args := buyerQuoteArgs(uid, now, id, page.PageSize, page.Offset())
	args["cut"], args["reversed"] = now.Add(-window), enum.EntryReversed
	rows, err := h.d.DB.Query(r.Context(), quoteInterruptionsSQL, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := interruptedCharges{AsOf: now, Items: []interruptedCharge{}}
	for rows.Next() {
		var item interruptedCharge
		var dispute *int64
		var end *time.Time
		if err := rows.Scan(&item.Request, &item.At, &item.Outcome, &item.Cost, &item.Returned, &item.Net, &end,
			&dispute, &item.Active, &item.CanCheck, &out.Total); err != nil {
			return err
		}
		if end != nil {
			dl := end.Add(window)
			item.Deadline = &dl
		}
		if dispute != nil {
			item.Dispute = ids.Format(ids.Dispute, *dispute)
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
