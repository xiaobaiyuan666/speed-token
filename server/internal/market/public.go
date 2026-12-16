package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
)

// PrivacyNoticeRelay 是「中转」来源挂牌的隐私披露代码（disclosure_versions.code）。
const PrivacyNoticeRelay = "relay_privacy"

// 质量档位（近 1 小时窗口，降权系数：成功率 ≥ 95% 正常，80%–95% 降权，< 80% 兜底层；route_tier = 2 即兜底层）。
const (
	TierNormal       = "normal"
	TierDegraded     = "degraded"
	TierFallback     = "fallback"
	normalSuccessPPM = 950_000
)

// QualityTier 按近 1 小时成功率与路由层级给出质量档位；样本不足时只看路由层级。
func QualityTier(routeTier int16, success1h *int32, sample1h int32, minSamples int64) string {
	if routeTier == enum.TierFallback {
		return TierFallback
	}
	if success1h != nil && int64(sample1h) >= minSamples && sample1h > 0 {
		switch {
		case *success1h < 800_000:
			return TierFallback
		case *success1h < normalSuccessPPM:
			return TierDegraded
		}
	}
	return TierNormal
}

// gate 按样本门槛返回质量值（样本不足给 nil，前端显示「—」，不显示 100%）。
func gate(v *int32, sample int32, minSamples int64) *int32 {
	if v == nil || int64(sample) < minSamples || sample <= 0 {
		return nil
	}
	return v
}

type handlers struct {
	d     *app.Deps
	cache *Cache
	agg   *Aggregator
	sf    singleflight.Group // 合并同一进程内并发的趋势查询
}

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now()
	}
	return time.Now().UTC()
}

// ---- 行情表 ----

// TickerRow 是行情表的一行。
type TickerRow struct {
	ModelCode             string      `json:"model_code"`
	DisplayName           string      `json:"display_name"`
	Vendor                string      `json:"vendor"`
	Origin                enum.Origin `json:"origin"`
	MinPriceInMicrosPerM  *int64      `json:"min_price_in_micros_per_m"`
	MinPriceOutMicrosPerM *int64      `json:"min_price_out_micros_per_m"`
	MinPriceListing       *string     `json:"min_price_listing"` // 最低价挂牌的短码
	RefPriceInMicrosPerM  int64       `json:"ref_price_in_micros_per_m"`
	RefPriceOutMicrosPerM int64       `json:"ref_price_out_micros_per_m"`
	ListingCount          int32       `json:"listing_count"`
	SellerCount           *int32      `json:"seller_count,omitempty"` // 同一卖家多条在售报价只算一家。汇总与实时挂牌不同步时省略。
	OfficialCount         int32       `json:"official_count"`
	RelayCount            int32       `json:"relay_count"`
	SuccessRate24hPPM     *int32      `json:"success_rate_24h_ppm"`
	TTFTP5024hMS          *int32      `json:"ttft_p50_24h_ms"`
	Volume24hTokens       int64       `json:"volume_24h_tokens"`
	SampleN24h            int32       `json:"sample_n_24h"`
	// 上下文长度（token，目录 models_catalog.context_length；未填为 null）。模型列表简洁视图显示（买家端简洁化 4.1）。
	// 管理端行情视图（AdminModel）嵌入本结构，同样读这一列（补）。
	ContextLength *int32 `json:"context_length"`
	// SelfOperated：有在售的平台自营挂牌（赠送余额 / 新用户体验额度只能用于自营，模型列表与快速开始页标「可用体验额度」）
	SelfOperated bool `json:"self_operated"`
	// ResponsesNative：有在售挂牌原生支持 /v1/responses（与网关直通同一判断：卖家声明、官方直连 OpenAI 或验真实测支持）。
	// Codex 等 Responses 客户端带自定义工具时只能直通原生挂牌，CC Switch 导入 Codex 时优先选这类模型。
	ResponsesNative bool `json:"responses_native"`
	// 「较官方价省 x%」：最低价那一对价格的综合单价对比官方参考价综合单价（ppm，向下取整）；没有参考价、不便宜或不到 1% 为 null
	SaveVsRefPPM *int64 `json:"save_vs_ref_ppm"`
	// 「X 折」（0.1 折，向上取整）：同一对价格的综合单价 ÷ 官方参考价综合单价；没有参考价或不低于官方价为 null（price_hourly.go）
	DiscountTenths *int64 `json:"discount_tenths"`
	// 模型列表市场视图「缓存价」：最低价挂牌当前价格版本的缓存读取价（不支持缓存为 null）；官方缓存读取价（没有为 0）
	MinPriceCacheReadMicrosPerM *int64 `json:"min_price_cache_read_micros_per_m"`
	RefPriceCacheReadMicrosPerM int64  `json:"ref_price_cache_read_micros_per_m"`
	// 「输出速度」：近 24 小时全部在售挂牌合计的输出吞吐（token/s × 1000，口径同报价表 out_tps_24h_milli）；样本不足为 null
	OutTPS24hMilli *int64 `json:"out_tps_24h_milli"`
	TputN24h       int32  `json:"tput_n_24h"`
	// 近 7 天每日最低综合单价（旧 → 新 7 个值，微元 / 百万 token；那天没有在售为 null）。只在 /api/market/ticker 填，管理端行情视图为 null。
	MinPrice7d []*int64 `json:"min_price_7d"`
	// 模型类型（chat / embedding / rerank）。只在 /api/market/ticker 填（管理端行情视图不填、不输出）：
	// 向量 / 重排模型没有输出价，前台输出价列显示「—」并打类型标签。
	Kind *enum.ModelKind `json:"kind,omitempty"`
	// （明码标价规定第 16、17、19 条）：划线「官方参考价」旁要标来源、采集日期、汇率口径；取不到的不显示划线价。
	// 备案号 / 上线编号（网信办 2026-01-09 公告：公示所用模型的名称和备案号或上线编号），没有的前台标出来。
	// 只在 /api/market/ticker 填（管理端行情视图不填、不输出）。
	RefCurrency string  `json:"ref_currency,omitempty"`
	RefFxRate   *string `json:"ref_fx_rate,omitempty"`
	RefSource   *string `json:"ref_source,omitempty"`
	RefDate     *string `json:"ref_date,omitempty"`
	FilingNo    *string `json:"filing_no,omitempty"`
	// 近 24 小时验真探测的成功率与首字延迟（买家样本不足时前台用它补位，单独标注；probe_stats.go）。只在 /api/market/ticker 填。
	ProbeStats
}

// applySavings 按比例给行情表各行算「较官方价省」。
func (t *Ticker) applySavings(w Weights) {
	for i := range t.Items {
		r := &t.Items[i]
		r.SaveVsRefPPM, r.DiscountTenths = nil, nil
		if r.MinPriceInMicrosPerM != nil && r.MinPriceOutMicrosPerM != nil {
			c := w.Composite(*r.MinPriceInMicrosPerM, *r.MinPriceOutMicrosPerM)
			r.SaveVsRefPPM = SaveVsRef(w, r.RefPriceInMicrosPerM, r.RefPriceOutMicrosPerM, c)
			r.DiscountTenths = DiscountTenths(w, r.RefPriceInMicrosPerM, r.RefPriceOutMicrosPerM, c)
		}
	}
}

// TickerSummary 是行情表上方的窄条卡片（在售模型、在售挂牌、24h 成交量、24h 平均成功率）。
type TickerSummary struct {
	ModelCount        int    `json:"model_count"`
	ListingCount      int64  `json:"listing_count"`
	OfficialCount     int64  `json:"official_count"`
	Volume24hTokens   int64  `json:"volume_24h_tokens"`
	SampleN24h        int64  `json:"sample_n_24h"`
	SuccessRate24hPPM *int64 `json:"success_rate_24h_ppm"` // 有成功率的模型按样本数加权
}

// Ticker 是 GET /api/market/ticker 的响应。
type Ticker struct {
	ComputedAt     time.Time     `json:"computed_at"`
	RefreshSeconds int           `json:"refresh_seconds"`
	MinSamples     int64         `json:"min_samples"`
	Weights        Weights       `json:"composite_weights"`
	Summary        TickerSummary `json:"summary"`
	Items          []TickerRow   `json:"items"`
}

// LoadTicker 读行情表（只含启用且有在售挂牌的模型，默认按 24h 成交量降序）；now 用来取最低价挂牌当前生效的缓存读取价。
func LoadTicker(ctx context.Context, q db.Querier, now time.Time, minSamples int64) (*Ticker, error) {
	rows, err := q.Query(ctx, `
		SELECT mc.model_code, mc.display_name, mc.vendor, mc.origin, s.min_price_in, s.min_price_out, l.short_code,
		       mc.ref_price_in, mc.ref_price_out, s.listing_count, s.official_count,
		       s.success_rate_24h_ppm, s.ttft_p50_24h_ms, s.volume_24h_tokens, s.sample_n_24h, s.computed_at, mc.context_length,
		       supply.has_self, mc.kind,
		       EXISTS (SELECT 1 FROM listings rl JOIN assets ra ON ra.id = rl.asset_id
		                WHERE rl.model_code = mc.model_code AND rl.status = $2 AND rl.protocol = $4
		                  AND (COALESCE(ra.responses_native, false) OR rl.cap_responses = 2 OR EXISTS (SELECT 1 FROM official_endpoints oe
		                       WHERE oe.id = ra.endpoint_id AND ra.source_tag = $5 AND lower(oe.vendor) = 'openai'))),
		       mc.ref_currency, mc.ref_fx_rate::text, mc.ref_source, to_char(mc.ref_date, 'YYYY-MM-DD'), mc.filing_no,
		       mc.ref_price_cache_read, cp.cache_read, s.out_tps_24h_milli, s.tput_n_24h,
               CASE WHEN supply.listings = s.listing_count THEN supply.sellers END
		  FROM market_model_stats s
		  JOIN models_catalog mc ON mc.model_code = s.model_code
		  LEFT JOIN listings l ON l.id = s.min_price_listing_id
          CROSS JOIN LATERAL (
            SELECT count(*) AS listings, count(DISTINCT sl.seller_id)::int AS sellers, COALESCE(bool_or(sp.is_self_operated), false) AS has_self
              FROM listings sl LEFT JOIN seller_profiles sp ON sp.user_id = sl.seller_id
             WHERE sl.model_code = s.model_code AND sl.status = $2
          ) supply
		  LEFT JOIN LATERAL (
		    SELECT CASE WHEN lp.cache_supported THEN lp.price_cache_read END cache_read FROM listing_prices lp
		     WHERE lp.listing_id = s.min_price_listing_id AND lp.canceled_at IS NULL
		       AND lp.effective_from <= $3 AND (lp.effective_to IS NULL OR lp.effective_to > $3)
		     ORDER BY lp.effective_from DESC LIMIT 1) cp ON true
		 WHERE mc.status = $1 AND s.listing_count > 0
		 ORDER BY s.volume_24h_tokens DESC, mc.model_code`, enum.CatalogEnabled, enum.ListingListed, now, enum.ProtocolOpenAI, enum.SourceOfficial)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	t := &Ticker{Items: []TickerRow{}, MinSamples: minSamples}
	var wsum, wn int64
	for rows.Next() {
		var r TickerRow
		var computed time.Time
		var kind int16
		if err := rows.Scan(&r.ModelCode, &r.DisplayName, &r.Vendor, &r.Origin, &r.MinPriceInMicrosPerM, &r.MinPriceOutMicrosPerM, &r.MinPriceListing,
			&r.RefPriceInMicrosPerM, &r.RefPriceOutMicrosPerM, &r.ListingCount, &r.OfficialCount,
			&r.SuccessRate24hPPM, &r.TTFTP5024hMS, &r.Volume24hTokens, &r.SampleN24h, &computed, &r.ContextLength, &r.SelfOperated, &kind, &r.ResponsesNative,
			&r.RefCurrency, &r.RefFxRate, &r.RefSource, &r.RefDate, &r.FilingNo,
			&r.RefPriceCacheReadMicrosPerM, &r.MinPriceCacheReadMicrosPerM, &r.OutTPS24hMilli, &r.TputN24h, &r.SellerCount); err != nil {
			return nil, err
		}
		if k := enum.ModelKind(kind); k.Valid() {
			r.Kind = &k
		}
		r.RelayCount = r.ListingCount - r.OfficialCount
		r.SuccessRate24hPPM = gate(r.SuccessRate24hPPM, r.SampleN24h, minSamples)
		r.TTFTP5024hMS = gate(r.TTFTP5024hMS, r.SampleN24h, minSamples)
		r.OutTPS24hMilli = gateTPS(r.OutTPS24hMilli, r.TputN24h, minSamples)
		if computed.After(t.ComputedAt) {
			t.ComputedAt = computed
		}
		t.Summary.ModelCount++
		t.Summary.ListingCount += int64(r.ListingCount)
		t.Summary.OfficialCount += int64(r.OfficialCount)
		t.Summary.Volume24hTokens += r.Volume24hTokens
		t.Summary.SampleN24h += int64(r.SampleN24h)
		if r.SuccessRate24hPPM != nil {
			wsum += int64(*r.SuccessRate24hPPM) * int64(r.SampleN24h)
			wn += int64(r.SampleN24h)
		}
		t.Items = append(t.Items, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if wn > 0 {
		v := wsum / wn
		t.Summary.SuccessRate24hPPM = &v
	}
	// 验真探测的质量数字（单独一组字段，不改上面的买家口径）
	probes, err := loadProbeStats(ctx, q, now, minSamples, "")
	if err != nil {
		return nil, err
	}
	for i := range t.Items {
		t.Items[i].ProbeStats = probes[t.Items[i].ModelCode]
	}
	if t.ComputedAt.IsZero() {
		var c *time.Time
		if err := q.QueryRow(ctx, `SELECT max(computed_at) FROM market_model_stats`).Scan(&c); err != nil {
			return nil, err
		}
		if c != nil {
			t.ComputedAt = *c
		}
	}
	return t, nil
}

// tickerETag 只对数据部分（不含 computed_at）取哈希：数据没变就返回 304，前端不重绘。
func tickerETag(t *Ticker) string {
	b, _ := json.Marshal(struct {
		S TickerSummary
		I []TickerRow
		M int64
		W Weights
	}{t.Summary, t.Items, t.MinSamples, t.Weights})
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func etagMatch(header, etag string) bool {
	for _, p := range strings.Split(header, ",") {
		p = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), "W/"))
		if p == etag || p == "*" {
			return true
		}
	}
	return false
}

type cachedTicker struct {
	ETag       string    `json:"etag"`
	ComputedAt time.Time `json:"computed_at"`
	Body       []byte    `json:"body"`
}

func (h *handlers) ticker(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var ct cachedTicker
	b, hit := h.cache.get(ctx, h.cache.tickerKey())
	if !hit || json.Unmarshal(b, &ct) != nil || ct.ETag == "" {
		t, err := LoadTicker(ctx, h.d.DB, h.now(), MinSamples(ctx, h.d.Settings))
		if err != nil {
			return err
		}
		t.RefreshSeconds = int(h.refresh().Seconds())
		t.Weights = LoadWeights(ctx, h.d.Settings)
		t.applySavings(t.Weights)
		// 7 天最低价走势
		trend, err := LoadPriceTrend(ctx, h.d.DB, h.now())
		if err != nil {
			return err
		}
		for i := range t.Items {
			if v := trend[t.Items[i].ModelCode]; v != nil {
				t.Items[i].MinPrice7d = v
			} else {
				t.Items[i].MinPrice7d = make([]*int64, PriceTrendDays)
			}
		}
		body, err := json.Marshal(t)
		if err != nil {
			return err
		}
		ct = cachedTicker{ETag: tickerETag(t), ComputedAt: t.ComputedAt, Body: body}
		if cb, err := json.Marshal(ct); err == nil {
			h.cache.set(ctx, h.cache.tickerKey(), cb, TickerTTL)
		}
	}
	w.Header().Set("ETag", ct.ETag)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-ST-Computed-At", ct.ComputedAt.UTC().Format(time.RFC3339))
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatch(inm, ct.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ct.Body)
	return nil
}

func (h *handlers) refresh() time.Duration {
	if h.d.Config != nil && h.d.Config.MarketRefresh > 0 {
		return h.d.Config.MarketRefresh
	}
	return time.Minute
}

// ---- 模型详情 ----

// ModelDetail 是 GET /api/market/models/{code} 的响应（顶部与「模型说明」页签）。
type ModelDetail struct {
	ModelCode                    string           `json:"model_code"`
	DisplayName                  string           `json:"display_name"`
	Vendor                       string           `json:"vendor"`
	Origin                       enum.Origin      `json:"origin"`
	FilingNo                     *string          `json:"filing_no"`
	Aliases                      []string         `json:"aliases"`
	ContextLength                *int32           `json:"context_length"`
	MaxOutputTokens              *int32           `json:"max_output_tokens"`
	Capabilities                 map[string]bool  `json:"capabilities"`
	Interfaces                   Interfaces       `json:"interfaces"`
	Kind                         enum.ModelKind   `json:"kind"` // chat / embedding / rerank
	CountMethod                  enum.CountMethod `json:"count_method"`
	MeterRebill                  bool             `json:"meter_rebill"`
	RefPriceInMicrosPerM         int64            `json:"ref_price_in_micros_per_m"`
	RefPriceOutMicrosPerM        int64            `json:"ref_price_out_micros_per_m"`
	RefPriceCacheReadMicrosPerM  int64            `json:"ref_price_cache_read_micros_per_m"`
	RefPriceCacheWriteMicrosPerM int64            `json:"ref_price_cache_write_micros_per_m"`
	RefCurrency                  string           `json:"ref_currency"`
	RefFxRate                    *string          `json:"ref_fx_rate"` // 外币标价的折算汇率（汇率口径），境内为 null
	RefSource                    *string          `json:"ref_source"`
	RefDate                      *string          `json:"ref_date"`
	PriceCapInMicrosPerM         int64            `json:"price_cap_in_micros_per_m"` // 单价上界：任何挂牌都不会超过
	PriceCapOutMicrosPerM        int64            `json:"price_cap_out_micros_per_m"`
	Stats                        ModelStats       `json:"stats"`
}

// Interfaces 是模型支持的推理接口。
type Interfaces struct {
	ChatCompletions bool `json:"chat_completions"`
	Messages        bool `json:"messages"`
	// MessagesNativeListings 是 Anthropic 原生协议的在售挂牌数；为 0 时 /v1/messages 经格式转换（响应头 X-ST-Protocol-Converted: 1）
	MessagesNativeListings int64 `json:"messages_native_listings"`
	// ResponsesNativeListings是原生支持 /v1/responses 的在售挂牌数（卖家声明、官方直连 OpenAI 或验真实测支持，与网关直通同一判断）；
	// 为 0 时 /v1/responses 经网关转成 chat/completions，Codex 的自定义工具（apply_patch 等）用不了。只对对话模型填
	ResponsesNativeListings int64 `json:"responses_native_listings"`
	// 向量模型只接 /v1/embeddings，重排模型只接 /v1/rerank（这两类的 chat_completions、messages 为 false）
	Embeddings bool `json:"embeddings"`
	Rerank     bool `json:"rerank"`
}

// ModelStats 是模型的行情汇总（与行情表同口径）。
type ModelStats struct {
	MinPriceInMicrosPerM  *int64     `json:"min_price_in_micros_per_m"`
	MinPriceOutMicrosPerM *int64     `json:"min_price_out_micros_per_m"`
	MinPriceListing       *string    `json:"min_price_listing"`
	ListingCount          int32      `json:"listing_count"`
	OfficialCount         int32      `json:"official_count"`
	SuccessRate24hPPM     *int32     `json:"success_rate_24h_ppm"`
	TTFTP5024hMS          *int32     `json:"ttft_p50_24h_ms"`
	Volume24hTokens       int64      `json:"volume_24h_tokens"`
	SampleN24h            int32      `json:"sample_n_24h"`
	ComputedAt            *time.Time `json:"computed_at"`
	// 「较官方价省 x%」，口径同行情表
	SaveVsRefPPM *int64 `json:"save_vs_ref_ppm"`
	// 「X 折」，口径同行情表
	DiscountTenths *int64 `json:"discount_tenths"`
	// 验真探测的质量数字，口径同行情表
	ProbeStats
}

func loadModelStats(ctx context.Context, q db.Querier, code string, minSamples int64) (ModelStats, error) {
	var s ModelStats
	err := q.QueryRow(ctx, `SELECT s.min_price_in, s.min_price_out, l.short_code, s.listing_count, s.official_count,
			s.success_rate_24h_ppm, s.ttft_p50_24h_ms, s.volume_24h_tokens, s.sample_n_24h, s.computed_at
		  FROM market_model_stats s LEFT JOIN listings l ON l.id = s.min_price_listing_id WHERE s.model_code = $1`, code).
		Scan(&s.MinPriceInMicrosPerM, &s.MinPriceOutMicrosPerM, &s.MinPriceListing, &s.ListingCount, &s.OfficialCount,
			&s.SuccessRate24hPPM, &s.TTFTP5024hMS, &s.Volume24hTokens, &s.SampleN24h, &s.ComputedAt)
	if db.IsNoRows(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.SuccessRate24hPPM = gate(s.SuccessRate24hPPM, s.SampleN24h, minSamples)
	s.TTFTP5024hMS = gate(s.TTFTP5024hMS, s.SampleN24h, minSamples)
	probes, err := loadProbeStats(ctx, q, time.Now(), minSamples, code)
	if err != nil {
		return s, err
	}
	s.ProbeStats = probes[code]
	return s, nil
}

// publicModel 取启用的目录模型；停用或不存在返回 404。
func publicModel(ctx context.Context, q db.Querier, code string) (*catalog.Model, error) {
	m, err := catalog.Get(ctx, q, code)
	if errors.Is(err, catalog.ErrNotFound) || (err == nil && m.Status != enum.CatalogEnabled) {
		return nil, httpx.NotFound("模型不存在")
	}
	return m, err
}

func (h *handlers) model(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	m, err := publicModel(ctx, h.d.DB, r.PathValue("code"))
	if err != nil {
		return err
	}
	lim, err := m.PriceLimits()
	if err != nil {
		return err
	}
	stats, err := loadModelStats(ctx, h.d.DB, m.Code, MinSamples(ctx, h.d.Settings))
	if err != nil {
		return err
	}
	if stats.MinPriceInMicrosPerM != nil && stats.MinPriceOutMicrosPerM != nil {
		w := LoadWeights(ctx, h.d.Settings)
		c := w.Composite(*stats.MinPriceInMicrosPerM, *stats.MinPriceOutMicrosPerM)
		stats.SaveVsRefPPM = SaveVsRef(w, int64(m.RefPriceIn), int64(m.RefPriceOut), c)
		stats.DiscountTenths = DiscountTenths(w, int64(m.RefPriceIn), int64(m.RefPriceOut), c)
	}
	var native int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM listings WHERE model_code = $1 AND status = $2 AND protocol = $3`,
		m.Code, enum.ListingListed, enum.ProtocolAnthropic).Scan(&native); err != nil {
		return err
	}
	ifaces := interfacesOf(catalog.KindOf(m), native)
	if ifaces.ChatCompletions {
		if err := h.d.DB.QueryRow(ctx, `
			SELECT count(*) FROM listings l JOIN assets a ON a.id = l.asset_id
			 WHERE l.model_code = $1 AND l.status = $2 AND l.protocol = $3
			   AND (COALESCE(a.responses_native, false) OR l.cap_responses = 2 OR EXISTS (SELECT 1 FROM official_endpoints oe
			        WHERE oe.id = a.endpoint_id AND a.source_tag = $4 AND lower(oe.vendor) = 'openai'))`,
			m.Code, enum.ListingListed, enum.ProtocolOpenAI, enum.SourceOfficial).Scan(&ifaces.ResponsesNativeListings); err != nil {
			return err
		}
	}
	var refDate *string
	if m.RefDate != nil {
		s := m.RefDate.Format(time.DateOnly)
		refDate = &s
	}
	httpx.OK(w, ModelDetail{
		ModelCode: m.Code, DisplayName: m.DisplayName, Vendor: m.Vendor, Origin: enum.Origin(m.Origin), FilingNo: m.FilingNo,
		Aliases: m.Aliases, ContextLength: m.ContextLength, MaxOutputTokens: m.MaxOutputTokens, Capabilities: m.Capabilities,
		Interfaces:  ifaces,
		Kind:        enum.ModelKind(catalog.KindOf(m)),
		CountMethod: enum.CountMethod(m.CountMethod), MeterRebill: m.MeterRebill,
		RefPriceInMicrosPerM: int64(m.RefPriceIn), RefPriceOutMicrosPerM: int64(m.RefPriceOut),
		RefPriceCacheReadMicrosPerM: int64(m.RefPriceCacheRead), RefPriceCacheWriteMicrosPerM: int64(m.RefPriceCacheWrite),
		RefCurrency: m.RefCurrency, RefFxRate: m.RefFxRate, RefSource: m.RefSource, RefDate: refDate,
		PriceCapInMicrosPerM: int64(lim.CapIn), PriceCapOutMicrosPerM: int64(lim.CapOut), Stats: stats,
	})
	return nil
}

// ---- 挂牌报价表 ----

// Quote 是报价表的一行。不含卖家实名信息和接口地址。
type Quote struct {
	PriceID           string `json:"price_id"` // 当前价格版本。指定挂牌时可要求网关仅按这个版本转发。
	ListingID         string `json:"listing_id"`
	ShortCode         string `json:"short_code"`
	ModelParam        string `json:"model_param"` // 指定挂牌时的 model 写法：模型名@短码
	AssetName         string `json:"asset_name"`
	SellerDisplayName string `json:"seller_display_name"` // 卖家展示名（基本资料的 nickname），未设置时为资产名

	// 「卖家 · 分组」：seller_name 为昵称 → 上游平台名 → 资产名；group_name 只有上游平台分组资产才有；
	// seller_fold_key 同一卖家相同（不暴露卖家 ID），前台据此把同一卖家的行放在一起、可折叠
	SellerName    string  `json:"seller_name"`
	GroupName     *string `json:"group_name"`
	SellerFoldKey string  `json:"seller_fold_key"`
	SellerRef     string  `json:"seller_ref"`

	SellerKYCType             enum.KYCType      `json:"seller_kyc_type"`
	SelfOperated              bool              `json:"self_operated"`
	SourceTag                 enum.SourceTag    `json:"source_tag"`
	PrivacyNoticeCode         *string           `json:"privacy_notice_code"`
	Protocol                  enum.Protocol     `json:"protocol"`
	PriceInMicrosPerM         int64             `json:"price_in_micros_per_m"`
	PriceOutMicrosPerM        int64             `json:"price_out_micros_per_m"`
	PriceCacheReadMicrosPerM  *int64            `json:"price_cache_read_micros_per_m"` // 不支持缓存为 null（显示「—」）
	PriceCacheWriteMicrosPerM *int64            `json:"price_cache_write_micros_per_m"`
	CacheSupported            bool              `json:"cache_supported"`
	CompositeMicrosPerM       int64             `json:"composite_micros_per_m"`
	IsLowest                  bool              `json:"is_lowest"` // 只在纯净计费（seller）挂牌里取
	QualityTier               string            `json:"quality_tier"`
	SuccessRate24hPPM         *int32            `json:"success_rate_24h_ppm"`
	TTFTP5024hMS              *int32            `json:"ttft_p50_24h_ms"`
	SampleN24h                int32             `json:"sample_n_24h"`
	SuccessRate7dPPM          *int32            `json:"success_rate_7d_ppm"`
	TTFTP507dMS               *int32            `json:"ttft_p50_7d_ms"`
	SampleN7d                 int32             `json:"sample_n_7d"`
	MeterDevRatio24hPPM       *int32            `json:"meter_dev_ratio_24h_ppm"`
	VerifyStatus              enum.VerifyStatus `json:"verify_status"`
	LastVerifiedAt            *time.Time        `json:"last_verified_at"`
	FingerprintExempt         bool              `json:"fingerprint_exempt"` // 官方直连挂牌免指纹检测
	Mine                      bool              `json:"mine"`
	CanBuy                    bool              `json:"can_buy"`
	// 供货方：集中采购来的自营挂牌、且供货方同意展示时为 {name, type}，其他为 null。前台另起一行「供货：XX · 类型」（信用等级第二步才有）
	Supplier *QuoteSupplier `json:"supplier"`
	QuoteOverhead
	// 「较官方价省 x%」（ppm，向下取整）：比价单价（buyer 挂牌含附加提示词每次成本）对比官方参考价综合单价；没有参考价、不便宜或不到 1% 为 null
	SaveVsRefPPM *int64 `json:"save_vs_ref_ppm"`
	// 「X 折」（0.1 折）：比价单价同上；没有参考价或不低于官方价为 null
	DiscountTenths *int64 `json:"discount_tenths"`
	// 输出吞吐（token/s × 1000）：流式成功请求的可见输出 ÷ 生成耗时；吞吐样本不足 min_samples 为 null
	OutTPS24hMilli *int64 `json:"out_tps_24h_milli"`
	TputN24h       int32  `json:"tput_n_24h"`
	OutTPS7dMilli  *int64 `json:"out_tps_7d_milli"`
	TputN7d        int32  `json:"tput_n_7d"`
	// 工具调用正确率（ppm）：近 7 天买家请求返回的工具调用里，工具名在请求声明内、参数是合法 JSON 对象的比例；
	// 工具调用数不足 tool_ok_min_calls 为 null。tool_stable = 样本够且正确率 ≥ tool_ok_stable_ppm（报价表「工具调用稳定」筛选）
	ToolOKRate7dPPM *int32 `json:"tool_ok_rate_7d_ppm"`
	ToolCallsN7d    int32  `json:"tool_calls_n_7d"`
	ToolStable      bool   `json:"tool_stable"`
	toolBad7d       int32
	// 结构化输出正确率（ppm）：近 7 天要求 JSON 输出的买家请求里，正文是合法 JSON 对象的比例；请求数不足 tool_ok_min_calls 为 null
	JSONOKRate7dPPM *int32 `json:"json_ok_rate_7d_ppm"`
	JSONN7d         int32  `json:"json_n_7d"`
	jsonBad7d       int32
	// 缓存命中率（ppm）：近 7 天成功请求里缓存读取 token ÷ 输入 token 总量；请求数不足样本下限、或挂牌不支持缓存为 null。
	// 受买家用法影响（没用提示词缓存的请求命中率是 0），用来比较同一模型下各挂牌的缓存是否真的生效
	CacheHitRate7dPPM *int32 `json:"cache_hit_rate_7d_ppm"`
	CacheReqN7d       int32  `json:"cache_req_n_7d"`
	cacheRead7d       int64
	cacheInput7d      int64
	// 近 24 小时可用性色条：24 格，每格 1 小时，按时间升序
	Uptime24h []UptimeSlot `json:"uptime_24h"`
	// 平台探测的成功率与首字延迟：买家流量样本不足时前台用它，并标「平台探测」
	ListingProbe
	QuoteDataPolicy
	// 卖家等级：优选 / 正常 / 观察 / 暂停，is_new = 新上架；报告页 /listings/{short_code}/trust-report
	SellerGrade GradeBadge `json:"seller_grade"`
	// 能力标记与「承诺 vs 实测」：capabilities、promise
	QuoteCaps
}

// cacheHitRate 由近 7 天缓存读取 token 与输入 token 总量给出命中率；请求数不足、没有输入或挂牌不支持缓存为 nil。
func cacheHitRate(read, input int64, reqN int32, minSamples int64, supported bool) *int32 {
	if !supported || input <= 0 || int64(reqN) < minSamples || reqN <= 0 {
		return nil
	}
	v := int32(min(read*1_000_000/input, 1_000_000))
	return &v
}

// toolQuality 由近 7 天工具调用数与不合格数给出正确率（样本不足为 nil）与是否「工具调用稳定」。
func toolQuality(n, bad int32, minCalls, stablePPM int64) (*int32, bool) {
	if n <= 0 || int64(n) < minCalls {
		return nil, false
	}
	ppm := int32(int64(max(n-bad, 0)) * 1_000_000 / int64(n))
	return &ppm, int64(ppm) >= stablePPM
}

// settingInt 读整数设置，读不到用默认值。
func settingInt(ctx context.Context, st *settings.Store, key string, def int64) int64 {
	if st == nil {
		return def
	}
	if v, err := st.Int64(ctx, key); err == nil {
		return v
	}
	return def
}

// gateTPS 按吞吐样本数门槛返回吞吐（样本不足给 nil）。
func gateTPS(v *int64, n int32, minSamples int64) *int64 {
	if v == nil || n <= 0 || int64(n) < minSamples {
		return nil
	}
	return v
}

// QuoteSupplier 是自营挂牌的供货方展示（不含供应商 ID、采购价）。
type QuoteSupplier struct {
	Name string            `json:"name"`
	Type enum.SupplierType `json:"type"`
}

// poAssetName 是报价表、挂牌详情、指标曲线、验真记录、卖家列表里的资产名（要求查询里 l = listings、a = assets、u = 挂牌卖家 users）：平台采购挂牌引用的是供应商资产，不展示供应商的资产名，改用卖家展示名（「SpeedToken 自营」）。
// 平台自营卖家的挂牌（含导入的上游平台分组资产，资产名形如「上游平台 · 分组」）同样只显示自营展示名，不露上游平台与分组名（评估 G1，与 sellerNameCol 同一规则）。
// 自营判断用子查询而不是 sp 别名，引用它的查询不必都关联 seller_profiles。
const poAssetName = `CASE WHEN l.po_item_id IS NULL AND NOT EXISTS (SELECT 1 FROM seller_profiles sp_self WHERE sp_self.user_id = l.seller_id AND sp_self.is_self_operated)
	THEN a.name ELSE COALESCE(NULLIF(u.nickname, ''), 'SpeedToken 自营') END`

// poSupplierJoin 取平台采购挂牌的供货方展示（供货方同意展示时）。
const poSupplierJoin = ` LEFT JOIN LATERAL (SELECT po.display_name AS name, po.supplier_type AS typ FROM purchase_order_items poi
	  JOIN purchase_orders po ON po.id = poi.po_id WHERE poi.id = l.po_item_id AND po.display_consent AND po.display_name IS NOT NULL) sup ON true`

func quoteSupplier(name *string, typ *int16) *QuoteSupplier {
	if name == nil || typ == nil {
		return nil
	}
	return &QuoteSupplier{Name: *name, Type: enum.SupplierType(*typ)}
}

// QuoteOverhead 是挂牌的附加提示词公示（M4），报价表与挂牌详情共用。
type QuoteOverhead struct {
	OverheadBearer enum.OverheadBearer `json:"overhead_bearer"` // seller 纯净计费（扣除附加量）| buyer 附加量计入
	// 平台实测的每次附加输入 token 上限 max（生效值；是多提示词分布的上限）；null = 尚未实测（按 0 处理）。seller 挂牌也公示，买家不为它付费
	OverheadInTokens *int64 `json:"overhead_in_tokens"`
	// 分布的最小值与中位数（展示「每次附加约 min～max token」）；未实测为 null
	OverheadMinTokens    *int64 `json:"overhead_min_tokens"`
	OverheadMedianTokens *int64 `json:"overhead_median_tokens"`
	// 附加量不固定（max − min ≥ max(1000, 10% × max)）：报价表标「附加量不固定」
	OverheadUnstable bool `json:"overhead_unstable"`
	// 附加部分缓存命中比例（ppm）与来源 verification / traffic / liveness；未知为 null（按 0，即全价）
	OverheadCacheHitPPM *int64  `json:"overhead_cache_hit_ppm"`
	OverheadCacheSource *string `json:"overhead_cache_source"`
	// 每次固定成本期望值 ≈ 中位数 ×（命中比例 × 缓存读价 +（1 − 命中比例）× 输入价），微元向上取整。只有 buyer 挂牌非 0；只用于展示与比价，不是按次计价
	PerRequestOverheadMicros int64 `json:"per_request_overhead_micros"`
	// 每次固定成本全价上限 = max × 输入价（余额预检用它）。只有 buyer 挂牌非 0
	PerRequestOverheadMaxMicros int64 `json:"per_request_overhead_max_micros"`
	// buyer 挂牌比价用的有效综合单价 = 综合单价 + 中位数 × 折算输入价 ÷ overhead_ref_request_tokens（取整）；seller 挂牌为 null
	EffectiveCompositeMicrosPerM *int64 `json:"effective_composite_micros_per_m"`
	// 公示期中的承担方式变更（seller→buyer 到 effective_at 生效）；没有为 null
	OverheadBearerPending     *enum.OverheadBearer `json:"overhead_bearer_pending"`
	OverheadBearerEffectiveAt *time.Time           `json:"overhead_bearer_effective_at"`
	// 可用上下文 ≈ 模型声明的上下文长度 − 附加量上限（不低于 0）；模型没登记上下文长度时为 null
	AvailableContextTokens *int64 `json:"available_context_tokens"`
}

// RefRequestTokens 读 overhead_ref_request_tokens（参考请求规模，默认 4000）。
func RefRequestTokens(ctx context.Context, st *settings.Store) int64 {
	if st != nil {
		if v, err := st.Int64(ctx, settings.OverheadRefRequestTokens); err == nil && v > 0 {
			return v
		}
	}
	return 4000
}

// overheadCols 是挂牌附加提示词公示要读的列（表别名 l），与 overheadSrc.dest 对应。
const overheadCols = `l.overhead_bearer, l.overhead_in_tokens, l.overhead_min_tokens, l.overhead_median_tokens, l.overhead_cache_ppm, l.overhead_cache_source,
	l.overhead_bearer_pending, l.overhead_bearer_effective_at`

// overheadSrc 是算公示字段的输入：挂牌的列 + 当前价格 + 系统设置。
type overheadSrc struct {
	Bearer                   int16
	Max, Min, Median         *int64
	CachePPM                 *int64
	CacheSrc                 *int16
	Pending                  *int16
	EffAt                    *time.Time
	PriceIn, PriceCacheRead  int64 // 挂牌不支持缓存计价时缓存读价等于输入价（pricing 存库口径）
	Composite                int64
	ContextLen               *int64
	RefTokens                int64 // ≤ 0 时不给有效综合单价
	UnstableAbs, UnstablePPM int64
}

func (o *overheadSrc) dest() []any {
	return []any{&o.Bearer, &o.Max, &o.Min, &o.Median, &o.CachePPM, &o.CacheSrc, &o.Pending, &o.EffAt}
}

// buildQuoteOverhead 由挂牌的承担方式、生效分布、缓存命中比例、价格、模型上下文长度算出公示字段。
func buildQuoteOverhead(in overheadSrc) QuoteOverhead {
	o := QuoteOverhead{OverheadBearer: enum.OverheadBearer(in.Bearer), OverheadInTokens: in.Max, OverheadBearerEffectiveAt: in.EffAt,
		OverheadCacheHitPPM: in.CachePPM}
	if in.Pending != nil {
		v := enum.OverheadBearer(*in.Pending)
		o.OverheadBearerPending = &v
	}
	var d overhead.Dist
	if in.Max != nil {
		d = overhead.Dist{Min: *in.Max, Median: *in.Max, Max: *in.Max}
		if in.Min != nil {
			d.Min = *in.Min
		}
		if in.Median != nil {
			d.Median = *in.Median
		}
		o.OverheadMinTokens, o.OverheadMedianTokens = &d.Min, &d.Median
		o.OverheadUnstable = overhead.Unstable(d, in.UnstableAbs, in.UnstablePPM)
	}
	if in.CacheSrc != nil && in.CachePPM != nil {
		src := "verification"
		switch *in.CacheSrc {
		case 2:
			src = "traffic"
		case 3:
			src = "liveness" // 平台探活样本中位数（与 asset.OverheadCacheSourceCode 同一编码；asset 依赖 market，不能反过来引用）
		}
		o.OverheadCacheSource = &src
	}
	h := int64(-1)
	if in.CachePPM != nil {
		h = *in.CachePPM
	}
	if in.Bearer == enum.OverheadBuyer {
		o.PerRequestOverheadMicros = overhead.ExpectedMicros(d.Median, h, in.PriceIn, in.PriceCacheRead)
		o.PerRequestOverheadMaxMicros = overhead.PerRequestMicros(d.Max, in.PriceIn)
		if in.RefTokens > 0 {
			e := int64(math.Round(overhead.EffectiveComposite(float64(in.Composite), d.Median,
				overhead.BlendedInPrice(h, in.PriceIn, in.PriceCacheRead), in.RefTokens)))
			o.EffectiveCompositeMicrosPerM = &e
		}
	}
	if in.ContextLen != nil && *in.ContextLen > 0 {
		v := max(0, *in.ContextLen-d.Max)
		o.AvailableContextTokens = &v
	}
	return o
}

type quoteRow struct {
	Quote
	SellerID int64 `json:"seller_id_internal"`
	OwnerID  int64 `json:"owner_id_internal"` // 仅供内部缓存识别资产所有人，不进入公开 Quote
	priceEnd *time.Time
}

// 与网关 Listing.OwnedBy 一致。采购挂牌的卖家是平台，资产属于供货人，双方都不能购买。
func ownsListing(uid, sellerID, ownerID int64) bool {
	return uid != 0 && (uid == sellerID || uid == ownerID)
}

// Quotes 是 GET /api/market/models/{code}/quotes 的响应。
type Quotes struct {
	ModelCode  string      `json:"model_code"`
	Weights    Weights     `json:"composite_weights"`
	MinSamples int64       `json:"min_samples"`
	ComputedAt time.Time   `json:"computed_at"`
	SmartRange *PriceRange `json:"smart_range"` // 智能路由的可命中价格区间（排除本人挂牌）；没有可命中挂牌为 null
	Items      []Quote     `json:"items"`
}

// PriceRange 是一组挂牌的价格区间。
type PriceRange struct {
	InMinMicrosPerM  int64 `json:"in_min_micros_per_m"`
	InMaxMicrosPerM  int64 `json:"in_max_micros_per_m"`
	OutMinMicrosPerM int64 `json:"out_min_micros_per_m"`
	OutMaxMicrosPerM int64 `json:"out_max_micros_per_m"`
	Listings         int   `json:"listings"`
}

type quotesCache struct {
	ComputedAt time.Time  `json:"computed_at"`
	ValidUntil time.Time  `json:"valid_until"`
	Rows       []quoteRow `json:"rows"`
}

// loadQuotes 读某模型全部在售挂牌（不区分查看者），按综合单价升序、同价按 24h 成功率降序。
// refTokens 是 overhead_ref_request_tokens（buyer 挂牌有效综合单价的参考请求规模）。
func loadQuotes(ctx context.Context, q db.Querier, now time.Time, code string, w Weights, minSamples, refTokens int64, unstableAbs, unstablePPM int64, toolMin, toolStable int64) ([]quoteRow, error) {
	rows, err := q.Query(ctx, `
		SELECT l.id, l.short_code, `+poAssetName+`, COALESCE(NULLIF(u.nickname, ''), `+poAssetName+`), `+sellerNameCol+`, `+groupNameCol+`, u.kyc_type, COALESCE(sp.is_self_operated, false), l.source_tag, l.protocol,
		       p.price_in, p.price_out, p.price_cache_read, p.price_cache_write, p.cache_supported, p.effective_to, p.id,
		       l.route_tier, l.verify_status, l.last_verified_at, l.seller_id, COALESCE(a.seller_id, l.seller_id),
		       m1.success_rate_ppm, COALESCE(m1.sample_n, 0),
		       m24.success_rate_ppm, m24.ttft_p50_ms, COALESCE(m24.sample_n, 0), m24.meter_dev_ratio_ppm,
		       m7.success_rate_ppm, m7.ttft_p50_ms, COALESCE(m7.sample_n, 0),
		       `+overheadCols+`, mc.context_length, sup.name, sup.typ,
		       mc.ref_price_in, mc.ref_price_out, m24.out_tps_milli, COALESCE(m24.tput_n, 0), m7.out_tps_milli, COALESCE(m7.tput_n, 0),
		       COALESCE(m7.tool_calls_n, 0), COALESCE(m7.tool_calls_bad, 0),
		       COALESCE(m7.json_n, 0), COALESCE(m7.json_bad, 0), COALESCE(m7.cache_read_tokens, 0), COALESCE(m7.cache_input_tokens, 0), COALESCE(m7.cache_req_n, 0),
		       `+dataPolicyCols+`, `+gradeBadgeCols+`
		  FROM listings l
		  JOIN models_catalog mc ON mc.model_code = l.model_code
		  JOIN assets a ON a.id = l.asset_id
		  JOIN users u ON u.id = l.seller_id`+poSupplierJoin+poTermsJoin+platformJoin+`
		  LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		  LEFT JOIN seller_grades g ON g.seller_id = l.seller_id
		  JOIN LATERAL (
		    SELECT lp.price_in, lp.price_out, lp.price_cache_read, lp.price_cache_write, lp.cache_supported, lp.effective_to, lp.id FROM listing_prices lp
		     WHERE lp.listing_id = l.id AND lp.canceled_at IS NULL
		       AND lp.effective_from <= $2 AND (lp.effective_to IS NULL OR lp.effective_to > $2)
		     ORDER BY lp.effective_from DESC LIMIT 1) p ON true
		  LEFT JOIN listing_metrics m1 ON m1.listing_id = l.id AND m1.time_window = $4
		  LEFT JOIN listing_metrics m24 ON m24.listing_id = l.id AND m24.time_window = $5
		  LEFT JOIN listing_metrics m7 ON m7.listing_id = l.id AND m7.time_window = $6
		 WHERE l.model_code = $1 AND l.status = $3`, code, now, enum.ListingListed, enum.Window1h, enum.Window24h, enum.Window7d)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []quoteRow{}
	for rows.Next() {
		var x quoteRow
		var id, pid int64
		var kyc, tag, proto, tier, verify int16
		var cr, cw int64
		var s1 *int32
		var n1 int32
		oh := overheadSrc{RefTokens: refTokens, UnstableAbs: unstableAbs, UnstablePPM: unstablePPM}
		dest := []any{&id, &x.ShortCode, &x.AssetName, &x.SellerDisplayName, &x.SellerName, &x.GroupName, &kyc, &x.SelfOperated, &tag, &proto,
			&x.PriceInMicrosPerM, &x.PriceOutMicrosPerM, &cr, &cw, &x.CacheSupported, &x.priceEnd, &pid,
			&tier, &verify, &x.LastVerifiedAt, &x.SellerID, &x.OwnerID,
			&s1, &n1, &x.SuccessRate24hPPM, &x.TTFTP5024hMS, &x.SampleN24h, &x.MeterDevRatio24hPPM,
			&x.SuccessRate7dPPM, &x.TTFTP507dMS, &x.SampleN7d}
		var supName *string
		var supType *int16
		var refIn, refOut int64
		var dp dataPolicySrc
		dest = append(append(dest, oh.dest()...), &oh.ContextLen, &supName, &supType,
			&refIn, &refOut, &x.OutTPS24hMilli, &x.TputN24h, &x.OutTPS7dMilli, &x.TputN7d,
			&x.ToolCallsN7d, &x.toolBad7d, &x.JSONN7d, &x.jsonBad7d, &x.cacheRead7d, &x.cacheInput7d, &x.CacheReqN7d)
		dest = append(dest, dp.dest()...)
		var gGrade *int16
		var gNew *bool
		var gAt *time.Time
		var gManual bool
		dest = append(dest, &gGrade, &gNew, &gAt, &gManual)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		x.SellerGrade = gradeBadge(gGrade, gNew, gAt, gManual)
		x.QuoteDataPolicy = buildDataPolicy(dp, now)
		x.OutTPS24hMilli = gateTPS(x.OutTPS24hMilli, x.TputN24h, minSamples)
		x.OutTPS7dMilli = gateTPS(x.OutTPS7dMilli, x.TputN7d, minSamples)
		x.ToolOKRate7dPPM, x.ToolStable = toolQuality(x.ToolCallsN7d, x.toolBad7d, toolMin, toolStable)
		x.JSONOKRate7dPPM, _ = toolQuality(x.JSONN7d, x.jsonBad7d, toolMin, toolStable)
		x.CacheHitRate7dPPM = cacheHitRate(x.cacheRead7d, x.cacheInput7d, x.CacheReqN7d, minSamples, x.CacheSupported)
		x.Supplier = quoteSupplier(supName, supType)
		x.ListingID = ids.Format(ids.Listing, id)
		x.PriceID = ids.Format(ids.ListingPrice, pid)
		x.ModelParam = code + "@" + x.ShortCode
		x.SellerKYCType, x.SourceTag, x.Protocol, x.VerifyStatus = enum.KYCType(kyc), enum.SourceTag(tag), enum.Protocol(proto), enum.VerifyStatus(verify)
		if tag == enum.SourceRelay {
			c := PrivacyNoticeRelay
			x.PrivacyNoticeCode = &c
		}
		x.FingerprintExempt = tag == enum.SourceOfficial
		if x.CacheSupported {
			x.PriceCacheReadMicrosPerM, x.PriceCacheWriteMicrosPerM = &cr, &cw
		}
		x.CompositeMicrosPerM = w.Composite(x.PriceInMicrosPerM, x.PriceOutMicrosPerM)
		oh.PriceIn, oh.PriceCacheRead, oh.Composite = x.PriceInMicrosPerM, cr, x.CompositeMicrosPerM
		x.QuoteOverhead = buildQuoteOverhead(oh)
		x.SaveVsRefPPM = SaveVsRef(w, refIn, refOut, quoteCompareComposite(x.CompositeMicrosPerM, x.QuoteOverhead))
		x.DiscountTenths = DiscountTenths(w, refIn, refOut, quoteCompareComposite(x.CompositeMicrosPerM, x.QuoteOverhead))
		x.QualityTier = QualityTier(tier, s1, n1, minSamples)
		x.SuccessRate24hPPM = gate(x.SuccessRate24hPPM, x.SampleN24h, minSamples)
		x.TTFTP5024hMS = gate(x.TTFTP5024hMS, x.SampleN24h, minSamples)
		x.SuccessRate7dPPM = gate(x.SuccessRate7dPPM, x.SampleN7d, minSamples)
		x.TTFTP507dMS = gate(x.TTFTP507dMS, x.SampleN7d, minSamples)
		x.MeterDevRatio24hPPM = gate(x.MeterDevRatio24hPPM, x.SampleN24h, minSamples)
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 近 24 小时可用性色条
	idList := make([]int64, 0, len(out))
	for _, x := range out {
		id, _ := ids.Parse(ids.Listing, x.ListingID)
		idList = append(idList, id)
	}
	up, err := loadUptime(ctx, q, idList, now)
	if err != nil {
		return nil, err
	}
	capRows, err := loadCapsRows(ctx, q, idList)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].QuoteCaps = buildQuoteCaps(capRows[idList[i]], out[i].TTFTP507dMS, nil)
	}
	pw, err := loadProbeWindows(ctx, q, now, probeByListing, idList)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Uptime24h = up[idList[i]]
		w := pw[strconv.FormatInt(idList[i], 10)]
		out[i].ListingProbe = listingProbe(w.d1, w.d7, minSamples)
	}
	// 最低价高亮：与行情表同口径（只在验真状态 verified 且纯净计费的挂牌里取）
	lowest := -1
	for i, x := range out {
		if x.VerifyStatus != enum.VerifyStatus(enum.VerifyVerified) || x.OverheadBearer != enum.OverheadBearer(enum.OverheadSeller) {
			continue
		}
		if lowest < 0 || lessPrice(w, x.Quote, out[lowest].Quote, x.ListingID, out[lowest].ListingID) {
			lowest = i
		}
	}
	if lowest >= 0 {
		out[lowest].IsLowest = true
	}
	slices.SortStableFunc(out, func(a, b quoteRow) int {
		if a.CompositeMicrosPerM != b.CompositeMicrosPerM {
			return cmpInt(a.CompositeMicrosPerM, b.CompositeMicrosPerM)
		}
		sa, sb := int32(-1), int32(-1)
		if a.SuccessRate24hPPM != nil {
			sa = *a.SuccessRate24hPPM
		}
		if b.SuccessRate24hPPM != nil {
			sb = *b.SuccessRate24hPPM
		}
		if sa != sb {
			return cmpInt(int64(sb), int64(sa))
		}
		return strings.Compare(a.ShortCode, b.ShortCode)
	})
	return out, nil
}

func lessPrice(w Weights, a, b Quote, aid, bid string) bool {
	ca, cb := w.In*a.PriceInMicrosPerM+w.Out*a.PriceOutMicrosPerM, w.In*b.PriceInMicrosPerM+w.Out*b.PriceOutMicrosPerM
	if ca != cb {
		return ca < cb
	}
	if a.PriceInMicrosPerM != b.PriceInMicrosPerM {
		return a.PriceInMicrosPerM < b.PriceInMicrosPerM
	}
	ia, _ := ids.Parse(ids.Listing, aid)
	ib, _ := ids.Parse(ids.Listing, bid)
	return ia < ib
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// 已排期的调价按最早的生效时刻截断缓存。缓存写入后新提交的降价最早在下个整分钟生效。
func quoteExpiry(now time.Time, rows []quoteRow) time.Time {
	until := now.Add(QuotesTTL)
	if minute := now.Truncate(time.Minute).Add(time.Minute); minute.Before(until) {
		until = minute
	}
	for i := range rows {
		if end := rows[i].priceEnd; end != nil && end.Before(until) {
			until = *end
		}
	}
	return until
}

// cachedQuotes 读报价表（Redis 最多缓存 15 秒，所有查看者共用；「我的」标记在出参时按查看者算）。
func (h *handlers) cachedQuotes(ctx context.Context, code string, w Weights, minSamples int64) (quotesCache, error) {
	var qc quotesCache
	if b, ok := h.cache.get(ctx, h.cache.quotesKey(code)); ok && json.Unmarshal(b, &qc) == nil && qc.Rows != nil && h.now().Before(qc.ValidUntil) {
		return qc, nil
	}
	now := h.now()
	ua, up := h.d.Settings.OverheadUnstableParams(ctx)
	rows, err := loadQuotes(ctx, h.d.DB, now, code, w, minSamples, RefRequestTokens(ctx, h.d.Settings), ua, up,
		settingInt(ctx, h.d.Settings, "tool_ok_min_calls", 50), settingInt(ctx, h.d.Settings, "tool_ok_stable_ppm", 995_000))
	if err != nil {
		return qc, err
	}
	qc = quotesCache{ComputedAt: now, ValidUntil: quoteExpiry(now, rows), Rows: rows}
	if b, err := json.Marshal(qc); err == nil {
		if ttl := qc.ValidUntil.Sub(h.now()); ttl > 0 {
			h.cache.set(ctx, h.cache.quotesKey(code), b, ttl)
		}
	}
	return qc, nil
}

// smartRange 是智能路由下可命中挂牌的价格区间：排除本人挂牌；officialOnly 时只看官方直连；
// allowOverhead 为假（默认）时不含附加提示词计入（buyer）的挂牌，与网关 smartPlan 同口径。
func smartRange(rows []quoteRow, viewer int64, officialOnly, allowOverhead bool) *PriceRange {
	var r *PriceRange
	for _, x := range rows {
		if !smartEligible(x, viewer, officialOnly, allowOverhead) {
			continue
		}
		if r == nil {
			r = &PriceRange{InMinMicrosPerM: x.PriceInMicrosPerM, InMaxMicrosPerM: x.PriceInMicrosPerM,
				OutMinMicrosPerM: x.PriceOutMicrosPerM, OutMaxMicrosPerM: x.PriceOutMicrosPerM}
		}
		r.InMinMicrosPerM = min(r.InMinMicrosPerM, x.PriceInMicrosPerM)
		r.InMaxMicrosPerM = max(r.InMaxMicrosPerM, x.PriceInMicrosPerM)
		r.OutMinMicrosPerM = min(r.OutMinMicrosPerM, x.PriceOutMicrosPerM)
		r.OutMaxMicrosPerM = max(r.OutMaxMicrosPerM, x.PriceOutMicrosPerM)
		r.Listings++
	}
	return r
}

// smartEligible 判断智能路由能否命中这一行（排除本人、只用官方直连、未开偏好时排除 buyer 挂牌）。
func smartEligible(x quoteRow, viewer int64, officialOnly, allowOverhead bool) bool {
	switch {
	case ownsListing(viewer, x.SellerID, x.OwnerID):
		return false
	case officialOnly && x.SourceTag != enum.SourceTag(enum.SourceOfficial):
		return false
	case !allowOverhead && x.OverheadBearer == enum.OverheadBearer(enum.OverheadBuyer):
		return false
	}
	return true
}

func viewer(r *http.Request) int64 {
	id, _ := auth.UserID(r.Context())
	return id
}

func (h *handlers) quotes(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	m, err := publicModel(ctx, h.d.DB, r.PathValue("code"))
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var source int16
	if s := q.Get("source"); s != "" {
		if source, err = enum.ParseSourceTag(s); err != nil {
			return httpx.BadRequest("source 取 official 或 relay")
		}
	}
	hideDegraded := q.Get("hide_degraded") == "true"
	// seller_grade=preferred,normal：只看这些卖家等级的挂牌，在缓存行上过滤
	var gradeFilter map[SellerGradeCode]bool
	if s := strings.TrimSpace(q.Get("seller_grade")); s != "" {
		gradeFilter = map[SellerGradeCode]bool{}
		for _, p := range strings.Split(s, ",") {
			g, ok := ParseGrade(strings.TrimSpace(p))
			if !ok {
				return httpx.BadRequest("seller_grade 取 preferred / normal / watch / suspended（可逗号分隔多个）")
			}
			gradeFilter[g] = true
		}
	}
	// overhead=clean：只看纯净计费（seller）挂牌（「只看纯净计费」），在缓存行上过滤，不拆缓存键
	cleanOnly := false
	switch q.Get("overhead") {
	case "":
	case "clean":
		cleanOnly = true
	default:
		return httpx.BadRequest("overhead 只能是 clean")
	}
	wts, minS := LoadWeights(ctx, h.d.Settings), MinSamples(ctx, h.d.Settings)
	qc, err := h.cachedQuotes(ctx, m.Code, wts, minS)
	if err != nil {
		return err
	}
	me := viewer(r)
	out := Quotes{ModelCode: m.Code, Weights: wts, MinSamples: minS, ComputedAt: qc.ComputedAt, Items: []Quote{},
		SmartRange: smartRange(qc.Rows, me, q.Get("official_only") == "true", q.Get("allow_overhead") == "true")}
	for _, x := range qc.Rows {
		if source != 0 && x.SourceTag != enum.SourceTag(source) {
			continue
		}
		if hideDegraded && x.QualityTier != TierNormal {
			continue
		}
		if cleanOnly && x.OverheadBearer != enum.OverheadBearer(enum.OverheadSeller) {
			continue
		}
		if gradeFilter != nil && !gradeFilter[x.SellerGrade.Grade] {
			continue
		}
		x.Mine = ownsListing(me, x.SellerID, x.OwnerID)
		x.CanBuy = !x.Mine
		x.SellerFoldKey = SellerFoldKey(h.d.Hasher, x.SellerID)
		x.SellerRef = SellerRef(x.SellerID)
		out.Items = append(out.Items, x.Quote)
	}
	httpx.OK(w, out)
	return nil
}

// ---- 质量曲线 ----

// Point 是质量曲线上的一个点。
type Point struct {
	T              time.Time `json:"t"`
	SampleN        int64     `json:"sample_n"`
	SuccessRatePPM *int64    `json:"success_rate_ppm"`
	TTFTP50MS      *int64    `json:"ttft_p50_ms"`
	Rate429PPM     *int64    `json:"rate_429_ppm"`
	// 输出吞吐（token/s × 1000）与吞吐样本数；这个桶没有吞吐样本为 null
	OutTPSMilli *int64 `json:"out_tps_milli"`
	TputN       int64  `json:"tput_n"`
	// 平台探测：这个桶的探测次数；source = "probe" 表示本桶的成功率与首字延迟来自平台探测（买家请求少于探测次数）
	ProbeN int64  `json:"probe_n"`
	Source string `json:"source,omitempty"`
	// e429 是这个桶的 429 次数（可用性色条用；不进曲线 JSON）
	e429 int64
}

// Series 是一个挂牌的曲线。
type Series struct {
	ListingID string         `json:"listing_id"`
	ShortCode string         `json:"short_code"`
	AssetName string         `json:"asset_name"`
	SourceTag enum.SourceTag `json:"source_tag"`
	Points    []Point        `json:"points"`
}

// VerifyRecord 是验真与抽检记录（只给时间、触发方式、结论）。
type VerifyRecord struct {
	ShortCode  string             `json:"short_code"`
	AssetName  string             `json:"asset_name"`
	Trigger    enum.VerifyTrigger `json:"trigger"`
	Verdict    *enum.Verdict      `json:"verdict"` // null 表示进行中
	StartedAt  time.Time          `json:"started_at"`
	FinishedAt *time.Time         `json:"finished_at"`
}

// rangeParam 解析 range=24h|7d：返回起点与分桶宽度（24h 按小时，7d 按 6 小时）。
func rangeParam(s string, now time.Time) (from time.Time, step time.Duration, err error) {
	switch s {
	case "", "24h":
		return now.Truncate(time.Hour).Add(-23 * time.Hour), time.Hour, nil
	case "7d":
		return now.Truncate(6 * time.Hour).Add(-27 * 6 * time.Hour), 6 * time.Hour, nil
	}
	return time.Time{}, 0, httpx.BadRequest("range 取 24h 或 7d")
}

// loadSeries 读一组挂牌在 [from, now] 的分桶曲线。
func loadSeries(ctx context.Context, q db.Querier, listingIDs []int64, from time.Time, step time.Duration) (map[int64][]Point, error) {
	return loadSeriesBy(ctx, q, listingIDs, from, step, true)
}

// loadSeriesBy 读分桶曲线：byListing 为真时按挂牌分组，否则全部挂牌合计（结果放在键 0）。
// 成功率 = 有效成功 ÷（有效请求 − 429）；首字延迟 = 各 5 分钟桶 P50 按请求数加权；输出吞吐 = Σ 可见输出 token ÷ Σ 生成耗时。
func loadSeriesBy(ctx context.Context, q db.Querier, listingIDs []int64, from time.Time, step time.Duration, byListing bool) (map[int64][]Point, error) {
	key := "listing_id"
	if !byListing {
		key = "0::bigint"
	}
	rows, err := q.Query(ctx, `
		SELECT `+key+` k, date_bin($3::interval, bucket_start, '2000-01-01') t,
		       greatest(sum(req_n) - sum(reversed_related_n), 0)::bigint er,
		       greatest(sum(success_n) - sum(reversed_related_n), 0)::bigint es,
		       sum(err_429_n)::bigint e429,
		       sum(ttft_p50_ms::bigint * req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0)::bigint tw,
		       sum(req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0)::bigint tn,
		       sum(tput_out_tokens)::bigint tt, sum(tput_gen_ms)::bigint tm, sum(tput_n)::bigint tc
		  FROM listing_stats_5m
		 WHERE listing_id = ANY ($1) AND bucket_start >= $2
		 GROUP BY 1, 2 ORDER BY 1, 2`, listingIDs, from, step.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]Point{}
	for rows.Next() {
		var id, er, es, e429, tt, tm, tc int64
		var tw, tn *int64
		var p Point
		if err := rows.Scan(&id, &p.T, &er, &es, &e429, &tw, &tn, &tt, &tm, &tc); err != nil {
			return nil, err
		}
		p.SampleN, p.e429 = er, e429
		if d := er - e429; d > 0 {
			v := min(es*1_000_000/d, 1_000_000)
			p.SuccessRatePPM = &v
		}
		if er > 0 {
			v := min(e429*1_000_000/er, 1_000_000)
			p.Rate429PPM = &v
		}
		if tw != nil && tn != nil && *tn > 0 {
			v := (*tw + *tn/2) / *tn
			p.TTFTP50MS = &v
		}
		p.TputN = tc
		p.OutTPSMilli = OutTPSMilli(tt, tm)
		out[id] = append(out[id], p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// 平台探测兜底
	probes, err := loadProbeBuckets(ctx, q, listingIDs, from, step, byListing)
	if err != nil {
		return nil, err
	}
	for id, m := range probes {
		out[id] = overlayProbe(out[id], m)
	}
	return out, nil
}

// OutTPSMilli 是输出吞吐（token/s × 1000，四舍五入）= tokens × 10⁶ ÷ 毫秒；没有耗时返回 nil。
func OutTPSMilli(tokens, ms int64) *int64 {
	if ms <= 0 || tokens <= 0 {
		return nil
	}
	v := (tokens*1_000_000 + ms/2) / ms
	return &v
}

// fillSeries 补齐没有数据的桶（样本 0、指标 null），让多条曲线横轴一致。
func fillSeries(pts []Point, from, now time.Time, step time.Duration) []Point {
	byT := map[int64]Point{}
	for _, p := range pts {
		byT[p.T.Unix()] = p
	}
	out := []Point{}
	for t := from; !t.After(now); t = t.Add(step) {
		if p, ok := byT[t.Unix()]; ok {
			p.T = p.T.UTC()
			out = append(out, p)
		} else {
			out = append(out, Point{T: t.UTC()})
		}
	}
	return out
}

func loadVerifyRecords(ctx context.Context, q db.Querier, listingIDs []int64, from time.Time, limit int) ([]VerifyRecord, error) {
	rows, err := q.Query(ctx, `
		SELECT l.short_code, `+poAssetName+`, v.trigger, v.verdict, v.started_at, v.finished_at
		  FROM verification_reports v JOIN listings l ON l.id = v.listing_id JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id
		 WHERE v.listing_id = ANY ($1) AND v.started_at >= $2
		 ORDER BY v.started_at DESC LIMIT $3`, listingIDs, from, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VerifyRecord{}
	for rows.Next() {
		var r VerifyRecord
		var verdict *int16
		if err := rows.Scan(&r.ShortCode, &r.AssetName, &r.Trigger, &verdict, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		if verdict != nil {
			v := enum.Verdict(*verdict)
			r.Verdict = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// maxSeries 是一次最多对比的挂牌数。
const maxSeries = 20

func (h *handlers) metrics(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	m, err := publicModel(ctx, h.d.DB, r.PathValue("code"))
	if err != nil {
		return err
	}
	now := h.now()
	from, step, err := rangeParam(r.URL.Query().Get("range"), now)
	if err != nil {
		return err
	}
	var shorts []string
	if s := strings.TrimSpace(r.URL.Query().Get("listings")); s != "" {
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				shorts = append(shorts, p)
			}
		}
		if len(shorts) > maxSeries {
			return httpx.BadRequest("一次最多对比 20 个挂牌")
		}
	}
	rows, err := h.d.DB.Query(ctx, `
		SELECT l.id, l.short_code, `+poAssetName+`, l.source_tag FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id
		 WHERE l.model_code = $1 AND l.status = $2 AND (cardinality($3::text[]) = 0 OR l.short_code = ANY ($3))
		 ORDER BY l.short_code LIMIT $4`, m.Code, enum.ListingListed, nonNilStr(shorts), maxSeries)
	if err != nil {
		return err
	}
	type meta struct {
		id    int64
		short string
		name  string
		tag   int16
	}
	var ls []meta
	for rows.Next() {
		var x meta
		if err := rows.Scan(&x.id, &x.short, &x.name, &x.tag); err != nil {
			rows.Close()
			return err
		}
		ls = append(ls, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	idList := make([]int64, 0, len(ls))
	for _, x := range ls {
		idList = append(idList, x.id)
	}
	pts, err := loadSeries(ctx, h.d.DB, idList, from, step)
	if err != nil {
		return err
	}
	recs, err := loadVerifyRecords(ctx, h.d.DB, idList, from, 100)
	if err != nil {
		return err
	}
	series := []Series{}
	for _, x := range ls {
		series = append(series, Series{ListingID: ids.Format(ids.Listing, x.id), ShortCode: x.short, AssetName: x.name,
			SourceTag: enum.SourceTag(x.tag), Points: fillSeries(pts[x.id], from, now, step)})
	}
	httpx.OK(w, map[string]any{"model_code": m.Code, "range": rangeName(step), "step_seconds": int(step.Seconds()),
		"from": from.UTC(), "to": now.UTC(), "series": series, "verifications": recs})
	return nil
}

func rangeName(step time.Duration) string {
	if step == time.Hour {
		return "24h"
	}
	return "7d"
}

func nonNilStr(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// ---- 单个挂牌 ----

// PriceVersion 是挂牌的一个价格版本。
type PriceVersion struct {
	priceID                   string     // 仅供刷新公开报价缓存时比较版本
	PriceInMicrosPerM         int64      `json:"price_in_micros_per_m"`
	PriceOutMicrosPerM        int64      `json:"price_out_micros_per_m"`
	PriceCacheReadMicrosPerM  *int64     `json:"price_cache_read_micros_per_m"`
	PriceCacheWriteMicrosPerM *int64     `json:"price_cache_write_micros_per_m"`
	EffectiveFrom             time.Time  `json:"effective_from"`
	EffectiveTo               *time.Time `json:"effective_to"`
	Current                   bool       `json:"current"`
	Scheduled                 bool       `json:"scheduled"` // 尚未生效（涨价预告）
}

// WindowMetrics 是一个窗口的挂牌指标（样本不足的质量值为 null）。
type WindowMetrics struct {
	Window            enum.TimeWindow `json:"window"`
	SuccessRatePPM    *int32          `json:"success_rate_ppm"`
	TTFTP50MS         *int32          `json:"ttft_p50_ms"`
	Rate429PPM        *int32          `json:"rate_429_ppm"`
	EstimatedRatioPPM *int32          `json:"estimated_usage_ratio_ppm"`
	MeterDevRatioPPM  *int32          `json:"meter_dev_ratio_ppm"`
	VolumeTokens      int64           `json:"volume_tokens"`
	SampleN           int32           `json:"sample_n"`
	ComputedAt        *time.Time      `json:"computed_at"`
	// 输出吞吐（token/s × 1000）与吞吐样本数；样本不足 min_samples 为 null
	OutTPSMilli *int64 `json:"out_tps_milli"`
	TputN       int32  `json:"tput_n"`
}

// LoadWindowMetrics 读挂牌的各窗口指标（按窗口顺序）。
func LoadWindowMetrics(ctx context.Context, q db.Querier, listingID int64, minSamples int64) ([]WindowMetrics, error) {
	out, err := LoadWindowMetricsBatch(ctx, q, []int64{listingID}, minSamples)
	return out[listingID], err
}

// LoadWindowMetricsBatch 一次读取多条挂牌，保留单条读取的展示门槛及空数组约定。
func LoadWindowMetricsBatch(ctx context.Context, q db.Querier, listingIDs []int64, minSamples int64) (map[int64][]WindowMetrics, error) {
	out := make(map[int64][]WindowMetrics, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	for _, id := range listingIDs {
		out[id] = []WindowMetrics{}
	}
	rows, err := q.Query(ctx, `SELECT listing_id, time_window, success_rate_ppm, ttft_p50_ms, rate_429_ppm, estimated_usage_ratio_ppm, meter_dev_ratio_ppm,
			volume_tokens, sample_n, computed_at, out_tps_milli, tput_n FROM listing_metrics WHERE listing_id = ANY($1::bigint[]) ORDER BY listing_id, time_window`, listingIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var m WindowMetrics
		if err := rows.Scan(&id, &m.Window, &m.SuccessRatePPM, &m.TTFTP50MS, &m.Rate429PPM, &m.EstimatedRatioPPM, &m.MeterDevRatioPPM,
			&m.VolumeTokens, &m.SampleN, &m.ComputedAt, &m.OutTPSMilli, &m.TputN); err != nil {
			return nil, err
		}
		m.SuccessRatePPM = gate(m.SuccessRatePPM, m.SampleN, minSamples)
		m.TTFTP50MS = gate(m.TTFTP50MS, m.SampleN, minSamples)
		m.Rate429PPM = gate(m.Rate429PPM, m.SampleN, minSamples)
		m.EstimatedRatioPPM = gate(m.EstimatedRatioPPM, m.SampleN, minSamples)
		m.MeterDevRatioPPM = gate(m.MeterDevRatioPPM, m.SampleN, minSamples)
		m.OutTPSMilli = gateTPS(m.OutTPSMilli, m.TputN, minSamples)
		out[id] = append(out[id], m)
	}
	return out, rows.Err()
}

// VerifySummary 是最近一次已完成验真的结论摘要。
type VerifySummary struct {
	Trigger    enum.VerifyTrigger `json:"trigger"`
	Verdict    enum.Verdict       `json:"verdict"`
	FinishedAt time.Time          `json:"finished_at"`
	Groups     map[string]string  `json:"groups"` // 检测组 → 结论（报告 items.groups.<组>.status：pass/fail/gray/skip…）
}

// parseVerifyGroups 从验真报告 items 取各检测组结论。items 的结构是
// {"groups":{"identity":{"status":"pass",…},…},"planned":…}（verification.ReportItems）；
// 兼容早期按顶层键存放、字段叫 verdict / result 的格式。
func parseVerifyGroups(items []byte) map[string]string {
	out := map[string]string{}
	type group struct {
		Status  string `json:"status"`
		Verdict string `json:"verdict"`
		Result  string `json:"result"`
	}
	pick := func(g group) string {
		switch {
		case g.Status != "":
			return g.Status
		case g.Verdict != "":
			return g.Verdict
		default:
			return g.Result
		}
	}
	var wrapped struct {
		Groups map[string]json.RawMessage `json:"groups"`
	}
	if json.Unmarshal(items, &wrapped) == nil && len(wrapped.Groups) > 0 {
		for k, v := range wrapped.Groups {
			var g group
			if json.Unmarshal(v, &g) == nil {
				if st := pick(g); st != "" {
					out[k] = st
				}
			}
		}
		return out
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(items, &raw) == nil {
		for k, v := range raw {
			var g group
			if json.Unmarshal(v, &g) == nil {
				if st := pick(g); st != "" {
					out[k] = st
				}
			}
		}
	}
	return out
}

// LoadVerifySummary 读挂牌最近一次已完成的验真（没有返回 nil）。
func LoadVerifySummary(ctx context.Context, q db.Querier, listingID int64) (*VerifySummary, error) {
	out, err := LoadVerifySummaries(ctx, q, []int64{listingID})
	return out[listingID], err
}

// LoadVerifySummaries 每条挂牌只查最近一次已完成的验真，避免单独往返数据库。
func LoadVerifySummaries(ctx context.Context, q db.Querier, listingIDs []int64) (map[int64]*VerifySummary, error) {
	out := make(map[int64]*VerifySummary, len(listingIDs))
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT l.id, r.trigger, r.verdict, r.finished_at, r.items
    FROM unnest($1::bigint[]) AS l(id)
    CROSS JOIN LATERAL (
      SELECT trigger, verdict, finished_at, items FROM verification_reports
      WHERE listing_id = l.id AND verdict IS NOT NULL AND finished_at IS NOT NULL
      ORDER BY finished_at DESC, id DESC LIMIT 1
    ) r`, listingIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var s VerifySummary
		var items []byte
		var verdict int16
		if err := rows.Scan(&id, &s.Trigger, &verdict, &s.FinishedAt, &items); err != nil {
			return nil, err
		}
		s.Verdict = enum.Verdict(verdict)
		s.Groups = parseVerifyGroups(items)
		out[id] = &s
	}
	return out, rows.Err()
}

func (h *handlers) listing(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	short := r.PathValue("short_code")
	var id, seller, owner int64
	var model, asset, sellerDisplay, sellerName string
	var groupName, groupNote *string
	var status, tag, proto, kyc, verify, routeTier int16
	var self bool
	var lastVerified *time.Time
	var pausedReason *string
	var supName *string
	var supType *int16
	var oh overheadSrc
	var refIn, refOut int64
	var dp dataPolicySrc
	var gGrade *int16
	var gNew *bool
	var gAt *time.Time
	var gManual bool
	var gMetrics []byte
	err := h.d.DB.QueryRow(ctx, `
		SELECT l.id, l.seller_id, COALESCE(a.seller_id, l.seller_id), l.model_code, `+poAssetName+`, COALESCE(NULLIF(u.nickname, ''), `+poAssetName+`), `+sellerNameCol+`,
		       `+groupNameCol+`, `+groupNoteCol+`, l.status, l.source_tag, l.protocol, u.kyc_type, l.verify_status, l.route_tier,
		       COALESCE(sp.is_self_operated, false), l.last_verified_at, l.pause_reason,
		       `+overheadCols+`, mc.context_length, sup.name, sup.typ, mc.ref_price_in, mc.ref_price_out, `+dataPolicyCols+`,
		       `+gradeBadgeCols+`, g.metrics
		  FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id`+poSupplierJoin+poTermsJoin+platformJoin+`
		  JOIN models_catalog mc ON mc.model_code = l.model_code
		  LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		  LEFT JOIN seller_grades g ON g.seller_id = l.seller_id
		 WHERE l.short_code = $1 AND l.status IN ($2, $3) AND mc.status = $4`,
		short, enum.ListingListed, enum.ListingPaused, enum.CatalogEnabled).
		Scan(append(append([]any{&id, &seller, &owner, &model, &asset, &sellerDisplay, &sellerName, &groupName, &groupNote, &status, &tag, &proto, &kyc, &verify, &routeTier, &self, &lastVerified, &pausedReason},
			oh.dest()...), append(append([]any{&oh.ContextLen, &supName, &supType, &refIn, &refOut}, dp.dest()...), &gGrade, &gNew, &gAt, &gManual, &gMetrics)...)...)
	if db.IsNoRows(err) {
		return httpx.NotFound("挂牌不存在或未在售")
	}
	if err != nil {
		return err
	}
	now := h.now()
	minS := MinSamples(ctx, h.d.Settings)
	// 作废的调价和首次挂牌前已经失效的草稿价都不是公开报价，先排除再截取最近版本。
	// 草稿期就已录入的首价，从首次上架才算公开生效。
	rows, err := h.d.DB.Query(ctx, `SELECT p.price_in, p.price_out, p.price_cache_read, p.price_cache_write, p.cache_supported,
			greatest(p.effective_from, l.listed_at), p.effective_to, p.id
		FROM listing_prices p JOIN listings l ON l.id = p.listing_id
		WHERE p.listing_id = $1 AND p.canceled_at IS NULL
		  AND (p.effective_to IS NULL OR l.listed_at IS NULL OR p.effective_to > l.listed_at)
		ORDER BY p.effective_from DESC LIMIT 20`, id)
	if err != nil {
		return err
	}
	prices := []PriceVersion{}
	for rows.Next() {
		var p PriceVersion
		var cr, cw, pid int64
		var cache bool
		if err := rows.Scan(&p.PriceInMicrosPerM, &p.PriceOutMicrosPerM, &cr, &cw, &cache, &p.EffectiveFrom, &p.EffectiveTo, &pid); err != nil {
			rows.Close()
			return err
		}
		if cache {
			p.PriceCacheReadMicrosPerM, p.PriceCacheWriteMicrosPerM = &cr, &cw
		}
		p.priceID = ids.Format(ids.ListingPrice, pid)
		p.Scheduled = p.EffectiveFrom.After(now)
		p.Current = !p.Scheduled && (p.EffectiveTo == nil || p.EffectiveTo.After(now))
		prices = append(prices, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	wm, err := LoadWindowMetrics(ctx, h.d.DB, id, minS)
	if err != nil {
		return err
	}
	var s1 *int32
	var n1 int32
	for _, m := range wm {
		if m.Window == enum.TimeWindow(enum.Window1h) {
			s1, n1 = m.SuccessRatePPM, m.SampleN
		}
	}
	from := now.Truncate(6 * time.Hour).Add(-27 * 6 * time.Hour)
	pts, err := loadSeries(ctx, h.d.DB, []int64{id}, from, 6*time.Hour)
	if err != nil {
		return err
	}
	vs, err := LoadVerifySummary(ctx, h.d.DB, id)
	if err != nil {
		return err
	}
	mine := ownsListing(viewer(r), seller, owner)
	var notice *string
	if tag == enum.SourceRelay {
		c := PrivacyNoticeRelay
		notice = &c
	}
	// 附加提示词公示（M4）：按当前生效价格算每次固定成本与有效综合单价
	var curIn, curOut, curCR int64
	var current *PriceVersion
	for _, p := range prices {
		if p.Current {
			current = &p
			curIn, curOut, curCR = p.PriceInMicrosPerM, p.PriceOutMicrosPerM, p.PriceInMicrosPerM
			if p.PriceCacheReadMicrosPerM != nil {
				curCR = *p.PriceCacheReadMicrosPerM
			}
			break
		}
	}
	oh.PriceIn, oh.PriceCacheRead, oh.Composite = curIn, curCR, LoadWeights(ctx, h.d.Settings).Composite(curIn, curOut)
	oh.RefTokens = RefRequestTokens(ctx, h.d.Settings)
	oh.UnstableAbs, oh.UnstablePPM = h.d.Settings.OverheadUnstableParams(ctx)
	q := buildQuoteOverhead(oh)
	h.cache.recheckQuote(ctx, model, id, status, verify, current, q, now)
	up, err := loadUptime(ctx, h.d.DB, []int64{id}, now)
	if err != nil {
		return err
	}
	var save, disc *int64
	if curIn > 0 || curOut > 0 {
		save = SaveVsRef(LoadWeights(ctx, h.d.Settings), refIn, refOut, quoteCompareComposite(oh.Composite, q))
		disc = DiscountTenths(LoadWeights(ctx, h.d.Settings), refIn, refOut, quoteCompareComposite(oh.Composite, q))
	}
	pol := buildDataPolicy(dp, now)
	data := map[string]any{
		"save_vs_ref_ppm": save, "discount_tenths": disc, "uptime_24h": up[id],
		"data_policy": pol.DataPolicy, "data_policy_pending": pol.DataPolicyPending, "data_policy_effective_at": pol.DataPolicyEffectiveAt,
		"data_policy_updated_at": pol.DataPolicyUpdatedAt, "data_policy_source": pol.DataPolicySource,
		"overhead_bearer": q.OverheadBearer, "overhead_in_tokens": q.OverheadInTokens, "per_request_overhead_micros": q.PerRequestOverheadMicros,
		"per_request_overhead_max_micros": q.PerRequestOverheadMaxMicros, "overhead_min_tokens": q.OverheadMinTokens,
		"overhead_median_tokens": q.OverheadMedianTokens, "overhead_unstable": q.OverheadUnstable, "overhead_cache_hit_ppm": q.OverheadCacheHitPPM,
		"overhead_cache_source":            q.OverheadCacheSource,
		"effective_composite_micros_per_m": q.EffectiveCompositeMicrosPerM, "overhead_bearer_pending": q.OverheadBearerPending,
		"overhead_bearer_effective_at": q.OverheadBearerEffectiveAt, "available_context_tokens": q.AvailableContextTokens,
		"listing_id": ids.Format(ids.Listing, id), "short_code": short, "model_code": model, "model_param": model + "@" + short,
		"asset_name": asset, "status": enum.ListingStatus(status), "pause_reason": pausedReason,
		"seller_display_name": sellerDisplay, "seller_name": sellerName, "group_name": groupName, "group_note": groupNote, "seller_fold_key": SellerFoldKey(h.d.Hasher, seller), "seller_ref": SellerRef(seller),
		"source_tag": enum.SourceTag(tag), "protocol": enum.Protocol(proto), "seller_kyc_type": enum.KYCType(kyc), "self_operated": self,
		"supplier":      quoteSupplier(supName, supType),
		"verify_status": enum.VerifyStatus(verify), "last_verified_at": lastVerified, "fingerprint_exempt": tag == enum.SourceOfficial,
		"quality_tier": QualityTier(routeTier, s1, n1, minS), "privacy_notice_code": notice,
		"mine": mine, "can_buy": status == enum.ListingListed && !mine,
		"prices": prices, "metrics": wm, "quality_7d": fillSeries(pts[id], from, now, 6*time.Hour), "verification": vs,
		"seller_record": publicRecord(gMetrics, minS),
		"seller_grade":  gradeBadge(gGrade, gNew, gAt, gManual), "trust_report_url": "/api/market/listings/" + short + "/trust-report",
	}
	if r.URL.Query().Get("history") == "1" {
		history, err := loadOfferHistory(ctx, h.d.DB, id, minS, now)
		if err != nil {
			return err
		}
		data["history"] = history
	}
	httpx.OK(w, data)
	return nil
}

// ---- 筛选项与披露 ----

func (h *handlers) filters(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	rows, err := h.d.DB.Query(ctx, `
		SELECT mc.vendor, count(*) FROM models_catalog mc JOIN market_model_stats s ON s.model_code = mc.model_code
		 WHERE mc.status = $1 AND s.listing_count > 0 GROUP BY mc.vendor ORDER BY sum(s.volume_24h_tokens) DESC, mc.vendor`, enum.CatalogEnabled)
	if err != nil {
		return err
	}
	defer rows.Close()
	type vendor struct {
		Vendor     string `json:"vendor"`
		ModelCount int64  `json:"model_count"`
	}
	vendors := []vendor{}
	for rows.Next() {
		var v vendor
		if err := rows.Scan(&v.Vendor, &v.ModelCount); err != nil {
			return err
		}
		vendors = append(vendors, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// 目录与 publicModel 同样只开放已启用的模型，供搜索和自选使用。厂商计数和行情仍只看在售。
	type catalogRow struct {
		ModelCode   string      `json:"model_code"`
		DisplayName string      `json:"display_name"`
		Vendor      string      `json:"vendor"`
		Origin      enum.Origin `json:"origin"`
	}
	models, err := h.d.DB.Query(ctx, `SELECT model_code, display_name, vendor, origin FROM models_catalog
		WHERE status = $1 ORDER BY vendor, model_code`, enum.CatalogEnabled)
	if err != nil {
		return err
	}
	defer models.Close()
	items := []catalogRow{}
	for models.Next() {
		var m catalogRow
		if err := models.Scan(&m.ModelCode, &m.DisplayName, &m.Vendor, &m.Origin); err != nil {
			return err
		}
		items = append(items, m)
	}
	if err := models.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{
		"catalog":     items,
		"vendors":     vendors,
		"source_tags": enum.SourceTagCodes(),
		"origins":     enum.OriginCodes(),
		"quality": []map[string]any{
			{"code": "success_99", "min_success_rate_ppm": 990_000},
			{"code": "success_97", "min_success_rate_ppm": 970_000},
			{"code": "ttft_1s", "max_ttft_ms": 1000},
		},
	})
	return nil
}

// Notice 是一条需要明示的提示文案。
type Notice struct {
	Code          string    `json:"code"`
	Version       string    `json:"version"`
	Content       string    `json:"content"`
	EffectiveFrom time.Time `json:"effective_from"`
}

// CurrentNotices 读各 code 当前生效的披露文案（effective_from 不晚于 now 的最新版本）。code 为空表示全部。
func CurrentNotices(ctx context.Context, q db.Querier, now time.Time, code string) ([]Notice, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (code) code, version, content, effective_from FROM disclosure_versions
		WHERE effective_from <= $1 AND ($2 = '' OR code = $2) ORDER BY code, effective_from DESC, created_at DESC`, now, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Notice{}
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.Code, &n.Version, &n.Content, &n.EffectiveFrom); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (h *handlers) notices(w http.ResponseWriter, r *http.Request) error {
	ns, err := CurrentNotices(r.Context(), h.d.DB, h.now(), strings.TrimSpace(r.URL.Query().Get("code")))
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": ns})
	return nil
}
