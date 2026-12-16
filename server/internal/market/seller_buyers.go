package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// BuyerCounts 的分母和分子都只统计当前范围内有正扣费的买家账号。
// 同日高频调用只算一天，跨天使用不同挂牌可以在全店或同模型下算复购。
type BuyerCounts struct {
	Paid   int64 `json:"paid"`
	Repeat int64 `json:"repeat"`
}

type buyerSeries struct {
	total  BuyerCounts
	models map[string]BuyerCounts
	days   map[string]int64
}

// loadTrades 先按挂牌、北京日和账号压缩用量记录，再分别按全店、模型、挂牌、日去重。
// 收入、计费笔数和失败原因沿用原统计范围。账号标识只在 SQL 内去重，不返回应用层。
func loadTrades(ctx context.Context, q db.Querier, sellerID int64, start, end time.Time, lids []int64, byID map[int64]*alisting) (buyerSeries, error) {
	result := buyerSeries{models: map[string]BuyerCounts{}, days: map[string]int64{}}
	if len(lids) == 0 {
		return result, nil
	}
	rows, err := q.Query(ctx, `
        WITH activity AS (
            SELECT listing_id, (request_time AT TIME ZONE 'Asia/Shanghai')::date AS day, billing_state,
                CASE WHEN billing_state = $5 THEN COALESCE(status_code, 0) ELSE 0 END AS sc,
                CASE WHEN billing_state = $5 THEN COALESCE(error_code, '') ELSE '' END AS ec,
                CASE WHEN billing_state = $5 THEN client_disconnected ELSE false END AS cd,
                CASE WHEN billing_state = $6 AND buyer_cost > 0 AND user_id > 0 AND user_id <> $1 THEN user_id END AS buyer,
                count(*) AS n, COALESCE(sum(seller_income), 0) AS income
            FROM usage_records
            WHERE seller_id = $1 AND request_time >= $2 AND request_time <= $3 AND listing_id = ANY($4)
              AND (billing_state = $6 OR (billing_state = $5 AND COALESCE(status_code, 0) NOT IN (400, 403, 413)))
            GROUP BY 1, 2, 3, 4, 5, 6, 7
        ), accounts AS (
            SELECT a.listing_id, l.model_code, a.day, min(a.day) <> max(a.day) AS repeated
            FROM activity a JOIN listings l ON l.id = a.listing_id
            WHERE a.buyer IS NOT NULL
            GROUP BY a.buyer, GROUPING SETS ((), (a.listing_id), (l.model_code), (a.day))
        )
        SELECT listing_id, day::text, billing_state, sc, ec, cd, sum(n)::bigint, sum(income)::bigint,
               '' AS model, 0 AS paid, 0 AS repeated
        FROM activity GROUP BY 1, 2, 3, 4, 5, 6
        UNION ALL
        SELECT COALESCE(listing_id,0), COALESCE(day::text,''), 0, 0, '', false, 0, 0,
               COALESCE(model_code,''), count(*), count(*) FILTER (WHERE repeated)
        FROM accounts GROUP BY listing_id, day, model_code
    `, sellerID, start, end, lids, enum.BillingFailed, enum.BillingCharged)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var lid, n, inc int64
		var day, ec, model string
		var bs int16
		var sc int
		var cd bool
		var buyers BuyerCounts
		if err := rows.Scan(&lid, &day, &bs, &sc, &ec, &cd, &n, &inc, &model, &buyers.Paid, &buyers.Repeat); err != nil {
			return result, err
		}
		if buyers.Paid > 0 {
			switch {
			case lid != 0:
				byID[lid].out.Buyers = buyers
			case model != "":
				result.models[model] = buyers
			case day != "":
				result.days[day] = buyers.Paid
			default:
				result.total = buyers
			}
			continue
		}
		x := byID[lid]
		x.hasData = true
		d := x.days[day]
		if bs == enum.BillingCharged {
			x.out.IncomeMicros += inc
			x.out.ChargedN += n
			if d != nil {
				d.IncomeMicros += inc
			}
			continue
		}
		x.fails[failClass(sc, ec, cd)] += n
		x.out.FailN += n
		if d != nil {
			d.FailN += n
		}
	}
	return result, rows.Err()
}
