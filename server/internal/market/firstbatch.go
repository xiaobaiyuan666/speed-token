package market

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 买家端展示规则：
//
//   - 「较官方价省 x%」save_vs_ref_ppm = (官方综合单价 − 挂牌比价单价) ÷ 官方综合单价，向下取整到 ppm。
//     官方综合单价 = composite_price_weights 加权的 (ref_price_in, ref_price_out)（参考价已按运营维护的汇率折成人民币）；
//     挂牌比价单价与报价表排序、「每次约 ¥x」同口径：纯净计费（seller）挂牌 = 综合单价；附加提示词由买家承担（buyer）挂牌 =
//     有效综合单价（综合单价 + 附加量中位数 × 按缓存命中比例折算的输入价 ÷ overhead_ref_request_tokens）。
//     参考价任一项为 0（没有参考价）、挂牌不比官方便宜、或省不到 1% 时为 null（前端不显示，不出现负数和「省 0%」）。
//     行情表、模型详情用「最低价」那一对价格（最低价只在纯净计费挂牌里取，所以就是综合单价）。
//   - 输出吞吐 out_tps_milli（token/s × 1000）：只统计流式、成功、买家没中途断开、可见输出 ≥ 20 token 的真实请求，
//     每条的生成耗时 = 结束时刻 − 首个内容分片时刻（网关计时），吞吐 = Σ 可见输出 token ÷ Σ 生成耗时（按 token 加权）。
//     可见输出 = 平台自己数的可见输出 meter_out（正文 + 随流返回的推理，不含看不到的推理），不用上游报的 usage（卖家刷不高）；
//     本条计量超容差的不计；单条超过 5000 token/s 的伪流式不计、另记 tput_burst_n。样本数 tput_n 低于 market_min_samples 时对外为 null。
//   - 24 小时可用性色条 uptime_24h：近 24 个整点小时（含当前小时）每小时一格，成功率与报价表同口径（有效成功 ÷（有效请求 − 429）），
//     level：ok ≥ 95%、degraded 80%～95%、down < 80%（与降权档位同阈值）、limited = 这一小时有请求但全是 429（被限流，算不出成功率）、
//     none = 这一小时没有请求。每格不设样本门槛，带 sample_n（有效请求数，含 429）与 err_429_n（其中 429 次数），成功率的分母是 sample_n − err_429_n。
//   - 数据政策：挂牌自报（listings.data_policy）；平台采购挂牌没填时取采购单的数据条款（data_terms，方案第 3 节「进挂牌披露」），
//     data_policy_source = seller / procurement；全部未声明为 null。

// MinSaveVsRefPPM 是「较官方价省 x%」的显示下限（省不到 1% 不显示）。
const MinSaveVsRefPPM = 10_000

// SaveVsRef 按上面的口径算「较官方价省」比例（ppm）；不显示时返回 nil。
func SaveVsRef(w Weights, refIn, refOut, cmpComposite int64) *int64 {
	if refIn <= 0 || refOut <= 0 || cmpComposite < 0 {
		return nil
	}
	ref := w.Composite(refIn, refOut)
	if ref <= 0 || cmpComposite >= ref {
		return nil
	}
	v := (ref - cmpComposite) * 1_000_000 / ref
	if v < MinSaveVsRefPPM {
		return nil
	}
	return &v
}

// quoteCompareComposite 是挂牌的比价单价（buyer 挂牌用有效综合单价）。
func quoteCompareComposite(composite int64, o QuoteOverhead) int64 {
	if o.EffectiveCompositeMicrosPerM != nil && *o.EffectiveCompositeMicrosPerM > composite {
		return *o.EffectiveCompositeMicrosPerM
	}
	return composite
}

// 可用性色条的档位。
const (
	UptimeOK       = "ok"
	UptimeDegraded = "degraded"
	UptimeDown     = "down"
	UptimeLimited  = "limited" // 有请求但全是 429
	UptimeNone     = "none"
)

// UptimeSlot 是可用性色条的一格（1 小时）。
type UptimeSlot struct {
	T time.Time `json:"t"`
	// SampleN 是有效请求数（含 429）；Err429N 是其中的 429 次数；成功率 = 有效成功 ÷（SampleN − Err429N）
	SampleN        int64  `json:"sample_n"`
	Err429N        int64  `json:"err_429_n"`
	SuccessRatePPM *int64 `json:"success_rate_ppm"`
	Level          string `json:"level"`
	// 平台探测：这一格的探测次数；source = "probe" 表示这一格的成功率与档位来自平台探测
	ProbeN int64  `json:"probe_n"`
	Source string `json:"source,omitempty"`
}

func uptimeLevel(p Point) string {
	probe := p.Source == SourceProbe
	if p.SampleN <= 0 && !probe {
		return UptimeNone
	}
	if p.SuccessRatePPM == nil {
		if probe {
			return UptimeNone
		}
		return UptimeLimited
	}
	switch {
	case *p.SuccessRatePPM >= 950_000:
		return UptimeOK
	case *p.SuccessRatePPM >= 800_000:
		return UptimeDegraded
	}
	return UptimeDown
}

// uptimeFrom 是近 24 小时色条的起点（当前整点往前 23 小时，共 24 格）。
func uptimeFrom(now time.Time) time.Time { return now.Truncate(time.Hour).Add(-23 * time.Hour) }

// loadUptime 读一组挂牌近 24 小时的可用性色条（每个挂牌固定 24 格）。
func loadUptime(ctx context.Context, q db.Querier, listingIDs []int64, now time.Time) (map[int64][]UptimeSlot, error) {
	out := map[int64][]UptimeSlot{}
	if len(listingIDs) == 0 {
		return out, nil
	}
	from := uptimeFrom(now)
	pts, err := loadSeries(ctx, q, listingIDs, from, time.Hour)
	if err != nil {
		return nil, err
	}
	for _, id := range listingIDs {
		filled := fillSeries(pts[id], from, now, time.Hour)
		slots := make([]UptimeSlot, 0, len(filled))
		for _, p := range filled {
			slots = append(slots, UptimeSlot{T: p.T, SampleN: p.SampleN, Err429N: p.e429, SuccessRatePPM: p.SuccessRatePPM, Level: uptimeLevel(p), ProbeN: p.ProbeN, Source: p.Source})
		}
		out[id] = slots
	}
	return out, nil
}

// QuoteDataPolicy 是挂牌的数据政策公示（报价表与挂牌详情共用）。
type QuoteDataPolicy struct {
	// DataPolicy 为 null = 全部未声明（前端显示「未声明」）；对象里某项为 null = 该项未声明
	DataPolicy *datapolicy.Policy `json:"data_policy"`
	// 公示中的变更（对买家更不利的变更 24 小时后生效）；{} = 届时撤回全部声明；没有为 null
	DataPolicyPending     *datapolicy.Policy `json:"data_policy_pending"`
	DataPolicyEffectiveAt *time.Time         `json:"data_policy_effective_at"`
	DataPolicyUpdatedAt   *time.Time         `json:"data_policy_updated_at"`
	// seller（卖家自报）/ procurement（平台采购挂牌取采购单数据条款）；未声明为 null
	DataPolicySource *string `json:"data_policy_source"`
}

// dataPolicySrc 是算数据政策公示的输入（列见 dataPolicyCols）。
type dataPolicySrc struct {
	Cur, Pending []byte
	EffAt, UpdAt *time.Time
	POTerms      []byte
}

// dataPolicyCols 要求查询里 l = listings，并带 poTermsJoin。
const dataPolicyCols = `l.data_policy, l.data_policy_pending, l.data_policy_effective_at, l.data_policy_updated_at, pot.data_terms`

// poTermsJoin 取平台采购挂牌所属采购单的数据条款（不含供应商名称、采购价）。
const poTermsJoin = ` LEFT JOIN LATERAL (SELECT po.data_terms FROM purchase_order_items poi JOIN purchase_orders po ON po.id = poi.po_id
	  WHERE poi.id = l.po_item_id) pot ON true`

func (s *dataPolicySrc) dest() []any {
	return []any{&s.Cur, &s.Pending, &s.EffAt, &s.UpdAt, &s.POTerms}
}

func buildDataPolicy(s dataPolicySrc, now time.Time) QuoteDataPolicy {
	passed := s.EffAt != nil && !s.EffAt.After(now)
	cur, pending := datapolicy.Effective(s.Cur, s.Pending, passed)
	o := QuoteDataPolicy{DataPolicy: cur, DataPolicyUpdatedAt: s.UpdAt}
	if passed {
		o.DataPolicyUpdatedAt = s.EffAt
	}
	if pending != nil {
		o.DataPolicyPending, o.DataPolicyEffectiveAt = pending, s.EffAt
	}
	switch {
	case cur != nil:
		v := "seller"
		o.DataPolicySource = &v
	case pending == nil && len(s.Cur) == 0:
		if p := datapolicy.Lenient(s.POTerms); p != nil {
			v := "procurement"
			o.DataPolicy, o.DataPolicySource, o.DataPolicyUpdatedAt = p, &v, nil
		}
	}
	return o
}

// ---- 7 天趋势 ----

// loadModelSeries 读一组挂牌合计的分桶曲线（模型级趋势，口径同 loadSeries）。
func loadModelSeries(ctx context.Context, q db.Querier, listingIDs []int64, from time.Time, step time.Duration) ([]Point, error) {
	pts, err := loadSeriesBy(ctx, q, listingIDs, from, step, false)
	if err != nil {
		return nil, err
	}
	return pts[0], nil
}

// trend 是 GET /api/market/models/{code}/trend?range=7d|24h：模型全部在售挂牌合计的成功率、首字延迟、输出吞吐曲线
// （7 天按 6 小时、24 小时按 1 小时分桶），模型详情页「7 天趋势」用；逐挂牌的曲线仍走 /metrics。
// 这个接口每次要现场汇总模型下全部在售挂牌的明细桶（挂牌数没有上限），所以按 model_code + range 走 Redis 缓存 TrendTTL（60 秒），
// 同一进程内并发的未命中用 singleflight 合并成一次查询。
func (h *handlers) trend(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	m, err := publicModel(ctx, h.d.DB, r.PathValue("code"))
	if err != nil {
		return err
	}
	rg := r.URL.Query().Get("range")
	if rg == "" {
		rg = "7d"
	}
	if _, _, err := rangeParam(rg, h.now()); err != nil {
		return err
	}
	key := h.cache.trendKey(m.Code, rg)
	body, hit := h.cache.get(ctx, key)
	if !hit || !json.Valid(body) {
		v, err, _ := h.sf.Do(key, func() (any, error) {
			// 合并后的查询不受某一个请求取消的影响
			b, err := h.loadTrend(context.WithoutCancel(ctx), m.Code, rg)
			if err == nil {
				h.cache.set(ctx, key, b, TrendTTL)
			}
			return b, err
		})
		if err != nil {
			return err
		}
		body = v.([]byte)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(TrendTTL.Seconds())))
	_, _ = w.Write(body)
	return nil
}

// loadTrend 现场汇总一次趋势（返回接口的 JSON 正文）。
func (h *handlers) loadTrend(ctx context.Context, code, rg string) ([]byte, error) {
	now := h.now()
	from, step, err := rangeParam(rg, now)
	if err != nil {
		return nil, err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT id FROM listings WHERE model_code = $1 AND status = $2`, code, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	var lids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		lids = append(lids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var pts []Point
	if len(lids) > 0 {
		if pts, err = loadModelSeries(ctx, h.d.DB, lids, from, step); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"model_code": code, "range": rangeName(step), "step_seconds": int(step.Seconds()),
		"from": from.UTC(), "to": now.UTC(), "listing_count": len(lids), "min_samples": MinSamples(ctx, h.d.Settings),
		"points": fillSeries(pts, from, now, step)})
}
