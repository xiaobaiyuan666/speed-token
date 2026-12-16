package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 同一挂牌的一次实际调价。两个区间在生效时刻相接，左闭右开。
type PriceEffect struct {
	Start       time.Time   `json:"start"`
	EffectiveAt time.Time   `json:"effective_at"`
	End         time.Time   `json:"end"`
	Before      PricePeriod `json:"before"`
	After       PricePeriod `json:"after"`
}

type PricePeriod struct {
	In         int64       `json:"in_micros"`
	Out        int64       `json:"out_micros"`
	Read       int64       `json:"cache_read_micros"`
	Write      int64       `json:"cache_write_micros"`
	Cache      bool        `json:"cache_supported"`
	Calls      int64       `json:"calls"`
	Gross      int64       `json:"gross_micros"`
	Income     int64       `json:"income_micros"`
	Buyers     BuyerCounts `json:"buyers"`
	CrossesDay bool        `json:"crosses_day"`
	Excluded   int64       `json:"excluded"`
}

// 仅查单挂牌。相邻版本须无缝生效，排除撤销、预告、草稿定价和同价重存。
// 每次调价两边取较短的时长，不能跨出统计期、首次上架时刻或相邻价格区间。
// 同一笔成交可用于相邻两次调价的独立比较，不得把多个比较相加。
func listingPriceEffects(ctx context.Context, q db.Querier, seller, listing int64, from, now time.Time) ([]PriceEffect, error) {
	rows, err := q.Query(ctx, `
WITH changes AS (
    SELECT prev.id AS old_id, curr.id AS new_id, curr.effective_from AS at_time, a.seller_id AS owner,
        LEAST(curr.effective_from - GREATEST(prev.effective_from, $3, l.listed_at),
              LEAST(curr.effective_to, $4) - curr.effective_from) AS width
    FROM listings l JOIN assets a ON a.id=l.asset_id
    JOIN listing_prices curr ON curr.listing_id=l.id
    JOIN listing_prices prev ON prev.listing_id=l.id AND prev.effective_to=curr.effective_from
    WHERE l.seller_id=$1 AND l.id=$2 AND curr.change_kind>0
        AND curr.canceled_at IS NULL AND prev.canceled_at IS NULL
        AND curr.effective_from >= $3 AND curr.effective_from <= $4
        AND ((curr.price_in,curr.price_out,curr.cache_supported) <> (prev.price_in,prev.price_out,prev.cache_supported)
           OR (curr.cache_supported AND (curr.price_cache_read,curr.price_cache_write) <> (prev.price_cache_read,prev.price_cache_write)))
), periods AS (
    SELECT c.*, p.id AS price_id, p.price_in,p.price_out,p.price_cache_read,p.price_cache_write,p.cache_supported,
        p.id=c.new_id AS after_change,
        CASE WHEN p.id=c.old_id THEN c.at_time-c.width ELSE c.at_time END AS lo,
        CASE WHEN p.id=c.old_id THEN c.at_time ELSE c.at_time+c.width END AS hi
    FROM changes c JOIN listing_prices p ON p.id IN (c.old_id,c.new_id)
    WHERE c.width>interval '0'
)
SELECT p.at_time-p.width, p.at_time, p.at_time+p.width, p.after_change,
    (p.lo AT TIME ZONE 'Asia/Shanghai')::date <> ((p.hi - interval '1 microsecond') AT TIME ZONE 'Asia/Shanghai')::date,
    p.price_in,p.price_out,p.price_cache_read,p.price_cache_write,p.cache_supported,
    m.calls,m.gross,m.income,m.paid,m.repeat_n,m.excluded
FROM periods p
CROSS JOIN LATERAL (
    SELECT COALESCE(sum(n) FILTER (WHERE matched),0)::bigint calls,
        COALESCE(sum(gross) FILTER (WHERE matched),0)::bigint gross,
        COALESCE(sum(income) FILTER (WHERE matched),0)::bigint income,
        count(*) FILTER (WHERE matched) paid,
        count(*) FILTER (WHERE matched AND first_day<>last_day) repeat_n,
        COALESCE(sum(n) FILTER (WHERE NOT matched),0)::bigint excluded
    FROM (
        SELECT u.user_id, u.price_id IS NOT DISTINCT FROM p.price_id AS matched,
            count(*) n, sum(u.buyer_cost) gross, sum(u.seller_income) income,
            (min(u.request_time) AT TIME ZONE 'Asia/Shanghai')::date first_day,
            (max(u.request_time) AT TIME ZONE 'Asia/Shanghai')::date last_day
        FROM usage_records u
        WHERE u.seller_id=$1 AND u.listing_id=$2 AND u.billing_state=$5
          AND u.request_time >= $3 AND u.request_time < $4
          AND u.request_time >= p.lo AND u.request_time < p.hi
          AND u.buyer_cost>0 AND u.user_id>0 AND u.user_id NOT IN ($1,p.owner)
        GROUP BY 1,2
    ) buyers
) m
ORDER BY p.at_time DESC,p.after_change`, seller, listing, from, now, enum.BillingCharged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PriceEffect{}
	for rows.Next() {
		var change PriceEffect
		var part PricePeriod
		var after bool
		if err := rows.Scan(&change.Start, &change.EffectiveAt, &change.End, &after, &part.CrossesDay, &part.In, &part.Out, &part.Read, &part.Write, &part.Cache,
			&part.Calls, &part.Gross, &part.Income, &part.Buyers.Paid, &part.Buyers.Repeat, &part.Excluded); err != nil {
			return nil, err
		}
		if after {
			out[len(out)-1].After = part
		} else {
			change.Before = part
			out = append(out, change)
		}
	}
	return out, rows.Err()
}
