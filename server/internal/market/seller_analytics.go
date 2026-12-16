package market

// 卖家经营分析：撮合市场的核心循环——卖家看到自己被选中的份额和价格位置，才会良性降价、补质量。
//
// 接口（卖家中心，只读，只看本人挂牌）：
//   GET /api/console/sell/analytics?days=7|30&model=<model_code>
//     本人在售 / 暂停的挂牌（以及统计期内有数据的已下架挂牌）逐个给出：路由份额、同模型价格位置、请求数、成功率、首字延迟、
//     成交收入、失败原因分布、经营提示；另按模型汇总，并给出所选范围的按日趋势。model 可选，只看该模型。
//   GET /api/console/sell/analytics/listings/{id}?days=7|30
//     单个挂牌的同样指标、按日趋势和调价前后比较。不是本人的挂牌一律 404（不暴露是否存在）。
//
// 口径：
//   - 统计期：北京时间自然日，含今天，往前共 days 天（默认 7，最多 30，与 listing_stats_5m 保留 35 天对齐）。
//   - 路由份额 = selected_n ÷ candidate_n（listing_route_daily，网关在每次选路时给候选集里的每个挂牌记一次候选、最终转发的记一次选中；
//     只记买家请求）。同模型平均份额 = 该模型全部挂牌 Σselected ÷ Σcandidate（每个请求恰好选中一个，所以它也等于「每个请求平均候选数」的倒数，
//     是「大家平分」时的份额基准）。市场占比 = 本人在该模型被选中次数 ÷ 该模型全部被选中次数（只给比例，不给全市场的绝对量）。
//   - 价格位置：同模型在售（LISTED）挂牌按当前生效价格（未撤销的有效区间）的综合单价比较（比例同 composite_price_weights，默认 3:1），
//     cheaper = 比你便宜的其他在售挂牌数，total = 其他在售挂牌数 + 1（含你自己，暂停的挂牌也按「假如恢复在售」放进去比）；
//     位置 pos = cheaper ÷ (total − 1)，0 表示最便宜、1 表示最贵；total < 3 时不分档。
//   - 请求数、成功率、首字延迟：listing_stats_5m（与行情、质量报告同一口径：有效请求 = req_n − reversed_related_n；
//     成功率 = 有效成功 ÷（有效请求 − 429）；首字延迟 = 各桶 P50 按请求数加权平均）。同模型中位数取 listing_metrics 7 天 / 30 天窗口、
//     样本数 ≥ market_min_samples 的在售挂牌。
//   - 扣费买家按账号去重，复购买家至少两个北京自然日有正扣费，按查询范围、模型和挂牌分别计算。
//   - 成交收入：usage_records 已计费（billing_state = 1）的 seller_income 按请求时刻的北京日汇总；不含验真补偿、冲正与调整，以对账单为准。
//   - 失败原因：usage_records 未计费（失败，billing_state = 2）的记录按状态码 / 错误码 / 是否买家断开归类（failClass）；
//     与成功率同口径，买家侧错误（400、413、403）不计。智能路由整组失败的兜底归因（listing_id 为空、只记在 attributed_listing_ids）
//     不在这里展开（没有索引可用，且不知道引擎实际试了谁），只计入成功率。
//   - 经营提示（buildHints）：只说现象与可以考虑的方向，不承诺调整后的效果；页面另有一句免责说明。
//
// 查询都走现有索引：listings_seller_status_idx、listing_route_daily 主键与 day 索引、listing_stats_5m 主键、
// usage_records_seller_idx（seller_id, request_time）、listings_model_status_idx、listing_metrics 主键。

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// analyticsMaxListings 防止极端情况下一次算太多挂牌（正常卖家远少于此）。
const analyticsMaxListings = 500

// AnalyticsNotice 是页面固定的免责说明（经营提示不承诺结果）。
const AnalyticsNotice = "经营提示只根据统计期内的数据给出参考方向，份额还受买家路由偏好、调用量和其他卖家变动影响，平台不承诺调整后的效果。"

// 失败原因分类。
const (
	FailRateLimited  = "rate_limited"  // 上游限速（429）
	FailTimeout      = "timeout"       // 上游超时
	FailUpstream     = "upstream_5xx"  // 上游报错（5xx）
	FailStreamBroken = "stream_broken" // 已开始输出后中途中断
	FailRejected     = "rejected_4xx"  // 上游拒绝请求（4xx）
	FailClientClosed = "client_closed" // 买家中途断开
	FailOther        = "other"
)

// FailLabels 是失败原因的中文名。
var FailLabels = map[string]string{
	FailRateLimited:  "上游限速（429）",
	FailTimeout:      "上游超时",
	FailUpstream:     "上游报错（5xx）",
	FailStreamBroken: "输出中途中断",
	FailRejected:     "上游拒绝请求（4xx）",
	FailClientClosed: "买家中途断开",
	FailOther:        "其他",
}

// failOrder 是展示顺序（同数量时）。
var failOrder = []string{FailRateLimited, FailTimeout, FailUpstream, FailStreamBroken, FailRejected, FailClientClosed, FailOther}

// failClass 把一条失败记录归类。status 为 0 表示没有状态码。
func failClass(status int, errCode string, clientDisconnected bool) string {
	code := strings.ToLower(errCode)
	switch {
	case clientDisconnected || status == 499 || code == "client_disconnected":
		return FailClientClosed
	case status == http.StatusTooManyRequests || code == string(httpx.CodeRateLimitExceeded):
		return FailRateLimited
	case status == http.StatusGatewayTimeout || status == http.StatusRequestTimeout || strings.Contains(code, "timeout"):
		return FailTimeout
	case status == http.StatusOK && code != "":
		return FailStreamBroken // 已向买家写出 200 之后上游中途出错（网关 stream_error）
	case status >= 500:
		return FailUpstream
	case status >= 400:
		return FailRejected
	}
	return FailOther
}

// FailBucket 是一类失败的条数。
type FailBucket struct {
	Class string `json:"class"`
	Label string `json:"label"`
	N     int64  `json:"n"`
}

// sortFails 把 map 转成按条数降序（同数按 failOrder）的列表，跳过 0。
func sortFails(m map[string]int64) []FailBucket {
	out := []FailBucket{}
	for _, c := range failOrder {
		if n := m[c]; n > 0 {
			out = append(out, FailBucket{Class: c, Label: FailLabels[c], N: n})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].N > out[j].N })
	return out
}

// PricePos 是挂牌在同模型在售挂牌里的价格位置。
type PricePos struct {
	CompositeMicros int64  `json:"composite_micros_per_m"` // 本挂牌综合单价（微元 / 百万 token）
	Cheaper         int    `json:"cheaper"`                // 比你便宜的其他在售挂牌数
	Same            int    `json:"same"`                   // 与你同价的其他在售挂牌数
	Total           int    `json:"total"`                  // 参与比较的挂牌数（含你自己）
	PosPPM          *int64 `json:"pos_ppm"`                // 0 最便宜 … 1,000,000 最贵（同价的算一半）；只有你一个时为 null
	Band            string `json:"band"`                   // only / tied_lowest / cheapest20 / lower / upper / top30（total < 3 时为 only 或 few）
	BandLabel       string `json:"band_label"`
	MinMicros       int64  `json:"min_composite_micros_per_m"`    // 同模型在售最低综合单价（含你自己）
	MedianMicros    int64  `json:"median_composite_micros_per_m"` // 同模型在售综合单价中位数（含你自己）
}

// pricePosition 算价格位置：mine 是本挂牌综合单价，others 是其他在售挂牌的综合单价。
func pricePosition(mine int64, others []int64) PricePos {
	p := PricePos{CompositeMicros: mine, Total: len(others) + 1}
	all := append([]int64{mine}, others...)
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	p.MinMicros = all[0]
	if n := len(all); n%2 == 1 {
		p.MedianMicros = all[n/2]
	} else {
		p.MedianMicros = (all[n/2-1] + all[n/2] + 1) / 2
	}
	for _, o := range others {
		if o < mine {
			p.Cheaper++
		} else if o == mine {
			p.Same++
		}
	}
	if len(others) == 0 {
		p.Band, p.BandLabel = "only", "目前只有你在卖这个模型"
		return p
	}
	// 同价的算一半（全都同价时在正中间），不再把同价当成「比你贵」——否则全市场同价时人人都是「最便宜的 20%」，
	// 提示还会说「再降价帮助有限」，而其实略降一点就能成为唯一最低价。
	pos := int64(2*p.Cheaper+p.Same) * 1_000_000 / int64(2*len(others))
	p.PosPPM = &pos
	tie := ""
	if p.Same > 0 {
		tie = fmt.Sprintf("（与 %d 家同价）", p.Same)
	}
	switch {
	case p.Total < 3:
		switch {
		case p.Cheaper > 0:
			p.Band, p.BandLabel = "few", "在售挂牌较少，你的价格高于另一家"
		case p.Same > 0:
			p.Band, p.BandLabel = "few", "在售挂牌较少，你与另一家同价"
		default:
			p.Band, p.BandLabel = "few", "在售挂牌较少，你的价格低于另一家"
		}
	case p.Cheaper == 0 && p.Same > 0:
		p.Band, p.BandLabel = "tied_lowest", fmt.Sprintf("与 %d 家同为最低价", p.Same)
	case pos <= 200_000:
		p.Band, p.BandLabel = "cheapest20", "最便宜的 20%"+tie
	case pos < 500_000:
		p.Band, p.BandLabel = "lower", "中间偏便宜"+tie
	case pos < 700_000:
		p.Band, p.BandLabel = "upper", "中间偏贵"+tie
	default:
		p.Band, p.BandLabel = "top30", "最贵的 30%"+tie
	}
	return p
}

// RouteShare 是路由份额。
type RouteShare struct {
	CandidateN    int64  `json:"candidate_n"`
	SelectedN     int64  `json:"selected_n"`
	SharePPM      *int64 `json:"share_ppm"`       // selected ÷ candidate；没有候选时为 null
	ModelSharePPM *int64 `json:"model_share_ppm"` // 同模型全部挂牌的 Σselected ÷ Σcandidate（平分基准）
}

// Quality 是统计期内的请求与质量。
type Quality struct {
	ReqN             int64  `json:"req_n"`
	SuccessN         int64  `json:"success_n"`
	Err429N          int64  `json:"err_429_n"`
	SuccessRatePPM   *int64 `json:"success_rate_ppm"`
	TTFTP50Ms        *int64 `json:"ttft_p50_ms"`
	ModelSuccessPPM  *int64 `json:"model_success_rate_ppm"` // 同模型在售挂牌中位数（listing_metrics）
	ModelTTFTP50Ms   *int64 `json:"model_ttft_p50_ms"`
	ModelBenchmarkOf string `json:"model_benchmark_window"` // 7d / 30d
}

// AnalyticsListing 是一个挂牌的经营分析。
type AnalyticsListing struct {
	Recent       *RecentQuality     `json:"recent,omitempty"`
	AssetID      string             `json:"asset_id,omitempty"`
	Buyers       BuyerCounts        `json:"buyers"`
	ListingID    string             `json:"listing_id"`
	ShortCode    string             `json:"short_code"`
	AssetName    string             `json:"asset_name"`
	ModelCode    string             `json:"model_code"`
	Status       enum.ListingStatus `json:"status"`
	PriceIn      *int64             `json:"price_in_micros"`
	PriceOut     *int64             `json:"price_out_micros"`
	Route        RouteShare         `json:"route"`
	Price        *PricePos          `json:"price"` // 没有当前价格时为 null
	Quality      Quality            `json:"quality"`
	IncomeMicros int64              `json:"income_micros"`
	ChargedN     int64              `json:"charged_n"`
	FailN        int64              `json:"fail_n"`
	Failures     []FailBucket       `json:"failures"`
	Hints        []string           `json:"hints"`
}

// AnalyticsModel 是本人某个模型全部挂牌的合计。
type AnalyticsModel struct {
	Buyers         BuyerCounts  `json:"buyers"`
	ModelCode      string       `json:"model_code"`
	ListingN       int          `json:"listing_n"`
	Route          RouteShare   `json:"route"`
	MarketSharePPM *int64       `json:"market_share_ppm"` // 本人被选中 ÷ 该模型全部被选中
	BestPrice      *PricePos    `json:"best_price"`       // 本人在该模型最便宜的那个挂牌的价格位置
	Quality        Quality      `json:"quality"`
	IncomeMicros   int64        `json:"income_micros"`
	FailN          int64        `json:"fail_n"`
	Failures       []FailBucket `json:"failures"`
}

// AnalyticsDay 是一天的趋势点。
type AnalyticsDay struct {
	PaidBuyers     int64  `json:"paid_buyers"`
	Day            string `json:"day"`
	CandidateN     int64  `json:"candidate_n"`
	SelectedN      int64  `json:"selected_n"`
	SharePPM       *int64 `json:"share_ppm"`
	ReqN           int64  `json:"req_n"`
	SuccessN       int64  `json:"success_n"`
	Err429N        int64  `json:"err_429_n"`
	SuccessRatePPM *int64 `json:"success_rate_ppm"`
	TTFTP50Ms      *int64 `json:"ttft_p50_ms"`
	IncomeMicros   int64  `json:"income_micros"`
	FailN          int64  `json:"fail_n"`

	ttftW, ttftN int64
}

// AnalyticsResp 是概览接口的返回。
type AnalyticsResp struct {
	Demands         demandOutcomes     `json:"demands"`
	Buyers          BuyerCounts        `json:"buyers"`
	Truncated       bool               `json:"truncated"`
	AvailableModels []string           `json:"available_models,omitempty"`
	Days            int                `json:"days"`
	From            string             `json:"from"`
	To              string             `json:"to"`
	Model           string             `json:"model,omitempty"`
	Weights         Weights            `json:"composite_weights"`
	Listings        []AnalyticsListing `json:"listings"`
	Models          []AnalyticsModel   `json:"models"`
	Trend           []AnalyticsDay     `json:"trend"`
	Failures        []FailBucket       `json:"failures"`
	Notice          string             `json:"notice"`
}

// AnalyticsListingResp 是单挂牌接口的返回。
type AnalyticsListingResp struct {
	PriceChanges []PriceEffect    `json:"price_changes"`
	Days         int              `json:"days"`
	From         string           `json:"from"`
	To           string           `json:"to"`
	Weights      Weights          `json:"composite_weights"`
	Listing      AnalyticsListing `json:"listing"`
	Trend        []AnalyticsDay   `json:"trend"`
	Notice       string           `json:"notice"`
}

// successPPM 按行情口径算成功率：成功 ÷（请求 − 429）。
func successPPM(req, succ, e429 int64) *int64 {
	den := req - e429
	if den <= 0 {
		return nil
	}
	if succ > den {
		succ = den
	}
	if succ < 0 {
		succ = 0
	}
	return ratioPPM(succ, den)
}

func avgPtr(w, n int64) *int64 {
	if n <= 0 {
		return nil
	}
	v := (w + n/2) / n
	return &v
}

// HintInput 是生成经营提示的输入。
type HintInput struct {
	Recent       *RecentQuality
	MinSamples   int64
	ClientClosed int64
	Timed        int64
	Listed       bool
	Days         int
	Route        RouteShare
	Price        *PricePos
	Quality      Quality
	FailN        int64
	TopFail      string
	RPMLimit     int64
}

// hintMinCandidates 是判断份额高低需要的最少候选次数（太少时份额波动大，只提示样本不足）。
const hintMinCandidates = 100

// BuildHints 生成白话经营提示：只描述现象和可以考虑的方向，不承诺效果。
func BuildHints(in HintInput) []string {
	out := []string{}
	if !in.Listed {
		return append(out, "挂牌当前不在售（已暂停或已下架），不会作为路由候选，恢复在售后才会有份额。")
	}
	// 连续两小时存在异常时先查供给。此时不要同时建议降价引流。
	if in.Recent != nil && len(in.Recent.Ongoing) > 0 {
		for _, signal := range in.Recent.Ongoing {
			switch signal.Issue {
			case "interrupted":
				out = append(out, "连续两小时有已计费断流，先核对流式调用的结束状态与上游超时。")
			case "failure":
				out = append(out, "连续两小时成功率偏低，查看近两小时的失败明细，排查上游报错。")
			case "throttle":
				out = append(out, "连续两小时触发限流提醒，检查上游可用额度与挂牌限额。")
			case "latency":
				out = append(out, "连续两小时首字较慢，核对输入长度、上游排队与线路延迟。")
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	r := in.Route
	switch {
	case r.CandidateN == 0:
		out = append(out, "统计期内没有作为路由候选：可能这段时间该模型没有买家调用，或请求用到的能力、买家设置的单价上限等条件排除了这个挂牌。")
	case r.CandidateN < hintMinCandidates:
		if in.Days < 30 {
			out = append(out, fmt.Sprintf("统计期内只作为候选 %d 次，份额波动较大，建议看 30 天的数据再判断。", r.CandidateN))
		} else {
			out = append(out, fmt.Sprintf("近 30 天只作为候选 %d 次，该模型调用量较少，份额参考意义有限。", r.CandidateN))
		}
	}
	back30 := in.Price != nil && in.Price.Total >= 3 && in.Price.PosPPM != nil && *in.Price.PosPPM >= 700_000
	// 只有「唯一的最低价一档」才说再降价帮助有限；与别家同为最低价时另给提示
	front20 := in.Price != nil && in.Price.Band == "cheapest20" && in.Price.Same == 0
	tiedLow := in.Price != nil && in.Price.Band == "tied_lowest"
	q := in.Quality
	// 经营提醒只在足量样本下解释指标。发生客户端断开时不把损失全归因给卖家。
	enough := q.ReqN-q.Err429N-in.ClientClosed >= in.MinSamples
	lowSucc := enough && in.ClientClosed == 0 && q.SuccessRatePPM != nil && q.ModelSuccessPPM != nil && *q.SuccessRatePPM+20_000 < *q.ModelSuccessPPM
	slow := in.Timed >= in.MinSamples && q.TTFTP50Ms != nil && q.ModelTTFTP50Ms != nil && *q.ModelTTFTP50Ms > 0 && *q.TTFTP50Ms*2 > *q.ModelTTFTP50Ms*3
	if r.CandidateN >= hintMinCandidates && r.SharePPM != nil && r.ModelSharePPM != nil {
		share, avg := *r.SharePPM, *r.ModelSharePPM
		low := share*10 < avg*6 // 低于平均的 60%
		switch {
		case low:
			said := false
			if back30 {
				out = append(out, "路由份额低于同模型平均，且价格在同模型在售挂牌的后 30%，可考虑调价。")
				said = true
			}
			if lowSucc {
				out = append(out, fmt.Sprintf("路由份额低于同模型平均，成功率 %s 低于同模型中位数 %s，路由会按成功率降权，建议先看失败原因。",
					pctText(*q.SuccessRatePPM), pctText(*q.ModelSuccessPPM)))
				said = true
			}
			if slow {
				out = append(out, fmt.Sprintf("首字延迟 %d 毫秒，明显慢于同模型中位数 %d 毫秒，路由会参考首字延迟，可检查上游线路或代理。",
					*q.TTFTP50Ms, *q.ModelTTFTP50Ms))
				said = true
			}
			if tiedLow {
				out = append(out, tiedLowHint(in.Price.Same))
				said = true
			}
			if !said && enough && in.ClientClosed == 0 {
				out = append(out, "路由份额低于同模型平均，但价格与质量都不算落后；份额还受买家路由设置影响，可继续观察。")
			}
		case share >= avg && front20:
			out = append(out, "价格已在同模型最便宜的 20%，份额不低于平均；再降价对份额的帮助可能有限，可以更关注成功率与首字延迟。")
		case tiedLow:
			out = append(out, tiedLowHint(in.Price.Same))
		}
	} else {
		if back30 {
			out = append(out, "价格在同模型在售挂牌的后 30%，按价格排序的买家会优先选到更便宜的挂牌。")
		}
		if tiedLow {
			out = append(out, tiedLowHint(in.Price.Same))
		}
		if lowSucc {
			out = append(out, fmt.Sprintf("成功率 %s 低于同模型中位数 %s，建议先看失败原因。", pctText(*q.SuccessRatePPM), pctText(*q.ModelSuccessPPM)))
		}
	}
	// 失败原因：失败占比 ≥ 5% 且至少 10 条时，按最多的那类给方向
	if in.FailN >= 10 && q.ReqN >= in.MinSamples && q.ReqN > 0 && in.FailN*20 >= q.ReqN {
		switch in.TopFail {
		case FailRateLimited:
			if in.RPMLimit > 0 {
				out = append(out, fmt.Sprintf("失败以上游限速（429）为主，可检查上游账号的额度与并发；挂牌当前每分钟请求数上限 %d，高于上游实际额度时可考虑调低。", in.RPMLimit))
			} else {
				out = append(out, "失败以上游限速（429）为主，可检查上游账号的额度与并发。")
			}
		case FailTimeout, FailUpstream, FailStreamBroken:
			out = append(out, "失败以上游报错或超时为主，建议检查上游服务与网络（代理、出口线路）是否稳定。")
		case FailRejected:
			out = append(out, "失败以上游拒绝请求（4xx）为主，可检查上游 Key 的权限、模型名映射和上下文长度限制。")
		case FailClientClosed:
			out = append(out, "失败以买家中途断开为主，单凭断开记录无法判定上游故障。")
		}
	}
	if len(out) == 0 {
		switch {
		case !enough:
			out = append(out, "排除限流和客户端断开后，样本不足，暂不判断服务质量。")
		case in.ClientClosed > 0:
			out = append(out, "统计期内有客户端断开，可查看明细核对原因。")
		default:
			out = append(out, "各项指标与同模型相比没有明显短板，可继续保持。")
		}
	}
	return out
}

// tiedLowHint 是「与别家同为最低价」的提示（只说事实与取舍，不承诺效果）。
func tiedLowHint(same int) string {
	return fmt.Sprintf("价格与另外 %d 家同为同模型最低价；按价格排序的买家在同价挂牌间不分先后，略降一点可成为唯一的最低价，需自行权衡利润。", same)
}

func pctText(ppm int64) string {
	return strconv.FormatFloat(float64(ppm)/10_000, 'f', 1, 64) + "%"
}

// analyticsSpan 解析 days（默认 7，1～30），返回北京日的起止（含今天）与 UTC 起点。
func analyticsSpan(daysS string, now time.Time) (days int, from, to time.Time, err error) {
	days = 7
	if v := strings.TrimSpace(daysS); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 1 || n > 30 {
			return 0, from, to, httpx.BadRequest("统计天数须为 1～30")
		}
		days = n
	}
	n := now.In(clock.Shanghai)
	to = time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, clock.Shanghai)
	from = to.AddDate(0, 0, -(days - 1))
	return days, from, to, nil
}

// alisting 是计算中间态。
type alisting struct {
	id        int64
	out       AnalyticsListing
	rpm       int64
	composite *int64
	fails     map[string]int64
	days      map[string]*AnalyticsDay
	hasData   bool
	ttftW     int64
	ttftN     int64
	modelSel  int64 // 该模型全部挂牌被选中次数（市场占比的分母）
}

// AnalyticsFilter 限定计算范围。
type AnalyticsFilter struct {
	Model     string
	ListingID int64
}

type analyticsSelection struct {
	list      []*alisting
	buyers    buyerSeries
	truncated bool
}

// 生效区间与公开市场一致。定时价格生效时，挂牌的 current_price_id 可能尚未切换。
const analyticsPrice = ` LATERAL (
    SELECT p.price_in, p.price_out FROM listing_prices p
    WHERE p.listing_id=l.id AND p.canceled_at IS NULL AND p.effective_from <= $3
      AND (p.effective_to IS NULL OR p.effective_to > $3)
    ORDER BY p.effective_from DESC LIMIT 1
) p ON true `

// ComputeSellerAnalytics 算卖家 sellerID 在 [from, to]（北京日，含两端）的经营分析。
// 返回按挂牌的结果（含每个挂牌的按日数据）；调用方再组装概览或单挂牌视图。
func ComputeSellerAnalytics(ctx context.Context, q db.Querier, sellerID int64, from, to, now time.Time, w Weights, minSamples int64,
	f AnalyticsFilter) (*analyticsSelection, error) {
	start, end := from.UTC(), now.UTC()
	dayList := daysBetween(from, to)
	// 1. 本人挂牌
	args := []any{sellerID, []int16{enum.ListingListed, enum.ListingPaused, enum.ListingDelisted}, now}
	cond := ""
	if f.Model != "" {
		args = append(args, f.Model)
		cond += fmt.Sprintf(" AND l.model_code = $%d", len(args))
	}
	if f.ListingID != 0 {
		args = append(args, f.ListingID)
		cond += fmt.Sprintf(" AND l.id = $%d", len(args))
	}
	args = append(args, analyticsMaxListings+1)
	rows, err := q.Query(ctx, `SELECT l.id, l.short_code,
        CASE WHEN a.seller_id=l.seller_id THEN a.name ELSE '采购挂牌' END,
        CASE WHEN a.seller_id=l.seller_id AND l.po_item_id IS NULL THEN a.id END,
        l.model_code, l.status, l.rpm_limit, p.price_in, p.price_out
		FROM listings l JOIN assets a ON a.id = l.asset_id
		LEFT JOIN `+analyticsPrice+`
		WHERE l.seller_id = $1 AND l.status = ANY($2)`+cond+`
		ORDER BY l.model_code, l.id LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	var list []*alisting
	byID := map[int64]*alisting{}
	for rows.Next() {
		x := &alisting{fails: map[string]int64{}, days: map[string]*AnalyticsDay{}}
		var st int16
		var assetID *int64
		if err := rows.Scan(&x.id, &x.out.ShortCode, &x.out.AssetName, &assetID, &x.out.ModelCode, &st, &x.rpm, &x.out.PriceIn, &x.out.PriceOut); err != nil {
			rows.Close()
			return nil, err
		}
		if assetID != nil {
			x.out.AssetID = ids.Format(ids.Asset, *assetID)
		}
		x.out.ListingID = ids.Format(ids.Listing, x.id)
		x.out.Status = enum.ListingStatus(st)
		if x.out.PriceIn != nil && x.out.PriceOut != nil {
			c := w.Composite(*x.out.PriceIn, *x.out.PriceOut)
			x.composite = &c
		}
		for _, d := range dayList {
			x.days[d] = &AnalyticsDay{Day: d}
		}
		list = append(list, x)
		byID[x.id] = x
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return &analyticsSelection{}, nil
	}
	truncated := len(list) > analyticsMaxListings
	if truncated {
		list = list[:analyticsMaxListings]
	}
	lids := make([]int64, len(list))
	models := []string{}
	seenM := map[string]bool{}
	for i, x := range list {
		lids[i] = x.id
		if !seenM[x.out.ModelCode] {
			seenM[x.out.ModelCode] = true
			models = append(models, x.out.ModelCode)
		}
	}
	fromD, toD := from.Format(time.DateOnly), to.Format(time.DateOnly)

	// 2. 路由份额（listing_route_daily 主键）
	rows, err = q.Query(ctx, `SELECT listing_id, day::text, candidate_n, selected_n FROM listing_route_daily
		WHERE listing_id = ANY($1) AND day BETWEEN $2::date AND $3::date`, lids, fromD, toD)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var lid, c, s int64
		var day string
		if err := rows.Scan(&lid, &day, &c, &s); err != nil {
			rows.Close()
			return nil, err
		}
		x := byID[lid]
		if x == nil {
			continue
		}
		x.out.Route.CandidateN += c
		x.out.Route.SelectedN += s
		if d := x.days[day]; d != nil {
			d.CandidateN += c
			d.SelectedN += s
		}
		if c > 0 || s > 0 {
			x.hasData = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 3. 请求与质量（listing_stats_5m 主键）
	rows, err = q.Query(ctx, `SELECT listing_id, ((bucket_start AT TIME ZONE 'Asia/Shanghai')::date)::text AS day,
		  sum(req_n - reversed_related_n)::bigint, sum(success_n - reversed_related_n)::bigint, sum(err_429_n)::bigint,
		  COALESCE(sum(ttft_p50_ms::bigint * req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0), 0)::bigint,
		  COALESCE(sum(req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0), 0)::bigint
		FROM listing_stats_5m WHERE listing_id = ANY($1) AND bucket_start >= $2 AND bucket_start < $3
		GROUP BY 1, 2`, lids, start, end.Add(time.Second))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var lid, req, succ, e429, tw, tn int64
		var day string
		if err := rows.Scan(&lid, &day, &req, &succ, &e429, &tw, &tn); err != nil {
			rows.Close()
			return nil, err
		}
		x := byID[lid]
		if x == nil {
			continue
		}
		x.out.Quality.ReqN += req
		x.out.Quality.SuccessN += succ
		x.out.Quality.Err429N += e429
		x.ttftW += tw
		x.ttftN += tn
		if d := x.days[day]; d != nil {
			d.ReqN += req
			d.SuccessN += succ
			d.Err429N += e429
			d.ttftW += tw
			d.ttftN += tn
		}
		if req > 0 {
			x.hasData = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 4. 成交收入、买家和失败原因共用一次用量扫描。
	buyers, err := loadTrades(ctx, q, sellerID, start, end, lids, byID)
	if err != nil {
		return nil, err
	}

	// 5. 同模型在售挂牌的当前价格（listings_model_status_idx）
	peers := map[string][]struct {
		id int64
		c  int64
	}{}
	rows, err = q.Query(ctx, `SELECT l.id, l.model_code, p.price_in, p.price_out FROM listings l
		JOIN `+analyticsPrice+`
		WHERE l.model_code = ANY($1) AND l.status = $2`, models, enum.ListingListed, now)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, pin, pout int64
		var m string
		if err := rows.Scan(&id, &m, &pin, &pout); err != nil {
			rows.Close()
			return nil, err
		}
		peers[m] = append(peers[m], struct {
			id int64
			c  int64
		}{id, w.Composite(pin, pout)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 6. 同模型平均份额（listing_route_daily 的 day 索引 + listings 主键）
	modelShare := map[string][2]int64{}
	rows, err = q.Query(ctx, `SELECT l.model_code, COALESCE(sum(r.selected_n), 0)::bigint, COALESCE(sum(r.candidate_n), 0)::bigint
		FROM listing_route_daily r JOIN listings l ON l.id = r.listing_id
		WHERE r.day BETWEEN $2::date AND $3::date AND l.model_code = ANY($1) GROUP BY 1`, models, fromD, toD)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		var s, c int64
		if err := rows.Scan(&m, &s, &c); err != nil {
			rows.Close()
			return nil, err
		}
		modelShare[m] = [2]int64{s, c}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 7. 同模型在售挂牌的成功率、首字延迟中位数（listing_metrics；统计期 ≤ 7 天用 7 天窗口，否则 30 天窗口）
	win, winCode := enum.Window7d, "7d"
	if len(dayList) > 7 {
		win, winCode = enum.Window30d, "30d"
	}
	bench := map[string][2]*int64{}
	rows, err = q.Query(ctx, `SELECT l.model_code,
		  (percentile_disc(0.5) WITHIN GROUP (ORDER BY m.success_rate_ppm) FILTER (WHERE m.success_rate_ppm IS NOT NULL))::bigint,
		  (percentile_disc(0.5) WITHIN GROUP (ORDER BY m.ttft_p50_ms) FILTER (WHERE m.ttft_p50_ms IS NOT NULL))::bigint
		FROM listings l JOIN listing_metrics m ON m.listing_id = l.id AND m.time_window = $2
		WHERE l.model_code = ANY($1) AND l.status = $3 AND m.sample_n >= $4 GROUP BY 1`, models, win, enum.ListingListed, minSamples)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		var s, t *int64
		if err := rows.Scan(&m, &s, &t); err != nil {
			rows.Close()
			return nil, err
		}
		bench[m] = [2]*int64{s, t}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 经营周期和近两小时质量使用各自的窗口。只读取本人可在质量报告核查的挂牌。
	active := make([]int64, 0, len(list))
	for _, x := range list {
		if int16(x.out.Status) != enum.ListingDelisted {
			active = append(active, x.id)
		}
	}
	recent, err := LoadRecentQuality(ctx, q, active, now, minSamples)
	if err != nil {
		return nil, err
	}

	// 8. 组装
	kept := list[:0]
	for _, x := range list {
		if int16(x.out.Status) == enum.ListingDelisted && !x.hasData && f.ListingID == 0 {
			continue // 已下架且统计期内没有数据的不列
		}
		o := &x.out
		if r := recent[x.id]; r != nil && r.Status != "quiet" {
			o.Recent = r
		}
		o.Route.SharePPM = ratioPPM(o.Route.SelectedN, o.Route.CandidateN)
		if ms, ok := modelShare[o.ModelCode]; ok {
			o.Route.ModelSharePPM = ratioPPM(ms[0], ms[1])
		}
		if x.composite != nil {
			var others []int64
			for _, p := range peers[o.ModelCode] {
				if p.id != x.id {
					others = append(others, p.c)
				}
			}
			pp := pricePosition(*x.composite, others)
			o.Price = &pp
		}
		o.Quality.SuccessRatePPM = successPPM(o.Quality.ReqN, o.Quality.SuccessN, o.Quality.Err429N)
		o.Quality.TTFTP50Ms = avgPtr(x.ttftW, x.ttftN)
		if b, ok := bench[o.ModelCode]; ok {
			o.Quality.ModelSuccessPPM, o.Quality.ModelTTFTP50Ms = b[0], b[1]
		}
		o.Quality.ModelBenchmarkOf = winCode
		o.Failures = sortFails(x.fails)
		top := ""
		if len(o.Failures) > 0 {
			top = o.Failures[0].Class
		}
		o.Hints = BuildHints(HintInput{Recent: o.Recent, MinSamples: max(minSamples, 1), ClientClosed: x.fails[FailClientClosed], Timed: min(x.ttftN, o.Quality.SuccessN), Listed: int16(o.Status) == enum.ListingListed, Days: len(dayList), Route: o.Route, Price: o.Price,
			Quality: o.Quality, FailN: o.FailN, TopFail: top, RPMLimit: x.rpm})
		for _, d := range x.days {
			finishDay(d)
		}
		kept = append(kept, x)
	}
	// 市场占比要用到全模型被选中次数：放在 modelShare 里，由 buildModels 取
	for _, x := range kept {
		x.modelSel = modelShare[x.out.ModelCode][0]
	}
	return &analyticsSelection{list: kept, buyers: buyers, truncated: truncated}, nil
}

func finishDay(d *AnalyticsDay) {
	d.SharePPM = ratioPPM(d.SelectedN, d.CandidateN)
	d.SuccessRatePPM = successPPM(d.ReqN, d.SuccessN, d.Err429N)
	d.TTFTP50Ms = avgPtr(d.ttftW, d.ttftN)
}

// daysBetween 返回 [from, to] 的北京日列表（旧 → 新）。
func daysBetween(from, to time.Time) []string {
	var out []string
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format(time.DateOnly))
	}
	return out
}

// 按日买家在查询范围内去重，不能累加各挂牌的人数。
func (scope *analyticsSelection) trend(from, to time.Time) []AnalyticsDay {
	list := scope.list
	dl := daysBetween(from, to)
	out := make([]AnalyticsDay, len(dl))
	for i, day := range dl {
		t := &out[i]
		t.Day = day
		t.PaidBuyers = scope.buyers.days[day]
		for _, x := range list {
			d := x.days[day]
			if d == nil {
				continue
			}
			t.CandidateN += d.CandidateN
			t.SelectedN += d.SelectedN
			t.ReqN += d.ReqN
			t.SuccessN += d.SuccessN
			t.Err429N += d.Err429N
			t.IncomeMicros += d.IncomeMicros
			t.FailN += d.FailN
			t.ttftW += d.ttftW
			t.ttftN += d.ttftN
		}
		finishDay(t)
	}
	return out
}

// buildModels 按模型汇总本人挂牌。
func buildModels(list []*alisting) []AnalyticsModel {
	var out []AnalyticsModel
	idx := map[string]int{}
	type acc struct {
		tw, tn int64
		fails  map[string]int64
		sel    int64
	}
	accs := map[string]*acc{}
	for _, x := range list {
		o := x.out
		i, ok := idx[o.ModelCode]
		if !ok {
			i = len(out)
			idx[o.ModelCode] = i
			out = append(out, AnalyticsModel{ModelCode: o.ModelCode})
			accs[o.ModelCode] = &acc{fails: map[string]int64{}, sel: x.modelSel}
		}
		m, a := &out[i], accs[o.ModelCode]
		m.ListingN++
		m.Route.CandidateN += o.Route.CandidateN
		m.Route.SelectedN += o.Route.SelectedN
		m.Route.ModelSharePPM = o.Route.ModelSharePPM
		m.Quality.ReqN += o.Quality.ReqN
		m.Quality.SuccessN += o.Quality.SuccessN
		m.Quality.Err429N += o.Quality.Err429N
		m.Quality.ModelSuccessPPM, m.Quality.ModelTTFTP50Ms, m.Quality.ModelBenchmarkOf =
			o.Quality.ModelSuccessPPM, o.Quality.ModelTTFTP50Ms, o.Quality.ModelBenchmarkOf
		m.IncomeMicros += o.IncomeMicros
		m.FailN += o.FailN
		a.tw += x.ttftW
		a.tn += x.ttftN
		for k, v := range x.fails {
			a.fails[k] += v
		}
		if o.Price != nil && int16(o.Status) == enum.ListingListed && (m.BestPrice == nil || o.Price.CompositeMicros < m.BestPrice.CompositeMicros) {
			p := *o.Price
			m.BestPrice = &p
		}
	}
	for i := range out {
		m, a := &out[i], accs[out[i].ModelCode]
		m.Route.SharePPM = ratioPPM(m.Route.SelectedN, m.Route.CandidateN)
		m.MarketSharePPM = ratioPPM(m.Route.SelectedN, a.sel)
		m.Quality.SuccessRatePPM = successPPM(m.Quality.ReqN, m.Quality.SuccessN, m.Quality.Err429N)
		m.Quality.TTFTP50Ms = avgPtr(a.tw, a.tn)
		m.Failures = sortFails(a.fails)
	}
	if out == nil {
		out = []AnalyticsModel{}
	}
	return out
}

// sellerAnalytics 是 GET /api/console/sell/analytics。
func (h *handlers) sellerAnalytics(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	now := h.now()
	days, from, to, err := analyticsSpan(r.URL.Query().Get("days"), now)
	if err != nil {
		return err
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	wts := LoadWeights(ctx, h.d.Settings)
	scope, err := ComputeSellerAnalytics(ctx, h.d.DB, uid, from, to, now, wts, MinSamples(ctx, h.d.Settings), AnalyticsFilter{Model: model})
	if err != nil {
		return err
	}
	list := scope.list
	out := AnalyticsResp{Buyers: scope.buyers.total, Truncated: scope.truncated, Days: days, From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), Model: model, Weights: wts,
		Listings: make([]AnalyticsListing, 0, len(list)), Models: buildModels(list), Trend: scope.trend(from, to), Notice: AnalyticsNotice}
	out.Demands, err = h.sellerDemandOutcomes(ctx, uid, model, from, now)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	for i := range out.Models {
		out.Models[i].Buyers = scope.buyers.models[out.Models[i].ModelCode]
	}
	// 模型下拉只补代码，避免切换统计范围时再扫一次所有挂牌的用量。
	if model != "" || scope.truncated {
		rows, err := h.d.DB.Query(ctx, `SELECT DISTINCT model_code FROM listings
            WHERE seller_id=$1 AND status=ANY($2) ORDER BY model_code`, uid, []int16{enum.ListingListed, enum.ListingPaused, enum.ListingDelisted})
		if err != nil {
			return err
		}
		out.AvailableModels, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
	}
	all := map[string]int64{}
	for _, x := range list {
		out.Listings = append(out.Listings, x.out)
		for k, v := range x.fails {
			all[k] += v
		}
	}
	out.Failures = sortFails(all)
	httpx.OK(w, out)
	return nil
}

// sellerAnalyticsListing 是 GET /api/console/sell/analytics/listings/{id}：不是本人的挂牌 404。
func (h *handlers) sellerAnalyticsListing(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, ok := auth.UserID(ctx)
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	lid, err := ids.Parse(ids.Listing, r.PathValue("id"))
	if err != nil {
		return httpx.NotFound("挂牌不存在")
	}
	now := h.now()
	days, from, to, err := analyticsSpan(r.URL.Query().Get("days"), now)
	if err != nil {
		return err
	}
	wts := LoadWeights(ctx, h.d.Settings)
	scope, err := ComputeSellerAnalytics(ctx, h.d.DB, uid, from, to, now, wts, MinSamples(ctx, h.d.Settings), AnalyticsFilter{ListingID: lid})
	if err != nil {
		return err
	}
	if len(scope.list) == 0 {
		return httpx.NotFound("挂牌不存在")
	}
	effects, err := listingPriceEffects(ctx, h.d.DB, uid, lid, from, now)
	if err != nil {
		return err
	}
	httpx.OK(w, AnalyticsListingResp{Days: days, From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), Weights: wts, PriceChanges: effects,
		Listing: scope.list[0].out, Trend: scope.trend(from, to), Notice: AnalyticsNotice})
	return nil
}

// registerSellerAnalytics 注册卖家经营分析接口。只读、只看本人挂牌，用 Console（卖出能力冻结的卖家也能看）。
func registerSellerAnalytics(r *app.Router, h *handlers) {
	r.Console("GET /api/console/sell/analytics", httpx.Handle(h.sellerAnalytics))
	r.Console("GET /api/console/sell/analytics/listings/{id}", httpx.Handle(h.sellerAnalyticsListing))
}
