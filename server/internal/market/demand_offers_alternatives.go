package market

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
)

type demandAlternative struct {
	offerPrice
	SellerRef string    `json:"seller_ref"`
	From      time.Time `json:"effective_from"`
	Read      *int64    `json:"price_cache_read_micros_per_m"`
	Write     *int64    `json:"price_cache_write_micros_per_m"`
}

type demandAlternatives struct {
	Items     []demandAlternative `json:"items"`
	Truncated bool                `json:"truncated"`
}

// 买家主动找替代时才查在售价。已回应的版本仍归原响应，其他版本只用于比价，不生成响应或成交记录。
func (h *handlers) demandAlternatives(ctx context.Context, q db.Querier, key, buyer int64, now time.Time) (*demandAlternatives, error) {
	args := supplyArgs(ctx, h.d.Settings, now)
	args["key"], args["buyer"], args["limit"] = key, buyer, demandLimit+1
	rows, err := q.Query(ctx, `SELECT l.seller_id,l.short_code,p.price_in,p.price_out,greatest(p.effective_from,l.listed_at),
            CASE WHEN p.cache_supported THEN p.price_cache_read END,
            CASE WHEN p.cache_supported THEN p.price_cache_write END`+demandSupplyFrom+`
        WHERE d.id=@key AND d.buyer_id=@buyer AND `+validDemandListing+`
          AND NOT EXISTS (SELECT 1 FROM market_demand_offers o WHERE o.demand_id=d.id AND o.price_id=p.id)
        ORDER BY p.price_in,p.price_out,l.short_code LIMIT @limit`, args)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (demandAlternative, error) {
		var a demandAlternative
		var sid int64
		err := row.Scan(&sid, &a.Short, &a.In, &a.Out, &a.From, &a.Read, &a.Write)
		a.SellerRef = SellerRef(sid)
		return a, err
	})
	if err != nil {
		return nil, err
	}
	return &demandAlternatives{Items: items[:min(len(items), demandLimit)], Truncated: len(items) > demandLimit}, nil
}
