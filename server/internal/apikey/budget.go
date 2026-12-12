package apikey

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/httpx"
)

// Key 的周期额度、RPM / TPM 上限、预警阈值。
//
//   - quota_period：none 不设 / day 每天 / week 每周（周一起）/ month 每月，按北京时间切分（keyquota.PeriodBounds）；
//     period_limit_micros 是每周期的花费上限（微元，按调用费用 buyer_cost）。设了周期必须设上限，不设周期不能设上限。
//   - rpm_limit / tpm_limit：每分钟请求数 / token 数上限，null 不单独限制；由网关执行（K1 组读 api_keys 这两列）。
//   - alert_thresholds_ppm：预警阈值（百万分比，整百分点，1%～100%，最多 5 个，升序去重），默认 80%、100%；
//     周期额度与总额度（quota_limit）都按它发站内信、邮件与 Webhook（budget_alert.go）。空数组 = 只在用尽时由入账提醒一次。

// 上限（示例值，暂不进系统设置）。
const (
	MaxRPMLimit     = 100_000
	MaxTPMLimit     = 100_000_000
	MaxAlertCount   = 5
	ppmPerPercent   = 10_000
	fullPPM         = 1_000_000
	defaultLowPPM   = 800_000
	defaultFullPPM  = fullPPM
	maxPeriodMicros = int64(1e15)
)

// DefaultAlertThresholds 是新 Key 的默认预警阈值：80%、100%。
var DefaultAlertThresholds = []int32{defaultLowPPM, defaultFullPPM}

// Budget 是 api_keys 的列。
type Budget struct {
	QuotaPeriod     int16   `json:"quota_period"`
	PeriodLimit     *int64  `json:"period_limit_micros"`
	RPMLimit        *int32  `json:"rpm_limit"`
	TPMLimit        *int32  `json:"tpm_limit"`
	AlertThresholds []int32 `json:"alert_thresholds_ppm"`
}

// defaultPlatformRPM 与网关 defaultKeyRPM 一致（系统设置 gateway_key_rpm 读不到时的默认）。
const defaultPlatformRPM = 600

// platformRPM 读平台单 Key 默认每分钟请求上限（gateway_key_rpm；0 或负数 = 不限）。
func (s *service) platformRPM(ctx context.Context) int64 {
	if s.d.Settings == nil {
		return defaultPlatformRPM
	}
	v, err := s.d.Settings.Int64(ctx, "gateway_key_rpm")
	if err != nil {
		return defaultPlatformRPM
	}
	return max(v, 0)
}

// checkRPMCap：网关按「平台默认与 Key 自定义取更小」执行 RPM，自定义只能更严；
// 写入时就拒绝高于平台默认的值，避免页面与 /v1/credits 显示一个实际不生效的 RPM。
func (s *service) checkRPMCap(ctx context.Context, rpm *int32) error {
	if rpm == nil {
		return nil
	}
	if limit := s.platformRPM(ctx); limit > 0 && int64(*rpm) > limit {
		return httpx.BadRequest(fmt.Sprintf("每分钟请求数上限不能高于平台默认的 %d 次/分钟（自定义 RPM 只能更严）", limit))
	}
	return nil
}

// validBudget 校验并规范化（阈值排序去重）。
func validBudget(b *Budget) error {
	if b.QuotaPeriod < keyquota.PeriodNone || b.QuotaPeriod > keyquota.PeriodMonth {
		return httpx.BadRequest("quota_period 只能是 none、day、week、month")
	}
	if b.QuotaPeriod == keyquota.PeriodNone && b.PeriodLimit != nil {
		return httpx.BadRequest("请先选择额度周期（每天 / 每周 / 每月），再填每周期额度")
	}
	if b.QuotaPeriod != keyquota.PeriodNone && b.PeriodLimit == nil {
		return httpx.BadRequest("选了额度周期，请填写每周期额度")
	}
	if b.PeriodLimit != nil && (*b.PeriodLimit <= 0 || *b.PeriodLimit > maxPeriodMicros) {
		return httpx.BadRequest("每周期额度必须大于 0")
	}
	if b.RPMLimit != nil && (*b.RPMLimit < 1 || *b.RPMLimit > MaxRPMLimit) {
		return httpx.BadRequest(fmt.Sprintf("每分钟请求数上限取 1–%d", MaxRPMLimit))
	}
	if b.TPMLimit != nil && (*b.TPMLimit < 1 || *b.TPMLimit > MaxTPMLimit) {
		return httpx.BadRequest(fmt.Sprintf("每分钟 token 上限取 1–%d", MaxTPMLimit))
	}
	if b.AlertThresholds != nil {
		th, err := normalizeThresholds(b.AlertThresholds)
		if err != nil {
			return err
		}
		b.AlertThresholds = th
	}
	return nil
}

// normalizeThresholds：每个取整百分点 1%～100%，升序去重，最多 5 个。
func normalizeThresholds(in []int32) ([]int32, error) {
	seen := map[int32]bool{}
	out := []int32{}
	for _, v := range in {
		if v < ppmPerPercent || v > fullPPM || v%ppmPerPercent != 0 {
			return nil, httpx.BadRequest("预警阈值取 1%～100% 的整百分点（百万分比 10000～1000000）")
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if len(out) > MaxAlertCount {
		return nil, httpx.BadRequest(fmt.Sprintf("预警阈值最多 %d 个", MaxAlertCount))
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func parsePeriod(s string) (int16, error) {
	v, ok := keyquota.ParsePeriod(strings.TrimSpace(s))
	if !ok {
		return 0, httpx.BadRequest("quota_period 只能是 none、day、week、month")
	}
	return v, nil
}

// budgetReq 是创建请求里的字段（都可省略）。
type budgetReq struct {
	QuotaPeriod       *string `json:"quota_period"`
	PeriodLimitMicros *int64  `json:"period_limit_micros"`
	RPMLimit          *int32  `json:"rpm_limit"`
	TPMLimit          *int32  `json:"tpm_limit"`
	AlertThresholdPPM []int32 `json:"alert_thresholds_ppm"`
}

func (r budgetReq) spec() (Budget, error) {
	b := Budget{PeriodLimit: r.PeriodLimitMicros, RPMLimit: r.RPMLimit, TPMLimit: r.TPMLimit, AlertThresholds: r.AlertThresholdPPM}
	if r.QuotaPeriod != nil {
		p, err := parsePeriod(*r.QuotaPeriod)
		if err != nil {
			return b, err
		}
		b.QuotaPeriod = p
	}
	return b, validBudget(&b)
}

// budgetPatch 是 PATCH 的字段：*Set 为真表示出现在请求里（null = 清空）。
type budgetPatch struct {
	PeriodSet    bool
	Period       int16
	LimitSet     bool
	Limit        *int64
	RPMSet       bool
	RPM          *int32
	TPMSet       bool
	TPM          *int32
	ThresholdSet bool
	Thresholds   []int32
}

// field 解析一个 PATCH 字段；不是本组字段返回 false。
func (p *budgetPatch) field(k string, v json.RawMessage) (bool, error) {
	null := strings.TrimSpace(string(v)) == "null"
	switch k {
	case "quota_period":
		p.PeriodSet = true
		if null {
			p.Period = keyquota.PeriodNone
			return true, nil
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return true, httpx.BadRequest("quota_period 只能是 none、day、week、month")
		}
		var err error
		p.Period, err = parsePeriod(s)
		return true, err
	case "period_limit_micros":
		p.LimitSet = true
		if !null {
			var n int64
			if err := json.Unmarshal(v, &n); err != nil {
				return true, httpx.BadRequest("period_limit_micros 必须是整数微元或 null")
			}
			p.Limit = &n
		}
		return true, nil
	case "rpm_limit", "tpm_limit":
		var dst **int32
		if k == "rpm_limit" {
			p.RPMSet, dst = true, &p.RPM
		} else {
			p.TPMSet, dst = true, &p.TPM
		}
		if !null {
			var n int32
			if err := json.Unmarshal(v, &n); err != nil {
				return true, httpx.BadRequest(k + " 必须是整数或 null")
			}
			*dst = &n
		}
		return true, nil
	case "alert_thresholds_ppm":
		p.ThresholdSet = true
		if null {
			p.Thresholds = []int32{}
			return true, nil
		}
		if err := json.Unmarshal(v, &p.Thresholds); err != nil {
			return true, httpx.BadRequest("alert_thresholds_ppm 必须是整数数组")
		}
		if p.Thresholds == nil {
			p.Thresholds = []int32{}
		}
		return true, nil
	}
	return false, nil
}

// apply 把 PATCH 叠加到现值并校验。只改周期为 none 时一并清掉每周期额度。
func (p budgetPatch) apply(b *Budget) error {
	if !(p.PeriodSet || p.LimitSet || p.RPMSet || p.TPMSet || p.ThresholdSet) {
		return nil
	}
	if p.PeriodSet {
		b.QuotaPeriod = p.Period
		if p.Period == keyquota.PeriodNone && !p.LimitSet {
			b.PeriodLimit = nil
		}
	}
	if p.LimitSet {
		b.PeriodLimit = p.Limit
	}
	if p.RPMSet {
		b.RPMLimit = p.RPM
	}
	if p.TPMSet {
		b.TPMLimit = p.TPM
	}
	if p.ThresholdSet {
		b.AlertThresholds = p.Thresholds
	}
	return validBudget(b)
}

// PeriodUsageDTO 是 Key 列表的「周期用量」（进度条与重置时间）。
type PeriodUsageDTO struct {
	UsedMicros  int64     `json:"used_micros"`
	LimitMicros *int64    `json:"limit_micros"`
	PeriodStart time.Time `json:"period_start"`
	ResetAt     time.Time `json:"reset_at"` // 下次重置（北京时间零点），即周期终点
}

// budgetDTO 是 KeyDTO 的字段。
type budgetDTO struct {
	QuotaPeriod        string          `json:"quota_period"` // none / day / week / month
	PeriodLimitMicros  *int64          `json:"period_limit_micros"`
	RPMLimit           *int32          `json:"rpm_limit"`
	TPMLimit           *int32          `json:"tpm_limit"`
	AlertThresholdsPPM []int32         `json:"alert_thresholds_ppm"`
	PeriodUsage        *PeriodUsageDTO `json:"period_usage"` // 没设周期为 null
}

func toBudgetDTO(k *Key, u *keyquota.Usage) budgetDTO {
	th := k.AlertThresholds
	if th == nil {
		th = []int32{}
	}
	out := budgetDTO{QuotaPeriod: keyquota.PeriodCode(k.QuotaPeriod), PeriodLimitMicros: k.PeriodLimit, RPMLimit: k.RPMLimit,
		TPMLimit: k.TPMLimit, AlertThresholdsPPM: th}
	if k.QuotaPeriod != keyquota.PeriodNone && u != nil {
		out.PeriodUsage = &PeriodUsageDTO{UsedMicros: u.UsedMicros, LimitMicros: k.PeriodLimit, PeriodStart: u.Start, ResetAt: u.End}
	}
	return out
}

// periodBounds 返回只有起止、已用为 0 的周期用量（toDTO 先填，列表 / 详情再由 fillPeriodUsage 补已用）。
func periodBounds(k *Key, now time.Time) *keyquota.Usage {
	if k.QuotaPeriod == keyquota.PeriodNone {
		return nil
	}
	st, end := keyquota.PeriodBounds(k.QuotaPeriod, now)
	return &keyquota.Usage{Period: k.QuotaPeriod, Start: st, End: end, LimitMicros: k.PeriodLimit}
}

// fillPeriodUsage 一次查出这些 Key 本周期的已用费用，填进 DTO。
func (s *service) fillPeriodUsage(ctx context.Context, dtos []*KeyDTO, keys []*Key) error {
	var need []int64
	for _, k := range keys {
		if k.QuotaPeriod != keyquota.PeriodNone {
			need = append(need, k.ID)
		}
	}
	if len(need) == 0 {
		return nil
	}
	m, err := keyquota.PeriodUsageMany(ctx, s.d.DB, need, s.now())
	if err != nil {
		return err
	}
	for i, k := range keys {
		if u, ok := m[k.ID]; ok && dtos[i].PeriodUsage != nil {
			dtos[i].PeriodUsage.UsedMicros = u.UsedMicros
		}
	}
	return nil
}
