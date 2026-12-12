package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
)

// ModelDTO 是管理端模型目录的一行（「模型目录」）。
type ModelDTO struct {
	ModelCode                    string             `json:"model_code"`
	Aliases                      []string           `json:"aliases"`
	DisplayName                  string             `json:"display_name"`
	Vendor                       string             `json:"vendor"`
	Origin                       enum.Origin        `json:"origin"`
	FilingNo                     *string            `json:"filing_no"`
	RefPriceInMicrosPerM         int64              `json:"ref_price_in_micros_per_m"`
	RefPriceOutMicrosPerM        int64              `json:"ref_price_out_micros_per_m"`
	RefPriceCacheReadMicrosPerM  int64              `json:"ref_price_cache_read_micros_per_m"`
	RefPriceCacheWriteMicrosPerM int64              `json:"ref_price_cache_write_micros_per_m"`
	RefCurrency                  string             `json:"ref_currency"`
	RefFxRate                    *string            `json:"ref_fx_rate"`
	RefSource                    *string            `json:"ref_source"` // 对外来源（短标签）
	RefNote                      *string            `json:"ref_note"`   // 内部备注（仅管理端）
	RefDate                      *string            `json:"ref_date"`
	GuidePriceInMicrosPerM       int64              `json:"guide_price_in_micros_per_m"`
	GuidePriceOutMicrosPerM      int64              `json:"guide_price_out_micros_per_m"`
	GuidePriceIsDefault          bool               `json:"guide_price_is_default"` // 未单独设置，等于参考价
	CapRatioPPM                  int64              `json:"cap_ratio_ppm"`
	FloorRatioPPM                int64              `json:"floor_ratio_ppm"`
	PriceCapInMicrosPerM         int64              `json:"price_cap_in_micros_per_m"`
	PriceCapOutMicrosPerM        int64              `json:"price_cap_out_micros_per_m"`
	PriceFloorInMicrosPerM       int64              `json:"price_floor_in_micros_per_m"`
	PriceFloorOutMicrosPerM      int64              `json:"price_floor_out_micros_per_m"`
	ContextLength                *int32             `json:"context_length"`
	MaxOutputTokens              *int32             `json:"max_output_tokens"`
	Capabilities                 map[string]bool    `json:"capabilities"`
	CountMethod                  enum.CountMethod   `json:"count_method"`
	Tokenizer                    *string            `json:"tokenizer"`
	MeterRebill                  bool               `json:"meter_rebill"`
	LowBalanceThresholdMicros    int64              `json:"low_balance_threshold_micros"`
	BaselineVersion              *string            `json:"baseline_version"`
	Listable                     bool               `json:"listable"` // 启用且已登记基线，才能上架
	Status                       enum.CatalogStatus `json:"status"`
	Kind                         enum.ModelKind     `json:"kind"`     // chat / embedding / rerank
	Featured                     bool               `json:"featured"` // 实时价格页精选
	// 成本基准价（微美元 / 百万 token，未填为 null）、来源与日期
	CostBasisUSDInMicros         *int64    `json:"cost_basis_usd_in_micros"`
	CostBasisUSDOutMicros        *int64    `json:"cost_basis_usd_out_micros"`
	CostBasisUSDCacheReadMicros  *int64    `json:"cost_basis_usd_cache_read_micros"`
	CostBasisUSDCacheWriteMicros *int64    `json:"cost_basis_usd_cache_write_micros"`
	CostBasisSource              *string   `json:"cost_basis_source"`
	CostBasisDate                *string   `json:"cost_basis_date"`
	ListedCount                  int64     `json:"listed_count"`
	CreatedAt                    time.Time `json:"created_at"`
	UpdatedAt                    time.Time `json:"updated_at"`
}

// ToDTO 把目录行转成对外结构（listed 为在售挂牌数）。
func ToDTO(m *Model, listed int64) ModelDTO {
	gi, go_ := m.EffectiveGuide()
	l, _ := m.PriceLimits()
	var refDate, basisDate *string
	if m.RefDate != nil {
		s := m.RefDate.Format(time.DateOnly)
		refDate = &s
	}
	if m.CostBasisDate != nil {
		s := m.CostBasisDate.Format(time.DateOnly)
		basisDate = &s
	}
	return ModelDTO{
		CostBasisUSDInMicros: m.CostBasisUSDIn, CostBasisUSDOutMicros: m.CostBasisUSDOut,
		CostBasisUSDCacheReadMicros: m.CostBasisUSDCacheRead, CostBasisUSDCacheWriteMicros: m.CostBasisUSDCacheWrite,
		CostBasisSource: m.CostBasisSource, CostBasisDate: basisDate,
		ModelCode: m.Code, Aliases: m.Aliases, DisplayName: m.DisplayName, Vendor: m.Vendor, Origin: enum.Origin(m.Origin),
		FilingNo:             m.FilingNo,
		RefPriceInMicrosPerM: int64(m.RefPriceIn), RefPriceOutMicrosPerM: int64(m.RefPriceOut),
		RefPriceCacheReadMicrosPerM: int64(m.RefPriceCacheRead), RefPriceCacheWriteMicrosPerM: int64(m.RefPriceCacheWrite),
		RefCurrency: m.RefCurrency, RefFxRate: trimFx(m.RefFxRate), RefSource: m.RefSource, RefNote: m.RefNote, RefDate: refDate,
		GuidePriceInMicrosPerM: int64(gi), GuidePriceOutMicrosPerM: int64(go_),
		GuidePriceIsDefault: m.GuidePriceIn == nil && m.GuidePriceOut == nil,
		CapRatioPPM:         int64(m.CapRatioPPM), FloorRatioPPM: int64(m.FloorRatioPPM),
		PriceCapInMicrosPerM: int64(l.CapIn), PriceCapOutMicrosPerM: int64(l.CapOut),
		PriceFloorInMicrosPerM: int64(l.FloorIn), PriceFloorOutMicrosPerM: int64(l.FloorOut),
		ContextLength: m.ContextLength, MaxOutputTokens: m.MaxOutputTokens, Capabilities: m.Capabilities,
		CountMethod: enum.CountMethod(m.CountMethod), Tokenizer: m.Tokenizer, MeterRebill: m.MeterRebill,
		LowBalanceThresholdMicros: int64(m.LowBalanceThreshold), BaselineVersion: m.BaselineVersion,
		Listable: m.Status == enum.CatalogEnabled && ((m.BaselineVersion != nil && *m.BaselineVersion != "") || KindOf(m) == enum.ModelChat),
		Status:   enum.CatalogStatus(m.Status), Kind: enum.ModelKind(KindOf(m)), Featured: m.Featured, ListedCount: listed, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

// trimFx 把 NUMERIC(12,6) 的 "7.200000" 显示成 "7.2"。
func trimFx(s *string) *string {
	if s == nil {
		return nil
	}
	v := *s
	if strings.Contains(v, ".") {
		v = strings.TrimRight(strings.TrimRight(v, "0"), ".")
	}
	return &v
}

// modelPatch 是 POST / PATCH /api/admin/models 的请求体。POST 时 model_code 等必填项必须出现；PATCH 时 model_code 不可改。
type modelPatch struct {
	ModelCode          opt[string]             `json:"model_code"`
	Aliases            opt[[]string]           `json:"aliases"`
	DisplayName        opt[string]             `json:"display_name"`
	Vendor             opt[string]             `json:"vendor"`
	Origin             opt[enum.Origin]        `json:"origin"`
	FilingNo           opt[string]             `json:"filing_no"`
	RefPriceIn         opt[int64]              `json:"ref_price_in_micros_per_m"`
	RefPriceOut        opt[int64]              `json:"ref_price_out_micros_per_m"`
	RefPriceCacheRead  opt[int64]              `json:"ref_price_cache_read_micros_per_m"`
	RefPriceCacheWrite opt[int64]              `json:"ref_price_cache_write_micros_per_m"`
	RefCurrency        opt[string]             `json:"ref_currency"`
	RefFxRate          opt[json.Number]        `json:"ref_fx_rate"`
	RefSource          opt[string]             `json:"ref_source"`
	RefNote            opt[string]             `json:"ref_note"`
	RefDate            opt[string]             `json:"ref_date"`
	GuidePriceIn       opt[int64]              `json:"guide_price_in_micros_per_m"`
	GuidePriceOut      opt[int64]              `json:"guide_price_out_micros_per_m"`
	CapRatioPPM        opt[int64]              `json:"cap_ratio_ppm"`
	FloorRatioPPM      opt[int64]              `json:"floor_ratio_ppm"`
	ContextLength      opt[int32]              `json:"context_length"`
	MaxOutputTokens    opt[int32]              `json:"max_output_tokens"`
	Capabilities       opt[map[string]bool]    `json:"capabilities"`
	CountMethod        opt[enum.CountMethod]   `json:"count_method"`
	Tokenizer          opt[string]             `json:"tokenizer"`
	MeterRebill        opt[bool]               `json:"meter_rebill"`
	BaselineVersion    opt[string]             `json:"baseline_version"`
	Status             opt[enum.CatalogStatus] `json:"status"`
	Kind               opt[enum.ModelKind]     `json:"kind"`     // chat / embedding / rerank；有未下架挂牌时不可改
	Featured           opt[bool]               `json:"featured"` // 实时价格页精选
	// 成本基准价（微美元 / 百万 token；null 清空）、来源与日期
	CostBasisUSDIn         opt[int64]  `json:"cost_basis_usd_in_micros"`
	CostBasisUSDOut        opt[int64]  `json:"cost_basis_usd_out_micros"`
	CostBasisUSDCacheRead  opt[int64]  `json:"cost_basis_usd_cache_read_micros"`
	CostBasisUSDCacheWrite opt[int64]  `json:"cost_basis_usd_cache_write_micros"`
	CostBasisSource        opt[string] `json:"cost_basis_source"`
	CostBasisDate          opt[string] `json:"cost_basis_date"`
	Reason                 opt[string] `json:"reason"` // 变更说明，只进审计
}

func bad(format string, a ...any) *httpx.Error { return httpx.BadRequest(fmt.Sprintf(format, a...)) }

// modelFieldLabel 是模型字段在报错里的中文名（提示面向管理员，不出现接口字段名）。
var modelFieldLabel = map[string]string{
	"display_name": "展示名", "vendor": "厂商", "origin": "产地", "ref_currency": "标价币种", "count_method": "计数方法",
	"ref_price_in_micros_per_m": "官方输入价", "ref_price_out_micros_per_m": "官方输出价",
	"ref_price_cache_read_micros_per_m": "官方缓存读取价", "ref_price_cache_write_micros_per_m": "官方缓存写入价",
	"ref_price_in": "官方输入价", "ref_price_out": "官方输出价", "ref_price_cache_read": "官方缓存读取价", "ref_price_cache_write": "官方缓存写入价",
}

func fieldLabel(name string) string {
	if l, ok := modelFieldLabel[name]; ok {
		return l
	}
	return "该项"
}

// apply 把请求体合并到 m 上（m 为新建时的默认值或当前行）。只做类型层面的转换，业务校验在 validate。
func (p *modelPatch) apply(m *Model, creating bool) error {
	if p.ModelCode.Set && !creating {
		if p.ModelCode.Null || p.ModelCode.V != m.Code {
			return httpx.BadRequest("统一模型名不可修改")
		}
	}
	if creating {
		if !p.ModelCode.Set || p.ModelCode.Null {
			return httpx.BadRequest("请填写统一模型名")
		}
		m.Code = strings.TrimSpace(p.ModelCode.V)
	}
	setStr := func(o opt[string], dst *string, name string) error {
		if !o.Set {
			return nil
		}
		if o.Null {
			return bad("%s不能为空", fieldLabel(name))
		}
		*dst = strings.TrimSpace(o.V)
		return nil
	}
	setPrice := func(o opt[int64], dst *money.UnitPrice, name string) error {
		if !o.Set {
			return nil
		}
		if o.Null {
			return bad("%s不能为空", fieldLabel(name))
		}
		*dst = money.UnitPrice(o.V)
		return nil
	}
	nullableStr := func(o opt[string], cur *string) *string {
		v := o.ptr(cur)
		if v != nil {
			s := strings.TrimSpace(*v)
			if s == "" {
				return nil
			}
			v = &s
		}
		return v
	}
	if err := setStr(p.DisplayName, &m.DisplayName, "display_name"); err != nil {
		return err
	}
	if err := setStr(p.Vendor, &m.Vendor, "vendor"); err != nil {
		return err
	}
	if err := setStr(p.RefCurrency, &m.RefCurrency, "ref_currency"); err != nil {
		return err
	}
	if p.Aliases.Set {
		m.Aliases = []string{}
		if !p.Aliases.Null {
			for _, a := range p.Aliases.V {
				m.Aliases = append(m.Aliases, strings.TrimSpace(a))
			}
		}
	}
	if p.Origin.Set {
		if p.Origin.Null {
			return httpx.BadRequest("产地不能为空")
		}
		m.Origin = int16(p.Origin.V)
	}
	m.FilingNo = nullableStr(p.FilingNo, m.FilingNo)
	for _, x := range []struct {
		o    opt[int64]
		dst  *money.UnitPrice
		name string
	}{
		{p.RefPriceIn, &m.RefPriceIn, "ref_price_in_micros_per_m"}, {p.RefPriceOut, &m.RefPriceOut, "ref_price_out_micros_per_m"},
		{p.RefPriceCacheRead, &m.RefPriceCacheRead, "ref_price_cache_read_micros_per_m"},
		{p.RefPriceCacheWrite, &m.RefPriceCacheWrite, "ref_price_cache_write_micros_per_m"},
	} {
		if err := setPrice(x.o, x.dst, x.name); err != nil {
			return err
		}
	}
	if p.RefFxRate.Set {
		if p.RefFxRate.Null {
			m.RefFxRate = nil
		} else {
			s := p.RefFxRate.V.String()
			m.RefFxRate = &s
		}
	}
	m.RefSource = nullableStr(p.RefSource, m.RefSource)
	m.RefNote = nullableStr(p.RefNote, m.RefNote)
	if p.RefDate.Set {
		if p.RefDate.Null || strings.TrimSpace(p.RefDate.V) == "" {
			m.RefDate = nil
		} else {
			d, err := time.Parse(time.DateOnly, strings.TrimSpace(p.RefDate.V))
			if err != nil {
				return httpx.BadRequest("采集日期格式不正确")
			}
			m.RefDate = &d
		}
	}
	if p.GuidePriceIn.Set {
		m.GuidePriceIn = nil
		if !p.GuidePriceIn.Null {
			v := money.UnitPrice(p.GuidePriceIn.V)
			m.GuidePriceIn = &v
		}
	}
	if p.GuidePriceOut.Set {
		m.GuidePriceOut = nil
		if !p.GuidePriceOut.Null {
			v := money.UnitPrice(p.GuidePriceOut.V)
			m.GuidePriceOut = &v
		}
	}
	if p.CapRatioPPM.Set {
		if p.CapRatioPPM.Null {
			return httpx.BadRequest("限价上限比例不能为空")
		}
		m.CapRatioPPM = money.PPM(p.CapRatioPPM.V)
	}
	if p.FloorRatioPPM.Set {
		if p.FloorRatioPPM.Null {
			return httpx.BadRequest("限价下限比例不能为空")
		}
		m.FloorRatioPPM = money.PPM(p.FloorRatioPPM.V)
	}
	m.ContextLength = p.ContextLength.ptr(m.ContextLength)
	m.MaxOutputTokens = p.MaxOutputTokens.ptr(m.MaxOutputTokens)
	if p.Capabilities.Set {
		m.Capabilities = map[string]bool{}
		if !p.Capabilities.Null {
			for k, v := range p.Capabilities.V {
				m.Capabilities[k] = v
			}
		}
	}
	if p.CountMethod.Set {
		if p.CountMethod.Null {
			return httpx.BadRequest("计数方法不能为空")
		}
		m.CountMethod = int16(p.CountMethod.V)
	}
	m.Tokenizer = nullableStr(p.Tokenizer, m.Tokenizer)
	if p.MeterRebill.Set {
		if p.MeterRebill.Null {
			return httpx.BadRequest("「按平台计数计费」不能为空")
		}
		m.MeterRebill = p.MeterRebill.V
	}
	if p.Featured.Set {
		if p.Featured.Null {
			return httpx.BadRequest("「实时价格页精选」不能为空")
		}
		m.Featured = p.Featured.V
	}
	if p.BaselineVersion.Set {
		if creating && !p.BaselineVersion.Null {
			return httpx.BadRequest("新建模型时不能指定验真基线，请先登记验真基线后再选用")
		}
		m.BaselineVersion = nullableStr(p.BaselineVersion, m.BaselineVersion)
	}
	if p.Status.Set {
		if p.Status.Null {
			return httpx.BadRequest("状态不能为空")
		}
		m.Status = int16(p.Status.V)
	}
	if p.Kind.Set {
		if p.Kind.Null {
			return httpx.BadRequest("模型类型不能为空")
		}
		m.Kind = int16(p.Kind.V)
	}
	m.CostBasisUSDIn = p.CostBasisUSDIn.ptr(m.CostBasisUSDIn)
	m.CostBasisUSDOut = p.CostBasisUSDOut.ptr(m.CostBasisUSDOut)
	m.CostBasisUSDCacheRead = p.CostBasisUSDCacheRead.ptr(m.CostBasisUSDCacheRead)
	m.CostBasisUSDCacheWrite = p.CostBasisUSDCacheWrite.ptr(m.CostBasisUSDCacheWrite)
	m.CostBasisSource = nullableStr(p.CostBasisSource, m.CostBasisSource)
	if p.CostBasisDate.Set {
		if p.CostBasisDate.Null || strings.TrimSpace(p.CostBasisDate.V) == "" {
			m.CostBasisDate = nil
		} else {
			d, err := time.Parse(time.DateOnly, strings.TrimSpace(p.CostBasisDate.V))
			if err != nil {
				return httpx.BadRequest("成本基准价日期格式不正确（YYYY-MM-DD）")
			}
			m.CostBasisDate = &d
		}
	}
	return nil
}

// maxBasisMicros 是成本基准价的合理上限（10 万美元 / 百万 token），防止单位填错。
const maxBasisMicros = 100_000 * 1_000_000

// validateCostBasis 校验成本基准价：各项为非负整数（微美元 / 百万 token）；填了任一项时来源、日期必填。
func validateCostBasis(m *Model) error {
	set := false
	for _, v := range []*int64{m.CostBasisUSDIn, m.CostBasisUSDOut, m.CostBasisUSDCacheRead, m.CostBasisUSDCacheWrite} {
		if v == nil {
			continue
		}
		set = true
		if *v < 0 || *v > maxBasisMicros {
			return httpx.BadRequest("成本基准价超出允许范围（美元 / 百万 token，不能为负）")
		}
	}
	if !set {
		return nil
	}
	if m.CostBasisSource == nil || *m.CostBasisSource == "" {
		return httpx.BadRequest("填写了成本基准价时须填写基准价来源")
	}
	if len([]rune(*m.CostBasisSource)) > 200 {
		return httpx.BadRequest("基准价来源最长 200 字")
	}
	if m.CostBasisDate == nil {
		return httpx.BadRequest("填写了成本基准价时须填写基准价日期")
	}
	if m.CostBasisDate.After(time.Now().Add(24 * time.Hour)) {
		return httpx.BadRequest("基准价日期不能晚于今天")
	}
	return nil
}

// validate 是目录行的业务校验。
func validate(m *Model) error {
	switch {
	case !ValidModelCode(m.Code):
		return httpx.BadRequest("统一模型名只能包含小写字母、数字和 . _ -，以字母或数字开头，最长 64 个字符")
	case m.DisplayName == "" || len([]rune(m.DisplayName)) > 64:
		return httpx.BadRequest("展示名必填，最长 64 字")
	case m.Vendor == "" || len([]rune(m.Vendor)) > 32:
		return httpx.BadRequest("厂商必填，最长 32 字")
	case !enum.Origin(m.Origin).Valid():
		return httpx.BadRequest("产地不正确")
	case !enum.CountMethod(m.CountMethod).Valid():
		return httpx.BadRequest("计数方法不正确")
	case !enum.CatalogStatus(m.Status).Valid():
		return httpx.BadRequest("状态不正确")
	case m.Kind != 0 && !enum.ModelKind(m.Kind).Valid():
		return httpx.BadRequest("模型类型不正确")
	}
	if len(m.Aliases) > 32 {
		return httpx.BadRequest("别名最多 32 个")
	}
	seen := map[string]bool{}
	for _, a := range m.Aliases {
		if !validAlias(a) {
			return bad("别名 %q 不合法：只能包含小写字母、数字和 . _ : -，以字母或数字开头", a)
		}
		if a == m.Code {
			return bad("别名 %q 与模型名相同", a)
		}
		if seen[a] {
			return bad("别名 %q 重复", a)
		}
		seen[a] = true
	}
	if m.FilingNo != nil && len([]rune(*m.FilingNo)) > 64 {
		return httpx.BadRequest("备案号最长 64 字")
	}
	for _, p := range []struct {
		v    money.UnitPrice
		name string
	}{{m.RefPriceIn, "ref_price_in"}, {m.RefPriceOut, "ref_price_out"}, {m.RefPriceCacheRead, "ref_price_cache_read"}, {m.RefPriceCacheWrite, "ref_price_cache_write"}} {
		if p.v < 0 || int64(p.v) > maxUnitPrice {
			return bad("%s超出允许范围", fieldLabel(p.name))
		}
	}
	if m.RefPriceIn == 0 && m.RefPriceOut == 0 {
		return httpx.BadRequest("参考输入价、输出价不能都为 0（限价以参考价为基准）")
	}
	for _, g := range []*money.UnitPrice{m.GuidePriceIn, m.GuidePriceOut} {
		if g != nil && (*g < 0 || int64(*g) > maxUnitPrice) {
			return httpx.BadRequest("指导价超出允许范围")
		}
	}
	if !reCurrency.MatchString(m.RefCurrency) {
		return httpx.BadRequest("标价币种须为三位大写代码，如 CNY、USD")
	}
	if m.RefCurrency == "CNY" {
		if m.RefFxRate != nil {
			return httpx.BadRequest("人民币标价不需要填写折算汇率")
		}
	} else {
		// 境外模型的官方价以外币公布，按运营维护的汇率折成人民币后存
		if m.RefFxRate == nil {
			return httpx.BadRequest("外币标价须填写折算汇率")
		}
		if !reFx.MatchString(*m.RefFxRate) || strings.Trim(*m.RefFxRate, "0.") == "" {
			return httpx.BadRequest("折算汇率须为正数，最多 6 位整数、6 位小数")
		}
	}
	if m.RefSource != nil {
		if err := CheckRefLabel(*m.RefSource); err != nil {
			return err
		}
	}
	if m.RefNote != nil && len([]rune(*m.RefNote)) > 1000 {
		return httpx.BadRequest("参考价内部备注最长 1000 字")
	}
	if m.RefDate != nil && m.RefDate.After(time.Now().Add(24*time.Hour)) {
		return httpx.BadRequest("采集日期不能晚于今天")
	}
	switch {
	case m.CapRatioPPM <= 0 || m.CapRatioPPM > maxRatioPPM:
		return httpx.BadRequest("限价上限比例超出允许范围")
	case m.FloorRatioPPM < 0:
		return httpx.BadRequest("限价下限不能为负")
	case m.CapRatioPPM < m.FloorRatioPPM:
		return httpx.BadRequest("限价上限比例不能低于下限比例")
	}
	if m.ContextLength != nil && *m.ContextLength <= 0 {
		return httpx.BadRequest("上下文长度须大于 0")
	}
	if m.MaxOutputTokens != nil && *m.MaxOutputTokens <= 0 {
		return httpx.BadRequest("输出上限须大于 0")
	}
	if m.ContextLength != nil && m.MaxOutputTokens != nil && *m.MaxOutputTokens > *m.ContextLength {
		return httpx.BadRequest("输出上限不能大于上下文长度")
	}
	if len(m.Capabilities) > 32 {
		return httpx.BadRequest("能力声明最多 32 项")
	}
	for k := range m.Capabilities {
		if !reCapKey.MatchString(k) {
			return bad("能力声明 %q 不合法", k)
		}
	}
	if m.CountMethod == enum.CountTokenizer && (m.Tokenizer == nil || *m.Tokenizer == "") {
		return httpx.BadRequest("计数方法为分词器时须填写分词器")
	}
	if m.Tokenizer != nil && len(*m.Tokenizer) > 64 {
		return httpx.BadRequest("分词器名称最长 64 个字符")
	}
	return validateCostBasis(m)
}

type adminModels struct{ d *app.Deps }

func (h *adminModels) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var f ListFilter
	var err error
	if s := q.Get("status"); s != "" {
		if f.Status, err = enum.ParseCatalogStatus(s); err != nil {
			return httpx.BadRequest("状态不正确")
		}
	}
	if s := q.Get("origin"); s != "" {
		if f.Origin, err = enum.ParseOrigin(s); err != nil {
			return httpx.BadRequest("产地不正确")
		}
	}
	f.Vendor = strings.TrimSpace(q.Get("vendor"))
	f.Query = q.Get("q")
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	all, err := List(r.Context(), h.d.DB, f)
	if err != nil {
		return err
	}
	counts, err := listedCounts(r.Context(), h.d.DB)
	if err != nil {
		return err
	}
	items := []ModelDTO{}
	for i, m := range all {
		if i < page.Offset() || len(items) >= page.PageSize {
			continue
		}
		items = append(items, ToDTO(m, counts[m.Code]))
	}
	httpx.OK(w, httpx.NewList(items, int64(len(all)), page))
	return nil
}

func listedCounts(ctx context.Context, q db.Querier) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT model_code, count(*) FROM listings WHERE status = $1 GROUP BY model_code`, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var c string
		var n int64
		if err := rows.Scan(&c, &n); err != nil {
			return nil, err
		}
		out[c] = n
	}
	return out, rows.Err()
}

func (h *adminModels) create(w http.ResponseWriter, r *http.Request) error {
	var p modelPatch
	if err := httpx.ReadJSON(w, r, &p, 0); err != nil {
		return err
	}
	m := &Model{
		Aliases: []string{}, RefCurrency: "CNY", CapRatioPPM: money.PPMOne, FloorRatioPPM: 200_000,
		Capabilities: map[string]bool{}, Status: enum.CatalogEnabled,
	}
	for _, req := range []struct {
		set  bool
		name string
	}{
		{p.DisplayName.Set, "display_name"}, {p.Vendor.Set, "vendor"}, {p.Origin.Set, "origin"},
		{p.RefPriceIn.Set, "ref_price_in_micros_per_m"}, {p.RefPriceOut.Set, "ref_price_out_micros_per_m"},
		{p.CountMethod.Set, "count_method"},
	} {
		if !req.set {
			return bad("请填写%s", fieldLabel(req.name))
		}
	}
	if err := p.apply(m, true); err != nil {
		return err
	}
	// 缓存价缺省等于输入价（与挂牌价缺省规则一致）
	if !p.RefPriceCacheRead.Set {
		m.RefPriceCacheRead = m.RefPriceIn
	}
	if !p.RefPriceCacheWrite.Set {
		m.RefPriceCacheWrite = m.RefPriceIn
	}
	// 实测计量误差前一律不开改判；新建时显式要求打开也拒绝，先建再由运营逐个打开
	if p.MeterRebill.Set && p.MeterRebill.V {
		return httpx.BadRequest("新建模型须先完成计数校准，之后方可开启「按平台计数计费」")
	}
	m.MeterRebill = false
	if err := validate(m); err != nil {
		return err
	}
	th, err := money.Cost(money.Tokens{Out: LowBalanceOutputTokens}, money.Prices{Out: m.RefPriceOut})
	if err != nil {
		return err
	}
	m.LowBalanceThreshold = th
	var out *Model
	err = db.InTx(r.Context(), h.d.DB, func(tx pgx.Tx) error {
		if err := insertModel(r.Context(), tx, m); err != nil {
			return err
		}
		var e error
		out, e = Get(r.Context(), tx, m.Code)
		if e != nil {
			return e
		}
		if err := closeAdded(r.Context(), tx, nowOf(h.d)); err != nil {
			return err
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: "catalog.model_create", ObjectType: "model", ObjectID: m.Code,
			After: map[string]any{"model": ToDTO(out, 0), "reason": p.Reason.V}})
	})
	if err != nil {
		return mapModelErr(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, ToDTO(out, 0))
	return nil
}

func mapModelErr(err error) error {
	switch {
	case db.IsUniqueViolation(err, "models_catalog_pkey"):
		return httpx.Conflict("模型名已存在")
	case db.PgCode(err) == "23505":
		// 别名触发器：别名与其他模型名或别名冲突、模型名已被用作别名
		return httpx.Conflict("模型名或别名与已有模型冲突")
	case db.IsCheckViolation(err):
		return httpx.Wrap(httpx.CodeInvalidRequest, "字段取值不符合约束", err)
	}
	return err
}

func insertModel(ctx context.Context, q db.Querier, m *Model) error {
	caps, err := json.Marshal(m.Capabilities)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO models_catalog (model_code, aliases, display_name, vendor, origin, filing_no,
			ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, ref_currency, ref_fx_rate, ref_source, ref_date,
			guide_price_in, guide_price_out, cap_ratio_ppm, floor_ratio_ppm, context_length, max_output_tokens, capabilities,
			count_method, tokenizer, meter_rebill, low_balance_threshold, baseline_version, status, kind, featured,
			cost_basis_usd_in, cost_basis_usd_out, cost_basis_usd_cache_read, cost_basis_usd_cache_write, cost_basis_source, cost_basis_date, ref_note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::numeric,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,
			$30,$31,$32,$33,$34,$35,$36)`,
		m.Code, m.Aliases, m.DisplayName, m.Vendor, m.Origin, m.FilingNo,
		int64(m.RefPriceIn), int64(m.RefPriceOut), int64(m.RefPriceCacheRead), int64(m.RefPriceCacheWrite), m.RefCurrency, m.RefFxRate, m.RefSource, m.RefDate,
		priceArg(m.GuidePriceIn), priceArg(m.GuidePriceOut), int64(m.CapRatioPPM), int64(m.FloorRatioPPM), m.ContextLength, m.MaxOutputTokens, caps,
		m.CountMethod, m.Tokenizer, m.MeterRebill, int64(m.LowBalanceThreshold), m.BaselineVersion, m.Status, KindOf(m), m.Featured,
		m.CostBasisUSDIn, m.CostBasisUSDOut, m.CostBasisUSDCacheRead, m.CostBasisUSDCacheWrite, m.CostBasisSource, m.CostBasisDate, m.RefNote)
	return err
}

func priceArg(p *money.UnitPrice) any {
	if p == nil {
		return nil
	}
	return int64(*p)
}

func (h *adminModels) patch(w http.ResponseWriter, r *http.Request) error {
	code := r.PathValue("code")
	var p modelPatch
	if err := httpx.ReadJSON(w, r, &p, 0); err != nil {
		return err
	}
	ctx := r.Context()
	var out *Model
	var listed int64
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := scanModel(tx.QueryRow(ctx, `SELECT `+modelCols+` FROM models_catalog WHERE model_code = $1 FOR UPDATE`, code))
		if db.IsNoRows(err) {
			return httpx.NotFound("模型不存在")
		}
		if err != nil {
			return err
		}
		before := ToDTO(cur, 0)
		next := *cur
		next.Aliases = append([]string{}, cur.Aliases...)
		next.Capabilities = map[string]bool{}
		for k, v := range cur.Capabilities {
			next.Capabilities[k] = v
		}
		if err := p.apply(&next, false); err != nil {
			return err
		}
		if err := validate(&next); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM listings WHERE model_code = $1 AND status = $2`, code, enum.ListingListed).Scan(&listed); err != nil {
			return err
		}
		// 停用前必须先让在售挂牌退出（网关按目录状态拒绝请求，停用会让在售挂牌静默失效）
		if cur.Status == enum.CatalogEnabled && next.Status == enum.CatalogDisabled && listed > 0 {
			return httpx.Conflict(fmt.Sprintf("该模型还有 %d 个在售挂牌，先暂停或下架后再停用", listed))
		}
		if next.BaselineVersion != nil && (cur.BaselineVersion == nil || *cur.BaselineVersion != *next.BaselineVersion) {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM verification_baselines WHERE model_code = $1 AND version = $2)`,
				code, *next.BaselineVersion).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return httpx.BadRequest("该验真基线版本尚未登记")
			}
		}
		// 改类型会改引擎 deployment 的 provider 前缀与网关接受的接口，有未下架挂牌（含草稿、验真中、暂停）时不允许
		if KindOf(&next) != KindOf(cur) {
			var live int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM listings WHERE model_code = $1 AND status <> $2`, code, enum.ListingDelisted).Scan(&live); err != nil {
				return err
			}
			if live > 0 {
				return httpx.Conflict(fmt.Sprintf("该模型还有 %d 个未下架的挂牌，不能修改模型类型", live))
			}
		}
		if cur.BaselineVersion != nil && next.BaselineVersion == nil && listed > 0 {
			return httpx.Conflict("有在售挂牌依赖当前验真基线，不能清空")
		}
		caps, err := json.Marshal(next.Capabilities)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE models_catalog SET aliases = $2, display_name = $3, vendor = $4, origin = $5, filing_no = $6,
				ref_price_in = $7, ref_price_out = $8, ref_price_cache_read = $9, ref_price_cache_write = $10, ref_currency = $11,
				ref_fx_rate = $12::numeric, ref_source = $13, ref_date = $14, guide_price_in = $15, guide_price_out = $16,
				cap_ratio_ppm = $17, floor_ratio_ppm = $18, context_length = $19, max_output_tokens = $20, capabilities = $21,
				count_method = $22, tokenizer = $23, meter_rebill = $24, baseline_version = $25, status = $26, kind = $27,
				featured = $28, cost_basis_usd_in = $29, cost_basis_usd_out = $30, cost_basis_usd_cache_read = $31, cost_basis_usd_cache_write = $32,
				cost_basis_source = $33, cost_basis_date = $34, ref_note = $35
			 WHERE model_code = $1`,
			code, next.Aliases, next.DisplayName, next.Vendor, next.Origin, next.FilingNo,
			int64(next.RefPriceIn), int64(next.RefPriceOut), int64(next.RefPriceCacheRead), int64(next.RefPriceCacheWrite), next.RefCurrency,
			next.RefFxRate, next.RefSource, next.RefDate, priceArg(next.GuidePriceIn), priceArg(next.GuidePriceOut),
			int64(next.CapRatioPPM), int64(next.FloorRatioPPM), next.ContextLength, next.MaxOutputTokens, caps,
			next.CountMethod, next.Tokenizer, next.MeterRebill, next.BaselineVersion, next.Status, KindOf(&next), next.Featured,
			next.CostBasisUSDIn, next.CostBasisUSDOut, next.CostBasisUSDCacheRead, next.CostBasisUSDCacheWrite, next.CostBasisSource, next.CostBasisDate, next.RefNote)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return httpx.NotFound("模型不存在")
		}
		if _, err := RecalcLowBalanceThreshold(ctx, tx, code, nowOf(h.d)); err != nil {
			return err
		}
		if out, err = Get(ctx, tx, code); err != nil {
			return err
		}
		if err := closeAdded(ctx, tx, nowOf(h.d)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "catalog.model_update", ObjectType: "model", ObjectID: code,
			Before: before, After: map[string]any{"model": ToDTO(out, listed), "reason": p.Reason.V}})
	})
	if err != nil {
		return mapModelErr(err)
	}
	httpx.OK(w, ToDTO(out, listed))
	return nil
}

// KindOf 返回模型类型；没有设置（0，新建时未传）按对话模型。
func KindOf(m *Model) int16 {
	if m == nil || m.Kind == 0 {
		return enum.ModelChat
	}
	return m.Kind
}
