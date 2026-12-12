package report

import (
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/httpx"
)

// 转化漏斗，GET /api/admin/funnel?days=7|30|90。
// 按「注册时间在窗口内」的新用户（排除平台托管账号）算 cohort：
//
//	注册 → 首次成功调用（usage_records 无 error_code 且状态码 < 400）→ 首次充值（recharge_orders.paid_at 非空）→ 7 日留存
//
// 7 日留存的分母只算注册满 7 天的人（没满 7 天的看不出来），分子是其中注册 7 天后仍有成功调用的。
// 另给注册到首次成功调用的中位时长（分钟）。匿名访客不统计（平台没有访问计数）。

type funnelStep struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int64  `json:"count"`
	// Base 是这一步的分母（留存只算注册满 7 天的人；其余步骤 = 注册人数）
	Base int64 `json:"base"`
}

type funnelResp struct {
	Days              int          `json:"days"`
	From              time.Time    `json:"from"`
	Steps             []funnelStep `json:"steps"`
	MedianFirstCallMn *int64       `json:"median_first_call_minutes"`
}

// 成功调用的判断（与用量页「成功」同口径）
const funnelOKCall = `u2.error_code IS NULL AND COALESCE(u2.status_code, 200) < 400`

func (h *handlers) adminFunnel(w http.ResponseWriter, r *http.Request) error {
	if auth.StaffSession(r.Context()) == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || (n != 7 && n != 30 && n != 90) {
			return httpx.BadRequest("days 取 7、30 或 90")
		}
		days = n
	}
	ctx := r.Context()
	now := h.now()
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	var reg, called, paid, mature, retained int64
	var median *float64
	err := h.d.DB.QueryRow(ctx, `WITH c AS (
			SELECT u.id, u.created_at FROM users u WHERE u.created_at >= $1 AND u.created_at < $2 AND NOT u.managed_by_platform
		), f AS (
			SELECT c.id, c.created_at,
				(SELECT min(u2.request_time) FROM usage_records u2 WHERE u2.user_id = c.id AND `+funnelOKCall+`) AS first_call,
				EXISTS (SELECT 1 FROM recharge_orders o WHERE o.user_id = c.id AND o.paid_at IS NOT NULL) AS paid,
				EXISTS (SELECT 1 FROM usage_records u2 WHERE u2.user_id = c.id AND `+funnelOKCall+` AND u2.request_time >= c.created_at + interval '7 days') AS kept
			FROM c
		)
		SELECT count(*), count(first_call), count(*) FILTER (WHERE paid),
			count(*) FILTER (WHERE created_at <= $2::timestamptz - interval '7 days'),
			count(*) FILTER (WHERE created_at <= $2::timestamptz - interval '7 days' AND kept),
			percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM first_call - created_at) / 60) FILTER (WHERE first_call IS NOT NULL)
		FROM f`, from, now).Scan(&reg, &called, &paid, &mature, &retained, &median)
	if err != nil {
		return err
	}
	out := funnelResp{Days: days, From: from, Steps: []funnelStep{
		{Key: "registered", Label: "注册", Count: reg, Base: reg},
		{Key: "first_call", Label: "首次成功调用", Count: called, Base: reg},
		{Key: "first_recharge", Label: "首次充值", Count: paid, Base: reg},
		{Key: "retained_7d", Label: "7 日留存", Count: retained, Base: mature},
	}}
	if median != nil {
		m := int64(*median + 0.5)
		out.MedianFirstCallMn = &m
	}
	httpx.OK(w, out)
	return nil
}
