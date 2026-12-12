package billing

import (
	"encoding/json"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/overhead"
)

// Meter 是网关交给计费的一条用量记录（request_meters 一行 + 网关知道、表里没有的归属字段）。
// 入账的权威来源。只有数字与 ID，没有正文。
//
// gateway 的 meter_flush 任务在批量落 request_meters 的同时调用 SubmitMeters（README「跨模块需求」）。
type Meter struct {
	RequestID     string `json:"request_id"`                // = litellm_call_id（本次尝试），入账幂等键
	BaseRequestID string `json:"base_request_id,omitempty"` // 买家可见的请求 ID（X-ST-Request-Id）；网关层重试时 RequestID = Base + ".1"、".2"
	Attempt       int    `json:"attempt,omitempty"`
	UserID        int64  `json:"user_id"`    // 买家（users.id）；探针为内部验真账号，可为 0
	APIKeyID      int64  `json:"api_key_id"` // 平台 Key（api_keys.id）；0 表示未知（补录）
	ListingID     int64  `json:"listing_id"` // 响应头 x-litellm-model-id 对应的挂牌；0 表示未路由（拦截、失败）
	ModelCode     string `json:"model_code"`
	CallType      int16  `json:"call_type"` // enum.CallChat / CallMessages
	Stream        bool   `json:"stream"`
	Pinned        bool   `json:"pinned"` // 指定挂牌（模型@短码）；false 为智能路由

	StatusCode int    `json:"status_code"`
	ErrorCode  string `json:"error_code,omitempty"` // 失败时的平台错误码，不含上游原文
	Blocked    bool   `json:"blocked"`              // 网关拦截（余额、权限、限流），请求未发往上游

	UsageSeen      bool         `json:"usage_seen"`      // 网关是否从响应里读到 usage
	UsageEstimated bool         `json:"usage_estimated"` // 读到的 usage 是引擎补发的估算值（V13；网关分辨不出时 false）
	Usage          engine.Usage `json:"usage"`           // 规范化后的上游 usage（InputTokens 不含缓存）

	MeterIn  *int64 `json:"meter_in"`  // 平台计数：输入总量（含缓存部分）
	MeterOut *int64 `json:"meter_out"` // 平台计数：可见输出（含可见推理）
	// MeterReasoning 是 MeterOut 里可见推理（reasoning_content、thinking）的部分（request_meters.out_reasoning）；nil = 没有
	MeterReasoning *int64 `json:"meter_reasoning,omitempty"`
	CountMethod    int16  `json:"count_method"`
	CountSkipped   bool   `json:"count_skipped"`
	// 该侧平台计数没有校准（网关按模型拟合结果与请求内容判定）：交叉校验对该侧只记录、不改判、不计入超容差
	InUncalibrated  bool `json:"in_uncalibrated,omitempty"`
	OutUncalibrated bool `json:"out_uncalibrated,omitempty"`

	EngineCostRaw      string `json:"engine_cost_raw,omitempty"` // 响应头 x-litellm-response-cost 原值
	ContentForwarded   bool   `json:"content_forwarded"`         // 是否已向买家转发内容
	ClientDisconnected bool   `json:"client_disconnected"`

	StartedAt time.Time       `json:"started_at"` // 请求开始（价格与费率快照、分区键）
	EndedAt   time.Time       `json:"ended_at"`   // 请求结束（观察期 release_at、对账单收录）
	TTFTMs    *int            `json:"ttft_ms"`
	ClientIP  string          `json:"client_ip,omitempty"`
	Attempts  json.RawMessage `json:"attempts,omitempty"` // 按次记录挂牌短码与状态码

	EngineRequestID string `json:"engine_request_id,omitempty"`
	Probe           bool   `json:"probe"` // 验真探针（5.4：不向买家计费，按挂牌价结给卖家，服务费 0，平台承担）

	// 附加提示词。
	// OverheadIn / OverheadBearer 是网关请求时按命中挂牌写的快照（request_meters.overhead_in / overhead_bearer）；
	// nil 表示没有快照（旧行、没有命中挂牌），按 0 处理，结果与没有本功能时一致。
	OverheadIn *int64 `json:"overhead_in,omitempty"`
	// OverheadMinIn 是生效分布 min 的快照（request_meters.overhead_min_in）：输入侧计数没校准时 seller 扣减的下限；nil 按 0（不设下限）
	OverheadMinIn  *int64 `json:"overhead_min_in,omitempty"`
	OverheadBearer int16  `json:"overhead_bearer,omitempty"`
	// OverheadFallback 表示这条记录由回调或 SpendLogs 合成（网关记录丢失、没有快照）：入账时按 listing_id 读挂牌当前生效值兜底（F1）。
	OverheadFallback bool `json:"overhead_fallback,omitempty"`
	// OverheadForced 是探针的强制扣减量（verification_probe_calls.overhead_tokens，F2）：不按公式、两种承担方式都扣。
	OverheadForced *int64 `json:"overhead_forced,omitempty"`

	// Superseded 表示这是网关层重试里失败的中间尝试（同一 base 有更后的尝试）：只计质量统计，不单独出调用日志。
	Superseded bool `json:"superseded,omitempty"`

	// 智能路由整组失败的归因。GroupFailed、FallbackListingID 来自网关（request_meters）；
	// PollMeters 按引擎失败回调或首选挂牌兜底填 Attribution、AttributedIDs（以及回调归因时的 ListingID）。
	GroupFailed       bool    `json:"group_failed,omitempty"`
	FallbackListingID int64   `json:"fallback_listing_id,omitempty"`
	Attribution       int16   `json:"attribution,omitempty"`    // 0 直接归因；AttrEngineCallback；AttrPreferredFallback
	AttributedIDs     []int64 `json:"attributed_ids,omitempty"` // 这条失败计入 listing_stats_5m 的挂牌（含 ListingID）

	// 买家追踪号与用量标签：来自 request_meters.client_request_id / usage_tag，入账抄到 usage_records；空 = 没带
	ClientRequestID string `json:"client_request_id,omitempty"`
	UsageTag        string `json:"usage_tag,omitempty"`
	// 请求时 Key 所属的项目：来自 request_meters.project_id，入账抄到 usage_records；0 = 未分组。
	// 补录（没有网关计量）时为 0，入账按 Key 当前所属项目兜底
	ProjectID int64 `json:"project_id,omitempty"`
	// SafetyBlocked 是内容安全命中（来自 request_meters.safety_blocked）：0 无、1 输入命中、2 输出命中。
	// 计费规则（输入命中不计费、输出命中按上游实际用量计费）由 ingest 按它判定；补录时为 0
	SafetyBlocked int16 `json:"safety_blocked,omitempty"`
}

// 内容安全命中方向（Meter.SafetyBlocked，与网关 request_meters.safety_blocked 同值）。
const (
	SafetyInput  int16 = 1
	SafetyOutput int16 = 2
)

// 失败归因来源（usage_records.listing_attribution）。
const (
	AttrEngineCallback    int16 = 1 // 引擎失败回调里的 model_id（引擎实际试过的挂牌）
	AttrPreferredFallback int16 = 2 // 等不到回调，归到网关候选里的首选挂牌
)

// Tolerance 是计量交叉校验的参数（system_settings）。
type Tolerance struct {
	InPPM      int64 // usage_tolerance_in_ppm，输入 5%
	OutPPM     int64 // usage_tolerance_out_ppm，输出 10%
	RatioExtra int64 // usage_tolerance_ratio_extra_ppm，ratio 法另加 5 个百分点
	AbsFloor   int64 // usage_abs_floor，50 token
}

// DefaultTolerance 是 0002_defaults.sql 的默认值。
var DefaultTolerance = Tolerance{InPPM: 50_000, OutPPM: 100_000, RatioExtra: 50_000, AbsFloor: 50}

// CheckResult 是计量交叉校验的结论。
type CheckResult struct {
	Billed      engine.Usage // 计费采用的 token 数
	UsageSource int16        // enum.Usage*
	MeterState  int16        // enum.Meter*；0 = 无（平台估算）
	DevIn       bool         // 输入侧超容差
	DevOut      bool         // 输出侧超容差
	Overhead    int64        // 本次附加量 adj：seller（及探针）已从 Billed 输入里扣除，buyer 含在 Billed 里
	Deducted    bool         // Billed 是否已扣除 Overhead
	// CmpIn、CmpOut 是交叉校验拿来和平台计数比的上游可比量（输入扣掉 adj；输出推理不可见时去掉推理）。
	// Compared = 做了交叉校验（不可校验为 false，可比量不落库），入账抄到 usage_records.meter_cmp_*，卖家质量页算计量偏差均值用。
	// 用值而不是指针：调用方按值比较 CheckResult
	Compared bool
	CmpIn    int64
	CmpOut   int64
}

// Overhead 是一条记录计量核对与计费用到的附加量参数。零值 = 没有附加量，CrossCheck 的结果与没有本功能时逐字段相同。
type Overhead struct {
	Snapshot int64           // 快照附加量上限 max（≤ 0 视为没有）
	Min      int64           // 快照分布 min（输入侧没校准、seller 承担时 adj 的下限）；≤ 0 不设下限
	Bearer   int16           // enum.Overhead*；buyer 只在核对时扣除、照常计费，其他（seller、0）计费时扣除
	Forced   *int64          // 强制扣减量（探针，F2）：不按公式，截到上游输入总量；两种方式都扣
	Prices   overhead.Prices // 本次价格版本的输入侧单价，决定扣减桶顺序（F3）
}

// deducts 报告计费 token 是否扣除附加量。
func (o Overhead) deducts() bool { return o.Forced != nil || o.Bearer != enum.OverheadBuyer }

func inputBuckets(u engine.Usage) overhead.Buckets {
	return overhead.Buckets{Input: u.InputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens}
}

func withInput(u engine.Usage, b overhead.Buckets) engine.Usage {
	u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens = b.Input, b.CacheRead, b.CacheWrite
	return u
}

// Deviation 表示任一侧超容差。
func (c CheckResult) Deviation() bool { return c.DevIn || c.DevOut }

// over 判断上游值相对平台计数是否超容差：(up − meter) / meter > tol 且 up − meter > floor。
func over(up, meter, tolPPM, floor int64) bool {
	diff := up - meter
	if diff <= floor {
		return false
	}
	if meter <= 0 {
		return true
	}
	return diff*1_000_000 > tolPPM*meter
}

// CrossCheck 是计量交叉校验：
//
//	未超容差 → 按上游计费，upstream / consistent
//	任一侧超容差且 meter_rebill → 该侧按平台计数（输入侧缓存拆分按上游比例同比缩小；输出侧推理 token 保留上游值），platform / rebilled
//	任一侧超容差但不改判 → 按上游，upstream / deviation_raw
//	上游低于平台计数 → 按上游，upstream / under_report
//	没有计数记录 → 按上游，upstream / unverifiable
//
// estimated 表示上游 usage 是引擎补发的估算值（usage_source = estimated；改判时仍记 platform）。
//
// 附加量（ov 为零值时与旧口径逐字段相同）：
//
//	adj = overhead.Adj(快照, 上游输入总量, 平台计数)；计数不完整（count_skipped）时用已计入的部分计数作下限，完全没有计数时 adj = min(快照, 上游)（F1）；
//	探针用强制扣减量（F2）。两种承担方式都用「上游 − adj」与平台计数比对。
//	seller：计费输入 = 上游按单价从贵到便宜扣掉 adj（F3）；改判时输入总量 = 平台计数（扣减后的桶按比例缩小）。
//	buyer ：计费按上游原值；改判时输入总量 = 平台计数 + adj（adj 留在原桶，其余部分按比例缩小）。
func CrossCheck(up engine.Usage, estimated bool, meterIn, meterOut *int64, countMethod int16, skipped, rebill bool, tol Tolerance, ov Overhead) CheckResult {
	return CrossCheckCal(up, estimated, meterIn, meterOut, countMethod, skipped, rebill, tol, ov, Calibration{})
}

// Calibration 是平台计数的校准状态。零值 = 两侧都校准过（与没有本功能时逐字段相同）。
type Calibration struct {
	InUncalibrated  bool // 输入侧没校准：不判输入侧超容差、不改判输入侧
	OutUncalibrated bool // 输出侧没校准
	// OutReasoning 是平台输出计数里可见推理的部分。> 0 时输出侧用「上游输出总量」比「平台计数总量」（两边都含推理），
	// 改判输出 = 平台计数总量；否则（没有可见推理：普通回答，或 o 系列这种推理不可见的）照旧用「上游输出 − reasoning_tokens」比正文，
	// 改判输出 = 平台计数 + 上游推理量。
	OutReasoning int64
}

// CrossCheckCal 是带校准状态的 CrossCheck：没校准的一侧「只记录」——
// 照常算附加量扣减，但不判该侧超容差、不改判、也不算少报。输入侧没校准且 seller 承担（非探针）时 adj 夹在 [min, max]
// （min 截到上游输入总量），不再让偏多的平台计数把扣减压到 min 以下；buyer 承担不受影响（只用于核对，而该侧不核对）；
// 两侧都没校准时 meter_state = 无法校验；只有一侧没校准时按另一侧判定。
func CrossCheckCal(up engine.Usage, estimated bool, meterIn, meterOut *int64, countMethod int16, skipped, rebill bool, tol Tolerance, ov Overhead, cal Calibration) CheckResult {
	res := CheckResult{Billed: up, UsageSource: enum.UsageUpstream}
	if estimated {
		res.UsageSource = enum.UsageEstimated
	}
	upIn := up.InputTotal()
	unverifiable := skipped || meterIn == nil || meterOut == nil
	var adj int64
	switch {
	case ov.Forced != nil:
		adj = min(max(0, *ov.Forced), max(0, upIn))
	case unverifiable:
		var partial int64
		if meterIn != nil {
			partial = *meterIn
		}
		adj = overhead.Adj(ov.Snapshot, upIn, partial)
	default:
		adj = overhead.Adj(ov.Snapshot, upIn, *meterIn)
		if cal.InUncalibrated && ov.deducts() {
			// 输入侧计数没校准时「上游 − 平台计数」不可信（DeepSeek 中文多数约 37% 会把 adj 压到 0，买家替卖家付附加量）。
			// seller 承担：adj 不低于验真见过的最小附加量 min（每次都见过的部分，扣它不伤卖家），上限仍是 max（卖家承担计数风险）。
			adj = overhead.ClampUncal(adj, ov.Min, ov.Snapshot, upIn)
		}
	}
	deduct := adj > 0 && ov.deducts()
	ded := up
	if adj > 0 {
		ded = withInput(up, overhead.Deduct(inputBuckets(up), adj, ov.Prices))
		res.Overhead = adj
		if deduct {
			res.Billed, res.Deducted = ded, true
		}
	}
	if unverifiable || (cal.InUncalibrated && cal.OutUncalibrated) {
		res.MeterState = enum.MeterUnverifiable
		return res
	}
	inTol, outTol := tol.InPPM, tol.OutPPM
	if countMethod == enum.CountRatio {
		inTol += tol.RatioExtra
		outTol += tol.RatioExtra
	}
	cmpIn := upIn - adj
	upOut := max(0, up.OutputTokens-up.ReasoningTokens)
	visibleReasoning := cal.OutReasoning > 0
	if visibleReasoning {
		upOut = up.OutputTokens
	}
	res.Compared, res.CmpIn, res.CmpOut = true, cmpIn, upOut
	res.DevIn = !cal.InUncalibrated && over(cmpIn, *meterIn, inTol, tol.AbsFloor)
	res.DevOut = !cal.OutUncalibrated && over(upOut, *meterOut, outTol, tol.AbsFloor)
	underIn := !cal.InUncalibrated && cmpIn < *meterIn
	underOut := !cal.OutUncalibrated && upOut < *meterOut
	switch {
	case res.Deviation() && rebill:
		b := res.Billed
		if res.DevIn {
			s := scaleInput(ded, *meterIn)
			if !deduct && adj > 0 {
				// buyer：附加量留在原桶（ded 是扣掉 adj 后的桶，up − ded 就是各桶被扣的部分）
				s.InputTokens += up.InputTokens - ded.InputTokens
				s.CacheReadTokens += up.CacheReadTokens - ded.CacheReadTokens
				s.CacheWriteTokens += up.CacheWriteTokens - ded.CacheWriteTokens
			}
			b = withInput(b, inputBuckets(s))
		}
		if res.DevOut {
			if visibleReasoning {
				b.OutputTokens = *meterOut
				b.ReasoningTokens = min(up.ReasoningTokens, cal.OutReasoning)
			} else {
				b.OutputTokens = *meterOut + up.ReasoningTokens
			}
		}
		res.Billed = b
		res.UsageSource = enum.UsagePlatform
		res.MeterState = enum.MeterRebilled
	case res.Deviation():
		res.MeterState = enum.MeterDeviationRaw
	case underIn || underOut:
		res.MeterState = enum.MeterUnderReport
	default:
		res.MeterState = enum.MeterConsistent
	}
	return res
}

// scaleInput 把输入总量改成平台计数 total，缓存读写按上游报告的比例同比缩小（round half up），非缓存输入取余数。
func scaleInput(up engine.Usage, total int64) engine.Usage {
	sum := up.InputTotal()
	out := up
	if sum <= 0 {
		out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens = total, 0, 0
		return out
	}
	cr := divHalfUp(up.CacheReadTokens*total, sum)
	cw := divHalfUp(up.CacheWriteTokens*total, sum)
	if cr+cw > total {
		cw = total - cr
	}
	out.CacheReadTokens, out.CacheWriteTokens = cr, cw
	out.InputTokens = total - cr - cw
	return out
}

func divHalfUp(num, den int64) int64 {
	q, r := num/den, num%den
	if 2*r >= den {
		q++
	}
	return q
}

// PlatformEstimate 是三处都没有 usage、但已向买家转发了内容时的平台估算：
// 输入取请求体计数（不拆缓存），输出取已转发内容的计数。
func PlatformEstimate(meterIn, meterOut *int64) engine.Usage {
	var u engine.Usage
	if meterIn != nil {
		u.InputTokens = *meterIn
	}
	if meterOut != nil {
		u.OutputTokens = *meterOut
	}
	return u
}

// TokensEqual 比较两路 usage 的 token 数（两路不一致的判定，「计费判定规则」）。
func TokensEqual(a, b engine.Usage) bool {
	return a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens &&
		a.CacheReadTokens == b.CacheReadTokens && a.CacheWriteTokens == b.CacheWriteTokens
}
