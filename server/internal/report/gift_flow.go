package report

import (
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
)

// 赠送子余额混合了注册体验、活动等多种来源。这里只回答实际支付去了哪里，
// 不把某次扣款归给某一笔发放。迟到的退回跟随原请求日。
type giftFlowMetrics struct {
	Buyers   int64 `json:"buyers"`
	Calls    int64 `json:"calls"`
	Spent    int64 `json:"spent_micros"`
	Returned int64 `json:"returned_micros"`
	Net      int64 `json:"net_micros"`
	Review   int64 `json:"review_calls"`
}

type giftFlowRow struct {
	Label string `json:"label"`
	giftFlowMetrics
}

type giftFlowReply struct {
	From   string          `json:"from"`
	To     string          `json:"to"`
	Total  giftFlowMetrics `json:"total"`
	Days   []giftFlowRow   `json:"days"`
	Models []giftFlowRow   `json:"models"`
}

// 统计和逐笔复核共用同一筛选条件。只把原单的赠送子账退回归入该请求，
// 同一原单多次部分退回时，抵扣、人次和复核记录都只计一次。
var giftFlowSQL = `
        WITH flows AS (
            SELECT u.id, u.request_time, COALESCE(u.base_request_id,u.litellm_call_id) AS request_id,
                   (u.request_time AT TIME ZONE 'Asia/Shanghai')::date AS day,
                   u.model_code, u.user_id, u.paid_by_gift AS spent, refunds.amount AS returned,
                   array_remove(ARRAY[
                      CASE WHEN NOT ` + sellerpolicy.SelfOperatedSQL("u.seller_id") + ` THEN 'seller' END,
                      CASE WHEN e.id IS NULL THEN 'missing'
                           WHEN e.buyer_id IS DISTINCT FROM u.user_id OR e.seller_id IS DISTINCT FROM u.seller_id THEN 'parties' END,
                      CASE WHEN refunds.amount NOT BETWEEN 0 AND u.paid_by_gift THEN 'refund' END
                   ], NULL) AS reasons
              FROM usage_records u
              LEFT JOIN settlement_entries e ON e.usage_record_id=u.id AND e.type=1
              CROSS JOIN LATERAL (
                  SELECT COALESCE(sum(t.amount),0)::bigint AS amount
                    FROM settlement_entries rev
                    JOIN wallet_transactions t ON t.ref_type=$4 AND t.ref_id=rev.id
                         AND t.user_id=u.user_id AND t.ledger=$5 AND t.type IN ($6,$7)
                   WHERE rev.type=3 AND rev.reverses_entry_id=e.id
              ) refunds
             WHERE u.request_time >= $1 AND u.request_time < $2 AND u.billing_state=$3 AND u.paid_by_gift>0
        )
`

type giftWindow struct {
	start, now time.Time
	days       int
}

func (f giftWindow) args() []any {
	return []any{f.start, f.now, enum.BillingCharged, enum.RefSettlementEntry, enum.LedgerGift, enum.WTxDisputeReturn, enum.WTxVoidReturn}
}

func (h *handlers) giftWindow(r *http.Request) (giftWindow, error) {
	staff := auth.StaffSession(r.Context())
	if staff == nil {
		return giftWindow{}, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if !viewOf(staff.Role).money {
		return giftWindow{}, httpx.E(httpx.CodeForbidden, "仅限财务和超级管理员查看")
	}
	days := 7
	switch r.URL.Query().Get("days") {
	case "", "7":
	case "30":
		days = 30
	default:
		return giftWindow{}, httpx.BadRequest("days 取 7 或 30")
	}
	now := h.now()
	return giftWindow{start: bjDay(now).AddDate(0, 0, 1-days), now: now, days: days}, nil
}

func (h *handlers) adminGiftFlow(w http.ResponseWriter, r *http.Request) error {
	f, err := h.giftWindow(r)
	if err != nil {
		return err
	}
	today, days := bjDay(f.now), f.days
	result := giftFlowReply{From: f.start.Format(time.DateOnly), To: today.Format(time.DateOnly), Models: []giftFlowRow{}}
	rows, err := h.d.DB.Query(r.Context(), giftFlowSQL+`
        SELECT GROUPING(day, model_code) AS level, COALESCE(to_char(day,'YYYY-MM-DD'), model_code, ''),
               count(DISTINCT user_id), count(*), COALESCE(sum(spent),0)::bigint,
               COALESCE(sum(returned),0)::bigint, count(*) FILTER (WHERE cardinality(reasons)>0)
          FROM flows GROUP BY GROUPING SETS ((day),(model_code),())
         ORDER BY 1, 7 DESC, (sum(spent)-sum(returned)) DESC, 2`,
		f.args()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	byDay := make(map[string]giftFlowRow, days)
	for rows.Next() {
		var row giftFlowRow
		var level int
		if err := rows.Scan(&level, &row.Label, &row.Buyers, &row.Calls, &row.Spent, &row.Returned, &row.Review); err != nil {
			return err
		}
		row.Net = row.Spent - row.Returned
		switch level {
		case 1:
			byDay[row.Label] = row
		case 2:
			result.Models = append(result.Models, row)
		case 3:
			result.Total = row.giftFlowMetrics
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := 0; i < days; i++ {
		label := today.AddDate(0, 0, -i).Format(time.DateOnly)
		row := byDay[label]
		row.Label = label
		result.Days = append(result.Days, row)
	}
	httpx.OK(w, result)
	return nil
}

// 复核只返回请求号和账务信息，身份信息和调用内容不进入总览。
type giftReviewRow struct {
	Request  string    `json:"request_id"`
	At       time.Time `json:"request_time"`
	Model    string    `json:"model_code"`
	Spent    int64     `json:"spent_micros"`
	Returned int64     `json:"returned_micros"`
	Reasons  []string  `json:"reasons"`
}

type giftReviewPage struct {
	Items []giftReviewRow `json:"items"`
	Next  string          `json:"next_cursor,omitempty"`
}

const giftReviewPageSize = 20

func (h *handlers) adminGiftReview(w http.ResponseWriter, r *http.Request) error {
	f, err := h.giftWindow(r)
	if err != nil {
		return err
	}
	args := append(f.args(), giftReviewPageSize+1)
	query := giftFlowSQL + `SELECT id,request_id,request_time,model_code,spent,returned,reasons FROM flows
        WHERE cardinality(reasons)>0`
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		stamp, key, _ := strings.Cut(cursor, ",")
		at, e1 := time.Parse(time.RFC3339Nano, stamp)
		id, e2 := ids.Parse(ids.UsageRecord, key)
		if e1 != nil || e2 != nil || id <= 0 {
			return httpx.BadRequest("复核分页位置无效")
		}
		query += ` AND (request_time,id) < ($9,$10)`
		args = append(args, at, id)
	}
	query += ` ORDER BY request_time DESC,id DESC LIMIT $8`
	rows, err := h.d.DB.Query(r.Context(), query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	page := giftReviewPage{Items: []giftReviewRow{}}
	var id int64
	for rows.Next() {
		if len(page.Items) == giftReviewPageSize {
			last := page.Items[len(page.Items)-1]
			page.Next = last.At.UTC().Format(time.RFC3339Nano) + "," + ids.Format(ids.UsageRecord, id)
			break
		}
		var x giftReviewRow
		if err := rows.Scan(&id, &x.Request, &x.At, &x.Model, &x.Spent, &x.Returned, &x.Reasons); err != nil {
			return err
		}
		page.Items = append(page.Items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, page)
	return nil
}
