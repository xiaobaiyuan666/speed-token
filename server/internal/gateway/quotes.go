package gateway

import (
	"context"
	"strings"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// quoted 只复制本次要选路的挂牌（含已配置的备用模型），不改各请求共享的目录快照。
// 模型列表和路由设置页不传 codes，检查全部模型。每次批量查价一次，重选时沿用
// 请求开始时的单价，与计量入账 pricing.PriceHistory.At 使用相同的左闭右开区间。
func (sn *snapshot) quoted(ctx context.Context, q db.Querier, at time.Time, codes ...string) (*snapshot, error) {
	out := *sn
	out.byModel = make(map[string][]*Listing, len(codes))
	out.byID = make(map[int64]*Listing)
	out.byShort = make(map[string]*Listing)
	var ids []int64
	add := func(code string) {
		ls := sn.byModel[code]
		if len(ls) == 0 || out.byModel[code] != nil {
			return
		}
		quoted := make([]*Listing, 0, len(ls))
		local := make([]Listing, len(ls))
		for i, l := range ls {
			local[i] = *l
			row := &local[i]
			// 没有任何生效价时保持不可用，不能当成零元，也不能把整组交给引擎选路。
			row.Blocked = true
			quoted = append(quoted, row)
			out.byID[l.ID] = row
			out.byShort[l.ShortCode] = row
			if !l.Blocked {
				ids = append(ids, l.ID)
			}
		}
		out.byModel[code] = quoted
	}
	if len(codes) == 0 {
		for code := range sn.byModel {
			add(code)
		}
	} else {
		for _, code := range codes {
			add(code)
		}
	}
	if len(ids) == 0 {
		return &out, nil
	}
	// listing_prices_no_overlap 保证每个挂牌此时最多命中一个未作废版本。
	rows, err := q.Query(ctx, `SELECT listing_id, id, price_in, price_out, price_cache_read, price_cache_write
        FROM listing_prices WHERE listing_id=ANY($1::bigint[]) AND canceled_at IS NULL
          AND tstzrange(effective_from,effective_to,'[)') @> $2::timestamptz`, ids, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, pid, in, outPrice, cr, cw int64
		if err := rows.Scan(&id, &pid, &in, &outPrice, &cr, &cw); err != nil {
			return nil, err
		}
		l := out.byID[id]
		l.PriceID, l.PriceIn, l.PriceOut, l.PriceCR, l.PriceCW = pid, in, outPrice, cr, cw
		l.Blocked = false
	}
	return &out, rows.Err()
}

// 备用模型仅在非指定挂牌的请求中生效。报价错误不能回退到缓存价。
func (x *exchange) prepareQuotes() *apiErr {
	codes := []string{x.model.Code}
	if rt := x.c.Routes[x.model.Code]; rt != nil && x.pinned == nil {
		codes = append(codes, rt.FallbackModels...)
	}
	priced, err := x.sn.quoted(x.ctx, x.g.db, x.start, codes...)
	if err != nil {
		x.g.log.Error("gateway: quote lookup failed", "err", err)
		return errUnavailable
	}
	x.sn = priced
	if x.pinned != nil {
		x.pinned = priced.byID[x.pinned.ID]
	}
	return nil
}

// checkExpectedPrice 只允许精确指定一份报价。禁止在报价保护开启时自动换线。
// 版本仅用于比对，价格始终由服务端决定。
func (x *exchange) checkExpectedPrice() *apiErr {
	values := x.r.Header.Values("X-ST-Expected-Price")
	if len(values) == 0 {
		return nil
	}
	if x.pinned == nil || x.fallbackSmart {
		return newErr(httpx.CodeInvalidRequest, "核对价格版本时请指定模型名@挂牌短码并关闭自动换线")
	}
	id, err := ids.Parse(ids.ListingPrice, strings.TrimSpace(values[0]))
	if len(values) != 1 || err != nil || id <= 0 {
		return newErr(httpx.CodeInvalidRequest, "请只传一个有效的 X-ST-Expected-Price 价格版本")
	}
	if id != x.pinned.PriceID {
		return newErr(httpx.CodeQuoteChanged, "所选报价已变化或失效，本次未转发。请刷新报价并确认后重试。")
	}
	return nil
}
