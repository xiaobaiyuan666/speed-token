package pricing

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// ResolveModel 把模型名或别名解析为目录里的 model_code；不在目录里返回 ErrModelNotFound。
func ResolveModel(ctx context.Context, q db.Querier, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrModelNotFound
	}
	var code string
	err := q.QueryRow(ctx, `SELECT model_code FROM models_catalog WHERE model_code = $1 OR $1 = ANY (aliases) LIMIT 1`, strings.ToLower(name)).Scan(&code)
	if db.IsNoRows(err) {
		return "", ErrModelNotFound
	}
	return code, err
}

type pricePair struct {
	In  int64 `json:"price_in_micros_per_m"`
	Out int64 `json:"price_out_micros_per_m"`
}

type fourPrices struct {
	In         int64 `json:"price_in_micros_per_m"`
	Out        int64 `json:"price_out_micros_per_m"`
	CacheRead  int64 `json:"price_cache_read_micros_per_m"`
	CacheWrite int64 `json:"price_cache_write_micros_per_m"`
}

// Hint 是上架第二步和改价页的定价提示（/hall/sell-hint）。
type Hint struct {
	ModelCode   string      `json:"model_code"`
	DisplayName string      `json:"display_name"`
	Vendor      string      `json:"vendor"`
	Origin      enum.Origin `json:"origin"`
	Listable    bool        `json:"listable"` // 模型启用（向量、重排须已登记验真基线）
	// BaselinePending：对话模型还没有验真基线，上架走「首个上架采集」（转人工审核）
	BaselinePending       bool       `json:"baseline_pending"`
	Ref                   fourPrices `json:"ref"`
	Cap                   pricePair  `json:"cap"`
	Floor                 pricePair  `json:"floor"`
	MarketMin             *pricePair `json:"market_min"` // 口径，排除本人挂牌；没有在售挂牌为 null
	MarketMinComposite    *int64     `json:"market_min_composite_micros_per_m"`
	Guide                 *pricePair `json:"guide"` // 平台指导价，成交样本不足为 null
	CompositeWeights      Weights    `json:"composite_weights"`
	SuspiciousDiscountPPM int64      `json:"suspicious_discount_ppm"` // 低于市场最低价该比例转人工、属高风险（4.3）
	FeeRatePPM            *int64     `json:"fee_rate_ppm"`            // 该卖家当前生效的服务费率（收入试算）
	DefaultRPM            int64      `json:"default_rpm"`
	DefaultTPM            int64      `json:"default_tpm"`
	PriceRaiseNoticeHours int64      `json:"price_raise_notice_hours"`
	PriceChangeDailyMax   int64      `json:"price_change_daily_max"`
	ComputedAt            time.Time  `json:"computed_at"`
	// Kind 是目录模型类型：embedding / rerank 只填输入价，输出价存 0、不校验
	Kind enum.ModelKind `json:"kind"`
}

// BuildHint 计算定价提示；sellerID 为当前卖家（市场最低价排除其挂牌、费率按其取）。
func BuildHint(ctx context.Context, q db.Querier, s *settings.Store, code string, sellerID int64, now time.Time) (*Hint, error) {
	m, err := LoadModel(ctx, q, code)
	if err != nil {
		return nil, err
	}
	b := m.Bounds()
	w := CompositeWeights(ctx, s)
	h := &Hint{
		ModelCode: m.Code, DisplayName: m.DisplayName, Vendor: m.Vendor, Origin: enum.Origin(m.Origin),
		Listable:         m.Status == enum.CatalogEnabled && ((m.Baseline != nil && *m.Baseline != "") || !m.EmbedLike()),
		BaselinePending:  m.Status == enum.CatalogEnabled && (m.Baseline == nil || *m.Baseline == "") && !m.EmbedLike(),
		Ref:              fourPrices{int64(m.Ref.In), int64(m.Ref.Out), int64(m.Ref.CacheRead), int64(m.Ref.CacheWrite)},
		Cap:              pricePair{int64(b.CapIn), int64(b.CapOut)},
		Floor:            pricePair{int64(b.FloorIn), int64(b.FloorOut)},
		CompositeWeights: w, ComputedAt: now, Kind: enum.ModelKind(max(m.Kind, enum.ModelChat)),
	}
	mm, err := MarketMinPrice(ctx, q, s, now, m.Code, sellerID)
	if err != nil {
		return nil, err
	}
	if mm != nil {
		h.MarketMin = &pricePair{int64(mm.In), int64(mm.Out)}
		c := int64(w.Composite(mm.In, mm.Out))
		h.MarketMinComposite = &c
	}
	if m.GuideIn != nil && m.GuideOut != nil {
		h.Guide = &pricePair{*m.GuideIn, *m.GuideOut}
	}
	if fr, err := FeeRateAt(ctx, q, sellerID, now); err == nil {
		v := int64(fr.RatePPM)
		h.FeeRatePPM = &v
	} else if !errors.Is(err, ErrNoPlatformRule) {
		return nil, err
	}
	if s != nil {
		h.SuspiciousDiscountPPM = settingInt(ctx, s, "suspicious_discount_ppm", 500_000)
		h.DefaultRPM = settingInt(ctx, s, settings.DefaultListingRPM, 60)
		h.DefaultTPM = settingInt(ctx, s, settings.DefaultListingTPM, 200_000)
		h.PriceRaiseNoticeHours = settingInt(ctx, s, settings.PriceRaiseNoticeHours, 72)
		h.PriceChangeDailyMax = settingInt(ctx, s, settings.PriceChangeDailyMax, 3)
	}
	return h, nil
}

func settingInt(ctx context.Context, s *settings.Store, key string, def int64) int64 {
	if s == nil {
		return def
	}
	v, err := s.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// GET /api/console/hall/sell-hint?model={code}
func sellHint(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := auth.UserID(r.Context())
		code, err := ResolveModel(r.Context(), d.DB, r.URL.Query().Get("model"))
		if errors.Is(err, ErrModelNotFound) {
			return httpx.NotFound("模型不在目录里")
		}
		if err != nil {
			return err
		}
		h, err := BuildHint(r.Context(), d.DB, d.Settings, code, uid, nowOf(d))
		if err != nil {
			return err
		}
		httpx.OK(w, h)
		return nil
	})
}

// RunGuidePrice 是 pricing.guide_price：平台指导价 = 该模型在售挂牌近 7 天的成交量加权均价（6.2），每日更新。
// 输入价按非缓存输入 token 加权、输出价按输出 token 加权，取整到 100 微元步长；只统计已计费的真实成交（不含探针），
// 样本（请求数）不足 market_min_samples 的模型不更新（界面显示缺省值）。经 catalog.SetGuidePrice 写回目录。
func RunGuidePrice(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	minN := settingInt(ctx, d.Settings, settings.MarketMinSamples, 50)
	rows, err := d.DB.Query(ctx, `
		SELECT u.model_code,
		       (round(sum(u.in_tokens::numeric * p.price_in) / NULLIF(sum(u.in_tokens), 0) / 100) * 100)::bigint,
		       (round(sum(u.out_tokens::numeric * p.price_out) / NULLIF(sum(u.out_tokens), 0) / 100) * 100)::bigint
		  FROM usage_records u JOIN listing_prices p ON p.id = u.price_id
		 WHERE u.request_time >= $1 AND u.request_time < $2 AND u.billing_state = $3 AND u.listing_id IS NOT NULL
		 GROUP BY u.model_code HAVING count(*) >= $4 AND sum(u.in_tokens) > 0 AND sum(u.out_tokens) > 0`,
		now.Add(-7*24*time.Hour), now, enum.BillingCharged, minN)
	if err != nil {
		return err
	}
	type g struct {
		code    string
		in, out int64
	}
	var gs []g
	for rows.Next() {
		var x g
		if err := rows.Scan(&x.code, &x.in, &x.out); err != nil {
			rows.Close()
			return err
		}
		gs = append(gs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range gs {
		in, out := money.UnitPrice(x.in), money.UnitPrice(x.out)
		if err := catalog.SetGuidePrice(ctx, d.DB, x.code, &in, &out); err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return err
		}
	}
	return nil
}

// RecomputeLowBalance 重算低余额阈值（16,384 × 在售挂牌最高输出价，经 catalog.RecalcLowBalanceThreshold）。modelCode 为空时重算全部模型。
func RecomputeLowBalance(ctx context.Context, q db.Querier, modelCode string, now time.Time) error {
	codes := []string{modelCode}
	if modelCode == "" {
		rows, err := q.Query(ctx, `SELECT model_code FROM models_catalog`)
		if err != nil {
			return err
		}
		codes = codes[:0]
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return err
			}
			codes = append(codes, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, c := range codes {
		if _, err := catalog.RecalcLowBalanceThreshold(ctx, q, c, now); err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return err
		}
	}
	return nil
}
