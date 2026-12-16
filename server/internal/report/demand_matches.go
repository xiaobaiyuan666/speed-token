package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

type waitingCoverage struct {
	NoPrice    int64 `json:"no_price"`
	Ineligible int64 `json:"ineligible"`
	OverBudget int64 `json:"over_budget"`
	Ready      int64 `json:"ready"`
}

type demandMatch struct {
	Model           string          `json:"model_code"`
	Published       int64           `json:"published"`
	Waiting         int64           `json:"waiting"`
	Responded       int64           `json:"responded"`
	Charged         int64           `json:"charged"`
	Coverage        waitingCoverage `json:"waiting_coverage"`
	Quoted          int64           `json:"quoted"`
	Requote         int64           `json:"requote"`
	RequoteCoverage waitingCoverage `json:"requote_coverage"`
}

type demandMatchReport struct {
	From  time.Time     `json:"from"`
	AsOf  time.Time     `json:"as_of"`
	Items []demandMatch `json:"items"`
}

// 先按需求合并多位卖家的多次回应，再按模型统计。已关闭、已过期和被替换的报价
// 仍保留历史回应，扣费则必须发生在当时有效的回应区间，且使用该次回应的价格版本。
func demandMatchSQL(from, eligible, price string) string {
	return `
 WITH requests AS (
   SELECT id, buyer_id, model_code, created_at, least(expires_at, closed_at) AS until_at
     FROM market_demands WHERE created_at>@start AND created_at<=@now
 ), matches AS (
   SELECT d.id, d.model_code, d.until_at>@now AS active, count(o.id)>0 AS responded,
          bool_or(hit.paid IS TRUE) AS charged
     FROM requests d
     LEFT JOIN market_demand_offers o ON o.demand_id=d.id AND o.seller_id<>d.buyer_id
       AND o.created_at>=d.created_at AND o.created_at<d.until_at AND o.created_at<=@now
     LEFT JOIN LATERAL (
       SELECT true AS paid FROM usage_records u
        WHERE ` + market.DemandChargeWhere + `
        LIMIT 1
     ) hit ON true
    GROUP BY d.id,d.model_code,d.until_at
 ), quoted AS (
   SELECT DISTINCT d.id
   ` + from + `
   JOIN matches r ON r.id=d.id AND r.active AND r.responded AND NOT r.charged
   JOIN market_demand_offers o ON o.demand_id=d.id
    WHERE o.created_at>=d.created_at AND o.created_at<=@now AND ` + market.ValidDemandOfferSQL() + `
 ), gaps AS (
   SELECT m.id, m.model_code FROM matches m
    WHERE m.active AND NOT m.charged AND NOT EXISTS (SELECT 1 FROM quoted q WHERE q.id=m.id)
 ), priced AS (
   SELECT model_code FROM (SELECT DISTINCT model_code FROM gaps) w
    WHERE EXISTS (
      SELECT 1 FROM listings l JOIN listing_prices p ON p.listing_id=l.id
       WHERE l.model_code=w.model_code AND l.status=@listed AND p.canceled_at IS NULL
         AND p.effective_from<=@now AND (p.effective_to IS NULL OR p.effective_to>@now)
    )
 ), candidates AS (
   SELECT d.id, bool_or(` + price + `) AS fits
   ` + from + `
   JOIN gaps w ON w.id=d.id
   WHERE ` + eligible + `
   GROUP BY d.id
 ), coverage AS (
   SELECT g.id, CASE WHEN p.model_code IS NULL THEN 'no_price'
                     WHEN c.id IS NULL THEN 'ineligible'
                     WHEN NOT c.fits THEN 'over_budget'
                     ELSE 'ready' END AS reason
     FROM gaps g LEFT JOIN priced p ON p.model_code=g.model_code LEFT JOIN candidates c ON c.id=g.id
 )
 SELECT m.model_code, count(*), count(*) FILTER (WHERE active AND NOT responded) AS waiting,
        count(*) FILTER (WHERE responded), count(*) FILTER (WHERE charged),
        count(*) FILTER (WHERE NOT responded AND reason='no_price'),
        count(*) FILTER (WHERE NOT responded AND reason='ineligible'),
        count(*) FILTER (WHERE NOT responded AND reason='over_budget'),
        count(*) FILTER (WHERE NOT responded AND reason='ready'),
        count(q.id), count(c.id) FILTER (WHERE responded),
        count(*) FILTER (WHERE responded AND reason='no_price'),
        count(*) FILTER (WHERE responded AND reason='ineligible'),
        count(*) FILTER (WHERE responded AND reason='over_budget'),
        count(*) FILTER (WHERE responded AND reason='ready')
   FROM matches m LEFT JOIN quoted q ON q.id=m.id LEFT JOIN coverage c ON c.id=m.id
  GROUP BY m.model_code ORDER BY waiting DESC, count(*) DESC, m.model_code`
}

func (h *handlers) adminDemandMatches(w http.ResponseWriter, r *http.Request) error {
	if err := requireMarketOperator(r); err != nil {
		return err
	}
	now := h.now()
	out := demandMatchReport{From: now.Add(-30 * 24 * time.Hour), AsOf: now, Items: []demandMatch{}}
	// 进行中且未成交的需求，只要任一回应仍有效就不需要重报。首次等待和全部失效
	// 共用卖家选价条件，按同一份挂牌核对输入和输出预算，再按需求合并候选。
	from, eligible, price, args := market.DemandSupplySQL(r.Context(), h.d.Settings, now)
	args["start"], args["charged"] = out.From, enum.BillingCharged
	rows, err := h.d.DB.Query(r.Context(), demandMatchSQL(from, eligible, price), args)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row demandMatch
		if err := rows.Scan(&row.Model, &row.Published, &row.Waiting, &row.Responded, &row.Charged,
			&row.Coverage.NoPrice, &row.Coverage.Ineligible, &row.Coverage.OverBudget, &row.Coverage.Ready,
			&row.Quoted, &row.Requote, &row.RequoteCoverage.NoPrice, &row.RequoteCoverage.Ineligible,
			&row.RequoteCoverage.OverBudget, &row.RequoteCoverage.Ready); err != nil {
			return err
		}
		out.Items = append(out.Items, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
