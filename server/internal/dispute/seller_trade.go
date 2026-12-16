package dispute

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// SellerTrade 仅随卖家本人查看的单个争议返回。原单价取请求绑定的价格版本。
// 冲正是带符号的应结变动，与买家收到的退款（含服务费部分）含义不同。
type SellerTrade struct {
	UsageID     string           `json:"usage_record_id"`
	Input       int64            `json:"in_tokens"`
	Output      int64            `json:"out_tokens"`
	CacheRead   int64            `json:"cache_read_tokens"`
	CacheWrite  int64            `json:"cache_write_tokens"`
	PriceIn     *int64           `json:"price_in"`
	PriceOut    *int64           `json:"price_out"`
	PriceRead   *int64           `json:"price_cache_read"`
	PriceWrite  *int64           `json:"price_cache_write"`
	Fee         int64            `json:"platform_fee_micros"`
	Income      int64            `json:"seller_income_micros"`
	Reversals   int64            `json:"reversals_micros"`
	Holds       enum.HoldFlags   `json:"hold_flags"`
	Status      enum.EntryStatus `json:"status"`
	StatementNo *string          `json:"statement_no"`
	ReleaseAt   *time.Time       `json:"release_at"`
	ReleasedAt  *time.Time       `json:"released_at"`
}

// 一次取齐所有请求，按 dispute_items 的原分录关联，避免同一时间、同价的调用串单。
func (s *Service) fillSellerTrades(ctx context.Context, d *row, out *DTO) error {
	rows, err := s.DB.Query(ctx, `SELECT COALESCE(u.base_request_id, u.litellm_call_id), u.id, u.in_tokens, u.out_tokens, u.cache_read_tokens, u.cache_write_tokens,
        p.price_in, p.price_out, p.price_cache_read, p.price_cache_write, e.platform_fee, e.seller_income,
        COALESCE((SELECT sum(r.seller_income) FROM settlement_entries r
            WHERE r.reverses_entry_id = e.id AND r.seller_id = e.seller_id AND r.type = $3), 0)::bigint,
        e.hold_flags, e.status, st.statement_no, e.release_at, e.released_at
      FROM dispute_items i
      JOIN usage_records u ON u.id = i.usage_record_id AND u.seller_id = $2
      JOIN settlement_entries e ON e.id = i.entry_id AND e.usage_record_id = u.id AND e.seller_id = $2
      LEFT JOIN listing_prices p ON p.id = u.price_id AND p.listing_id = u.listing_id
      LEFT JOIN statements st ON st.id = e.statement_id AND st.seller_id = $2
      WHERE i.dispute_id = $1`, d.ID, d.SellerID, enum.EntryReversal)
	if err != nil {
		return err
	}
	defer rows.Close()
	byRequest := make(map[string]*Item, len(out.Items))
	for i := range out.Items {
		byRequest[out.Items[i].RequestID] = &out.Items[i]
	}
	for rows.Next() {
		var rid string
		var uid int64
		var flags, status int16
		var t SellerTrade
		if err := rows.Scan(&rid, &uid, &t.Input, &t.Output, &t.CacheRead, &t.CacheWrite, &t.PriceIn, &t.PriceOut,
			&t.PriceRead, &t.PriceWrite, &t.Fee, &t.Income, &t.Reversals, &flags, &status,
			&t.StatementNo, &t.ReleaseAt, &t.ReleasedAt); err != nil {
			return err
		}
		t.UsageID = ids.Format(ids.UsageRecord, uid)
		t.Holds, t.Status = enum.HoldFlags(flags), enum.EntryStatus(status)
		if item := byRequest[rid]; item != nil {
			item.SellerTrade = &t
		}
	}
	return rows.Err()
}
