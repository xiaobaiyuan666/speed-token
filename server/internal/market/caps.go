package market

import (
	"context"

	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// ---- 挂牌能力标记与「承诺 vs 实测」----
//
// 报价表与可信报告展示：工具调用、图片输入、JSON 模式三项能力的核实状态（none / declared / supported / unsupported），
// 卖家承诺的上下文长度、最大输出、目标首字延迟 P50，以及首字延迟 P50 的实测值与是否达成。
// 实测首字延迟 P50 优先取近 7 天真实流量（listing_metrics 7d，样本不足 market_min_samples 不用），
// 没有时取验真基线 V3 的探针 P50（source = probe）；都没有为 null（status = unknown）。

// RuleTTFTPromiseMissed 是可信报告偏差项：实测首字延迟 P50 高于卖家承诺（稳定组）。
const RuleTTFTPromiseMissed = "ttft_p50_promise_missed"

// QuoteCaps 是报价表一行与可信报告共用的能力与承诺字段。
type QuoteCaps struct {
	Capabilities caps.View    `json:"capabilities"`
	Promise      QuotePromise `json:"promise"`
}

// QuotePromise 是「承诺 vs 实测」。上下文、最大输出只有承诺值（平台不单独实测上限）；首字延迟有实测对比。
type QuotePromise struct {
	ContextLen *int         `json:"context_length"`
	MaxOutput  *int         `json:"max_output"`
	TTFTP50    caps.Promise `json:"ttft_p50_ms"`
	// TTFTSource：traffic 近 7 天真实流量 / probe 验真探针 / 空 = 无实测
	TTFTSource string `json:"ttft_source,omitempty"`
}

// buildQuoteCaps 由能力行与实测首字延迟组装（measured7d 已按样本门槛过滤；probe 是基线探针 P50）。
func buildQuoteCaps(raw caps.Raw, measured7d *int32, probe *int64) QuoteCaps {
	out := QuoteCaps{Capabilities: raw.View(), Promise: QuotePromise{ContextLen: raw.ContextLen, MaxOutput: raw.MaxOutput}}
	var declared, measured *int64
	if raw.TTFTP50MS != nil {
		v := int64(*raw.TTFTP50MS)
		declared = &v
	}
	switch {
	case measured7d != nil && *measured7d > 0:
		v := int64(*measured7d)
		measured, out.Promise.TTFTSource = &v, "traffic"
	case probe != nil && *probe > 0:
		measured, out.Promise.TTFTSource = probe, "probe"
	}
	out.Promise.TTFTP50 = caps.TTFTPromise(declared, measured)
	return out
}

// loadCapsRows 批量读挂牌的能力行（报价表用；读不到的挂牌为零值）。
func loadCapsRows(ctx context.Context, q db.Querier, idList []int64) (map[int64]caps.Raw, error) {
	out := make(map[int64]caps.Raw, len(idList))
	if len(idList) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT l.id, `+caps.Cols+` FROM listings l WHERE l.id = ANY($1)`, idList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r caps.Raw
		if err := rows.Scan(append([]any{&id}, r.Dest()...)...); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// fillCaps 填可信报告的能力与承诺。平台采购挂牌本身不验真，没核实过时取同资产开放挂牌的核实结果，声明仍用本挂牌的。
func (rep *TrustReport) fillCaps(ctx context.Context, q db.Querier, minS int64, id int64, verifyIDs []int64, bm BaselineMetrics) error {
	m, err := loadCapsRows(ctx, q, verifyIDs)
	if err != nil {
		return err
	}
	raw := m[id]
	if raw.VerifiedAt == nil {
		for _, vid := range verifyIDs[1:] {
			if src, ok := m[vid]; ok && src.VerifiedAt != nil {
				raw.Tools, raw.Vision, raw.JSON, raw.VerifiedAt = src.Tools, src.Vision, src.JSON, src.VerifiedAt
				break
			}
		}
	}
	var ttft *int32
	var n int64
	if err := q.QueryRow(ctx, `SELECT ttft_p50_ms, COALESCE(sample_n, 0) FROM listing_metrics WHERE listing_id = $1 AND time_window = $2`,
		id, enum.Window7d).Scan(&ttft, &n); err != nil && !db.IsNoRows(err) {
		return err
	}
	if n < minS {
		ttft = nil
	}
	c := buildQuoteCaps(raw, ttft, bm.TTFTP50MS)
	rep.Caps = &c
	if c.Promise.TTFTP50.Status == "missed" {
		rep.flag("stability", "ttft_p50", RuleTTFTPromiseMissed, c.Promise.TTFTP50.Declared, c.Promise.TTFTP50.Measured, "ms")
	}
	return nil
}

func init() {
	// 方法说明页的规则文案（不改 trust_method.go 的表）
	methodRules[RuleTTFTPromiseMissed] = "近 7 天首字延迟 P50（流量不足时取验真探针）高于卖家承诺的目标首字延迟"
}
