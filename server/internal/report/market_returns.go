package report

import (
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type modelReturns struct {
	ModelCode   string `json:"model_code"`
	DisplayName string `json:"display_name"`
	Buyers      int64  `json:"buyers"`
	Returned    int64  `json:"returned"`
	SameSeller  int64  `json:"same_seller"`
	SameListing int64  `json:"same_listing"`
	Interrupted int64  `json:"interrupted"`
	Recovered   int64  `json:"recovered"`
}

type returnReport struct {
	Days  int            `json:"days"`
	From  time.Time      `json:"from"`
	To    time.Time      `json:"to"`
	AsOf  time.Time      `json:"as_of"`
	Items []modelReturns `json:"items"`
}

func (h *handlers) adminMarketReturns(w http.ResponseWriter, r *http.Request) error {
	if err := requireMarketOperator(r); err != nil {
		return err
	}
	return h.marketReturns(w, r, 0)
}

func (h *handlers) sellerReturns(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	if uid <= 0 {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return h.marketReturns(w, r, uid)
}

// 北京时间今天不入样。基准期与后续观察期各 N 天，每个起点都有完整的次日起 N 个自然日。
func (h *handlers) marketReturns(w http.ResponseWriter, r *http.Request, seller int64) error {
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	for key, values := range q {
		if len(values) != 1 || (key != "days" && (seller == 0 || (key != "model" && key != "listing_id"))) {
			return httpx.BadRequest("回访筛选条件无效")
		}
	}
	days := 7
	switch q.Get("days") {
	case "", "7":
	case "30":
		days = 30
	default:
		return httpx.BadRequest("请选择 7 天或 30 天")
	}
	model := strings.TrimSpace(q.Get("model"))
	if !utf8.ValidString(model) || len(model) > 200 || strings.IndexByte(model, 0) >= 0 {
		return httpx.BadRequest("模型名无效")
	}
	var listing int64
	if q.Has("listing_id") {
		id, err := ids.Parse(ids.Listing, q.Get("listing_id"))
		if err != nil || id <= 0 {
			return httpx.BadRequest("挂牌编号无效")
		}
		var exists bool
		err = h.d.DB.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM listings WHERE id=$1 AND seller_id=$2 AND ($3='' OR model_code=$3))`, id, seller, model).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return httpx.NotFound("挂牌不存在或不属于所选模型")
		}
		listing = id
	}
	now := h.now()
	end := bjDay(now)
	out := returnReport{Days: days, From: end.AddDate(0, 0, -2*days), To: end.AddDate(0, 0, -days), AsOf: now, Items: []modelReturns{}}
	args := pgx.NamedArgs{
		"begin": out.From, "cut": out.To, "end": end, "now": now, "days": days,
		"seller": seller, "listing": listing, "model": model,
		"charged": enum.BillingCharged, "failed": enum.BillingFailed, "blocked": enum.BillingBlocked,
		"ref": enum.RefSettlementEntry, "void": enum.WTxVoidReturn, "dispute": enum.WTxDisputeReturn,
		"cash": enum.LedgerCashRefundable, "transfer": enum.LedgerCashTransferred, "gift": enum.LedgerGift,
	}
	query := returnCallsSQL + returnResultsSQL
	if seller != 0 {
		query = returnCallsSQL + sellerReturnScope + returnResultsSQL
	}
	rows, err := h.d.DB.Query(r.Context(), query, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it modelReturns
		if err := rows.Scan(&it.ModelCode, &it.DisplayName, &it.Buyers, &it.Returned, &it.SameSeller, &it.SameListing, &it.Interrupted, &it.Recovered); err != nil {
			return err
		}
		out.Items = append(out.Items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// 同一请求最终在其他卖家完成时，前一次失败不算原店的最终失败。
// 同店的尝试由后续 DISTINCT ON 处理，跨店只检查是否有应优先采用的记录。
const sellerReturnScope = `
  AND u.seller_id=@seller AND NOT EXISTS (
      SELECT 1 FROM usage_records peer
       WHERE peer.seller_id IS DISTINCT FROM u.seller_id
         AND peer.request_time>=@begin AND peer.request_time<@end
         AND ` + billing.PreferredAttemptSQL + `
    )`

// 同一模型每个买家最多有两个独立起点（首笔成交、首笔未交付）。后续只与这两个
// 起点配对，避免把一个高频买家的请求两两展开。退款只认退回买家钱包的分录。
const returnCallsSQL = `
WITH calls AS (
 SELECT DISTINCT ON (` + finalUsageKey + `)
   u.id,u.user_id,u.seller_id,u.asset_id,u.listing_id,u.model_code,u.request_time,
   COALESCE(u.ended_at,u.request_time) AS finished,u.buyer_cost,
   u.billing_state=@charged AND ` + billing.CompleteResponseSQL + ` AS complete,
   u.billing_state<>@blocked AND NOT u.client_disconnected AND COALESCE(u.status_code,0)<>499
     AND lower(COALESCE(u.error_code,'')) NOT IN ('content_blocked','content_check_unavailable','client_disconnected') AS attempted
 FROM usage_records u WHERE u.request_time>=@begin AND u.request_time<@end
   AND u.user_id>0 AND u.billing_state IN (@charged,@failed,@blocked)
`

const returnResultsSQL = `
 ORDER BY ` + finalUsageOrder + `
), refunds AS (
 SELECT e.usage_record_id, e.buyer_id, sum(t.amount) AS amount
 FROM settlement_entries rev
 JOIN settlement_entries e ON e.id=rev.reverses_entry_id AND e.type=1
 JOIN wallet_transactions t ON t.ref_type=@ref AND t.ref_id=rev.id AND t.user_id=e.buyer_id
   AND t.type IN (@void,@dispute) AND t.ledger IN (@cash,@transfer,@gift) AND t.created_at<=@now
 WHERE rev.type=3 AND rev.reverses_entry_id IS NOT NULL AND t.created_at>=@begin
 GROUP BY e.usage_record_id,e.buyer_id
), events AS (
 SELECT c.id,c.model_code,c.user_id,c.seller_id,c.listing_id,c.request_time,c.finished,c.complete,
        (c.request_time AT TIME ZONE 'Asia/Shanghai')::date AS day
 FROM calls c
 LEFT JOIN assets a ON a.id=c.asset_id
 LEFT JOIN refunds r ON r.usage_record_id=c.id AND r.buyer_id=c.user_id
 WHERE c.attempted AND c.user_id IS DISTINCT FROM c.seller_id AND c.user_id IS DISTINCT FROM a.seller_id
   AND (@model='' OR c.model_code=@model) AND c.model_code NOT IN ('','-')
   AND (NOT c.complete OR (c.seller_id>0 AND c.listing_id>0 AND c.buyer_cost>0 AND c.buyer_cost>COALESCE(r.amount,0)))
), anchors AS (
 SELECT DISTINCT ON (model_code,user_id,complete) *
 FROM events WHERE request_time<@cut AND (@listing::bigint=0 OR listing_id=@listing)
 ORDER BY model_code,user_id,complete,request_time,id
), results AS (
 SELECT a.model_code,a.user_id,a.complete,
    bool_or(b.id IS NOT NULL) AS came_back,
    bool_or(b.seller_id=a.seller_id) AS same_seller,
    bool_or(b.seller_id=a.seller_id AND b.listing_id=a.listing_id) AS same_listing
 FROM anchors a LEFT JOIN events b
   ON b.user_id=a.user_id AND b.model_code=a.model_code AND b.complete
   AND b.day<=a.day+@days::int
   AND CASE WHEN a.complete THEN b.day>a.day ELSE b.request_time>a.finished END
 GROUP BY a.model_code,a.user_id,a.complete
)
SELECT r.model_code,COALESCE(NULLIF(m.display_name,''),r.model_code),
 count(*) FILTER (WHERE complete), count(*) FILTER (WHERE complete AND came_back),
 count(*) FILTER (WHERE complete AND same_seller), count(*) FILTER (WHERE complete AND same_listing),
 count(*) FILTER (WHERE NOT complete), count(*) FILTER (WHERE NOT complete AND came_back)
FROM results r LEFT JOIN models_catalog m ON m.model_code=r.model_code
GROUP BY r.model_code,m.display_name ORDER BY 3 DESC,7 DESC,1`
