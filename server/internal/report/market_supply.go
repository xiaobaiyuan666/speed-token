package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 一次返回每个启用模型的汇总。目录抽屉内搜索、筛选、翻页共用这次查询，不在后台轮询。
type supplyReport struct {
	AsOf  time.Time     `json:"as_of"`
	From  string        `json:"from"`
	To    string        `json:"to"`
	Items []modelSupply `json:"items"`
}

type modelSupply struct {
	Code            string `json:"model_code"`
	Name            string `json:"display_name"`
	Sellers         int64  `json:"sellers"`
	Quotes          int64  `json:"quotes"`
	VerifiedSellers int64  `json:"verified_sellers"`
	VerifiedQuotes  int64  `json:"verified_quotes"`
	Rechecking      int64  `json:"rechecking"`
	Unpriced        int64  `json:"unpriced"`
	Paused          int64  `json:"paused"`
	Pending         int64  `json:"pending"`
	Watchers        int64  `json:"watchers"`
	Buyers          int64  `json:"buyers"`
}

func requireMarketOperator(r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if ss.Role != enum.RoleOperator && ss.Role != enum.RoleSuper {
		return httpx.E(httpx.CodeForbidden, "仅运营和超级管理员可以查看市场供需")
	}
	return nil
}

// 保留有生效价的在售数。已验真一列沿用恢复供应提醒的市场条件，按挂牌卖家去重。
// 这里没有指定买家，个人收到提醒前仍会排除自己的挂牌和供货。自选按正常账号的当前列表，扣费买家
// 取北京时间近 7 个自然日的正扣款汇总（含赠金，退款不追减），按模型跨天、跨 Key 去重。
// 不用 success_n，它包含平台承担费用的调用。两种人数可重合，不能相加。
func (h *handlers) adminMarketSupply(w http.ResponseWriter, r *http.Request) error {
	if err := requireMarketOperator(r); err != nil {
		return err
	}
	now := h.now()
	today := bjDay(now)
	s := span{From: today.AddDate(0, 0, -6), To: today}
	out := supplyReport{AsOf: now, From: s.From.Format(time.DateOnly), To: s.To.Format(time.DateOnly), Items: []modelSupply{}}
	args := s.args(now)
	args[3] = now.Truncate(time.Hour).Add(time.Hour) // 含本小时，报价则按查询时刻生效。
	rows, err := h.d.DB.Query(r.Context(), `
 WITH supply AS (
   SELECT l.model_code,
     count(DISTINCT l.seller_id) FILTER (WHERE p.listing_id IS NOT NULL) sellers,
     count(p.listing_id) quotes,
     count(DISTINCT l.seller_id) FILTER (WHERE p.listing_id IS NOT NULL AND l.verify_status=$11) verified_sellers,
     count(p.listing_id) FILTER (WHERE l.verify_status=$11) verified_quotes,
     count(p.listing_id) FILTER (WHERE l.verify_status=$12) rechecking,
     count(*) FILTER (WHERE l.status = $5 AND p.listing_id IS NULL) unpriced,
     count(*) FILTER (WHERE l.status = $6) paused
   FROM listings l
   LEFT JOIN listing_prices p ON l.status = $5 AND p.listing_id = l.id
     AND p.canceled_at IS NULL AND p.effective_from <= $10 AND (p.effective_to IS NULL OR p.effective_to > $10)
   WHERE l.status IN ($5, $6)
   GROUP BY l.model_code
 ), pending AS (
   SELECT l.model_code, count(*) n FROM listing_reviews rv JOIN listings l ON l.id=rv.listing_id
   WHERE rv.status = $7 GROUP BY l.model_code
 ), watches AS (
   SELECT x.model_code, count(DISTINCT w.user_id) n
   FROM user_watchlists w JOIN users a ON a.id = w.user_id AND a.status = $8
   CROSS JOIN LATERAL unnest(w.model_codes) x(model_code)
   GROUP BY x.model_code
 ), buyers AS (
   SELECT u.model_code, count(DISTINCT u.user_id) n
   FROM `+s.source("")+` WHERE u.user_id > 0 AND u.buyer_cost > 0
   GROUP BY u.model_code
 )
 SELECT m.model_code,m.display_name,COALESCE(s.sellers,0),COALESCE(s.quotes,0),
   COALESCE(s.verified_sellers,0),COALESCE(s.verified_quotes,0),COALESCE(s.rechecking,0),
   COALESCE(s.unpriced,0),COALESCE(s.paused,0),COALESCE(p.n,0),COALESCE(w.n,0),COALESCE(b.n,0)
   FROM models_catalog m
   LEFT JOIN supply s ON s.model_code=m.model_code
   LEFT JOIN pending p ON p.model_code=m.model_code
   LEFT JOIN watches w ON w.model_code=m.model_code
   LEFT JOIN buyers b ON b.model_code=m.model_code
  WHERE m.status = $9`, append(args, enum.ListingListed, enum.ListingPaused, enum.ReviewPending, enum.UserActive,
		enum.CatalogEnabled, now, enum.VerifyVerified, enum.VerifyRechecking)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item modelSupply
		if err := rows.Scan(&item.Code, &item.Name, &item.Sellers, &item.Quotes,
			&item.VerifiedSellers, &item.VerifiedQuotes, &item.Rechecking,
			&item.Unpriced, &item.Paused, &item.Pending, &item.Watchers, &item.Buyers); err != nil {
			return err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
