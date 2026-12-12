package procurement

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 结构化质量扣款规则（方案第 8 节、13 节《平台采购协议》「回验不达标扣款」「故障 4h / 24h / 72h」；照词元所协议要点，不自创平台保障承诺）。
//
// 规则写在采购单 quality_rules（起草时缺省取系统设置 po_quality_defaults，随审批、签署成为合同条款），扣款金额全部按「采购成本 × 比例」算，
// 不另设固定罚金：
//
//	可用性不达标 availability：认定时段实测可用率低于 target_ppm 时，每低 step_ppm（1 个百分点）扣该时段采购成本的 deduct_ppm_per_step（5%），
//	                            最多 cap_ppm（30%）。实测值由运营填写并附证据（平台监控截图、探活记录）。
//	故障响应超时 response：故障发生后 respond_hours（4h）未响应、plan_hours（24h）未给方案、fix_hours（72h）未修复，各档分别扣
//	                        故障前 window_days（30 天）采购成本的 respond_ppm / plan_ppm / fix_ppm（1% / 2% / 5%），可叠加。
//	                        生效的故障超时扣款 90 天内满两次，采购单标「建议发起终止」。
//	掉包 / 降级 substitution：认定时段（上一次身份验真通过 → 认定掉包的验真结束）的采购成本全额扣回（clawback），另可约定 penalty_ppm 加罚
//	                        （默认 0）。验真 / 抽检认定时系统自动生成待复核扣款单；生效后标「建议发起终止」。
//	其他 other：合同另有约定的，运营填金额与依据。
//
// 「采购成本」= 时段内该采购单平台采购挂牌用量记录的 po_cost 之和（平台计量 × 采购价，与预付抵扣同一口径）。
// 金额一律向下取到分（对供应商有利的方向）。

// QualityRules 是 purchase_orders.quality_rules。
type QualityRules struct {
	Availability *AvailabilityRule `json:"availability,omitempty"`
	Response     *ResponseRule     `json:"response,omitempty"`
	Substitution *SubstitutionRule `json:"substitution,omitempty"`
}

// AvailabilityRule 是可用性不达标扣款规则。
type AvailabilityRule struct {
	TargetPPM        int64 `json:"target_ppm"`          // 目标可用率（99% = 990000）
	StepPPM          int64 `json:"step_ppm"`            // 每低多少算一档（1 个百分点 = 10000）
	DeductPPMPerStep int64 `json:"deduct_ppm_per_step"` // 每档扣时段采购成本的比例（5% = 50000）
	CapPPM           int64 `json:"cap_ppm"`             // 最多扣的比例（30% = 300000）
}

// ResponseRule 是故障响应超时扣款规则。
type ResponseRule struct {
	RespondHours int   `json:"respond_hours"`
	PlanHours    int   `json:"plan_hours"`
	FixHours     int   `json:"fix_hours"`
	RespondPPM   int64 `json:"respond_ppm"`
	PlanPPM      int64 `json:"plan_ppm"`
	FixPPM       int64 `json:"fix_ppm"`
	WindowDays   int   `json:"window_days"` // 计算基数：故障前多少天的采购成本
}

// SubstitutionRule 是掉包 / 降级扣款规则。
type SubstitutionRule struct {
	Clawback   bool  `json:"clawback"`    // 认定时段采购成本全额扣回（固定为 true，照方案第 8 节）
	PenaltyPPM int64 `json:"penalty_ppm"` // 另加罚的比例（默认 0）
}

// DefaultQualityRules 是系统设置缺失时的兜底默认值（与迁移里 po_quality_defaults 一致）。
func DefaultQualityRules() QualityRules {
	return QualityRules{
		Availability: &AvailabilityRule{TargetPPM: 990_000, StepPPM: 10_000, DeductPPMPerStep: 50_000, CapPPM: 300_000},
		Response:     &ResponseRule{RespondHours: 4, PlanHours: 24, FixHours: 72, RespondPPM: 10_000, PlanPPM: 20_000, FixPPM: 50_000, WindowDays: 30},
		Substitution: &SubstitutionRule{Clawback: true},
	}
}

func loadDefaultRules(ctx context.Context, st *settings.Store) QualityRules {
	r := DefaultQualityRules()
	if st == nil {
		return r
	}
	var x QualityRules
	if err := st.Get(ctx, "po_quality_defaults", &x); err == nil && x.validate() == nil {
		if x.Availability != nil {
			r.Availability = x.Availability
		}
		if x.Response != nil {
			r.Response = x.Response
		}
		if x.Substitution != nil {
			r.Substitution = x.Substitution
		}
	}
	return r
}

func ppmOK(v int64) bool { return v >= 0 && v <= 1_000_000 }

func (r *QualityRules) validate() error {
	if a := r.Availability; a != nil {
		if a.TargetPPM <= 0 || a.TargetPPM > 1_000_000 || a.StepPPM <= 0 || a.StepPPM > 1_000_000 || !ppmOK(a.DeductPPMPerStep) || !ppmOK(a.CapPPM) {
			return httpx.BadRequest("quality_rules.availability：target_ppm、step_ppm 取 1～1,000,000，deduct_ppm_per_step、cap_ppm 取 0～1,000,000")
		}
	}
	if x := r.Response; x != nil {
		if x.RespondHours <= 0 || x.PlanHours < x.RespondHours || x.FixHours < x.PlanHours || x.FixHours > 24*90 ||
			!ppmOK(x.RespondPPM) || !ppmOK(x.PlanPPM) || !ppmOK(x.FixPPM) || x.RespondPPM+x.PlanPPM+x.FixPPM > 1_000_000 ||
			x.WindowDays <= 0 || x.WindowDays > 365 {
			return httpx.BadRequest("quality_rules.response：时限须 响应 ≤ 方案 ≤ 修复（小时，最多 90 天），三档比例合计不超过 100%，window_days 取 1～365")
		}
	}
	if x := r.Substitution; x != nil {
		if !x.Clawback {
			return httpx.BadRequest("quality_rules.substitution.clawback 固定为 true（认定时段采购成本全额扣回，方案第 8 节）")
		}
		if !ppmOK(x.PenaltyPPM) {
			return httpx.BadRequest("quality_rules.substitution.penalty_ppm 取 0～1,000,000")
		}
	}
	return nil
}

// parseRules 解析请求里的质量扣款规则；为空时取系统默认。三项缺哪项补默认（合同里三项都要有）。
func parseRules(ctx context.Context, st *settings.Store, raw json.RawMessage) (QualityRules, error) {
	def := loadDefaultRules(ctx, st)
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return def, nil
	}
	var r QualityRules
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, httpx.BadRequest("quality_rules 字段不符：" + err.Error())
	}
	if r.Availability == nil {
		r.Availability = def.Availability
	}
	if r.Response == nil {
		r.Response = def.Response
	}
	if r.Substitution == nil {
		r.Substitution = def.Substitution
	}
	return r, r.validate()
}

func rulesOf(p *PO) QualityRules {
	r := DefaultQualityRules()
	if len(p.QualityRules) > 2 {
		var x QualityRules
		if json.Unmarshal(p.QualityRules, &x) == nil {
			if x.Availability != nil {
				r.Availability = x.Availability
			}
			if x.Response != nil {
				r.Response = x.Response
			}
			if x.Substitution != nil {
				r.Substitution = x.Substitution
			}
		}
	}
	return r
}

// periodCost 是采购单 [from, to) 内平台采购挂牌用量记录的采购成本之和（按 request_time，走 usage_records 分区裁剪与 po_item_id 索引）。
func periodCost(ctx context.Context, q db.Querier, poID int64, from, to time.Time) (cost, records int64, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE(sum(u.po_cost), 0), count(*) FROM usage_records u
		WHERE u.po_item_id IN (SELECT id FROM purchase_order_items WHERE po_id = $1) AND u.po_cost IS NOT NULL
		  AND u.request_time >= $2 AND u.request_time < $3`, poID, from, to).Scan(&cost, &records)
	return
}

// DeductionInputs 是发起扣款时运营填的实测值。
type DeductionInputs struct {
	MeasuredPPM *int64     `json:"measured_availability_ppm,omitempty"` // availability：认定时段实测可用率
	IncidentAt  *time.Time `json:"incident_at,omitempty"`               // response：故障发生（通知供应商）时刻
	RespondedAt *time.Time `json:"responded_at,omitempty"`              // response：供应商响应时刻（没有填 = 至今未响应）
	PlanAt      *time.Time `json:"plan_at,omitempty"`                   // response：给出方案时刻
	FixedAt     *time.Time `json:"fixed_at,omitempty"`                  // response：修复时刻
}

// Calc 是一次扣款计算（写进 po_deductions.basis，前端预览同一结构）。
type Calc struct {
	Rule        enum.PODeductionRule `json:"rule"`
	PeriodFrom  time.Time            `json:"period_from"`
	PeriodTo    time.Time            `json:"period_to"`
	BaseCost    int64                `json:"base_cost_micros"`   // 计算基数：时段采购成本
	BaseRecords int64                `json:"base_records"`       // 基数里的用量记录条数
	RatioPPM    int64                `json:"ratio_ppm"`          // 扣款比例（掉包为 1,000,000 + 加罚）
	Amount      int64                `json:"calc_amount_micros"` // = 基数 × 比例，向下取到分
	Inputs      DeductionInputs      `json:"inputs"`
	Rules       any                  `json:"rule_params"`
	Steps       *int64               `json:"availability_steps,omitempty"`
	Breached    []string             `json:"response_breached,omitempty"` // respond / plan / fix
	Explain     string               `json:"explain"`
}

func floorFen(v int64) int64 {
	if v <= 0 {
		return 0
	}
	return v - v%int64(money.MicrosPerFen)
}

func mulPPMFloor(v, ppm int64) int64 {
	if v <= 0 || ppm <= 0 {
		return 0
	}
	// v ≤ 1e15 量级（千万元）、ppm ≤ 2e6：用 128 位安全的 money.MulPPM 再向下取分
	m, err := money.MulPPM(money.Micros(v), money.PPM(ppm))
	if err != nil {
		return 0
	}
	return floorFen(int64(m))
}

// calcDeduction 按采购单的质量规则算扣款（rule 为 other 时金额由调用方给，这里只取时段成本作参考）。
func calcDeduction(ctx context.Context, q db.Querier, p *PO, rule int16, from, to time.Time, in DeductionInputs, now time.Time) (Calc, error) {
	rs := rulesOf(p)
	c := Calc{Rule: enum.PODeductionRule(rule), Inputs: in}
	switch rule {
	case enum.PODedAvailability:
		a := rs.Availability
		c.Rules = a
		if in.MeasuredPPM == nil || *in.MeasuredPPM < 0 || *in.MeasuredPPM > 1_000_000 {
			return c, httpx.BadRequest("可用性扣款要填 inputs.measured_availability_ppm（0～1,000,000）")
		}
		if !to.After(from) {
			return c, httpx.BadRequest("认定时段 period_to 要晚于 period_from")
		}
		c.PeriodFrom, c.PeriodTo = from, to
		if *in.MeasuredPPM >= a.TargetPPM {
			return c, httpx.BadRequest(fmt.Sprintf("实测可用率 %.4f%% 不低于合同目标 %.4f%%，不扣款", float64(*in.MeasuredPPM)/1e4, float64(a.TargetPPM)/1e4))
		}
		gap := a.TargetPPM - *in.MeasuredPPM
		steps := (gap + a.StepPPM - 1) / a.StepPPM
		c.Steps = &steps
		c.RatioPPM = min(steps*a.DeductPPMPerStep, a.CapPPM)
		c.Explain = fmt.Sprintf("实测 %.4f%% 低于目标 %.4f%% 共 %d 档 × %.2f%%（上限 %.2f%%）= %.2f%% × 时段采购成本",
			float64(*in.MeasuredPPM)/1e4, float64(a.TargetPPM)/1e4, steps, float64(a.DeductPPMPerStep)/1e4, float64(a.CapPPM)/1e4, float64(c.RatioPPM)/1e4)
	case enum.PODedResponse:
		x := rs.Response
		c.Rules = x
		if in.IncidentAt == nil {
			return c, httpx.BadRequest("故障超时扣款要填 inputs.incident_at（故障发生 / 通知供应商的时刻）")
		}
		inc := *in.IncidentAt
		if inc.After(now) {
			return c, httpx.BadRequest("incident_at 不能晚于现在")
		}
		late := func(at *time.Time, hours int) bool {
			limit := inc.Add(time.Duration(hours) * time.Hour)
			if at == nil {
				return now.After(limit)
			}
			return at.After(limit)
		}
		if late(in.RespondedAt, x.RespondHours) {
			c.Breached, c.RatioPPM = append(c.Breached, "respond"), c.RatioPPM+x.RespondPPM
		}
		if late(in.PlanAt, x.PlanHours) {
			c.Breached, c.RatioPPM = append(c.Breached, "plan"), c.RatioPPM+x.PlanPPM
		}
		if late(in.FixedAt, x.FixHours) {
			c.Breached, c.RatioPPM = append(c.Breached, "fix"), c.RatioPPM+x.FixPPM
		}
		if len(c.Breached) == 0 {
			return c, httpx.BadRequest(fmt.Sprintf("响应、方案、修复都在合同时限内（%dh / %dh / %dh），不扣款", x.RespondHours, x.PlanHours, x.FixHours))
		}
		c.PeriodFrom, c.PeriodTo = inc.Add(-time.Duration(x.WindowDays)*24*time.Hour), inc
		c.Explain = fmt.Sprintf("超时档位 %v，合计 %.2f%% × 故障前 %d 天采购成本", c.Breached, float64(c.RatioPPM)/1e4, x.WindowDays)
	case enum.PODedSubstitution:
		x := rs.Substitution
		c.Rules = x
		if !to.After(from) {
			return c, httpx.BadRequest("认定时段 period_to 要晚于 period_from")
		}
		c.PeriodFrom, c.PeriodTo = from, to
		c.RatioPPM = 1_000_000 + x.PenaltyPPM
		c.Explain = fmt.Sprintf("认定时段采购成本全额扣回%s", map[bool]string{true: fmt.Sprintf("，另加罚 %.2f%%", float64(x.PenaltyPPM)/1e4), false: ""}[x.PenaltyPPM > 0])
	case enum.PODedOther:
		if !to.After(from) {
			return c, httpx.BadRequest("period_to 要晚于 period_from")
		}
		c.PeriodFrom, c.PeriodTo = from, to
		c.Explain = "合同其他约定，金额由运营填写并附依据"
	default:
		return c, httpx.BadRequest("rule 取 availability、response、substitution、other")
	}
	var err error
	c.BaseCost, c.BaseRecords, err = periodCost(ctx, q, p.ID, c.PeriodFrom, c.PeriodTo)
	if err != nil {
		return c, err
	}
	if rule != enum.PODedOther {
		c.Amount = mulPPMFloor(c.BaseCost, c.RatioPPM)
	}
	return c, nil
}
