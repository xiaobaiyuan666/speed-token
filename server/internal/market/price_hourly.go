package market

// 「X 折」与实时价格页：
//
//	折扣 discount_tenths = 比价综合单价 ÷ 官方参考综合单价 × 100，向上取整（单位 0.1 折；32 = 3.2 折）。
//	  向上取整与「较官方价省 x%」向下取整同方向：显示的折扣不会比实际更优惠（明码标价，不夸大）。
//	  参考价任一项为 0（没有参考价）、不比官方便宜（向上取整后 ≥ 10 折）时为 null，前端不显示；最小 1（0.1 折）。
//	  前端另要求参考价有来源、采集日期与汇率依据，缺了不显示折扣、不划线。
//	表 market_price_hourly（迁移 20261130000301）：模型 × 北京时间整点，这一小时出现过的最低综合单价及那一对价格、当时的官方参考综合价。
//	  写：market.aggregate 每轮、RefreshModel（改价、上下架即时重算）后并进当小时行，综合单价更低才覆盖（参考价变了同步更新）；
//	  保留 90 天（market.price_hourly_cleanup 每天删一次）。
//	接口：GET /api/market/models/{code}/price-history?range=48h|7d（逐小时折扣与当前 / 平均 / 最低）、
//	  GET /api/market/pricing（实时价格页卡片：运营标「精选」的模型 + 按 24 小时成交量取前 pricing_featured_count 个）。

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

// PriceHourlyRetention 是 market_price_hourly 的保留期。
const PriceHourlyRetention = 90 * 24 * time.Hour

// PricingFeaturedDefault 是实时价格页按成交量取的模型数（系统设置 pricing_featured_count 缺失或不合法时）。
const PricingFeaturedDefault = 6

// PricingFeaturedMax 是 pricing_featured_count 的上限。
const PricingFeaturedMax = 24

// discountFromRef 由比价综合单价和官方参考综合单价算折扣（0.1 折）；不显示时返回 nil。
func discountFromRef(ref, cmp int64) *int64 {
	if ref <= 0 || cmp < 0 {
		return nil
	}
	v := (cmp*100 + ref - 1) / ref // 向上取整
	if v >= 100 {
		return nil
	}
	if v < 1 {
		v = 1
	}
	return &v
}

// DiscountTenths 按文件头口径算「X 折」（单位 0.1 折）：refIn / refOut 是官方参考价，cmpComposite 是比价综合单价。
func DiscountTenths(w Weights, refIn, refOut, cmpComposite int64) *int64 {
	if refIn <= 0 || refOut <= 0 {
		return nil
	}
	return discountFromRef(w.Composite(refIn, refOut), cmpComposite)
}

// bjHour 返回北京时间整点（北京时间没有夏令时，整点与 UTC 整点是同一时刻，这里按时区算以免误解）。
func bjHour(t time.Time) time.Time {
	bj := t.In(clock.Shanghai)
	return time.Date(bj.Year(), bj.Month(), bj.Day(), bj.Hour(), 0, 0, 0, clock.Shanghai).UTC()
}

// UpsertPriceHourly 把当前最低价并进当小时行（modelCode 为空表示全部模型）：综合单价更低才覆盖最低价，参考价变了同步更新。
func UpsertPriceHourly(ctx context.Context, q db.Querier, now time.Time, w Weights, modelCode string) error {
	_, err := q.Exec(ctx, `
		INSERT INTO market_price_hourly AS h (model_code, hour, min_composite, min_price_in, min_price_out, ref_composite, updated_at)
		SELECT s.model_code, $1, ($2::bigint * s.min_price_in + $3::bigint * s.min_price_out + ($2::bigint + $3::bigint) / 2) / ($2::bigint + $3::bigint),
		       s.min_price_in, s.min_price_out,
		       CASE WHEN mc.ref_price_in > 0 AND mc.ref_price_out > 0
		            THEN ($2::bigint * mc.ref_price_in + $3::bigint * mc.ref_price_out + ($2::bigint + $3::bigint) / 2) / ($2::bigint + $3::bigint) END,
		       $4
		  FROM market_model_stats s JOIN models_catalog mc ON mc.model_code = s.model_code
		 WHERE s.min_price_in IS NOT NULL AND s.min_price_out IS NOT NULL AND ($5 = '' OR s.model_code = $5)
		ON CONFLICT (model_code, hour) DO UPDATE SET
		       min_composite = CASE WHEN EXCLUDED.min_composite < h.min_composite THEN EXCLUDED.min_composite ELSE h.min_composite END,
		       min_price_in  = CASE WHEN EXCLUDED.min_composite < h.min_composite THEN EXCLUDED.min_price_in ELSE h.min_price_in END,
		       min_price_out = CASE WHEN EXCLUDED.min_composite < h.min_composite THEN EXCLUDED.min_price_out ELSE h.min_price_out END,
		       ref_composite = EXCLUDED.ref_composite, updated_at = EXCLUDED.updated_at
		 WHERE EXCLUDED.min_composite < h.min_composite OR EXCLUDED.ref_composite IS DISTINCT FROM h.ref_composite`,
		bjHour(now), w.In, w.Out, now, modelCode)
	return err
}

// PriceHourlyCleanup 是 market.price_hourly_cleanup：删除早于保留期（90 天）的小时行，返回删除行数。
func (a *Aggregator) PriceHourlyCleanup(ctx context.Context) (int64, error) {
	tag, err := a.Q.Exec(ctx, `DELETE FROM market_price_hourly WHERE hour < $1`, bjHour(a.now()).Add(-PriceHourlyRetention))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ---- 折扣走势 ----

// PricePoint 是折扣走势的一个小时。
type PricePoint struct {
	Hour         time.Time `json:"hour"`
	MinComposite int64     `json:"min_composite"` // 这一小时最低综合单价（微元 / 百万 token）
	RefComposite *int64    `json:"ref_composite"` // 官方参考综合价；没有参考价为 null
	// DiscountTenths 是这一小时的最低折扣（0.1 折）；没有参考价或不低于官方价为 null
	DiscountTenths *int64 `json:"discount_tenths"`
}

// PriceSummary 是折扣走势的汇总（单位 0.1 折；算不出或不低于官方价为 null）。
type PriceSummary struct {
	Current *int64 `json:"current"` // 当前在售最低价的折扣（实时，不取小时行）
	Avg     *int64 `json:"avg"`     // 区间内有数据的小时的平均（向上取整）
	Min     *int64 `json:"min"`     // 区间内最低
	Hours   int    `json:"hours"`   // 有数据且有参考价的小时数
}

// PriceHistory 是 GET /api/market/models/{code}/price-history 的响应。
type PriceHistory struct {
	ModelCode string       `json:"model_code"`
	Range     string       `json:"range"`
	From      time.Time    `json:"from"`
	To        time.Time    `json:"to"`
	Points    []PricePoint `json:"points"`
	Summary   PriceSummary `json:"summary"`
}

// historyRange 解析 range（48h / 7d），返回小时数。
func historyRange(rg string) (string, int, error) {
	switch rg {
	case "", "48h":
		return "48h", 48, nil
	case "7d":
		return "7d", 168, nil
	}
	return "", 0, httpx.BadRequest("时间范围只支持 48 小时或 7 天")
}

// summarize 汇总逐小时折扣（只计有参考价的小时；原始比例不封顶参与平均，结果不低于官方价才给值）。
func summarize(points []PricePoint) PriceSummary {
	var s PriceSummary
	var sum, n int64
	var lo int64 = -1
	for _, p := range points {
		if p.RefComposite == nil || *p.RefComposite <= 0 {
			continue
		}
		raw := (p.MinComposite*100 + *p.RefComposite - 1) / *p.RefComposite
		sum += raw
		n++
		if lo < 0 || raw < lo {
			lo = raw
		}
	}
	s.Hours = int(n)
	if n == 0 {
		return s
	}
	clip := func(v int64) *int64 {
		if v >= 100 {
			return nil
		}
		if v < 1 {
			v = 1
		}
		return &v
	}
	s.Avg = clip((sum + n - 1) / n)
	s.Min = clip(lo)
	return s
}

// LoadPriceHistory 读近 hours 小时（含当前小时）的逐小时最低价。
func LoadPriceHistory(ctx context.Context, q db.Querier, code string, now time.Time, hours int) ([]PricePoint, time.Time, time.Time, error) {
	to := bjHour(now)
	from := to.Add(-time.Duration(hours-1) * time.Hour)
	rows, err := q.Query(ctx, `SELECT hour, min_composite, ref_composite FROM market_price_hourly
		 WHERE model_code = $1 AND hour >= $2 AND hour <= $3 ORDER BY hour`, code, from, to)
	if err != nil {
		return nil, from, to, err
	}
	defer rows.Close()
	out := []PricePoint{}
	for rows.Next() {
		var p PricePoint
		if err := rows.Scan(&p.Hour, &p.MinComposite, &p.RefComposite); err != nil {
			return nil, from, to, err
		}
		p.Hour = p.Hour.UTC()
		if p.RefComposite != nil {
			p.DiscountTenths = discountFromRef(*p.RefComposite, p.MinComposite)
		}
		out = append(out, p)
	}
	return out, from, to, rows.Err()
}

func (h *handlers) priceHistory(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	m, err := publicModel(ctx, h.d.DB, r.PathValue("code"))
	if err != nil {
		return err
	}
	rg, hours, err := historyRange(r.URL.Query().Get("range"))
	if err != nil {
		return err
	}
	pts, from, to, err := LoadPriceHistory(ctx, h.d.DB, m.Code, h.now(), hours)
	if err != nil {
		return err
	}
	res := PriceHistory{ModelCode: m.Code, Range: rg, From: from, To: to, Points: pts, Summary: summarize(pts)}
	var in, out *int64
	if err := h.d.DB.QueryRow(ctx, `SELECT min_price_in, min_price_out FROM market_model_stats WHERE model_code = $1`, m.Code).Scan(&in, &out); err != nil && !db.IsNoRows(err) {
		return err
	}
	if in != nil && out != nil {
		wts := LoadWeights(ctx, h.d.Settings)
		res.Summary.Current = DiscountTenths(wts, int64(m.RefPriceIn), int64(m.RefPriceOut), wts.Composite(*in, *out))
	}
	w.Header().Set("Cache-Control", "public, max-age=60")
	httpx.OK(w, res)
	return nil
}

// ---- 实时价格页卡片 ----

// PricingCard 是实时价格页的一张模型卡（价格单位：微元 / 百万 token；前端折成元）。
type PricingCard struct {
	ModelCode             string          `json:"model_code"`
	DisplayName           string          `json:"display_name"`
	Vendor                string          `json:"vendor"`
	ContextLength         *int32          `json:"context_length"`
	Kind                  *enum.ModelKind `json:"kind"`
	Featured              bool            `json:"featured"` // 运营标为精选
	DiscountTenths        *int64          `json:"discount_tenths"`
	RefPriceInMicrosPerM  int64           `json:"ref_price_in_micros_per_m"`
	RefPriceOutMicrosPerM int64           `json:"ref_price_out_micros_per_m"`
	MinPriceInMicrosPerM  int64           `json:"min_price_in_micros_per_m"`
	MinPriceOutMicrosPerM int64           `json:"min_price_out_micros_per_m"`
	Volume24hTokens       int64           `json:"volume_24h_tokens"`
	// 划线参考价的依据（来源、采集日期、汇率口径），前端缺任一项不划线、不显示折扣
	RefCurrency string  `json:"ref_currency"`
	RefFxRate   *string `json:"ref_fx_rate"`
	RefSource   *string `json:"ref_source"`
	RefDate     *string `json:"ref_date"`
}

// Pricing 是 GET /api/market/pricing 的响应。
type Pricing struct {
	ComputedAt time.Time     `json:"computed_at"`
	Weights    Weights       `json:"composite_weights"`
	Items      []PricingCard `json:"items"`
}

// FeaturedCount 读系统设置 pricing_featured_count（1～24，默认 6）。
func (h *handlers) featuredCount(ctx context.Context) int {
	if h.d.Settings == nil {
		return PricingFeaturedDefault
	}
	n, err := h.d.Settings.Int64(ctx, settings.PricingFeaturedCount)
	if err != nil || n < 1 || n > PricingFeaturedMax {
		return PricingFeaturedDefault
	}
	return int(n)
}

// LoadPricing 读实时价格页卡片：启用、有在售最低价、有官方参考价的模型；运营标「精选」的在前，
// 其余按 24 小时成交量降序取前 topN 个（同量按模型名）。
func LoadPricing(ctx context.Context, q db.Querier, w Weights, topN int) (*Pricing, error) {
	rows, err := q.Query(ctx, `
		SELECT mc.model_code, mc.display_name, mc.vendor, mc.context_length, mc.kind, mc.featured,
		       mc.ref_price_in, mc.ref_price_out, s.min_price_in, s.min_price_out, s.volume_24h_tokens, s.computed_at,
		       mc.ref_currency, mc.ref_fx_rate::text, mc.ref_source, to_char(mc.ref_date, 'YYYY-MM-DD')
		  FROM market_model_stats s
		  JOIN models_catalog mc ON mc.model_code = s.model_code
		 WHERE mc.status = $1 AND s.listing_count > 0 AND s.min_price_in IS NOT NULL AND s.min_price_out IS NOT NULL
		   AND mc.ref_price_in > 0 AND mc.ref_price_out > 0
		 ORDER BY mc.featured DESC, s.volume_24h_tokens DESC, mc.model_code`, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &Pricing{Weights: w, Items: []PricingCard{}}
	others := 0
	for rows.Next() {
		var c PricingCard
		var kind int16
		var computed time.Time
		if err := rows.Scan(&c.ModelCode, &c.DisplayName, &c.Vendor, &c.ContextLength, &kind, &c.Featured,
			&c.RefPriceInMicrosPerM, &c.RefPriceOutMicrosPerM, &c.MinPriceInMicrosPerM, &c.MinPriceOutMicrosPerM, &c.Volume24hTokens, &computed,
			&c.RefCurrency, &c.RefFxRate, &c.RefSource, &c.RefDate); err != nil {
			return nil, err
		}
		if computed.After(p.ComputedAt) {
			p.ComputedAt = computed
		}
		if !c.Featured {
			if others >= topN {
				continue
			}
			others++
		}
		if k := enum.ModelKind(kind); k.Valid() {
			c.Kind = &k
		}
		c.RefFxRate = trimFxText(c.RefFxRate)
		c.DiscountTenths = DiscountTenths(w, c.RefPriceInMicrosPerM, c.RefPriceOutMicrosPerM, w.Composite(c.MinPriceInMicrosPerM, c.MinPriceOutMicrosPerM))
		p.Items = append(p.Items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 精选在前；同为精选或同为非精选时按成交量（查询已排好，这里稳定排序只为保证精选在前）
	slices.SortStableFunc(p.Items, func(a, b PricingCard) int {
		if a.Featured == b.Featured {
			return 0
		}
		if a.Featured {
			return -1
		}
		return 1
	})
	return p, nil
}

// trimFxText 把 NUMERIC(12,6) 的 "7.200000" 显示成 "7.2"（与目录接口同口径）。
func trimFxText(s *string) *string {
	if s == nil || !strings.Contains(*s, ".") {
		return s
	}
	v := strings.TrimRight(strings.TrimRight(*s, "0"), ".")
	return &v
}

func (h *handlers) pricing(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	key := h.cache.pricingKey()
	body, hit := h.cache.get(ctx, key)
	if !hit || !json.Valid(body) {
		p, err := LoadPricing(ctx, h.d.DB, LoadWeights(ctx, h.d.Settings), h.featuredCount(ctx))
		if err != nil {
			return err
		}
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		body = b
		h.cache.set(ctx, key, body, TickerTTL)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(body)
	return nil
}
