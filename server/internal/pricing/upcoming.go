package pricing

import (
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 涨价预告：
//   GET /api/market/price-changes?model=<model_code>&page=&page_size=（游客可看）
// 列出在售、暂停中的挂牌已排好、尚未生效、未作废的涨价（listing_prices.change_kind = 2、effective_from > now），
// 按生效时间先后；模型详情页（带 model）与 /price-changes 页（不带）共用。只给挂牌短码、模型、新旧四项单价与生效时间，
// 不给卖家身份（与报价表口径一致，卖家信息看可信报告）。

// PriceSet 是一组单价（微元 / 百万 token）；不支持缓存的缓存价为 null。
type PriceSet struct {
	In         int64  `json:"price_in_micros_per_m"`
	Out        int64  `json:"price_out_micros_per_m"`
	CacheRead  *int64 `json:"price_cache_read_micros_per_m"`
	CacheWrite *int64 `json:"price_cache_write_micros_per_m"`
}

// UpcomingRaise 是一条即将生效的涨价。
type UpcomingRaise struct {
	ShortCode     string    `json:"short_code"`
	ModelCode     string    `json:"model_code"`
	ModelName     string    `json:"model_name"`
	Vendor        string    `json:"vendor"`
	SelfOperated  bool      `json:"self_operated"` // 平台自营（采购挂牌）
	Current       PriceSet  `json:"current"`
	Next          PriceSet  `json:"next"`
	EffectiveFrom time.Time `json:"effective_from"`
	AnnouncedAt   time.Time `json:"announced_at"`
}

func priceSet(in, out, cr, cw int64, cache bool) PriceSet {
	p := PriceSet{In: in, Out: out}
	if cache {
		p.CacheRead, p.CacheWrite = &cr, &cw
	}
	return p
}

func upcomingRaises(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		pg, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		model := strings.TrimSpace(r.URL.Query().Get("model"))
		if len(model) > 200 {
			return httpx.BadRequest("model 过长")
		}
		now := nowOf(d)
		ctx := r.Context()
		const from = `
		  FROM listing_prices p
		  JOIN listings l ON l.id = p.listing_id
		  JOIN models_catalog mc ON mc.model_code = l.model_code
		  JOIN listing_prices c ON c.id = l.current_price_id
		 WHERE p.canceled_at IS NULL AND p.change_kind = $1 AND p.effective_from > $2
		   AND l.status IN ($3, $4) AND mc.status = $5 AND ($6 = '' OR l.model_code = $6)`
		args := []any{ChangeIncrease, now, enum.ListingListed, enum.ListingPaused, enum.CatalogEnabled, model}
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
			return err
		}
		rows, err := d.DB.Query(ctx, `SELECT l.short_code, l.model_code, mc.display_name, mc.vendor, l.po_item_id IS NOT NULL,
			c.price_in, c.price_out, c.price_cache_read, c.price_cache_write, c.cache_supported,
			p.price_in, p.price_out, p.price_cache_read, p.price_cache_write, p.cache_supported, p.effective_from, p.created_at`+from+`
			ORDER BY p.effective_from, l.short_code LIMIT $7 OFFSET $8`, append(args, pg.PageSize, pg.Offset())...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var items []UpcomingRaise
		for rows.Next() {
			var x UpcomingRaise
			var ci, co, ccr, ccw, ni, no, ncr, ncw int64
			var cc, nc bool
			if err := rows.Scan(&x.ShortCode, &x.ModelCode, &x.ModelName, &x.Vendor, &x.SelfOperated,
				&ci, &co, &ccr, &ccw, &cc, &ni, &no, &ncr, &ncw, &nc, &x.EffectiveFrom, &x.AnnouncedAt); err != nil {
				return err
			}
			x.Current, x.Next = priceSet(ci, co, ccr, ccw, cc), priceSet(ni, no, ncr, ncw, nc)
			items = append(items, x)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "public, max-age=30")
		httpx.OK(w, httpx.NewList(items, total, pg))
		return nil
	})
}
