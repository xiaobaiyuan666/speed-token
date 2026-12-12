package pricing

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
)

// 路由分与权重。平台服务费率、来源标签不参与；自营与第三方同一公式。
//
//	P_i  = 每个成功应答的期望成本（对照 OpenRouter 的 cost per good answer）
//	     = 综合单价（输入价按模型的缓存命中率折算）÷ max(成功率, 0.5)；Sp = P_min ÷ P_i
//	       · 缓存折算：输入价 = (1 − h) × 输入价 + h × 缓存读价，h 是该模型全部在售挂牌近 7 天的缓存命中率（按模型取、不按挂牌取，
//	         免得买家用法不同造成的差别算到卖家头上；模型样本不足 h = 0）；不支持缓存的挂牌缓存读按输入价算，所以命中率高的模型里
//	         支持缓存、缓存价低的挂牌更占优；
//	       · 重试成本：失败的请求平台不计费，但买家要等一次重试，等价于为同一个应答多付时间；按成功率折算后，成功率低的挂牌即使便宜也排不到前面。
//	         成功率用下面与验真基线混合后的值，下限 0.5（再低已进兜底层）；
//	Ss   = clamp((SR − 0.80) ÷ (0.995 − 0.80), 0, 1)
//	Sl   = clamp(TTFT_min ÷ TTFT_i, 0, 1)
//	score = 0.5 Sp + 0.3 Ss + 0.2 Sl
//	weight = max(1, round(100 × score³ × 降权系数))
//
// 样本少于 minSamples 时 SR、TTFT 用验真基线与实际数据按样本量线性混合；1 小时成功率 < 80% 且样本 ≥ 50 进兜底层（order=2）；
// 降权系数：成功率 80%–95% × 0.3、计量超容差占比 > metering_mismatch_warn × 0.3、估算 usage 占比 > estimated_usage_max × 0.3；
// 附加提示词：buyer 挂牌（附加量计入）的 P_i 用有效综合单价 = 综合单价 + 附加量中位数 × 折算输入价 ÷ overhead_ref_request_tokens
// （折算输入价 = 命中比例 × 缓存读价 +（1 − 命中比例）× 输入价，命中比例未知按 0；即按每次期望成本比价，上限 max 不参与比价）；
// P_min 只在 seller 挂牌里取（组里没有 seller 挂牌时才在全组取），buyer 挂牌的 Sp 截断到 1——seller 挂牌的权重与组里没有 buyer 挂牌时相同。
// 新挂牌（未满 new_listing_days）组内份额不超过 new_listing_share_cap（组内只有它一个时不限）；权重相对上次写入变化超过 10% 或分层变化才写引擎。
// 卖家等级：卖家为「观察」时降权系数再乘 seller_grade_watch_weight_ppm（默认 0.5）；「暂停」的卖家挂牌已经是 PAUSED，不在这里。

// WeightInput 是一个挂牌的权重输入。
type WeightInput struct {
	ListingID    int64
	Composite    float64 // 综合单价；buyer 挂牌为有效综合单价（含每次固定成本的折算）
	Buyer        bool    // 附加提示词计入（overhead_bearer = buyer）：不参与 P_min
	SR           *float64
	TTFTms       *float64
	Samples      int64
	BaseTTFTms   *float64 // 验真基线（最近一次通过的验真报告）
	MeterDevPPM  *int64
	EstimatedPPM *int64
	New          bool // 新挂牌扶持期内
	Override     *int
	// GradeFactor 是卖家等级的降权系数：等级为「观察」时 = seller_grade_watch_weight_ppm ÷ 10⁶（默认 0.5），其他为 1；0 按 1 处理
	GradeFactor float64
}

// WeightParams 是权重计算的可配置参数。
type WeightParams struct {
	MinSamples      int64
	MeterWarnPPM    int64
	EstimatedMaxPPM int64
	NewShareCapPPM  int64
}

// WeightResult 是计算结果。
type WeightResult struct {
	ListingID int64
	Score     float64
	Weight    int
	Tier      int16
}

func clamp01(x float64) float64 { return math.Max(0, math.Min(1, x)) }

// CostPerGoodAnswer 是每个成功应答的期望成本：综合单价 ÷ max(成功率, 0.5)；成功率不在 (0, 1] 内按 1。
func CostPerGoodAnswer(composite, sr float64) float64 {
	if composite <= 0 {
		return 0
	}
	if sr <= 0 || sr > 1 {
		sr = 1
	}
	return composite / math.Max(sr, 0.5)
}

// CacheBlendedIn 是按模型缓存命中率折算的输入价：(1 − h) × 输入价 + h × 缓存读价；挂牌不支持缓存时缓存读按输入价算。
// hitPPM 超出 [0, 10⁶] 截断。
func CacheBlendedIn(in, cacheRead int64, supported bool, hitPPM int64) int64 {
	hitPPM = max(0, min(hitPPM, 1_000_000))
	if !supported || cacheRead <= 0 || cacheRead > in {
		return in
	}
	return (in*(1_000_000-hitPPM) + cacheRead*hitPPM + 500_000) / 1_000_000
}

// ComputeWeights 计算同一模型组内各挂牌的路由分、权重与分层（纯函数，便于测试）。
func ComputeWeights(in []WeightInput, p WeightParams) []WeightResult {
	if len(in) == 0 {
		return nil
	}
	if p.MinSamples <= 0 {
		p.MinSamples = 50
	}
	type mid struct {
		sr, ttft float64
		hasTTFT  bool
	}
	ms := make([]mid, len(in))
	pmin := math.Inf(1)
	tmin := math.Inf(1)
	hasSeller := false
	for _, x := range in {
		hasSeller = hasSeller || !x.Buyer
	}
	cost := make([]float64, len(in)) // 每个成功应答的期望成本
	for i, x := range in {
		// 成功率：基线 1.0（验真已通过）与实际按样本量混合
		base := 1.0
		sr := base
		if x.SR != nil {
			if x.Samples >= p.MinSamples {
				sr = *x.SR
			} else {
				n := float64(x.Samples)
				sr = (n**x.SR + (float64(p.MinSamples)-n)*base) / float64(p.MinSamples)
			}
		}
		ms[i].sr = sr
		cost[i] = CostPerGoodAnswer(x.Composite, sr)
		if cost[i] > 0 && cost[i] < pmin && (!x.Buyer || !hasSeller) {
			pmin = cost[i]
		}
		var t float64
		switch {
		case x.TTFTms != nil && *x.TTFTms > 0 && (x.Samples >= p.MinSamples || x.BaseTTFTms == nil):
			t = *x.TTFTms
		case x.TTFTms != nil && *x.TTFTms > 0 && x.BaseTTFTms != nil:
			n := float64(x.Samples)
			t = (n**x.TTFTms + (float64(p.MinSamples)-n)**x.BaseTTFTms) / float64(p.MinSamples)
		case x.BaseTTFTms != nil && *x.BaseTTFTms > 0:
			t = *x.BaseTTFTms
		}
		if t > 0 {
			ms[i].ttft, ms[i].hasTTFT = t, true
			if t < tmin {
				tmin = t
			}
		}
	}
	out := make([]WeightResult, len(in))
	for i, x := range in {
		sp := 1.0
		if cost[i] > 0 && !math.IsInf(pmin, 1) {
			sp = clamp01(pmin / cost[i]) // buyer 挂牌的有效单价可能低于 P_min（seller 里取），截断到 1
		}
		ss := clamp01((ms[i].sr - 0.80) / (0.995 - 0.80))
		sl := 1.0
		if ms[i].hasTTFT && !math.IsInf(tmin, 1) {
			sl = clamp01(tmin / ms[i].ttft)
		}
		score := 0.5*sp + 0.3*ss + 0.2*sl
		factor := 1.0
		tier := enum.TierNormal
		enough := x.Samples >= p.MinSamples
		if x.SR != nil && enough {
			switch {
			case *x.SR < 0.80:
				tier = enum.TierFallback
			case *x.SR < 0.95:
				factor *= 0.3
			}
		}
		if enough && x.MeterDevPPM != nil && p.MeterWarnPPM > 0 && *x.MeterDevPPM > p.MeterWarnPPM {
			factor *= 0.3
		}
		if enough && x.EstimatedPPM != nil && p.EstimatedMaxPPM > 0 && *x.EstimatedPPM > p.EstimatedMaxPPM {
			factor *= 0.3
		}
		if x.GradeFactor > 0 && x.GradeFactor < 1 {
			factor *= x.GradeFactor // 卖家等级「观察」（30 天汇总，不看本挂牌 1 小时样本是否充足）
		}
		w := int(math.Round(100 * score * score * score * factor))
		if w < 1 {
			w = 1
		}
		out[i] = WeightResult{ListingID: x.ListingID, Score: score, Weight: w, Tier: tier}
	}
	for i, x := range in {
		if x.Override != nil && *x.Override >= 1 {
			out[i].Weight = *x.Override
		}
	}
	// 新挂牌份额上限：w_new ≤ cap / (1 − cap) × Σ 同层其他非新挂牌（运营指定了权重的不再限制）
	if p.NewShareCapPPM > 0 && p.NewShareCapPPM < 1_000_000 && len(in) > 1 {
		capf := float64(p.NewShareCapPPM) / 1e6
		for i, x := range in {
			if !x.New || x.Override != nil {
				continue
			}
			var others float64
			for k := range in {
				if k != i && out[k].Tier == out[i].Tier && !in[k].New {
					others += float64(out[k].Weight)
				}
			}
			if others == 0 {
				continue
			}
			limit := int(math.Floor(capf / (1 - capf) * others))
			if limit < 1 {
				limit = 1
			}
			if out[i].Weight > limit {
				out[i].Weight = limit
			}
		}
	}
	return out
}

// RunWeights 是 pricing.weights：按 listing_metrics 的 1 小时窗口重算在售挂牌的权重与分层，变化时写 listings 并入队 deployment.upsert；
// 同时把 route_score、weight 写回 listing_metrics 的 1 小时行（行由 market 聚合生成），并重算各模型的低余额阈值。
func RunWeights(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	w := CompositeWeights(ctx, d.Settings)
	params := WeightParams{
		MinSamples:      settingInt(ctx, d.Settings, settings.MarketMinSamples, 50),
		MeterWarnPPM:    settingInt(ctx, d.Settings, "metering_mismatch_warn_ppm", 20_000),
		EstimatedMaxPPM: settingInt(ctx, d.Settings, "estimated_usage_max_ppm", 50_000),
		NewShareCapPPM:  settingInt(ctx, d.Settings, "new_listing_share_cap_ppm", 100_000),
	}
	newDays := settingInt(ctx, d.Settings, "new_listing_days", 14)
	refTokens := settingInt(ctx, d.Settings, settings.OverheadRefRequestTokens, 4000)
	watchFactor := float64(settingInt(ctx, d.Settings, "seller_grade_watch_weight_ppm", 500_000)) / 1e6
	if watchFactor <= 0 || watchFactor > 1 {
		watchFactor = 0.5
	}
	rows, err := d.DB.Query(ctx, `
		SELECT l.id, l.model_code, p.price_in, p.price_out, p.price_cache_read, p.cache_supported,
		       COALESCE(m7.cache_read_tokens, 0), COALESCE(m7.cache_input_tokens, 0), COALESCE(m7.cache_req_n, 0), l.overhead_bearer,
		       COALESCE(l.overhead_median_tokens, l.overhead_in_tokens, 0), COALESCE(l.overhead_cache_ppm, -1),
		       l.listed_at, l.weight, l.route_tier, l.weight_override,
		       m.success_rate_ppm, m.ttft_p50_ms, COALESCE(m.sample_n, 0), m.meter_dev_ratio_ppm, m.estimated_usage_ratio_ppm,
		       (SELECT r.ttft_ms FROM verification_reports r WHERE r.listing_id = l.id AND r.verdict IN (1, 3) AND r.ttft_ms IS NOT NULL
		         ORDER BY r.started_at DESC LIMIT 1),
		       COALESCE(g.grade, 2)
		  FROM listings l
		  JOIN listing_prices p ON p.id = l.current_price_id
		  LEFT JOIN listing_metrics m ON m.listing_id = l.id AND m.time_window = $2
		  LEFT JOIN listing_metrics m7 ON m7.listing_id = l.id AND m7.time_window = $3
		  LEFT JOIN seller_grades g ON g.seller_id = l.seller_id
		 WHERE l.status = $1
		 ORDER BY l.model_code, l.id`, enum.ListingListed, enum.Window1h, enum.Window7d)
	if err != nil {
		return err
	}
	type cur struct {
		weight int
		tier   int16
	}
	// 缓存折算要用模型级命中率，先把行读完再算综合单价
	type priced struct {
		pin, pout, pcr    int64
		cacheOK           bool
		bearer            int16
		ohTokens, ohCache int64
	}
	prices := map[int64]priced{}
	type cacheAgg struct{ read, input, n int64 }
	modelCache := map[string]*cacheAgg{}
	groups := map[string][]WeightInput{}
	current := map[int64]cur{}
	var order []string
	for rows.Next() {
		var x WeightInput
		var code string
		var pin, pout, pcr, ohTokens, ohCache, cRead, cIn, cN int64
		var cacheOK bool
		var bearer int16
		var listedAt *time.Time
		var weight int
		var tier int16
		var sr, ttft, base *int64
		var grade int16
		if err := rows.Scan(&x.ListingID, &code, &pin, &pout, &pcr, &cacheOK, &cRead, &cIn, &cN, &bearer, &ohTokens, &ohCache, &listedAt, &weight, &tier, &x.Override, &sr, &ttft, &x.Samples,
			&x.MeterDevPPM, &x.EstimatedPPM, &base, &grade); err != nil {
			rows.Close()
			return err
		}
		if grade == 3 { // seller_grades.grade 3 = 观察（market.GradeWatch）
			x.GradeFactor = watchFactor
		}
		prices[x.ListingID] = priced{pin, pout, pcr, cacheOK, bearer, ohTokens, ohCache}
		if modelCache[code] == nil {
			modelCache[code] = &cacheAgg{}
		}
		modelCache[code].read, modelCache[code].input, modelCache[code].n = modelCache[code].read+cRead, modelCache[code].input+cIn, modelCache[code].n+cN
		x.Buyer = bearer == enum.OverheadBuyer
		if sr != nil {
			v := float64(*sr) / 1e6
			x.SR = &v
		}
		if ttft != nil {
			v := float64(*ttft)
			x.TTFTms = &v
		}
		if base != nil {
			v := float64(*base)
			x.BaseTTFTms = &v
		}
		x.New = listedAt != nil && now.Sub(*listedAt) < time.Duration(newDays)*24*time.Hour
		if _, ok := groups[code]; !ok {
			order = append(order, code)
		}
		groups[code] = append(groups[code], x)
		current[x.ListingID] = cur{weight, tier}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, code := range order {
		// 模型级缓存命中率（近 7 天、全部在售挂牌合计）；请求数不足样本下限按 0（即不折算，与改动前一致）
		var hit int64
		if c := modelCache[code]; c != nil && c.input > 0 && c.n >= params.MinSamples {
			hit = min(c.read*1_000_000/c.input, 1_000_000)
		}
		for i := range groups[code] {
			x := &groups[code][i]
			pr := prices[x.ListingID]
			x.Composite = float64(w.Composite(moneyUP(CacheBlendedIn(pr.pin, pr.pcr, pr.cacheOK, hit)), moneyUP(pr.pout)))
			if x.Buyer {
				// 每次固定成本按期望值比价——附加量中位数 × 按缓存命中比例折算的输入价（未知按全价）
				x.Composite = overhead.EffectiveComposite(x.Composite, pr.ohTokens, overhead.BlendedInPrice(pr.ohCache, pr.pin, pr.pcr), refTokens)
			}
		}
		for _, res := range ComputeWeights(groups[code], params) {
			c := current[res.ListingID]
			scorePPM := int(math.Round(res.Score * 1e6))
			changed := res.Tier != c.tier || c.weight <= 0 || math.Abs(float64(res.Weight-c.weight))/float64(c.weight) > 0.10
			err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
				if changed {
					tag, err := tx.Exec(ctx, `UPDATE listings SET weight = $2, route_tier = $3, route_score_ppm = $4 WHERE id = $1 AND status = $5`,
						res.ListingID, res.Weight, res.Tier, scorePPM, enum.ListingListed)
					if err != nil {
						return err
					}
					if tag.RowsAffected() == 0 {
						return nil
					}
					if _, err := listingsync.Enqueue(ctx, tx, res.ListingID, outbox.KindDeploymentUpsert, "weights"); err != nil {
						return err
					}
				} else if _, err := tx.Exec(ctx, `UPDATE listings SET route_score_ppm = $2 WHERE id = $1`, res.ListingID, scorePPM); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `UPDATE listing_metrics SET route_score = $2, weight = $3 WHERE listing_id = $1 AND time_window = $4`,
					res.ListingID, scorePPM, res.Weight, enum.Window1h)
				return err
			})
			if err != nil {
				d.Log.Error("pricing: weight update failed", "listing", ids.Format(ids.Listing, res.ListingID), "err", err)
			}
		}
	}
	return RecomputeLowBalance(ctx, d.DB, "", now)
}

type adminPatchReq struct {
	WeightOverride json.RawMessage `json:"weight_override"` // 整数 ≥ 1，或 null 取消人工权重（恢复按公式）
	Note           string          `json:"note"`
}

// PATCH /api/admin/listings/{id}（运营改权重；不能改卖家挂牌价——请求体只接受 weight_override、note）
func adminPatchListing(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req adminPatchReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if len(req.WeightOverride) == 0 {
			return httpx.BadRequest("weight_override 必填（整数 ≥ 1，或 null 恢复按公式计算）")
		}
		var override *int
		if string(req.WeightOverride) != "null" {
			var v int
			if err := json.Unmarshal(req.WeightOverride, &v); err != nil || v < 1 || v > 1_000_000 {
				return httpx.BadRequest("weight_override 取 1–1,000,000 的整数或 null")
			}
			override = &v
		}
		var out map[string]any
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			var status int16
			var before *int
			var weight int
			err := tx.QueryRow(r.Context(), `SELECT status, weight_override, weight FROM listings WHERE id = $1 FOR UPDATE`, lid).Scan(&status, &before, &weight)
			if db.IsNoRows(err) {
				return httpx.NotFound("挂牌不存在")
			}
			if err != nil {
				return err
			}
			newWeight := weight
			if override != nil {
				newWeight = *override
			}
			if _, err := tx.Exec(r.Context(), `UPDATE listings SET weight_override = $2, weight = $3 WHERE id = $1`, lid, override, newWeight); err != nil {
				return err
			}
			if (status == enum.ListingListed || status == enum.ListingPaused) && newWeight != weight {
				if _, err := listingsync.Enqueue(r.Context(), tx, lid, outbox.KindDeploymentUpsert, "weight_override"); err != nil {
					return err
				}
			}
			out = map[string]any{"listing_id": ids.Format(ids.Listing, lid), "weight_override": override, "weight": newWeight}
			return audit.Write(r.Context(), tx, audit.Entry{Action: "listing.weight_override", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				Before: map[string]any{"weight_override": before, "weight": weight, "note": nil}, After: map[string]any{"weight_override": override, "weight": newWeight, "note": req.Note}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}
