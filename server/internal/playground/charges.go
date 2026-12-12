package playground

import (
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 实际入账费用：GET /api/console/playground/charges?ids=req_a,req_b（最多 20 个，逗号分隔或重复 ids=）
//
// 网关写计量后由 billing 入账（通常 10～15 秒内），之前查不到的请求 ID 不出现在结果里，前端继续显示预估。
// 只查本人、最近 2 天（usage_records 按 request_time 分区）；网关重试的多次尝试按买家可见的请求 ID 合计。
//
// 网关重试的各次尝试分别入账（先失败的那次可能先入账），所以 billed = false 不一定是最终结果。
// settled 表示结果已定：已计费；或这个请求 ID 的网关计量（request_meters）都已入账、且最后一条用量记录已过 settleGrace
// （给还在网关写入队列里的后续尝试留时间）。前端只在 settled 时才显示「未计费」，否则继续查。

const maxChargeIDs = 20

// settleGrace 是最后一条用量记录之后，等后续尝试的计量落库的时间。
const settleGrace = 20 * time.Second

// Charge 是一个请求 ID 的入账结果。
type Charge struct {
	RequestID string `json:"request_id"`
	// Billed：已计费（billing_state = 1）；false 表示失败或拦截、未计费
	Billed           bool  `json:"billed"`
	BuyerCostMicros  int64 `json:"buyer_cost_micros"`
	PaidByGiftMicros int64 `json:"paid_by_gift_micros"`
	// Settled：结果已定（见文件头）；Billed = false 且 Settled = false 时前端继续查
	Settled bool `json:"settled"`
}

func parseIDs(r *http.Request) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range r.URL.Query()["ids"] {
		for _, id := range strings.Split(v, ",") {
			id = strings.TrimSpace(id)
			if id == "" || len(id) > 128 || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *Service) handleCharges(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	list := parseIDs(r)
	if len(list) > maxChargeIDs {
		return httpx.BadRequest("一次最多查 20 个请求 ID")
	}
	items := []Charge{}
	if len(list) > 0 {
		ctx := r.Context()
		now := s.now()
		rows, err := s.DB.Query(ctx, `
			SELECT COALESCE(base_request_id, litellm_call_id), bool_or(billing_state = $4), COALESCE(SUM(buyer_cost), 0)::bigint, COALESCE(SUM(paid_by_gift), 0)::bigint,
			       max(COALESCE(ended_at, request_time))
			FROM usage_records
			WHERE user_id = $1 AND request_time >= $3 AND COALESCE(base_request_id, litellm_call_id) = ANY($2)
			GROUP BY 1`, uid, list, now.Add(-48*time.Hour), enum.BillingCharged)
		if err != nil {
			return err
		}
		var open []string
		lastAt := map[string]time.Time{}
		for rows.Next() {
			var c Charge
			var last time.Time
			if err := rows.Scan(&c.RequestID, &c.Billed, &c.BuyerCostMicros, &c.PaidByGiftMicros, &last); err != nil {
				rows.Close()
				return err
			}
			c.Settled = c.Billed
			if !c.Billed {
				open = append(open, c.RequestID)
				lastAt[c.RequestID] = last
			}
			items = append(items, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(open) > 0 {
			// 还有没入账的网关计量（后续尝试）的请求 ID
			pending := map[string]bool{}
			mrows, err := s.DB.Query(ctx, `SELECT DISTINCT COALESCE(base_request_id, request_id) FROM request_meters
				WHERE (base_request_id = ANY($1) OR request_id = ANY($1)) AND created_at >= $2 AND user_id = $3 AND billed_at IS NULL`,
				open, now.Add(-48*time.Hour), uid)
			if err != nil {
				return err
			}
			for mrows.Next() {
				var id string
				if err := mrows.Scan(&id); err != nil {
					mrows.Close()
					return err
				}
				pending[id] = true
			}
			mrows.Close()
			if err := mrows.Err(); err != nil {
				return err
			}
			for i := range items {
				c := &items[i]
				if !c.Billed {
					c.Settled = !pending[c.RequestID] && now.Sub(lastAt[c.RequestID]) >= settleGrace
				}
			}
		}
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}
