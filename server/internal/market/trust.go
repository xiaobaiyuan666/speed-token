package market

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 可信报告。每个在售或暂停的挂牌一页，游客可看，只放客观指标、计算方法与申诉入口，
// 不写主观评语；样本不足的指标 value 为 null、insufficient 为真（前端显示「样本不足」，不出数字）。
//
//   - 基线：上架验真、变更验真（trigger 1 上架 / 5 换 Key、换地址、改上游模型）通过（或灰区经人工放行）的报告里测到的数字，
//     按完成时间依次合并（新报告测到的项覆盖旧值，没测的项沿用上一版）。market.trust_baselines 每小时把新报告并入
//     listing_trust_baselines；人工复验、例行抽检不改基线。平台采购挂牌没有自己的验真报告，取供应商同资产 × 模型开放挂牌的基线与验真记录。
//   - 真实性（近 30 天）：模型身份组的通过率（每份结束了的报告里模型身份组跑了的算一次；灰区经人工放行算通过、灰区待复核不计）、
//     全部验真 / 抽检的通过率、最近一次例行抽检的时间与结论。没通过、但买家没用到被检版本的报告（上架前的验真、没通过的变更验真）
//     不进通过率与偏差，只记信息项 verify_failed_not_served。官方直连挂牌免指纹检测（只跑 V5）。
//   - 计量诚实度：近 7 天 / 30 天已计费请求里平台能判定的（usage_records.meter_state 为一致、少报、偏差已改判、偏差未改判）中
//     「一致或少报」的比例；平台计数没校准的（无法校验）不进分母、单列条数。最近一次 V4 计量探针的偏差对照基线。
//   - 稳定（近 7 天真实流量）：成功率与 429 比例取 listing_metrics 7 天窗口（与报价表同口径）；首字 P95、总时延 P95 取已计费请求；
//     超时率 = 失败请求里状态码 408 / 504 或总耗时 ≥ timeout_ms 的条数 ÷ 有效请求数（不含买家侧 400 / 403 / 413、429、499 断开）；
//     首字与基线比只取输入 ≤ ttft_compare_max_input 的请求（ttft_p95_short_input），全部流量的首字 P95 只展示；
//     输出吞吐取 listing_metrics 7 天窗口。首字 P95、吞吐与基线比，最近一次抽检的 V3 首字 P95 也与基线比。
//   - 容量：声明 RPM / TPM 与近 7 天 5 分钟桶峰值折算的每分钟请求数、token 数；基线 V9（按声明 RPM 的 50% 压 30 秒）的 429 比例。
//     近 7 天 429 比例超过 capacity_429_ppm 而峰值不到声明值的 capacity_low_ppm 时标「声明值未达成」；流量不够大时只说「未经验证」。
//   - 附加提示词（buyer 挂牌或实测过附加量的挂牌）：生效区间 min～max、近 7 天流量里扣减量的中位数 / P90 / 最大值、上一次复测值对照基线。
//   - 偏差项（deviations）：上面每条「与基线比」或「超过公开阈值」的项，逐条写出基线值、实测值和用的规则编码（方法说明页逐条解释）。
//   - 申诉：卖家对报告可申诉（trust_appeals，见 trust_appeal.go）；成立的申诉在对应分组旁公示更正说明。

// TrustTTL 是可信报告的 Redis 缓存时长（数据来自小时级任务与 7 天窗口，不需要秒级实时）。
const TrustTTL = 5 * time.Minute

// trustBuildTimeout 是一次报告计算的上限（与请求 ctx 脱钩）。
const trustBuildTimeout = 30 * time.Second

// TrustParams 是可信报告偏差判定的参数（系统设置 trust_report_params，缺省的键取默认值）。
type TrustParams struct {
	WindowDays          int64 `json:"window_days"`           // 稳定、容量、计量的窗口（7 天）
	AuthWindowDays      int64 `json:"auth_window_days"`      // 真实性、计量 30 天的窗口（30 天）
	MinChecks           int64 `json:"min_checks"`            // 验真、抽检次数低于它为样本不足（3）
	TTFTSlowerPPM       int64 `json:"ttft_slower_ppm"`       // 首字 P95 比基线慢超过该比例（500000 = 50%）……
	TTFTSlowerAbsMS     int64 `json:"ttft_slower_abs_ms"`    // ……且多出不少于该毫秒数（500）才标偏差
	TPSSlowerPPM        int64 `json:"tps_slower_ppm"`        // 吞吐比基线低超过该比例（500000 = 50%）标偏差
	SuccessFlagPPM      int64 `json:"success_flag_ppm"`      // 成功率低于它标出（950000，与降权档同）
	TimeoutMS           int64 `json:"timeout_ms"`            // 失败且总耗时达到它算超时（60000，对应引擎首字超时 60 秒）
	TimeoutFlagPPM      int64 `json:"timeout_flag_ppm"`      // 超时率高于它标出（20000 = 2%）
	Capacity429PPM      int64 `json:"capacity_429_ppm"`      // 近 7 天 429 比例高于它……（50000 = 5%，与 V9 判定同）
	CapacityLowPPM      int64 `json:"capacity_low_ppm"`      // ……且峰值不到声明 RPM 的该比例（500000 = 50%）标「声明值未达成」
	OverheadIncreasePPM int64 `json:"overhead_increase_ppm"` // 复测附加量比基线大超过该比例（200000，与暂停规则同）……
	OverheadIncreaseAbs int64 `json:"overhead_increase_abs"` // ……且多出不少于该 token 数（1000）标偏差
	// TTFTCompareMaxInput：实测首字与基线（V3 固定短提示词）比时，只取输入（含缓存）不超过该 token 数的请求（2000；审查修正）。
	// 长上下文请求的首字天然更慢，混进来比会把诚实卖家误标「比基线慢」。
	TTFTCompareMaxInput int64 `json:"ttft_compare_max_input"`
	// 能力抽测：近 30 天答题数达到 CapMinAsked（30）才出正确率；比同模型各挂牌里最高的正确率低超过 CapBelowPPM（100000 = 10 个百分点）标偏差。
	CapMinAsked int64 `json:"cap_min_asked"`
	CapBelowPPM int64 `json:"cap_below_ppm"`
}

// DefaultTrustParams 是可信报告参数的默认值。
func DefaultTrustParams() TrustParams {
	return TrustParams{WindowDays: 7, AuthWindowDays: 30, MinChecks: 3, TTFTSlowerPPM: 500_000, TTFTSlowerAbsMS: 500, TPSSlowerPPM: 500_000,
		SuccessFlagPPM: 950_000, TimeoutMS: 60_000, TimeoutFlagPPM: 20_000, Capacity429PPM: 50_000, CapacityLowPPM: 500_000,
		OverheadIncreasePPM: 200_000, OverheadIncreaseAbs: 1000, TTFTCompareMaxInput: 2000, CapMinAsked: 30, CapBelowPPM: 100_000}
}

// LoadTrustParams 读系统设置 trust_report_params（缺省或不合法的项取默认值）。
func LoadTrustParams(ctx context.Context, st *settings.Store) TrustParams {
	p := DefaultTrustParams()
	if st != nil {
		var v TrustParams
		if err := st.Get(ctx, "trust_report_params", &v); err == nil {
			def := DefaultTrustParams()
			pick := func(dst *int64, val, d int64) {
				if val > 0 {
					*dst = val
				} else {
					*dst = d
				}
			}
			pick(&p.WindowDays, v.WindowDays, def.WindowDays)
			pick(&p.AuthWindowDays, v.AuthWindowDays, def.AuthWindowDays)
			pick(&p.MinChecks, v.MinChecks, def.MinChecks)
			pick(&p.TTFTSlowerPPM, v.TTFTSlowerPPM, def.TTFTSlowerPPM)
			pick(&p.TTFTSlowerAbsMS, v.TTFTSlowerAbsMS, def.TTFTSlowerAbsMS)
			pick(&p.TPSSlowerPPM, v.TPSSlowerPPM, def.TPSSlowerPPM)
			pick(&p.SuccessFlagPPM, v.SuccessFlagPPM, def.SuccessFlagPPM)
			pick(&p.TimeoutMS, v.TimeoutMS, def.TimeoutMS)
			pick(&p.TimeoutFlagPPM, v.TimeoutFlagPPM, def.TimeoutFlagPPM)
			pick(&p.Capacity429PPM, v.Capacity429PPM, def.Capacity429PPM)
			pick(&p.CapacityLowPPM, v.CapacityLowPPM, def.CapacityLowPPM)
			pick(&p.OverheadIncreasePPM, v.OverheadIncreasePPM, def.OverheadIncreasePPM)
			pick(&p.OverheadIncreaseAbs, v.OverheadIncreaseAbs, def.OverheadIncreaseAbs)
			pick(&p.TTFTCompareMaxInput, v.TTFTCompareMaxInput, def.TTFTCompareMaxInput)
			pick(&p.CapMinAsked, v.CapMinAsked, def.CapMinAsked)
			pick(&p.CapBelowPPM, v.CapBelowPPM, def.CapBelowPPM)
		}
	}
	if p.WindowDays > 30 {
		p.WindowDays = 30 // listing_stats_5m 只保留 35 天，usage_records 按月分区：窗口不超过 30 天
	}
	if p.AuthWindowDays > 30 {
		p.AuthWindowDays = 30
	}
	return p
}

// 指标单位（前端按单位格式化）。
const (
	UnitPPM       = "ppm"
	UnitMS        = "ms"
	UnitTPSMilli  = "tps_milli" // token/s × 1000
	UnitRPM       = "rpm"
	UnitTPM       = "tpm"
	UnitTokens    = "tokens"
	UnitCount     = "count"
	UnitDays      = "days"
	UnitTPSPlain  = "tps" // 基线吞吐（验真报告只存整数 token/s）
	UnitRequestsN = "requests"
)

// 偏差规则编码（方法说明页逐条解释，前端按编码出文案）。
const (
	RuleIdentityNotPassed   = "identity_not_all_passed"     // 近 30 天模型身份组有未通过（失败、灰区未放行）
	RuleVerifyNotPassed     = "verify_not_all_passed"       // 近 30 天验真 / 抽检有未通过
	RuleMeterMismatch       = "meter_mismatch_high"         // 计量不一致比例超过 metering_mismatch_warn_ppm
	RuleMeterProbeFailed    = "meter_probe_failed"          // 最近一次 V4 计量探针未通过
	RuleSuccessLow          = "success_rate_low"            // 成功率低于 success_flag_ppm
	RuleTTFTSlower          = "ttft_p95_slower"             // 首字 P95 比基线慢 ttft_slower_ppm 且多 ttft_slower_abs_ms
	RuleProbeTTFTSlower     = "probe_ttft_p95_slower"       // 最近一次抽检的首字 P95 比基线慢（同上）
	RuleTPSSlower           = "throughput_slower"           // 吞吐比基线低 tps_slower_ppm
	RuleTimeoutHigh         = "timeout_rate_high"           // 超时率高于 timeout_flag_ppm
	RuleCapacityUnmet       = "capacity_below_declared"     // 429 多而峰值不到声明值的一半
	RuleOverheadIncreased   = "overhead_above_baseline"     // 附加量复测比基线明显变大
	RuleRateLimitProbeFails = "rate_limit_probe_failed"     // V9 限速探测（基线）未通过
	RuleMeterRecordOnly     = "meter_record_only"           // 该模型平台计数只记录不判定（信息项，不算偏差）
	RuleFingerprintExempt   = "fingerprint_exempt"          // 官方直连免指纹检测（信息项）
	RuleBaselineMissing     = "baseline_missing"            // 没有可用的基线（信息项）
	RuleCapacityUnproven    = "capacity_unproven"           // 近 7 天流量没有达到可以验证声明值的规模（信息项）
	RuleOverheadUnstableNt  = "overhead_unstable"           // 附加量不固定（信息项）
	RuleAppealCorrected     = "appeal_corrected"            // 卖家申诉成立，平台公示更正说明（信息项）
	RuleProbeSuccessBelow   = "probe_success_below_total"   // 基线探针有失败（信息项）
	RuleNoTraffic           = "no_traffic"                  // 没有真实流量（信息项）
	RuleSamplingNone        = "no_recent_sampling"          // 近 30 天没有例行抽检（信息项）
	RuleIdentityPendingNote = "identity_pending_review"     // 有灰区待人工复核（信息项）
	RuleTTFTLongInputNote   = "ttft_long_input"             // 全部流量的首字 P95 比基线慢、但短输入请求不足以比较（信息项）
	RuleVerifyPreListingNt  = "verify_failed_not_served"    // 上架前 / 变更验真没通过（买家没用到那个版本，信息项）
	RuleSampleUnavailable   = "sample_upstream_unavailable" // 验真 / 抽检时上游不可用（信息项，记在稳定组，不进真实性通过率）
	RuleCapabilityBelowRef  = "capability_below_ref"        // 能力抽测正确率比同模型各挂牌里最高的低超过 cap_below_ppm
)

// TrustMetric 是报告里的一个指标。Value 为 null 时看 Insufficient（样本不足）；Baseline 为 null 表示这项没有基线可比。
type TrustMetric struct {
	Value        *int64 `json:"value"`
	SampleN      int64  `json:"sample_n"`
	Unit         string `json:"unit"`
	Insufficient bool   `json:"insufficient"`
	Baseline     *int64 `json:"baseline"`
	Flagged      bool   `json:"flagged"`
	FlagRule     string `json:"flag_rule,omitempty"`
}

func metric(v *int64, n, min int64, unit string) TrustMetric {
	m := TrustMetric{SampleN: n, Unit: unit}
	if v == nil || n <= 0 || n < min {
		m.Insufficient = true
		return m
	}
	m.Value = v
	return m
}

func i64p(v int64) *int64 { return &v }

func ratioPPM(num, den int64) *int64 {
	if den <= 0 {
		return nil
	}
	v := num * 1_000_000 / den
	return &v
}

// ---- 基线 ----

// BaselineMetrics 是基线里的数字（JSON 存 listing_trust_baselines.metrics）。没测到的项为 null。
type BaselineMetrics struct {
	TTFTP50MS          *int64  `json:"ttft_p50_ms"`
	TTFTP95MS          *int64  `json:"ttft_p95_ms"`
	NonStreamP95MS     *int64  `json:"non_stream_p95_ms"`
	TokensPerSec       *int64  `json:"tokens_per_sec"`
	ProbeSamples       *int64  `json:"probe_samples"`
	ProbeFailed        *int64  `json:"probe_failed"`
	MeterStatus        *string `json:"meter_status"`
	MeterInDevPPM      *int64  `json:"meter_in_deviation_ppm"`
	MeterOutDevPPM     *int64  `json:"meter_out_deviation_ppm"`
	RateLimitStatus    *string `json:"rate_limit_status"`
	RateLimitDeclared  *int64  `json:"rate_limit_declared_rpm"`
	RateLimitTargetRPM *int64  `json:"rate_limit_target_rpm"`
	RateLimit429PPM    *int64  `json:"rate_limit_429_ppm"`
	OverheadMax        *int64  `json:"overhead_max_tokens"`
	OverheadMin        *int64  `json:"overhead_min_tokens"`
	OverheadMedian     *int64  `json:"overhead_median_tokens"`
	IdentityStatus     *string `json:"identity_status"`
	Official           *bool   `json:"official"`
}

// merge 用 o 里测到的项覆盖 b。
func (b *BaselineMetrics) merge(o BaselineMetrics) {
	setI := func(dst **int64, v *int64) {
		if v != nil {
			*dst = v
		}
	}
	setS := func(dst **string, v *string) {
		if v != nil {
			*dst = v
		}
	}
	setI(&b.TTFTP50MS, o.TTFTP50MS)
	setI(&b.TTFTP95MS, o.TTFTP95MS)
	setI(&b.NonStreamP95MS, o.NonStreamP95MS)
	setI(&b.TokensPerSec, o.TokensPerSec)
	setI(&b.ProbeSamples, o.ProbeSamples)
	setI(&b.ProbeFailed, o.ProbeFailed)
	setS(&b.MeterStatus, o.MeterStatus)
	setI(&b.MeterInDevPPM, o.MeterInDevPPM)
	setI(&b.MeterOutDevPPM, o.MeterOutDevPPM)
	setS(&b.RateLimitStatus, o.RateLimitStatus)
	setI(&b.RateLimitDeclared, o.RateLimitDeclared)
	setI(&b.RateLimitTargetRPM, o.RateLimitTargetRPM)
	setI(&b.RateLimit429PPM, o.RateLimit429PPM)
	setI(&b.OverheadMax, o.OverheadMax)
	setI(&b.OverheadMin, o.OverheadMin)
	setI(&b.OverheadMedian, o.OverheadMedian)
	setS(&b.IdentityStatus, o.IdentityStatus)
	if o.Official != nil {
		b.Official = o.Official
	}
}

// reportItems 是 verification_reports.items 里本包用到的部分（不 import verification，避免依赖环）。
type reportItems struct {
	Groups map[string]struct {
		Status string `json:"status"`
		Checks []struct {
			Code    string         `json:"code"`
			Status  string         `json:"status"`
			Reason  string         `json:"reason"`
			Metrics map[string]any `json:"metrics"`
		} `json:"checks"`
	} `json:"groups"`
	Official bool `json:"official"`
}

type checkView struct {
	Status  string
	Metrics map[string]any
}

func parseReportItems(b []byte) (reportItems, map[string]checkView) {
	var it reportItems
	checks := map[string]checkView{}
	if len(b) == 0 || json.Unmarshal(b, &it) != nil {
		return it, checks
	}
	for _, g := range it.Groups {
		for _, c := range g.Checks {
			if c.Code != "" {
				checks[c.Code] = checkView{Status: c.Status, Metrics: c.Metrics}
			}
		}
	}
	return it, checks
}

func numMetric(m map[string]any, key string) *int64 {
	if m == nil {
		return nil
	}
	switch v := m[key].(type) {
	case float64:
		x := int64(math.Round(v))
		return &x
	case int64:
		return &v
	case int:
		x := int64(v)
		return &x
	case json.Number:
		if x, err := v.Int64(); err == nil {
			return &x
		}
	}
	return nil
}

func strp(s string) *string { return &s }

// 检测项状态（verification.Status 的英文码）。
const (
	stPass    = "pass"
	stFail    = "fail"
	stGray    = "gray"
	stInfo    = "info"
	stSkipped = "skipped"
)

// reportRow 是计算报告要读的一份验真报告。
type reportRow struct {
	ID         int64
	Trigger    int16
	Scope      int16
	Verdict    *int16
	Decision   *int16
	FinishedAt time.Time
	Items      []byte
	OHMax      *int64
	OHMin      *int64
	OHMedian   *int64
	TTFT       *int32
	TPS        *int32
}

// passed 是「通过，或灰区经人工放行」。
func (r reportRow) passed() bool {
	if r.Verdict == nil {
		return false
	}
	return *r.Verdict == enum.VerdictPass || (*r.Verdict == enum.VerdictGray && r.Decision != nil && *r.Decision == enum.ApprovalApproved)
}

// concluded 是「有结论」（通过、失败、灰区已人工裁决）；灰区待复核不计入通过率。
func (r reportRow) concluded() bool {
	if r.Verdict == nil {
		return false
	}
	return *r.Verdict != enum.VerdictGray || r.Decision != nil
}

// extractBaseline 从一份报告里取基线数字（没跑的项为 null）。
func extractBaseline(r reportRow) BaselineMetrics {
	it, checks := parseReportItems(r.Items)
	var b BaselineMetrics
	if c, ok := checks["V3"]; ok && c.Status != stSkipped {
		b.TTFTP50MS = numMetric(c.Metrics, "ttft_p50_ms")
		b.TTFTP95MS = numMetric(c.Metrics, "ttft_p95_ms")
		b.NonStreamP95MS = numMetric(c.Metrics, "non_stream_p95_ms")
		b.TokensPerSec = numMetric(c.Metrics, "tokens_per_sec_p50")
		b.ProbeSamples = numMetric(c.Metrics, "samples")
		b.ProbeFailed = numMetric(c.Metrics, "failed")
		for _, p := range []**int64{&b.TTFTP50MS, &b.TTFTP95MS, &b.NonStreamP95MS, &b.TokensPerSec} {
			if *p != nil && **p <= 0 {
				*p = nil // 没有成功样本时 percentile 返回 0，不当作基线
			}
		}
	}
	if b.TTFTP50MS == nil && r.TTFT != nil && *r.TTFT > 0 {
		v := int64(*r.TTFT)
		b.TTFTP50MS = &v
	}
	if b.TokensPerSec == nil && r.TPS != nil && *r.TPS > 0 {
		v := int64(*r.TPS)
		b.TokensPerSec = &v
	}
	if c, ok := checks["V4"]; ok && (c.Status == stPass || c.Status == stFail) {
		b.MeterStatus = strp(c.Status)
		b.MeterInDevPPM = numMetric(c.Metrics, "in_deviation_ppm")
		b.MeterOutDevPPM = numMetric(c.Metrics, "out_deviation_ppm")
	}
	if c, ok := checks["V9"]; ok && (c.Status == stPass || c.Status == stFail) {
		b.RateLimitStatus = strp(c.Status)
		b.RateLimitDeclared = numMetric(c.Metrics, "declared_rpm")
		b.RateLimitTargetRPM = numMetric(c.Metrics, "target_rpm")
		b.RateLimit429PPM = numMetric(c.Metrics, "rate_429_ppm")
	}
	if r.OHMax != nil {
		b.OverheadMax, b.OverheadMin, b.OverheadMedian = r.OHMax, r.OHMin, r.OHMedian
	}
	if g, ok := it.Groups["identity"]; ok && (g.Status == stPass || g.Status == stGray || g.Status == stFail) {
		s := g.Status
		if s == stGray && r.Decision != nil && *r.Decision == enum.ApprovalApproved {
			s = stPass // 灰区经人工放行
		}
		b.IdentityStatus = &s
	}
	off := it.Official
	b.Official = &off
	return b
}

// TrustBaseline 是报告页上的基线摘要。
type TrustBaseline struct {
	EstablishedAt time.Time       `json:"established_at"`
	ReportCount   int             `json:"report_count"`
	Metrics       BaselineMetrics `json:"metrics"`
}

const reportCols = `r.id, r.trigger, r.scope, r.verdict, r.decision, r.finished_at, r.items, r.overhead_tokens, r.overhead_min_tokens,
	r.overhead_median_tokens, r.ttft_ms, r.tokens_per_sec`

func scanReport(row pgx.Row, lid *int64) (reportRow, error) {
	var r reportRow
	dest := []any{&r.ID, &r.Trigger, &r.Scope, &r.Verdict, &r.Decision, &r.FinishedAt, &r.Items, &r.OHMax, &r.OHMin, &r.OHMedian, &r.TTFT, &r.TPS}
	if lid != nil {
		dest = append([]any{lid}, dest...)
	}
	err := row.Scan(dest...)
	return r, err
}

// baselineQualifies 是并入基线的报告：已完成、上架或变更验真、通过或灰区经人工放行。
const baselineQualifies = `r.state = 3 AND r.finished_at IS NOT NULL AND r.trigger IN (1, 5)
	AND (r.verdict = 1 OR (r.verdict = 3 AND r.decision = 2))`

// baselineScanWindow 是基线任务每次回看的时间（审查修正）：只看最近 7 天结束的上架 / 变更验真，配合部分索引
// verification_reports_baseline_idx，不再每小时扫全表。任务每小时跑，7 天足够覆盖停机补跑；更早的报告读页面时由 loadBaseline 当场合并兜底。
const baselineScanWindow = 7 * 24 * time.Hour

// CaptureBaselines 是 market.trust_baselines：把新的上架 / 变更验真通过报告并入 listing_trust_baselines，返回更新的挂牌数。
func CaptureBaselines(ctx context.Context, q db.Querier) (int, error) {
	since := time.Now().Add(-baselineScanWindow)
	var any bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing_trust_baselines)`).Scan(&any); err != nil {
		return 0, err
	}
	if !any {
		since = time.Time{} // 第一次跑（表还是空的）：补齐全部存量挂牌的基线
	}
	return captureBaselinesSince(ctx, q, since)
}

func captureBaselinesSince(ctx context.Context, q db.Querier, since time.Time) (int, error) {
	rows, err := q.Query(ctx, `
		SELECT r.listing_id, `+reportCols+`
		  FROM verification_reports r
		  LEFT JOIN listing_trust_baselines b ON b.listing_id = r.listing_id
		 WHERE `+baselineQualifies+`
		   AND r.finished_at >= $1
		   AND (b.listing_id IS NULL OR (r.finished_at >= b.established_at AND NOT r.id = ANY(b.source_reports)))
		 ORDER BY r.listing_id, r.finished_at, r.id`, since)
	if err != nil {
		return 0, err
	}
	type pend struct {
		reports []reportRow
	}
	byListing := map[int64]*pend{}
	var order []int64
	for rows.Next() {
		var lid int64
		r, err := scanReport(rows, &lid)
		if err != nil {
			rows.Close()
			return 0, err
		}
		p := byListing[lid]
		if p == nil {
			p = &pend{}
			byListing[lid] = p
			order = append(order, lid)
		}
		p.reports = append(p.reports, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, lid := range order {
		p := byListing[lid]
		var cur BaselineMetrics
		var raw []byte
		var src []int64
		err := q.QueryRow(ctx, `SELECT metrics, source_reports FROM listing_trust_baselines WHERE listing_id = $1`, lid).Scan(&raw, &src)
		if err != nil && !db.IsNoRows(err) {
			return n, err
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &cur)
		}
		for _, r := range p.reports {
			cur.merge(extractBaseline(r))
			src = append(src, r.ID)
		}
		if len(src) > 20 {
			src = src[len(src)-20:]
		}
		last := p.reports[len(p.reports)-1]
		b, _ := json.Marshal(cur)
		if _, err := q.Exec(ctx, `INSERT INTO listing_trust_baselines (listing_id, report_id, source_reports, metrics, established_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (listing_id) DO UPDATE SET report_id = EXCLUDED.report_id, source_reports = EXCLUDED.source_reports,
			  metrics = EXCLUDED.metrics, established_at = EXCLUDED.established_at, updated_at = now()`,
			lid, last.ID, src, b, last.FinishedAt); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// loadBaseline 读挂牌的基线；任务还没写入时按同样规则当场合并（不写库）。
func loadBaseline(ctx context.Context, q db.Querier, listingID int64) (*TrustBaseline, error) {
	var raw []byte
	var src []int64
	var at time.Time
	err := q.QueryRow(ctx, `SELECT metrics, source_reports, established_at FROM listing_trust_baselines WHERE listing_id = $1`, listingID).Scan(&raw, &src, &at)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	var b TrustBaseline
	if src == nil {
		src = []int64{} // 没有基线行时不能传 NULL：id = ANY(NULL) 为 NULL，会把待并入的报告全部滤掉
	}
	if err == nil {
		_ = json.Unmarshal(raw, &b.Metrics)
		b.EstablishedAt, b.ReportCount = at, len(src)
	}
	// 并入任务还没处理到的新报告（不写库）
	rows, err := q.Query(ctx, `SELECT `+reportCols+` FROM verification_reports r WHERE r.listing_id = $1 AND `+baselineQualifies+`
		AND r.finished_at >= $2 AND NOT r.id = ANY($3) ORDER BY r.finished_at, r.id`, listingID, at, src)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanReport(rows, nil)
		if err != nil {
			return nil, err
		}
		b.Metrics.merge(extractBaseline(r))
		b.EstablishedAt = r.FinishedAt
		b.ReportCount++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if b.ReportCount == 0 {
		return nil, nil
	}
	return &b, nil
}

// ---- 报告 ----

// TrustAuthenticity 是「真实性」组。
type TrustAuthenticity struct {
	VerifyStatus      enum.VerifyStatus `json:"verify_status"`
	FingerprintExempt bool              `json:"fingerprint_exempt"`
	// 近 30 天模型身份组通过率（ppm）；SampleN = 有结论的次数
	IdentityPass TrustMetric `json:"identity_pass"`
	// 近 30 天全部验真与抽检通过率
	VerifyPass         TrustMetric        `json:"verify_pass"`
	IdentityPendingN   int64              `json:"identity_pending_n"` // 灰区待人工复核的次数（不进通过率）
	LastSampleAt       *time.Time         `json:"last_sample_at"`
	LastSampleVerdict  *enum.Verdict      `json:"last_sample_verdict"`
	LastFullAt         *time.Time         `json:"last_full_verify_at"`
	BaselineIdentity   *string            `json:"baseline_identity_status"`
	RecentChecks       []TrustCheckRecord `json:"recent_checks"` // 最近 10 次（只给时间、触发方式、结论）
	AuthWindowDays     int64              `json:"window_days"`
	SamplingCount30d   int64              `json:"sampling_count"`
	SamplingPassed30d  int64              `json:"sampling_passed"`
	IdentityPassedN30d int64              `json:"identity_passed_n"`
	// 近 30 天只因上游当时不可用（超时、5xx、连不上）而没通过的验真 / 抽检次数：不进 VerifyPass，前端放在稳定组
	UpstreamUnavailableN int64 `json:"upstream_unavailable_n"`
	// 能力抽测：近 30 天固定题集的答题正确率
	Capability TrustCapability `json:"capability"`
}

// TrustCapability 是能力抽测的汇总。Correct.Value = 正确率（ppm），SampleN = 答题数，Baseline = 同模型各挂牌里最高的正确率（只有一个挂牌可比时为 null）。
type TrustCapability struct {
	Correct    TrustMetric        `json:"correct"`
	CorrectN   int64              `json:"correct_n"`
	Runs       int64              `json:"runs"`        // 抽测次数
	PeerN      int64              `json:"peer_n"`      // 同模型里答题数够、参与对照的挂牌数（含本挂牌）
	ByCategory []TrustCapCategory `json:"by_category"` // 分题型（固定顺序）
}

// TrustCapCategory 是一个题型的答题数与答对数。
type TrustCapCategory struct {
	Category string `json:"category"`
	Asked    int64  `json:"asked"`
	Correct  int64  `json:"correct"`
}

// capCategories 是能力抽测题型的展示顺序（与 verification.capProbeSet 的 Category 一致）。
var capCategories = []string{"arith", "logic", "code", "string", "follow", "fact"}

// capAgg 累加各次 V18 的答题数。
type capAgg struct {
	asked, correct, runs int64
	cats                 map[string]*TrustCapCategory
}

func (c *capAgg) add(m map[string]any) {
	asked, correct := numMetric(m, "asked"), numMetric(m, "correct")
	if asked == nil || correct == nil || *asked <= 0 || *correct < 0 || *correct > *asked {
		return
	}
	c.asked, c.correct, c.runs = c.asked+*asked, c.correct+*correct, c.runs+1
	by, _ := m["by_category"].(map[string]any)
	for name, raw := range by {
		cm, _ := raw.(map[string]any)
		a, k := numMetric(cm, "asked"), numMetric(cm, "correct")
		if a == nil || k == nil || *a <= 0 || *k < 0 || *k > *a {
			continue
		}
		if c.cats == nil {
			c.cats = map[string]*TrustCapCategory{}
		}
		if c.cats[name] == nil {
			c.cats[name] = &TrustCapCategory{Category: name}
		}
		c.cats[name].Asked += *a
		c.cats[name].Correct += *k
	}
}

func (c *capAgg) categories() []TrustCapCategory {
	out := []TrustCapCategory{}
	for _, name := range capCategories {
		if v := c.cats[name]; v != nil {
			out = append(out, *v)
		}
	}
	return out
}

// upstreamUnavailable 判一份没通过的报告是不是「只因为上游当时不可用」：失败的检测项全是连通性预检、非流式对话、流式（V0-3、V1、V2），
// 且原因全是超时、上游 5xx、连不上、429 过多、验真通道不可用。这种失败说明的是可用性，不是模型真假或计量诚实，
// 不进真实性的通过率，改在稳定组记次数（可用性本身由成功率与平台探测反映）。
func upstreamUnavailable(it reportItems) bool {
	failed := 0
	for _, g := range it.Groups {
		for _, c := range g.Checks {
			if c.Status != stFail {
				continue
			}
			failed++
			if c.Code != "V0-3" && c.Code != "V1" && c.Code != "V2" {
				return false
			}
			switch c.Reason {
			case "timeout", "upstream_error", "unreachable", "rate_limited", "channel_unavailable":
			default:
				return false
			}
		}
	}
	return failed > 0
}

// capBelowRef：正确率比对照值低超过 belowPPM 才算偏差（两边样本都够由调用方保证）。
func capBelowRef(rate, ref, belowPPM int64) bool { return ref-rate > belowPPM }

// loadCapabilityRef 取同模型在售 / 暂停挂牌里近 30 天能力抽测正确率最高的那个（答题数达到 minAsked 的才参与），返回最高正确率与参与的挂牌数。
func loadCapabilityRef(ctx context.Context, q db.Querier, model string, from time.Time, minAsked int64) (*int64, int64, error) {
	var ref *int64
	var n int64
	err := q.QueryRow(ctx, `
		SELECT max(floor(correct * 1000000 / asked)::bigint), count(*) FROM (
			SELECT r.listing_id, sum((c->'metrics'->>'asked')::bigint) AS asked, sum((c->'metrics'->>'correct')::bigint) AS correct
			  FROM verification_reports r
			  JOIN listings l ON l.id = r.listing_id
			 CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(r.items->'groups'->'identity'->'checks') = 'array'
			       THEN r.items->'groups'->'identity'->'checks' ELSE '[]'::jsonb END) c
			 WHERE l.model_code = $1 AND l.status IN ($2, $3) AND r.state = 3 AND r.finished_at >= $4
			   AND c->>'code' = 'V18' AND jsonb_typeof(c->'metrics'->'asked') = 'number' AND jsonb_typeof(c->'metrics'->'correct') = 'number'
			 GROUP BY r.listing_id
			HAVING sum((c->'metrics'->>'asked')::bigint) >= $5) t`,
		model, enum.ListingListed, enum.ListingPaused, from, minAsked).Scan(&ref, &n)
	return ref, n, err
}

// TrustCheckRecord 是一次验真或抽检（只给时间、触发方式、结论）。
type TrustCheckRecord struct {
	Trigger    enum.VerifyTrigger `json:"trigger"`
	Verdict    *enum.Verdict      `json:"verdict"`
	Approved   bool               `json:"approved"` // 灰区经人工复核放行
	FinishedAt time.Time          `json:"finished_at"`
}

// TrustMetering 是「计量诚实度」组。
type TrustMetering struct {
	CountMethod   enum.CountMethod `json:"count_method"`
	MeterRebill   bool             `json:"meter_rebill"`
	Consistency7d TrustMetric      `json:"consistency_7d"`
	Consistency30 TrustMetric      `json:"consistency_30d"`
	// 7 天里平台计数没校准、无法判定的已计费请求数（不进分母）
	Unverifiable7dN int64 `json:"unverifiable_7d_n"`
	Rebilled7dN     int64 `json:"rebilled_7d_n"` // 7 天里超容差改按平台计数计费的条数
	// RecordOnly：7 天有已计费请求但一条都判定不了——该模型平台计数只记录、不判定
	RecordOnly bool             `json:"record_only"`
	LastProbe  *TrustMeterProbe `json:"last_probe"`
	Baseline   *TrustMeterProbe `json:"baseline"`
}

// TrustMeterProbe 是一次 V4 计量探针的结果（偏差 ppm：上游比基线多报的比例，负数为少报）。
type TrustMeterProbe struct {
	At       *time.Time `json:"at"`
	Status   string     `json:"status"`
	InDevPPM *int64     `json:"in_deviation_ppm"`
	OutDev   *int64     `json:"out_deviation_ppm"`
}

// TrustStability 是「稳定」组（近 7 天真实流量）。
type TrustStability struct {
	SuccessRate  TrustMetric      `json:"success_rate"`
	Rate429      TrustMetric      `json:"rate_429"`
	TTFTP95      TrustMetric      `json:"ttft_p95"`             // 全部已计费流式请求（含长输入），只展示、不与基线比
	TTFTShortP95 TrustMetric      `json:"ttft_p95_short_input"` // 输入 ≤ ttft_compare_max_input 的请求：与基线 V3 比
	LatencyP95   TrustMetric      `json:"latency_p95"`
	TimeoutRate  TrustMetric      `json:"timeout_rate"`
	OutTPS       TrustMetric      `json:"out_tps"`
	LastProbe    *TrustProbeSpeed `json:"last_probe"` // 最近一次例行抽检里的 V3
	// 输出质量：近 7 天买家请求的工具调用正确率、结构化输出正确率、缓存命中率；只展示，不参与偏差判定
	ToolOK   TrustMetric `json:"tool_ok"`
	JSONOK   TrustMetric `json:"json_ok"`
	CacheHit TrustMetric `json:"cache_hit"`
	// 平台探测：近 7 天存活探测与例行抽检的成功率、流式首字延迟中位数；只展示，不参与偏差判定。
	// 买家流量样本不足时，报告靠它说明「现在能不能用、多快」
	Probe TrustProbe7d `json:"probe"`
}

// TrustProbe7d 是近 7 天平台探测的汇总。
type TrustProbe7d struct {
	SuccessRate TrustMetric `json:"success_rate"`
	TTFTP50     TrustMetric `json:"ttft_p50"`
}

// TrustProbeSpeed 是一次抽检的延迟数字与基线对照。
type TrustProbeSpeed struct {
	At             time.Time   `json:"at"`
	TTFTP95        TrustMetric `json:"ttft_p95"`
	NonStreamP95MS *int64      `json:"non_stream_p95_ms"`
}

// TrustCapacity 是「容量」组。
type TrustCapacity struct {
	DeclaredRPM int64       `json:"declared_rpm"`
	DeclaredTPM int64       `json:"declared_tpm"`
	PeakRPM     TrustMetric `json:"peak_rpm"` // 近 7 天 5 分钟桶峰值折算每分钟（向上取整）；SampleN = 有请求的桶数
	PeakTPM     TrustMetric `json:"peak_tpm"`
	// 峰值 ÷ 声明值（ppm）
	RPMAchievedPPM *int64      `json:"rpm_achieved_ppm"`
	TPMAchievedPPM *int64      `json:"tpm_achieved_ppm"`
	Rate429        TrustMetric `json:"rate_429"`
	// 结论：ok 声明值内未见明显限流 / below_declared 429 多而峰值不到声明的一半 / unproven 流量不够大、无法验证 / insufficient 样本不足
	Verdict string `json:"verdict"`
	// 基线 V9：按声明 RPM 的一半压 30 秒
	ProbeStatus    *string `json:"probe_status"`
	ProbeTargetRPM *int64  `json:"probe_target_rpm"`
	Probe429PPM    *int64  `json:"probe_429_ppm"`
}

// TrustOverhead 是「附加提示词」组（附加量计入的挂牌，或实测过附加量的挂牌）。
type TrustOverhead struct {
	Bearer       enum.OverheadBearer `json:"bearer"`
	Min          *int64              `json:"min_tokens"`
	Median       *int64              `json:"median_tokens"`
	Max          *int64              `json:"max_tokens"`
	Unstable     bool                `json:"unstable"`
	BaselineMax  *int64              `json:"baseline_max_tokens"`
	LastMeasured TrustMetric         `json:"last_measured"` // 上一次复测的上限，Baseline = 基线上限
	MeasuredAt   *time.Time          `json:"measured_at"`
	// 近 7 天真实流量里每次扣减的附加量（平台计数与上游差值）中位数、P90、最大值；SampleN = 流量样本数
	TrafficMedian TrustMetric `json:"traffic_median"`
	TrafficP90    *int64      `json:"traffic_p90"`
	TrafficMax    *int64      `json:"traffic_max"`
	// 近 7 天探活复测的区间
	LiveMin *int64 `json:"live_min"`
	LiveMax *int64 `json:"live_max"`
	LiveN   int64  `json:"live_n"`
}

// TrustDeviation 是一条偏差（或信息）项。
type TrustDeviation struct {
	Group    string `json:"group"` // authenticity / metering / stability / capacity / overhead
	Metric   string `json:"metric"`
	Rule     string `json:"rule"`
	Baseline *int64 `json:"baseline"`
	Observed *int64 `json:"observed"`
	Unit     string `json:"unit"`
}

// TrustCorrection 是成立的申诉在报告页公示的更正说明。
type TrustCorrection struct {
	AppealNo  string    `json:"appeal_no"`
	Target    string    `json:"target"`
	Note      string    `json:"note"`
	DecidedAt time.Time `json:"decided_at"`
}

// TrustAppeals 是报告页的申诉摘要（不含申诉正文）。
type TrustAppeals struct {
	OpenN       int64             `json:"open_n"`
	Corrections []TrustCorrection `json:"corrections"`
}

// TrustReport 是 GET /api/market/listings/{short_code}/trust-report 的响应。
type TrustReport struct {
	ListingID         string `json:"listing_id"`
	ShortCode         string `json:"short_code"`
	ModelCode         string `json:"model_code"`
	ModelName         string `json:"model_display_name"`
	AssetName         string `json:"asset_name"` // 平台采购挂牌为平台展示名，不暴露供应商资产名
	SellerDisplayName string `json:"seller_display_name"`

	// 「卖家 · 分组」：同报价表；group_note 是分组说明（前台标「卖家自述」），非平台资产为 null
	SellerName  string  `json:"seller_name"`
	GroupName   *string `json:"group_name"`
	GroupNote   *string `json:"group_note"`
	PauseReason *string `json:"pause_reason"` // 暂停原因码（同挂牌详情；upstream_cost = 卖家调价中）

	SellerKYCType    enum.KYCType       `json:"seller_kyc_type"`
	SelfOperated     bool               `json:"self_operated"`
	Supplier         *QuoteSupplier     `json:"supplier"`
	SourceTag        enum.SourceTag     `json:"source_tag"`
	Status           enum.ListingStatus `json:"status"`
	ListedAt         *time.Time         `json:"listed_at"`
	SellerRecord     *SellerRecord      `json:"seller_record,omitempty"`
	SellerGrade      GradeBadge         `json:"seller_grade"`
	ComputedAt       time.Time          `json:"computed_at"`
	WindowDays       int64              `json:"window_days"`
	MinSamples       int64              `json:"min_samples"`
	Baseline         *TrustBaseline     `json:"baseline"`
	Authenticity     TrustAuthenticity  `json:"authenticity"`
	Metering         TrustMetering      `json:"metering"`
	Stability        TrustStability     `json:"stability"`
	Capacity         TrustCapacity      `json:"capacity"`
	Overhead         *TrustOverhead     `json:"overhead"`
	Deviations       []TrustDeviation   `json:"deviations"` // 偏差项（按组、规则排序）
	Notes            []TrustDeviation   `json:"notes"`      // 信息项（不算偏差：免指纹、只记录、未经验证等）
	Appeals          TrustAppeals       `json:"appeals"`
	Methodology      string             `json:"methodology_url"`
	Params           TrustParams        `json:"params"`
	MeterMismatchPPM int64              `json:"meter_mismatch_warn_ppm"`
	sellerID         int64              // 内部：出参时判断查看者是不是卖家

	// Caps 是能力标记与「承诺 vs 实测」
	Caps *QuoteCaps `json:"caps"`
}

// MethodologyURL 是前端方法说明页的路径（数据接口 GET /api/market/trust-methodology）。
const MethodologyURL = "/trust/methodology"

// BuildTrustReport 计算一个挂牌的可信报告；挂牌不存在或不在售 / 暂停时返回 (nil, nil)。
func BuildTrustReport(ctx context.Context, q db.Querier, st *settings.Store, now time.Time, short string) (*TrustReport, error) {
	p := LoadTrustParams(ctx, st)
	minS := MinSamples(ctx, st)
	warn := int64(20_000)
	if st != nil {
		if v, err := st.Int64(ctx, "metering_mismatch_warn_ppm"); err == nil && v > 0 {
			warn = v
		}
	}
	rep := &TrustReport{ShortCode: short, ComputedAt: now, WindowDays: p.WindowDays, MinSamples: minS, Methodology: MethodologyURL, Params: p,
		MeterMismatchPPM: warn, Deviations: []TrustDeviation{}, Notes: []TrustDeviation{}, Appeals: TrustAppeals{Corrections: []TrustCorrection{}}}
	var id, assetID int64
	var poItem *int64
	var status, tag, kyc, verify, countMethod, bearer int16
	var supName *string
	var supType *int16
	var rpm, tpm int64
	var gGrade *int16
	var gNew *bool
	var gAt *time.Time
	var gManual bool
	var gMetrics []byte
	var ohMax, ohMin, ohMed, ohBase, ohLast *int64
	var ohAt *time.Time
	err := q.QueryRow(ctx, `
		SELECT l.id, l.asset_id, l.po_item_id, l.seller_id, l.model_code, mc.display_name, `+poAssetName+`, COALESCE(NULLIF(u.nickname, ''), `+poAssetName+`),
		       `+sellerNameCol+`, `+groupNameCol+`, `+groupNoteCol+`, l.pause_reason,
		       u.kyc_type, COALESCE(sp.is_self_operated, false), l.source_tag, l.status, l.verify_status, l.listed_at, sup.name, sup.typ,
		       l.rpm_limit, l.tpm_limit, mc.count_method, mc.meter_rebill, `+gradeBadgeCols+`, g.metrics,
		       l.overhead_bearer, l.overhead_in_tokens, l.overhead_min_tokens, l.overhead_median_tokens, l.overhead_baseline_tokens,
		       l.overhead_last_tokens, l.overhead_measured_at
		  FROM listings l JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id`+poSupplierJoin+platformJoin+`
		  JOIN models_catalog mc ON mc.model_code = l.model_code
		  LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		  LEFT JOIN seller_grades g ON g.seller_id = l.seller_id
		 WHERE l.short_code = $1 AND l.status IN ($2, $3) AND mc.status = $4`,
		short, enum.ListingListed, enum.ListingPaused, enum.CatalogEnabled).
		Scan(&id, &assetID, &poItem, &rep.sellerID, &rep.ModelCode, &rep.ModelName, &rep.AssetName, &rep.SellerDisplayName,
			&rep.SellerName, &rep.GroupName, &rep.GroupNote, &rep.PauseReason,
			&kyc, &rep.SelfOperated, &tag, &status, &verify, &rep.ListedAt, &supName, &supType,
			&rpm, &tpm, &countMethod, &rep.Metering.MeterRebill, &gGrade, &gNew, &gAt, &gManual, &gMetrics,
			&bearer, &ohMax, &ohMin, &ohMed, &ohBase, &ohLast, &ohAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rep.ListingID = ids.Format(ids.Listing, id)
	rep.SellerKYCType, rep.SourceTag, rep.Status = enum.KYCType(kyc), enum.SourceTag(tag), enum.ListingStatus(status)
	rep.Supplier = quoteSupplier(supName, supType)
	rep.SellerRecord = publicRecord(gMetrics, minS)
	rep.SellerGrade = gradeBadge(gGrade, gNew, gAt, gManual)
	rep.Metering.CountMethod = enum.CountMethod(countMethod)
	official := tag == enum.SourceOfficial

	// 验真数据所在的挂牌：平台采购挂牌复用供应商同资产 × 模型开放挂牌的验真
	verifyIDs := []int64{id}
	if poItem != nil {
		var src int64
		err := q.QueryRow(ctx, `SELECT id FROM listings WHERE asset_id = $1 AND model_code = $2 AND po_item_id IS NULL ORDER BY id LIMIT 1`,
			assetID, rep.ModelCode).Scan(&src)
		if err == nil {
			verifyIDs = append(verifyIDs, src)
		} else if !db.IsNoRows(err) {
			return nil, err
		}
	}
	for _, vid := range verifyIDs {
		b, err := loadBaseline(ctx, q, vid)
		if err != nil {
			return nil, err
		}
		if b != nil {
			rep.Baseline = b
			break
		}
	}
	var bm BaselineMetrics
	if rep.Baseline != nil {
		bm = rep.Baseline.Metrics
	} else {
		rep.note("authenticity", "baseline", RuleBaselineMissing, nil, nil, "")
	}

	if err := rep.fillAuthenticity(ctx, q, now, p, verifyIDs, enum.VerifyStatus(verify), official, bm); err != nil {
		return nil, err
	}
	if err := rep.fillTraffic(ctx, q, now, p, minS, warn, id, bm); err != nil {
		return nil, err
	}
	rep.fillCapacityBaseline(rpm, tpm, bm)
	if err := rep.fillCapacity(ctx, q, now, p, minS, id, rpm, tpm); err != nil {
		return nil, err
	}
	if bearer == enum.OverheadBuyer || (ohMax != nil && *ohMax > 0) {
		if err := rep.fillOverhead(ctx, q, st, p, id, bearer, ohMax, ohMin, ohMed, ohBase, ohLast, ohAt, bm); err != nil {
			return nil, err
		}
	}
	if err := rep.fillCaps(ctx, q, minS, id, verifyIDs, bm); err != nil {
		return nil, err
	}
	if err := rep.fillAppeals(ctx, q, now, id); err != nil {
		return nil, err
	}
	sort.SliceStable(rep.Deviations, func(i, j int) bool { return groupOrder[rep.Deviations[i].Group] < groupOrder[rep.Deviations[j].Group] })
	sort.SliceStable(rep.Notes, func(i, j int) bool { return groupOrder[rep.Notes[i].Group] < groupOrder[rep.Notes[j].Group] })
	return rep, nil
}

var groupOrder = map[string]int{"authenticity": 1, "metering": 2, "stability": 3, "capacity": 4, "overhead": 5}

func (rep *TrustReport) flag(group, metric, rule string, base, obs *int64, unit string) {
	rep.Deviations = append(rep.Deviations, TrustDeviation{Group: group, Metric: metric, Rule: rule, Baseline: base, Observed: obs, Unit: unit})
}

func (rep *TrustReport) note(group, metric, rule string, base, obs *int64, unit string) {
	rep.Notes = append(rep.Notes, TrustDeviation{Group: group, Metric: metric, Rule: rule, Baseline: base, Observed: obs, Unit: unit})
}

func (rep *TrustReport) fillAuthenticity(ctx context.Context, q db.Querier, now time.Time, p TrustParams, verifyIDs []int64,
	vs enum.VerifyStatus, official bool, bm BaselineMetrics) error {
	a := &rep.Authenticity
	a.VerifyStatus, a.FingerprintExempt, a.AuthWindowDays = vs, official, p.AuthWindowDays
	a.BaselineIdentity = bm.IdentityStatus
	a.RecentChecks = []TrustCheckRecord{}
	from := now.Add(-time.Duration(p.AuthWindowDays) * 24 * time.Hour)
	rows, err := q.Query(ctx, `SELECT `+reportCols+` FROM verification_reports r
		WHERE r.listing_id = ANY($1) AND r.state = 3 AND r.finished_at IS NOT NULL AND r.verdict IS NOT NULL AND r.finished_at >= $2
		ORDER BY r.finished_at DESC, r.id DESC LIMIT 500`, verifyIDs, from)
	if err != nil {
		return err
	}
	var reports []reportRow
	for rows.Next() {
		r, err := scanReport(rows, nil)
		if err != nil {
			rows.Close()
			return err
		}
		reports = append(reports, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var idN, idPass, vN, vPass, notServed int64
	var cap capAgg
	var lastMeter, lastSpeed *reportRow
	for i := range reports {
		r := reports[i]
		// 没通过、但买家没用到那个版本的（上架前的验真、变更验真没通过时不切换版本）：不进通过率与偏差，只记信息项
		served := r.passed() || servedReport(r, rep.ListedAt)
		if len(a.RecentChecks) < 10 {
			var v *enum.Verdict
			if r.Verdict != nil {
				x := enum.Verdict(*r.Verdict)
				v = &x
			}
			a.RecentChecks = append(a.RecentChecks, TrustCheckRecord{Trigger: enum.VerifyTrigger(r.Trigger), Verdict: v,
				Approved: r.Verdict != nil && *r.Verdict == enum.VerdictGray && r.Decision != nil && *r.Decision == enum.ApprovalApproved, FinishedAt: r.FinishedAt})
		}
		it, checks := parseReportItems(r.Items)
		if r.concluded() {
			switch {
			case !served:
				notServed++
			case !r.passed() && upstreamUnavailable(it):
				a.UpstreamUnavailableN++ // 上游当时不可用：不进真实性通过率
			default:
				vN++
				if r.passed() {
					vPass++
				}
			}
		}
		// 能力抽测：只算买家用到的版本上跑的
		if c, ok := checks["V18"]; ok && served {
			cap.add(c.Metrics)
		}
		if g, ok := it.Groups["identity"]; ok && (served || g.Status == stPass) && (g.Status == stPass || g.Status == stGray || g.Status == stFail) {
			switch {
			case g.Status == stGray && r.Decision == nil:
				a.IdentityPendingN++
			case g.Status == stPass || (g.Status == stGray && r.Decision != nil && *r.Decision == enum.ApprovalApproved):
				idN++
				idPass++
			default:
				idN++
			}
		}
		if r.Trigger == enum.TriggerSample {
			a.SamplingCount30d++
			if r.passed() {
				a.SamplingPassed30d++
			}
			if a.LastSampleAt == nil {
				t := r.FinishedAt
				a.LastSampleAt = &t
				if r.Verdict != nil {
					v := enum.Verdict(*r.Verdict)
					a.LastSampleVerdict = &v
				}
			}
			if lastSpeed == nil {
				if c, ok := checks["V3"]; ok && c.Status == stInfo {
					lastSpeed = &reports[i]
				}
			}
		}
		if lastMeter == nil {
			if c, ok := checks["V4"]; ok && (c.Status == stPass || c.Status == stFail) {
				lastMeter = &reports[i]
			}
		}
		if a.LastFullAt == nil && r.Scope == 1 {
			t := r.FinishedAt
			a.LastFullAt = &t
		}
	}
	a.IdentityPassedN30d = idPass
	a.IdentityPass = metric(ratioPPM(idPass, idN), idN, p.MinChecks, UnitPPM)
	a.VerifyPass = metric(ratioPPM(vPass, vN), vN, p.MinChecks, UnitPPM)
	if idN > 0 && idPass < idN {
		a.IdentityPass.Flagged, a.IdentityPass.FlagRule = true, RuleIdentityNotPassed
		rep.flag("authenticity", "identity_pass", RuleIdentityNotPassed, nil, i64p(idN-idPass), UnitCount)
	}
	if vN > 0 && vPass < vN {
		a.VerifyPass.Flagged, a.VerifyPass.FlagRule = true, RuleVerifyNotPassed
		rep.flag("authenticity", "verify_pass", RuleVerifyNotPassed, nil, i64p(vN-vPass), UnitCount)
	}
	a.Capability = TrustCapability{Correct: metric(ratioPPM(cap.correct, cap.asked), cap.asked, p.CapMinAsked, UnitPPM),
		CorrectN: cap.correct, Runs: cap.runs, ByCategory: cap.categories()}
	if v := a.Capability.Correct.Value; v != nil {
		ref, peers, err := loadCapabilityRef(ctx, q, rep.ModelCode, from, p.CapMinAsked)
		if err != nil {
			return err
		}
		a.Capability.PeerN = peers
		if ref != nil && peers >= 2 {
			a.Capability.Correct.Baseline = ref
			if capBelowRef(*v, *ref, p.CapBelowPPM) {
				a.Capability.Correct.Flagged, a.Capability.Correct.FlagRule = true, RuleCapabilityBelowRef
				rep.flag("authenticity", "capability", RuleCapabilityBelowRef, ref, v, UnitPPM)
			}
		}
	}
	if a.UpstreamUnavailableN > 0 {
		rep.note("stability", "sample_unavailable", RuleSampleUnavailable, nil, i64p(a.UpstreamUnavailableN), UnitCount)
	}
	if notServed > 0 {
		rep.note("authenticity", "verify_pass", RuleVerifyPreListingNt, nil, i64p(notServed), UnitCount)
	}
	if a.IdentityPendingN > 0 {
		rep.note("authenticity", "identity_pass", RuleIdentityPendingNote, nil, i64p(a.IdentityPendingN), UnitCount)
	}
	if official {
		rep.note("authenticity", "identity_pass", RuleFingerprintExempt, nil, nil, "")
	}
	if a.SamplingCount30d == 0 {
		rep.note("authenticity", "last_sample_at", RuleSamplingNone, nil, nil, "")
	}
	// 计量探针：最近一次 V4 与基线
	if bm.MeterStatus != nil {
		rep.Metering.Baseline = &TrustMeterProbe{Status: *bm.MeterStatus, InDevPPM: bm.MeterInDevPPM, OutDev: bm.MeterOutDevPPM}
		if rep.Baseline != nil {
			t := rep.Baseline.EstablishedAt
			rep.Metering.Baseline.At = &t
		}
	}
	if lastMeter != nil {
		_, checks := parseReportItems(lastMeter.Items)
		c := checks["V4"]
		t := lastMeter.FinishedAt
		rep.Metering.LastProbe = &TrustMeterProbe{At: &t, Status: c.Status, InDevPPM: numMetric(c.Metrics, "in_deviation_ppm"), OutDev: numMetric(c.Metrics, "out_deviation_ppm")}
		if c.Status == stFail {
			rep.flag("metering", "last_probe", RuleMeterProbeFailed, bm.MeterInDevPPM, rep.Metering.LastProbe.InDevPPM, UnitPPM)
		}
	}
	// 抽检的首字 P95 与基线比
	if lastSpeed != nil {
		_, checks := parseReportItems(lastSpeed.Items)
		c := checks["V3"]
		v := numMetric(c.Metrics, "ttft_p95_ms")
		if v != nil && *v <= 0 {
			v = nil
		}
		ns := numMetric(c.Metrics, "non_stream_p95_ms")
		if ns != nil && *ns <= 0 {
			ns = nil
		}
		n := int64(0)
		if s := numMetric(c.Metrics, "samples"); s != nil {
			n = *s
		}
		ps := &TrustProbeSpeed{At: lastSpeed.FinishedAt, NonStreamP95MS: ns, TTFTP95: metric(v, n, 1, UnitMS)}
		ps.TTFTP95.Baseline = bm.TTFTP95MS
		if slower(v, bm.TTFTP95MS, p) {
			ps.TTFTP95.Flagged, ps.TTFTP95.FlagRule = true, RuleProbeTTFTSlower
			rep.flag("stability", "probe_ttft_p95", RuleProbeTTFTSlower, bm.TTFTP95MS, v, UnitMS)
		}
		rep.Stability.LastProbe = ps
	}
	return nil
}

// servedReport：这份报告结束时买家用的就是被检的版本——上架之后（listed_at 起）的例行抽检、人工复验、争议验真。
// 上架验真（结束时还没上架）与变更验真（没通过就不切换，买家一直用旧版本）不算；还没上架过的挂牌都不算。
func servedReport(r reportRow, listedAt *time.Time) bool {
	if r.Trigger == enum.TriggerListing || r.Trigger == enum.TriggerChange || listedAt == nil {
		return false
	}
	return !r.FinishedAt.Before(*listedAt)
}

// slower 判「比基线慢 ttft_slower_ppm 且多出 ttft_slower_abs_ms」。
func slower(v, base *int64, p TrustParams) bool {
	if v == nil || base == nil || *base <= 0 {
		return false
	}
	return (*v-*base)*1_000_000 > *base*p.TTFTSlowerPPM && *v-*base >= p.TTFTSlowerAbsMS
}

func (rep *TrustReport) fillTraffic(ctx context.Context, q db.Querier, now time.Time, p TrustParams, minS, warn, id int64, bm BaselineMetrics) error {
	// 成功率、429、吞吐：listing_metrics 7 天窗口（与报价表同口径）
	var sr, r429, tps *int32
	var n, tn int32
	var toolN, toolBad, jsonN, jsonBad, cacheN int32
	var cacheRead, cacheIn int64
	err := q.QueryRow(ctx, `SELECT success_rate_ppm, rate_429_ppm, sample_n, out_tps_milli, tput_n,
		       tool_calls_n, tool_calls_bad, json_n, json_bad, cache_read_tokens, cache_input_tokens, cache_req_n
		  FROM listing_metrics WHERE listing_id = $1 AND time_window = $2`,
		id, enum.Window7d).Scan(&sr, &r429, &n, &tps, &tn, &toolN, &toolBad, &jsonN, &jsonBad, &cacheRead, &cacheIn, &cacheN)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	conv := func(v *int32) *int64 {
		if v == nil {
			return nil
		}
		x := int64(*v)
		return &x
	}
	s := &rep.Stability
	pw, err := loadProbeWindows(ctx, q, now, probeByListing, []int64{id})
	if err != nil {
		return err
	}
	if a := pw[strconv.FormatInt(id, 10)].d7; true {
		s.Probe.SuccessRate = metric(a.successPPM(), a.n, minS, UnitPPM)
		s.Probe.TTFTP50 = metric(a.ttft, a.ttftN, probeTTFTMinSamples, UnitMS)
	}
	okPPM := func(n, bad int32) *int64 {
		if n <= 0 {
			return nil
		}
		return ratioPPM(int64(n-min(bad, n)), int64(n))
	}
	s.ToolOK = metric(okPPM(toolN, toolBad), int64(toolN), minS, UnitPPM)
	s.JSONOK = metric(okPPM(jsonN, jsonBad), int64(jsonN), minS, UnitPPM)
	s.CacheHit = metric(ratioPPM(min(cacheRead, cacheIn), cacheIn), int64(cacheN), minS, UnitPPM)
	s.SuccessRate = metric(conv(sr), int64(n), minS, UnitPPM)
	s.Rate429 = metric(conv(r429), int64(n), minS, UnitPPM)
	s.OutTPS = metric(conv(tps), int64(tn), minS, UnitTPSMilli)
	// 验真 V3 的 samples 是成功样本数（非流式 + 流式），failed 是失败次数：基线成功率 = samples ÷（samples + failed）
	if bm.ProbeSamples != nil && *bm.ProbeSamples >= 0 {
		ok, failed := *bm.ProbeSamples, max(0, ptrOr(bm.ProbeFailed, 0))
		if ok+failed > 0 {
			s.SuccessRate.Baseline = ratioPPM(ok, ok+failed)
			if failed > 0 {
				rep.note("stability", "success_rate", RuleProbeSuccessBelow, s.SuccessRate.Baseline, nil, UnitPPM)
			}
		}
	}
	if s.SuccessRate.Value != nil && *s.SuccessRate.Value < p.SuccessFlagPPM {
		s.SuccessRate.Flagged, s.SuccessRate.FlagRule = true, RuleSuccessLow
		rep.flag("stability", "success_rate", RuleSuccessLow, i64p(p.SuccessFlagPPM), s.SuccessRate.Value, UnitPPM)
	}
	if bm.TokensPerSec != nil {
		s.OutTPS.Baseline = i64p(*bm.TokensPerSec * 1000)
		if s.OutTPS.Value != nil && (*s.OutTPS.Baseline-*s.OutTPS.Value)*1_000_000 > *s.OutTPS.Baseline*p.TPSSlowerPPM {
			s.OutTPS.Flagged, s.OutTPS.FlagRule = true, RuleTPSSlower
			rep.flag("stability", "out_tps", RuleTPSSlower, s.OutTPS.Baseline, s.OutTPS.Value, UnitTPSMilli)
		}
	}

	// 首字 P95、总时延 P95、超时、计量一致：usage_records（近 30 天一次扫完，7 天用 FILTER）
	from30 := now.Add(-time.Duration(p.AuthWindowDays) * 24 * time.Hour)
	from7 := now.Add(-time.Duration(p.WindowDays) * 24 * time.Hour)
	var effN, toN, ttftN, latN, cons7, judged7, unver7, rebill7, cons30, judged30, charged7, ttftShortN int64
	var ttftP95, latP95, ttftShortP95 *int64
	err = q.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE request_time >= $3 AND (billing_state = 1 OR (billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499)))),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499)
		                          AND (status_code IN (408, 504) OR duration_ms >= $4)),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND ttft_ms IS NOT NULL),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND ttft_ms IS NOT NULL),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY duration_ms) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND duration_ms IS NOT NULL),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND duration_ms IS NOT NULL),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND meter_state IN (1, 3)),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND meter_state IN (1, 2, 3, 5)),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND meter_state = 4),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND meter_state = 2),
		       count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 3)),
		       count(*) FILTER (WHERE billing_state = 1 AND meter_state IN (1, 2, 3, 5)),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND ttft_ms IS NOT NULL
		                          AND in_tokens + cache_read_tokens + cache_write_tokens <= $6),
		       count(*) FILTER (WHERE request_time >= $3 AND billing_state = 1 AND ttft_ms IS NOT NULL
		                          AND in_tokens + cache_read_tokens + cache_write_tokens <= $6)
		  FROM usage_records WHERE listing_id = $1 AND request_time >= $2 AND request_time <= $5
		   AND NOT EXISTS (SELECT 1 FROM account_group_trades gt WHERE gt.usage_record_id = usage_records.id)`, // 同组买卖视同自买，不进报告样本
		id, from30, from7, p.TimeoutMS, now, p.TTFTCompareMaxInput).Scan(&effN, &toN, &ttftP95, &ttftN, &latP95, &latN, &cons7, &judged7, &unver7, &rebill7,
		&cons30, &judged30, &charged7, &ttftShortP95, &ttftShortN)
	if err != nil {
		return err
	}
	// 首字与基线比：只用短输入请求（与 V3 探针同量级）；全部流量的 P95 只展示。
	// 全部流量比基线慢、短输入样本又不够时只记信息项，不标偏差。
	s.TTFTP95 = metric(ttftP95, ttftN, minS, UnitMS)
	s.TTFTShortP95 = metric(ttftShortP95, ttftShortN, minS, UnitMS)
	s.TTFTShortP95.Baseline = bm.TTFTP95MS
	switch {
	case s.TTFTShortP95.Value != nil && slower(s.TTFTShortP95.Value, bm.TTFTP95MS, p):
		s.TTFTShortP95.Flagged, s.TTFTShortP95.FlagRule = true, RuleTTFTSlower
		rep.flag("stability", "ttft_p95_short_input", RuleTTFTSlower, bm.TTFTP95MS, s.TTFTShortP95.Value, UnitMS)
	case s.TTFTShortP95.Value == nil && s.TTFTP95.Value != nil && slower(s.TTFTP95.Value, bm.TTFTP95MS, p):
		rep.note("stability", "ttft_p95", RuleTTFTLongInputNote, bm.TTFTP95MS, s.TTFTP95.Value, UnitMS)
	}
	s.LatencyP95 = metric(latP95, latN, minS, UnitMS)
	s.TimeoutRate = metric(ratioPPM(toN, effN), effN, minS, UnitPPM)
	if s.TimeoutRate.Value != nil && *s.TimeoutRate.Value > p.TimeoutFlagPPM {
		s.TimeoutRate.Flagged, s.TimeoutRate.FlagRule = true, RuleTimeoutHigh
		rep.flag("stability", "timeout_rate", RuleTimeoutHigh, i64p(p.TimeoutFlagPPM), s.TimeoutRate.Value, UnitPPM)
	}
	if effN == 0 && n == 0 {
		rep.note("stability", "success_rate", RuleNoTraffic, nil, nil, "")
	}
	m := &rep.Metering
	m.Consistency7d = metric(ratioPPM(cons7, judged7), judged7, minS, UnitPPM)
	m.Consistency30 = metric(ratioPPM(cons30, judged30), judged30, minS, UnitPPM)
	m.Unverifiable7dN, m.Rebilled7dN = unver7, rebill7
	m.RecordOnly = charged7 > 0 && judged7 == 0
	if m.RecordOnly {
		rep.note("metering", "consistency_7d", RuleMeterRecordOnly, nil, nil, "")
	}
	limit := 1_000_000 - warn
	if m.Consistency7d.Value != nil && *m.Consistency7d.Value < limit {
		m.Consistency7d.Flagged, m.Consistency7d.FlagRule = true, RuleMeterMismatch
		rep.flag("metering", "consistency_7d", RuleMeterMismatch, i64p(limit), m.Consistency7d.Value, UnitPPM)
	}
	if m.Consistency30.Value != nil && *m.Consistency30.Value < limit {
		m.Consistency30.Flagged, m.Consistency30.FlagRule = true, RuleMeterMismatch
	}
	return nil
}

func ptrOr(p *int64, d int64) int64 {
	if p == nil {
		return d
	}
	return *p
}

// fillCapacityBaseline 填声明值与基线 V9。
func (rep *TrustReport) fillCapacityBaseline(rpm, tpm int64, bm BaselineMetrics) {
	c := &rep.Capacity
	c.DeclaredRPM, c.DeclaredTPM = rpm, tpm
	c.ProbeStatus, c.ProbeTargetRPM, c.Probe429PPM = bm.RateLimitStatus, bm.RateLimitTargetRPM, bm.RateLimit429PPM
	if bm.RateLimitStatus != nil && *bm.RateLimitStatus == stFail {
		rep.flag("capacity", "probe", RuleRateLimitProbeFails, nil, bm.RateLimit429PPM, UnitPPM)
	}
}

// fillCapacity 按近 7 天 5 分钟桶算峰值、429 比例与结论。
func (rep *TrustReport) fillCapacity(ctx context.Context, q db.Querier, now time.Time, p TrustParams, minS, id, rpm, tpm int64) error {
	c := &rep.Capacity
	from := now.Add(-time.Duration(p.WindowDays) * 24 * time.Hour)
	var buckets, req, e429 int64
	var peakReq, peakTok *int64
	err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE req_n > 0), COALESCE(sum(req_n - reversed_related_n), 0), COALESCE(sum(err_429_n), 0),
		max(req_n), max(in_tokens + out_tokens)
		FROM listing_stats_5m WHERE listing_id = $1 AND bucket_start >= $2 AND bucket_start <= $3`, id, from, now).
		Scan(&buckets, &req, &e429, &peakReq, &peakTok)
	if err != nil {
		return err
	}
	perMin := func(v *int64) *int64 {
		if v == nil {
			return nil
		}
		x := (*v + 4) / 5 // 5 分钟桶折算每分钟，向上取整
		return &x
	}
	// 峰值不设样本门槛（是一个桶的值），但没有请求时为样本不足
	c.PeakRPM = metric(perMin(peakReq), buckets, 1, UnitRPM)
	c.PeakTPM = metric(perMin(peakTok), buckets, 1, UnitTPM)
	c.Rate429 = metric(ratioPPM(e429, req), req, minS, UnitPPM)
	if c.PeakRPM.Value != nil && rpm > 0 {
		c.RPMAchievedPPM = ratioPPM(*c.PeakRPM.Value, rpm)
	}
	if c.PeakTPM.Value != nil && tpm > 0 {
		c.TPMAchievedPPM = ratioPPM(*c.PeakTPM.Value, tpm)
	}
	switch {
	case c.Rate429.Value == nil:
		c.Verdict = "insufficient"
	case *c.Rate429.Value > p.Capacity429PPM && c.RPMAchievedPPM != nil && *c.RPMAchievedPPM < p.CapacityLowPPM:
		c.Verdict = "below_declared"
		c.Rate429.Flagged, c.Rate429.FlagRule = true, RuleCapacityUnmet
		rep.flag("capacity", "peak_rpm", RuleCapacityUnmet, i64p(rpm), c.PeakRPM.Value, UnitRPM)
	case c.RPMAchievedPPM != nil && *c.RPMAchievedPPM < p.CapacityLowPPM:
		c.Verdict = "unproven"
		rep.note("capacity", "peak_rpm", RuleCapacityUnproven, i64p(rpm), c.PeakRPM.Value, UnitRPM)
	default:
		c.Verdict = "ok"
	}
	return nil
}

func (rep *TrustReport) fillOverhead(ctx context.Context, q db.Querier, st *settings.Store, p TrustParams, id int64, bearer int16,
	ohMax, ohMin, ohMed, ohBase, ohLast *int64, ohAt *time.Time, bm BaselineMetrics) error {
	o := &TrustOverhead{Bearer: enum.OverheadBearer(bearer), Min: ohMin, Median: ohMed, Max: ohMax, BaselineMax: ohBase, MeasuredAt: ohAt}
	if o.BaselineMax == nil {
		o.BaselineMax = bm.OverheadMax
	}
	o.LastMeasured = metric(ohLast, boolN(ohLast != nil), 1, UnitTokens)
	o.LastMeasured.Baseline = o.BaselineMax
	if ohMax != nil {
		d := struct{ min, max int64 }{*ohMax, *ohMax}
		if ohMin != nil {
			d.min = *ohMin
		}
		var ua, up int64 = 1000, 100_000
		if st != nil {
			ua, up = st.OverheadUnstableParams(ctx)
		}
		o.Unstable = d.max-d.min >= max(ua, d.max*up/1_000_000)
		if o.Unstable {
			rep.note("overhead", "range", RuleOverheadUnstableNt, ohMin, ohMax, UnitTokens)
		}
	}
	if ohLast != nil && o.BaselineMax != nil && *o.BaselineMax >= 0 {
		b, v := *o.BaselineMax, *ohLast
		if (v-b)*1_000_000 > b*p.OverheadIncreasePPM && v-b >= p.OverheadIncreaseAbs {
			o.LastMeasured.Flagged, o.LastMeasured.FlagRule = true, RuleOverheadIncreased
			rep.flag("overhead", "last_measured", RuleOverheadIncreased, o.BaselineMax, ohLast, UnitTokens)
		}
	}
	var tn, ln int64
	var tmed, tp90, tmax, lmin, lmax *int64
	err := q.QueryRow(ctx, `SELECT traffic_n, traffic_adj_median, traffic_adj_p90, traffic_adj_max, live_n, live_min, live_max
		FROM listing_overhead_stats WHERE listing_id = $1`, id).Scan(&tn, &tmed, &tp90, &tmax, &ln, &lmin, &lmax)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	o.TrafficMedian = metric(tmed, tn, 1, UnitTokens)
	o.TrafficP90, o.TrafficMax = tp90, tmax
	o.LiveMin, o.LiveMax, o.LiveN = lmin, lmax, ln
	rep.Overhead = o
	return nil
}

func boolN(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (rep *TrustReport) fillAppeals(ctx context.Context, q db.Querier, now time.Time, id int64) error {
	if err := q.QueryRow(ctx, `SELECT count(*) FROM trust_appeals WHERE listing_id = $1 AND status IN (1, 5, 6)`, id).Scan(&rep.Appeals.OpenN); err != nil {
		return err
	}
	rows, err := q.Query(ctx, `SELECT appeal_no, target, public_note, decided_at FROM trust_appeals
		WHERE listing_id = $1 AND status = 2 AND public_note IS NOT NULL AND decided_at >= $2 ORDER BY decided_at DESC LIMIT 20`,
		id, now.Add(-90*24*time.Hour))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c TrustCorrection
		if err := rows.Scan(&c.AppealNo, &c.Target, &c.Note, &c.DecidedAt); err != nil {
			return err
		}
		rep.Appeals.Corrections = append(rep.Appeals.Corrections, c)
		rep.note(appealGroup(c.Target), c.Target, RuleAppealCorrected, nil, nil, "")
	}
	return rows.Err()
}

func appealGroup(target string) string {
	if _, ok := groupOrder[target]; ok {
		return target
	}
	return "authenticity"
}

// ---- HTTP ----

// v3：带 seller_name、group_name、group_note、pause_reason。
func (c *Cache) trustKey(short string) string { return c.key("trust", "v3", short) }

// InvalidateTrust 删除一个挂牌的可信报告缓存（申诉裁决后调用）。
func (c *Cache) InvalidateTrust(ctx context.Context, short string) {
	if c.ok() {
		_ = c.R.Del(ctx, c.trustKey(short)).Err()
	}
}

type trustReportOut struct {
	*TrustReport
	SellerRef string `json:"seller_ref"`
	Mine      bool   `json:"mine"` // 查看者就是卖家：前端显示「申诉」按钮
}

// GET /api/market/listings/{short_code}/trust-report（游客可看）
func (h *handlers) trustReport(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	short := r.PathValue("short_code")
	if !shortCodeOK(short) {
		return httpx.NotFound("挂牌不存在或未在售")
	}
	var rep *TrustReport
	if b, ok := h.cache.get(ctx, h.cache.trustKey(short)); ok {
		var cached struct {
			R        *TrustReport `json:"r"`
			SellerID int64        `json:"s"`
		}
		if json.Unmarshal(b, &cached) == nil && cached.R != nil {
			rep = cached.R
			rep.sellerID = cached.SellerID
		}
	}
	if rep == nil {
		// 合并计算不跟第一个请求的 ctx 走（审查修正）：它断开时其余等同一份结果的请求不该一起失败；独立 30 秒超时，算完在里面写缓存。
		v, err, _ := h.sf.Do("trust:"+short, func() (any, error) {
			bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), trustBuildTimeout)
			defer cancel()
			rep, err := BuildTrustReport(bctx, h.d.DB, h.d.Settings, h.now(), short)
			if err != nil || rep == nil {
				return rep, err
			}
			if b, err := json.Marshal(struct {
				R        *TrustReport `json:"r"`
				SellerID int64        `json:"s"`
			}{rep, rep.sellerID}); err == nil {
				h.cache.set(bctx, h.cache.trustKey(short), b, TrustTTL)
			}
			return rep, nil
		})
		if err != nil {
			return err
		}
		rep, _ = v.(*TrustReport)
		if rep == nil {
			return httpx.NotFound("挂牌不存在或未在售")
		}
	}
	me := viewer(r)
	w.Header().Set("Cache-Control", "private, max-age=60")
	httpx.OK(w, trustReportOut{TrustReport: rep, SellerRef: SellerRef(rep.sellerID), Mine: me != 0 && me == rep.sellerID})
	return nil
}

func shortCodeOK(s string) bool {
	if len(s) != 6 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// TrustBaselinesJob 是 market.trust_baselines 任务。
func (a *Aggregator) TrustBaselinesJob(ctx context.Context) error {
	_, err := CaptureBaselines(ctx, a.Q)
	return err
}
