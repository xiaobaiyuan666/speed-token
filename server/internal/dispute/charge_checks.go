package dispute

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

type chargeCheck struct {
	RequestID    string    `json:"request_id"`
	Model        string    `json:"model_code"`
	At           time.Time `json:"request_time"`
	Deadline     time.Time `json:"dispute_deadline"`
	Amount       int64     `json:"cost_micros"`
	Status       *int16    `json:"status_code"`
	Disconnected bool      `json:"disconnected"`
	Issues       []string  `json:"issues"`
	Detail       string    `json:"detail"`
}

type chargeChecks struct {
	From      time.Time     `json:"from"`
	AsOf      time.Time     `json:"as_of"`
	Items     []chargeCheck `json:"items"`
	Truncated bool          `json:"truncated"`
}

// 核对窗口与发起争议均以请求结束时间为准，跨过窗口起点的长请求也能找到。
// 只提示未发起过争议的扣费。已发起过的从原账单回查，避免重复催办。
func (s *Service) handleChargeChecks(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := s.Clock.Now()
	window := time.Duration(s.setting(ctx, settings.DisputeWindowDays, 7)) * 24 * time.Hour
	out := chargeChecks{From: now.Add(-window), AsOf: now, Items: []chargeCheck{}}
	t := s.tolerance(ctx)
	// 从买家本人上一页的末条请求继续。即使其他记录完成处理，也不会因偏移而漏行。
	cursorAt, cursorID := out.From, int64(0)
	if values, ok := r.URL.Query()["after"]; ok {
		if len(values) != 1 || values[0] == "" || len(values[0]) > 256 {
			return httpx.BadRequest("请刷新扣费列表")
		}
		err = s.DB.QueryRow(ctx, `SELECT ended_at,id FROM usage_records
            WHERE user_id=$1 AND billing_state=$2 AND (base_request_id=$3 OR litellm_call_id=$3)
              AND ended_at>$4 AND ended_at<=$5 ORDER BY request_time DESC,id DESC LIMIT 1`, uid, enum.BillingCharged, values[0], out.From, now).Scan(&cursorAt, &cursorID)
		if db.IsNoRows(err) {
			return httpx.BadRequest("请刷新扣费列表")
		}
		if err != nil {
			return err
		}
	}
	// 先筛出错误响应、计费量超过绝对下限的候选。与正式初筛共用 judgeItem
	// 判断缓存、买家承担的附加量、计数方法与相对容差。不在此处判断或执行退款。
	rows, err := s.DB.Query(ctx, `
        SELECT COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id),u.model_code,u.request_time,u.ended_at,
               u.buyer_cost,u.status_code,u.client_disconnected,u.is_stream,coalesce(u.error_code,''),u.in_tokens,u.out_tokens,
               u.cache_read_tokens,u.cache_write_tokens,u.meter_in,u.meter_out,u.count_method,
               u.meter_state,u.count_skipped,u.overhead_tokens,u.overhead_bearer
        FROM usage_records u
        JOIN settlement_entries e ON e.usage_record_id=u.id AND e.buyer_id=$1 AND e.type=1 AND e.status<>$5
        WHERE u.user_id=$1 AND u.seller_id<>$1 AND u.billing_state=$4 AND u.buyer_cost>0
          AND u.request_time<=$3 AND u.ended_at>$2 AND u.ended_at<=$3 AND (u.ended_at,u.id)>($10,$11)
          AND (u.status_code NOT BETWEEN 200 AND 299 OR u.client_disconnected OR coalesce(u.error_code,'')<>'' OR
            (u.meter_in IS NOT NULL AND u.meter_out IS NOT NULL AND NOT u.count_skipped AND
             (u.in_tokens+u.cache_read_tokens+u.cache_write_tokens-u.meter_in>$6 OR u.out_tokens-u.meter_out>$6)))
          -- 详情与争议都按原请求号取最近的已扣费尝试。较早的尝试不能把买家带到另一笔账单。
          AND NOT EXISTS (
            SELECT 1 FROM usage_records x
            WHERE x.user_id=$1 AND x.billing_state=$4 AND (x.request_time,x.id)>(u.request_time,u.id)
              AND (x.base_request_id=COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id)
                OR x.litellm_call_id=COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id)))
          AND NOT EXISTS (
            SELECT 1 FROM disputes d JOIN dispute_items i ON i.dispute_id=d.id
            WHERE d.buyer_id=$1 AND i.usage_record_id=u.id)
          AND NOT EXISTS (
            SELECT 1 FROM settlement_entries re JOIN wallet_transactions wt ON wt.ref_id=re.id
            WHERE re.reverses_entry_id=e.id AND re.type=3 AND wt.user_id=$1
              AND wt.ref_type=$7 AND wt.type IN ($8,$9)
            HAVING sum(wt.amount)>=u.buyer_cost)
        ORDER BY u.ended_at,u.id`, uid, out.From, now, enum.BillingCharged, enum.EntryReversed, t.floor,
		enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn, cursorAt, cursorID)
	if err != nil {
		return err
	}
	defer rows.Close()
	const limit = 100
	for rows.Next() {
		var u usageMeta
		var model string
		var ended time.Time
		if err := rows.Scan(&u.requestID, &model, &u.requestTime, &ended, &u.amount, &u.status, &u.clientDisconnected, &u.stream, &u.errorCode,
			&u.inT, &u.outT, &u.cr, &u.cw, &u.meterIn, &u.meterOut, &u.countMethod, &u.meterState, &u.countSkipped, &u.ohTokens, &u.ohBearer); err != nil {
			return err
		}
		item := judgeItem(u, t)
		if len(item.Anomalies) == 0 {
			continue
		}
		if len(out.Items) == limit {
			out.Truncated = true
			break
		}
		out.Items = append(out.Items, chargeCheck{RequestID: u.requestID, Model: model, At: u.requestTime, Deadline: ended.Add(window),
			Amount: u.amount, Status: u.status, Disconnected: u.disconnected(),
			Issues: item.Anomalies, Detail: item.Detail})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.OK(w, out)
	return nil
}
