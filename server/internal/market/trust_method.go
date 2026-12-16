package market

import (
	"net/http"

	"speedtoken/server/internal/platform/httpx"
)

// MethodItem 是方法说明的一条（指标或规则）。
type MethodItem struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	How  string `json:"how"` // 怎么算（数字取当前系统设置，见 params / rules）
}

// MethodSection 是方法说明的一节。
type MethodSection struct {
	Key   string       `json:"key"`
	Title string       `json:"title"`
	Items []MethodItem `json:"items"`
}

// Methodology 是 GET /api/market/trust-methodology 的响应：口径文字 + 当前生效的参数（前端把参数代入文字展示，改设置不用改前端）。
type Methodology struct {
	Principles  []string                   `json:"principles"`
	Sections    []MethodSection            `json:"sections"`
	Rules       map[string]string          `json:"rules"` // 偏差 / 信息规则编码 → 说明
	Params      TrustParams                `json:"params"`
	GradeRules  GradeRules                 `json:"grade_rules"`
	GradeLabels map[SellerGradeCode]string `json:"grade_labels"`
	MinSamples  int64                      `json:"min_samples"`
	MeterWarn   int64                      `json:"meter_mismatch_warn_ppm"`
	WatchWeight int64                      `json:"watch_weight_ppm"`
}

var methodPrinciples = []string{
	"只公开平台自己测到、算出的客观数字和计算方法，不写主观评价；",
	"样本不足的指标显示「样本不足」，不出数字；",
	"每个挂牌上架、变更（换 Key、换地址、改上游模型）时平台验真通过的结果自动成为「基线」，之后的抽检和近 7 天真实流量与基线对比，偏差逐项标出、写明用的规则；",
	"模型身份检测用于发现明显异常，不作为真伪结论；发现异常时暂停挂牌并人工复核，报告只显示「已验真 / 复验中 / 已暂停」，不做定性；",
	"卖家对报告和等级有异议可以在卖家中心申诉，平台在 5 个工作日内给出结论（更正、维持或驳回），结论须说明理由；更正的，在报告对应位置公示更正说明；",
	"平台采购（自营）挂牌只显示平台展示名，供货方同意时显示供货方名称与类型，不显示供应商的资产名；",
	"平台自营挂牌与第三方卖家的挂牌适用同一套规则：同样的上架验真与例行抽检，同样的报告、偏差判定与等级算法，同样的路由权重、降权与暂停规则，自营不置顶、不加权。只有两处区别，都不影响排序：赠送余额与体验额度只能用于自营挂牌（赠金成本由平台承担）；买家可以在路由配置里自己选择「只用自营挂牌」；",
	"买家请求样本不足时，成功率、首字延迟、可用性用平台探测（存活探测与例行抽检）的结果，并标「探测」；两个口径分开计算、不相加，买家请求样本充足后改用买家请求的数据。",
}

var methodSections = []MethodSection{
	{Key: "baseline", Title: "基线", Items: []MethodItem{
		{Key: "source", Name: "来源", How: "上架验真、变更验真里「通过」或「经人工复核通过」的报告。多份报告按完成时间依次合并：新报告测到的项覆盖旧值，没测的项沿用上一版。人工复验、例行抽检不改基线。"},
		{Key: "items", Name: "包含的数字", How: "首字延迟 P50 / P95 与非流式总时延 P95（延迟检测，各 5 次）、吞吐（吞吐检测）、计量偏差（计量检测）、限速检测（按声明 RPM 的 50% 持续 30 秒的 429 比例）、附加提示词上限（附加提示词检测）、模型身份组结论。"},
	}},
	{Key: "authenticity", Title: "真实性", Items: []MethodItem{
		{Key: "identity_pass", Name: "模型身份通过率（近 30 天）", How: "结束了的验真与抽检里模型身份组跑了的次数中，通过（含经人工复核通过）的比例；待复核的不计入，单列次数。少于 min_checks 次为样本不足。官方直连挂牌无需身份检测。"},
		{Key: "verify_pass", Name: "验真与抽检通过率（近 30 天）", How: "结束了的验真、抽检里通过的比例（经人工复核通过的算通过，待复核的不计）。没通过、但买家没用到被检版本的不计入、只单列次数：上架前的验真（改正后重提通过才上架），以及没通过的变更验真（没通过时不切换，买家一直用原来已通过的版本）。只因上游当时不可用（连通性预检、非流式对话、流式这三项因超时、上游 5xx、连不上、429 过多而失败，其余项没有失败）而没完成的也不计入：这说明的是可用性，不是模型真假或计量是否诚实，次数列在「稳定」组。"},
		{Key: "capability", Name: "能力抽测正确率（近 30 天）", How: "平台在验真与例行抽检时，从固定题集（算术、逻辑、读代码、字符串处理、按格式作答、常识六类，每题有唯一标准答案）里每类随机抽一题发给上游，温度为 0，答案与标准答案完全一致才算对。正确率 = 答对题数 ÷ 作答题数；近 30 天作答不满 cap_min_asked 题显示样本不足。同一模型下各挂牌用同一套题，对照值取其中最高的正确率；比对照值低、差距超过 cap_below_ppm（按百分点计）标为偏差。这一项衡量的是上游返回的答案质量有没有比同模型的其他供应明显变差，不是模型之间的能力排名。"},
		{Key: "last_sample_at", Name: "最近一次抽检", How: "最近一次例行抽检（身份抽检或计量抽检）的完成时间与结论。"},
	}},
	{Key: "metering", Title: "计量诚实度", Items: []MethodItem{
		{Key: "consistency", Name: "与平台计数一致的比例（近 7 天 / 30 天）", How: "已计费请求里平台能判定的（一致、少报、多报已改判、多报未改判）中，「一致或少报」的比例。多报 = 输入多报超过 5%、输出超过 10%，且多出超过 50 token（取系统设置当前值）。平台计数没校准的请求（模型没有公开分词器等）不进分母，单列条数。"},
		{Key: "record_only", Name: "只记录的模型", How: "近 7 天有成交但一条都判定不了时标「只记录」：该模型平台计数按字符估算，只记录、不判定，计量诚实度靠计量检测与争议发现。"},
		{Key: "last_probe", Name: "计量检测", How: "最近一次计量检测用固定提示词比较上游返回的 token 数与官方基线，偏差为上游比基线多报的比例（负数为少报）；与上架时的基线并列显示。"},
	}},
	{Key: "stability", Title: "稳定（近 7 天真实流量）", Items: []MethodItem{
		{Key: "success_rate", Name: "成功率", How: "有效成功 ÷（有效请求 − 429），与报价表同口径；买家侧错误（400、403、413）不计入；被关联交易、自买冲正的成交，以及买卖双方在同一关联账户组（视同自买）的成交剔除。"},
		{Key: "rate_429", Name: "429 比例", How: "429 次数 ÷ 有效请求数，单独统计、不进成功率。"},
		{Key: "ttft_p95", Name: "首字延迟 P95", How: "已计费的流式请求里平台记录的首字延迟的第 95 百分位（含长输入，只展示，不与基线比）。"},
		{Key: "ttft_p95_short_input", Name: "首字延迟 P95（短输入）", How: "只取输入（含缓存）不超过 ttft_compare_max_input token 的已计费流式请求，与基线延迟检测（固定短提示词）的 P95 比，慢超过 ttft_slower_ppm 且多出 ttft_slower_abs_ms 标出。长上下文的首字天然更慢，不拿来和短提示词基线比。"},
		{Key: "latency_p95", Name: "总时延 P95", How: "已计费请求的总耗时第 95 百分位。随输出长度变化，不与基线比。"},
		{Key: "timeout_rate", Name: "超时率", How: "失败请求里状态码 408 / 504、或总耗时达到 timeout_ms 的条数 ÷ 有效请求数（不含买家侧错误、429、买家断开）。"},
		{Key: "out_tps", Name: "输出吞吐", How: "只统计流式、成功、买家没中途断开、可见输出 ≥ 20 token 的请求：平台计数的可见输出 ÷（结束 − 首个内容分片），按 token 加权；与基线吞吐比低于 tps_slower_ppm 标出。"},
		{Key: "sample_unavailable", Name: "验真 / 抽检时上游不可用（近 30 天）", How: "验真或抽检发出请求时上游超时、返回 5xx、连不上或 429 过多，导致这一次没有完成的次数。只计数、不单独判偏差；可用性的高低看成功率与平台探测。"},
		{Key: "probe_ttft_p95", Name: "抽检首字 P95", How: "最近一次例行抽检里的首字 P95，与基线同一规则比较。"},
	}},
	{Key: "capacity", Title: "容量", Items: []MethodItem{
		{Key: "declared", Name: "声明 RPM / TPM", How: "卖家上架时声明、平台据此限流的每分钟请求数与 token 数。"},
		{Key: "peak", Name: "实测峰值", How: "近 7 天 5 分钟统计桶里请求数、token 数的最大值折算每分钟（向上取整），与声明值的比例。"},
		{Key: "verdict", Name: "结论", How: "近 7 天 429 比例超过 capacity_429_ppm 且峰值不到声明 RPM 的 capacity_low_ppm 时为「声明值未达成」；没有那么多 429、但峰值也不到声明值一半时为「未经验证」（流量还不够大）；否则为「未见限流」。基线限速检测的结果并列显示。"},
	}},
	{Key: "overhead", Title: "附加提示词（中转站附加的系统提示词等）", Items: []MethodItem{
		{Key: "range", Name: "实测区间", How: "平台多提示词复测得到的每次附加输入 token 的最小值、中位数、最大值（生效值）；最大值 − 最小值 ≥ max(1000, 10% × 最大值) 标「附加量不固定」。"},
		{Key: "traffic", Name: "近 7 天流量", How: "真实流量里每次扣减的附加量（上游输入总量 − 平台计数，不超过生效上限）的中位数、P90、最大值。"},
		{Key: "last_measured", Name: "复测对照基线", How: "上一次复测的上限比基线上限大超过 overhead_increase_ppm 且多出 overhead_increase_abs token 标出（平台同时会暂停该挂牌转人工复核）。"},
	}},
	{Key: "grade", Title: "卖家等级（每天北京时间重算）", Items: []MethodItem{
		{Key: "suspended", Name: "暂停", How: "卖出能力被冻结、已退出，或账号被禁用；这些卖家的挂牌已暂停，不参与路由。"},
		{Key: "public_record", Name: "履约与售后", How: "卖家整体表现取最近一次评定，涵盖该卖家全部报价。售后只计评定期内结案且纳入计算的争议。部分或全额退款计为成立，驳回计入结案。结案少于 min_disputes 笔时只展示结案数。单份报价展示近 7 天买家请求，平台探测单独列出。"},
		{Key: "watch", Name: "观察", How: "近 window_days 天任一项命中即进入观察，样本不足的指标单独跳过。成功率低于 watch_success_below_ppm；计量一致率低于 watch_meter_below_ppm；例行抽检通过率低于 watch_sampling_below_ppm；成立的争议超过 watch_dispute_upheld_above 笔，或成立比例超过 watch_dispute_rate_above_ppm（已结案 ≥ min_disputes 笔才看比例）；有经人工确认的违规处置（暂停挂牌、暂挂结算）。观察期间智能路由将该卖家报价的权重乘以 watch_weight_ppm。"},
		{Key: "preferred", Name: "优选", How: "已过新上架阶段，须同时满足下列条件。首次上架满 preferred_min_days 天；近 window_days 天有效请求 ≥ preferred_min_requests；成功率 ≥ preferred_success_ppm；计量一致率 ≥ preferred_meter_ppm（该卖家的模型只记录、样本不足时不看这一项）；抽检通过率 ≥ preferred_sampling_ppm（抽检不足 min_checks 次算未达到）；成立的争议不超过 preferred_dispute_upheld_max 笔；没有确认违规；至少一个在售挂牌。优选只做展示，不加路由权重。"},
		{Key: "normal", Name: "正常", How: "其他情况。首次上架不满 new_days 天、或近 window_days 天有效请求不足 min_requests 的为「新上架」，未触发观察或暂停时为正常。"},
		{Key: "appeal", Name: "申诉", How: "卖家申诉后，平台自提交起 5 个工作日内给出结论（更正、维持或驳回）并说明理由。结论为「更正」的，可以把被证实受影响的一段时间（最长 7 天、近 30 天内）的样本从等级计算中剔除：挂牌类申诉只剔除该挂牌、等级类申诉剔除该卖家全部挂牌在这段时间的数据，然后立即重算。公开报告的数字按近 7 天滚动，不改数字，只在对应分组旁公示更正说明。"},
		{Key: "manual", Name: "人工调整", How: "平台可临时人工调整卖家等级（仅限优选、正常、观察），须说明理由，有效期最长 30 天，到期恢复公式结果，调整期间标注「人工调整」；因暂停或经确认违规所致的等级不能人工调高。"},
		{Key: "buyers", Name: "买家分散度", How: "单个买家占近 window_days 天有效请求超过 buyer_share_ppm 的为主导买家：成功率、计量一致率另算一遍去掉主导买家后的值（剩下的样本够 min_requests 才算），两者取低；有效请求数里主导买家最多按 buyer_share_ppm 计入。优选还要求不同买家不少于 preferred_min_buyers 个，且无待核实的异常交易。同一关联账户组的账号合并算一个买家；与卖家同组的买家视同自买，不计入。"},
	}},
}

var methodRules = map[string]string{
	RuleIdentityNotPassed:   "近 30 天模型身份组有未通过（失败或复核未通过）的次数",
	RuleVerifyNotPassed:     "近 30 天验真与抽检有未通过的次数",
	RuleSampleUnavailable:   "信息：近 30 天有验真或抽检因上游当时不可用（超时、5xx、连不上）而没有完成，不计入真实性的通过率；可用性见成功率与平台探测",
	RuleCapabilityBelowRef:  "能力抽测正确率低于同模型各挂牌里最高的正确率，差距超过 cap_below_ppm（按百分点计）",
	RuleMeterMismatch:       "与平台计数不一致的比例超过 metering_mismatch_warn_ppm",
	RuleMeterProbeFailed:    "最近一次计量检测上游多报超过容差",
	RuleSuccessLow:          "近 7 天成功率低于 success_flag_ppm",
	RuleTTFTSlower:          "近 7 天短输入（≤ ttft_compare_max_input token）请求的首字 P95 比基线慢超过 ttft_slower_ppm 且多出 ttft_slower_abs_ms",
	RuleProbeTTFTSlower:     "最近一次抽检的首字 P95 比基线慢（同上规则）",
	RuleTPSSlower:           "近 7 天输出吞吐比基线低超过 tps_slower_ppm",
	RuleTimeoutHigh:         "近 7 天超时率高于 timeout_flag_ppm",
	RuleCapacityUnmet:       "近 7 天 429 比例高于 capacity_429_ppm，而峰值不到声明 RPM 的 capacity_low_ppm",
	RuleOverheadIncreased:   "附加提示词复测上限比基线大超过 overhead_increase_ppm 且多出 overhead_increase_abs token",
	RuleRateLimitProbeFails: "基线限速检测 429 比例超过 5%",
	RuleMeterRecordOnly:     "信息：该模型平台计数只记录、不判定",
	RuleFingerprintExempt:   "信息：官方直连挂牌无需身份检测",
	RuleBaselineMissing:     "信息：暂无可用基线",
	RuleCapacityUnproven:    "信息：近 7 天流量未达到可以验证声明值的规模",
	RuleOverheadUnstableNt:  "信息：附加提示词长度不固定",
	RuleAppealCorrected:     "信息：卖家申诉成立，平台公示更正说明",
	RuleProbeSuccessBelow:   "信息：基线验真时部分检测调用失败",
	RuleNoTraffic:           "信息：近 7 天没有真实流量",
	RuleSamplingNone:        "信息：近 30 天没有例行抽检记录",
	RuleIdentityPendingNote: "信息：有检测结果待人工复核（不计入通过率）",
	RuleTTFTLongInputNote:   "信息：全部流量的首字 P95 比基线慢，但短输入请求不够、无法与基线比较（流量以长输入为主），不算偏差",
	RuleVerifyPreListingNt:  "信息：有上架前或变更时的验真没通过，买家没用到那个版本，不计入通过率",
}

// GET /api/market/trust-methodology（游客可看）
func (h *handlers) methodology(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	warn := int64(20_000)
	watch := int64(500_000)
	if h.d.Settings != nil {
		if v, err := h.d.Settings.Int64(ctx, "metering_mismatch_warn_ppm"); err == nil && v > 0 {
			warn = v
		}
		if v, err := h.d.Settings.Int64(ctx, "seller_grade_watch_weight_ppm"); err == nil && v > 0 && v <= 1_000_000 {
			watch = v
		}
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.OK(w, Methodology{Principles: methodPrinciples, Sections: methodSections, Rules: methodRules,
		Params: LoadTrustParams(ctx, h.d.Settings), GradeRules: LoadGradeRules(ctx, h.d.Settings), GradeLabels: GradeLabels,
		MinSamples: MinSamples(ctx, h.d.Settings), MeterWarn: warn, WatchWeight: watch})
	return nil
}
