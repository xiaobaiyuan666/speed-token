package pricing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 改价种类（listing_prices.change_kind）：每日改价次数只数 1、2。
const (
	ChangeDraft    int16 = 0 // 草稿定价（第二步、重新编辑）
	ChangeDecrease int16 = 1 // 降价：下一个整分钟生效
	ChangeIncrease int16 = 2 // 涨价（含有升有降）：price_raise_notice_hours 后生效
)

// Model 是定价用到的模型目录字段（只读 catalog 的 models_catalog）。
type Model struct {
	Code          string
	DisplayName   string
	Vendor        string
	Origin        int16
	Status        int16
	Ref           money.Prices
	CapRatio      money.PPM
	FloorRatio    money.PPM
	GuideIn       *int64
	GuideOut      *int64
	Baseline      *string
	MaxOutput     *int
	ContextLength *int
	Capabilities  map[string]any
	Kind          int16 // enum.ModelChat / ModelEmbedding / ModelRerank
}

// EmbedLike 表示向量或重排模型：只按输入价计费，输出价存 0、不校验。
func (m *Model) EmbedLike() bool { return m.Kind == enum.ModelEmbedding || m.Kind == enum.ModelRerank }

// ErrModelNotFound 表示目录里没有该模型（含别名）。
var ErrModelNotFound = errors.New("pricing: 模型不在目录里")

// LoadModel 读模型目录的一行（code 为 model_code；别名不在这里解析）。
func LoadModel(ctx context.Context, q db.Querier, code string) (*Model, error) {
	var m Model
	var in, out, cr, cw, capR, floorR int64
	err := q.QueryRow(ctx, `
		SELECT model_code, display_name, vendor, origin, status, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
		       cap_ratio_ppm, floor_ratio_ppm, guide_price_in, guide_price_out, baseline_version, max_output_tokens, context_length, capabilities, kind
		  FROM models_catalog WHERE model_code = $1`, code).Scan(
		&m.Code, &m.DisplayName, &m.Vendor, &m.Origin, &m.Status, &in, &out, &cr, &cw, &capR, &floorR,
		&m.GuideIn, &m.GuideOut, &m.Baseline, &m.MaxOutput, &m.ContextLength, &m.Capabilities, &m.Kind)
	if db.IsNoRows(err) {
		return nil, ErrModelNotFound
	}
	if err != nil {
		return nil, err
	}
	m.Ref = money.Prices{In: money.UnitPrice(in), Out: money.UnitPrice(out), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}
	m.CapRatio, m.FloorRatio = money.PPM(capR), money.PPM(floorR)
	return &m, nil
}

// Bounds 是一个模型的限价区间：上限 = 参考价 × cap_ratio，下限 = 参考价 × floor_ratio。
type Bounds struct {
	CapIn, CapOut     money.UnitPrice
	FloorIn, FloorOut money.UnitPrice
}

// Bounds 计算限价区间。
func (m *Model) Bounds() Bounds {
	f := func(p money.UnitPrice, r money.PPM) money.UnitPrice {
		v, err := money.MulPricePPM(p, r)
		if err != nil {
			return p
		}
		return v
	}
	return Bounds{CapIn: f(m.Ref.In, m.CapRatio), CapOut: f(m.Ref.Out, m.CapRatio),
		FloorIn: f(m.Ref.In, m.FloorRatio), FloorOut: f(m.Ref.Out, m.FloorRatio)}
}

// PriceInput 是卖家提交的四项单价（微元 / 百万 token）。缓存价缺省等于输入价；不支持缓存时两项都存成输入价。
type PriceInput struct {
	In             int64  `json:"price_in_micros_per_m"`
	Out            int64  `json:"price_out_micros_per_m"`
	CacheRead      *int64 `json:"price_cache_read_micros_per_m"`
	CacheWrite     *int64 `json:"price_cache_write_micros_per_m"`
	CacheSupported *bool  `json:"cache_supported"`
}

// Checked 是校验通过的价格。
type Checked struct {
	Prices         money.Prices
	CacheSupported bool
	BelowFloor     bool // 低于限价下限：可以提交，但不适用免审，进入低价观察期（4.3、6.2）
}

// Validate 校验四项单价：输入、输出必填且不为 0，100 微元步长（最多 4 位小数），不得高于限价上限；
// 缓存价不校验上下限（不校验 price_cache_write ≤ price_in）。
func Validate(m *Model, in PriceInput) (Checked, error) {
	var c Checked
	step := int64(money.MinPriceStep)
	chk := func(name string, v int64) error {
		if v < 0 {
			return httpx.BadRequest(name + "不能为负")
		}
		if v%step != 0 {
			return httpx.BadRequest(name + "最多 4 位小数（100 微元 / 百万 token 的整数倍）")
		}
		if v > 1_000_000_000_000 {
			return httpx.BadRequest(name + "过大")
		}
		return nil
	}
	if m.EmbedLike() {
		// 向量、重排只计输入 token，四项单价里只用输入价；输出价存 0，缓存价随输入价（不会被用到）
		if in.In <= 0 {
			return c, httpx.BadRequest("输入价必填且不能为 0")
		}
		if err := chk("输入价", in.In); err != nil {
			return c, err
		}
		c.CacheSupported = false
		c.Prices = money.Prices{In: money.UnitPrice(in.In), CacheRead: money.UnitPrice(in.In), CacheWrite: money.UnitPrice(in.In)}
		b := m.Bounds()
		if c.Prices.In > b.CapIn {
			return c, httpx.BadRequest(fmt.Sprintf("挂牌价不得高于限价上限（输入 %s 元 / 百万 token）", money.FormatUnitPrice(b.CapIn)))
		}
		c.BelowFloor = c.Prices.In < b.FloorIn
		return c, nil
	}
	if in.In <= 0 || in.Out <= 0 {
		return c, httpx.BadRequest("输入价、输出价必填且不能为 0")
	}
	if err := chk("输入价", in.In); err != nil {
		return c, err
	}
	if err := chk("输出价", in.Out); err != nil {
		return c, err
	}
	c.CacheSupported = in.CacheSupported == nil || *in.CacheSupported
	c.Prices = money.Prices{In: money.UnitPrice(in.In), Out: money.UnitPrice(in.Out), CacheRead: money.UnitPrice(in.In), CacheWrite: money.UnitPrice(in.In)}
	if c.CacheSupported {
		if in.CacheRead != nil {
			if err := chk("缓存读取价", *in.CacheRead); err != nil {
				return c, err
			}
			c.Prices.CacheRead = money.UnitPrice(*in.CacheRead)
		}
		if in.CacheWrite != nil {
			if err := chk("缓存写入价", *in.CacheWrite); err != nil {
				return c, err
			}
			c.Prices.CacheWrite = money.UnitPrice(*in.CacheWrite)
		}
	}
	b := m.Bounds()
	if c.Prices.In > b.CapIn || c.Prices.Out > b.CapOut {
		return c, httpx.BadRequest(fmt.Sprintf("挂牌价不得高于限价上限（输入 %s、输出 %s 元 / 百万 token）",
			money.FormatUnitPrice(b.CapIn), money.FormatUnitPrice(b.CapOut)))
	}
	c.BelowFloor = c.Prices.In < b.FloorIn || c.Prices.Out < b.FloorOut
	return c, nil
}

// Version 是一个价格版本。
type Version struct {
	ID             int64
	ListingID      int64
	Prices         money.Prices
	CacheSupported bool
	EffectiveFrom  time.Time
	EffectiveTo    *time.Time
	CanceledAt     *time.Time
	ChangeKind     int16
	CreatedBy      *int64
	CreatedAt      time.Time
}

const versionCols = `id, listing_id, price_in, price_out, price_cache_read, price_cache_write, cache_supported,
	effective_from, effective_to, canceled_at, change_kind, created_by, created_at`

func scanVersion(row interface{ Scan(...any) error }) (*Version, error) {
	var v Version
	var in, out, cr, cw int64
	if err := row.Scan(&v.ID, &v.ListingID, &in, &out, &cr, &cw, &v.CacheSupported, &v.EffectiveFrom, &v.EffectiveTo,
		&v.CanceledAt, &v.ChangeKind, &v.CreatedBy, &v.CreatedAt); err != nil {
		return nil, err
	}
	v.Prices = money.Prices{In: money.UnitPrice(in), Out: money.UnitPrice(out), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}
	return &v, nil
}

// ErrNoPrice 表示该时刻没有生效的价格版本。
var ErrNoPrice = errors.New("pricing: 没有生效的价格版本")

// PriceAt 返回 listing 在 t 时刻生效的价格版本（[effective_from, effective_to)，作废的不算）。
// 网关、计费按请求开始时刻取价用它。
func PriceAt(ctx context.Context, q db.Querier, listingID int64, t time.Time) (*Version, error) {
	v, err := scanVersion(q.QueryRow(ctx, `SELECT `+versionCols+` FROM listing_prices
		WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)
		ORDER BY effective_from DESC LIMIT 1`, listingID, t))
	if db.IsNoRows(err) {
		return nil, ErrNoPrice
	}
	return v, err
}

// GetVersion 按 ID 读价格版本。
func GetVersion(ctx context.Context, q db.Querier, id int64) (*Version, error) {
	v, err := scanVersion(q.QueryRow(ctx, `SELECT `+versionCols+` FROM listing_prices WHERE id = $1`, id))
	if db.IsNoRows(err) {
		return nil, ErrNoPrice
	}
	return v, err
}

// Scheduled 返回尚未生效、未作废的价格版本（改价预告）。
func Scheduled(ctx context.Context, q db.Querier, listingID int64, now time.Time) (*Version, error) {
	v, err := scanVersion(q.QueryRow(ctx, `SELECT `+versionCols+` FROM listing_prices
		WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2 ORDER BY effective_from LIMIT 1`, listingID, now))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return v, err
}

// SetDraftPrice 给未上架的 listing 定价（第二步、重新编辑）：截止当前版本、插入从 now 起生效的新版本，并立即设为 current_price_id。
// 草稿价从未用于计价，所以不走改价规则；仍然只追加（旧版本只写 effective_to）。tx 必须已锁住 listing 行。
func SetDraftPrice(ctx context.Context, tx db.Querier, listingID int64, c Checked, now time.Time, createdBy int64) (int64, error) {
	from := now
	var lastFrom *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(effective_from) FROM listing_prices WHERE listing_id = $1 AND canceled_at IS NULL`, listingID).Scan(&lastFrom); err != nil {
		return 0, err
	}
	if lastFrom != nil && !from.After(*lastFrom) {
		from = lastFrom.Add(time.Millisecond)
	}
	// 尚未生效的版本作废（草稿不应有，防御）
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET canceled_at = $2 WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from >= $3`,
		listingID, now, from); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_prices SET effective_to = $2
		WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from < $2 AND (effective_to IS NULL OR effective_to > $2)`, listingID, from); err != nil {
		return 0, err
	}
	id, err := insertVersion(ctx, tx, listingID, c, from, nil, ChangeDraft, createdBy)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE listings SET current_price_id = $2 WHERE id = $1`, listingID, id); err != nil {
		return 0, err
	}
	return id, nil
}

func insertVersion(ctx context.Context, q db.Querier, listingID int64, c Checked, from time.Time, to *time.Time, kind int16, createdBy int64) (int64, error) {
	id := newID()
	var cb any
	if createdBy != 0 {
		cb = createdBy
	}
	_, err := q.Exec(ctx, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write,
		cache_supported, effective_from, effective_to, change_kind, created_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, listingID, int64(c.Prices.In), int64(c.Prices.Out), int64(c.Prices.CacheRead), int64(c.Prices.CacheWrite),
		c.CacheSupported, from, to, kind, cb)
	return id, err
}

// Weights 是综合单价的权重（(3 × 输入价 + 输出价) ÷ 4，比例为示意，系统设置 composite_price_weights）。
type Weights struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// CompositeWeights 读综合单价权重；读不到时用 3:1。
func CompositeWeights(ctx context.Context, s *settings.Store) Weights {
	w := Weights{In: 3, Out: 1}
	if s != nil {
		var got Weights
		if err := s.Get(ctx, settings.CompositePriceWeights, &got); err == nil && got.In >= 0 && got.Out >= 0 && got.In+got.Out > 0 {
			w = got
		}
	}
	return w
}

// Composite 返回综合单价（微元 / 百万 token，向下取整，只用于展示和比较）。
func (w Weights) Composite(in, out money.UnitPrice) money.UnitPrice {
	return money.UnitPrice((w.In*int64(in) + w.Out*int64(out)) / (w.In + w.Out))
}

// compositeSQL 是 SQL 里的综合单价分子（比较大小时不必除）。
func (w Weights) sql(alias string) string {
	return fmt.Sprintf("(%d * %s.price_in + %d * %s.price_out)", w.In, alias, w.Out, alias)
}

// MarketMin 是「市场最低价」：在售（LISTED）、验真状态正常（verified）且纯净计费（seller）的挂牌中综合单价最低的那一个挂牌的一对价格。
type MarketMin struct {
	ListingID int64
	SellerID  int64
	In, Out   money.UnitPrice
}

// MarketMinPrice 计算市场最低价（与行情表同一口径，经 market.MarketMin）；excludeSeller ≠ 0 时排除该卖家的挂牌
// （上架第二步、改价页的提示口径）。没有在售挂牌返回 nil。
func MarketMinPrice(ctx context.Context, q db.Querier, st *settings.Store, now time.Time, modelCode string, excludeSeller int64) (*MarketMin, error) {
	in, out, lid, ok, err := market.MarketMin(ctx, q, st, now, modelCode, excludeSeller)
	if err != nil || !ok {
		return nil, err
	}
	return &MarketMin{ListingID: lid, In: money.UnitPrice(in), Out: money.UnitPrice(out)}, nil
}

// PriceRank 返回 listing 在同模型报价表（在售、验真正常，含本人）里按综合单价的名次（从 1 开始）与总数；不在报价表里时 rank 为 0。
// 与最低价同口径：只和纯净计费（seller）挂牌比，listing 本身是 buyer 挂牌时也算进去（给它一个名次）。
func PriceRank(ctx context.Context, q db.Querier, w Weights, listingID int64) (rank, total int, err error) {
	err = q.QueryRow(ctx, `
		WITH me AS (SELECT model_code FROM listings WHERE id = $1),
		     board AS (
		       SELECT l.id, row_number() OVER (ORDER BY `+w.sql("p")+`, p.price_in, l.id) AS rn
		         FROM listings l JOIN listing_prices p ON p.id = l.current_price_id, me
		        WHERE l.model_code = me.model_code AND l.status = $2 AND l.verify_status = $3 AND (l.overhead_bearer = $4 OR l.id = $1))
		SELECT COALESCE((SELECT rn FROM board WHERE id = $1), 0)::int, (SELECT count(*) FROM board)::int`,
		listingID, enum.ListingListed, enum.VerifyVerified, enum.OverheadSeller).Scan(&rank, &total)
	return rank, total, err
}
