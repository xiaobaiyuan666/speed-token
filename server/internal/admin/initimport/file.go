// Package initimport 是生产初始化导入：把模型目录、官方端点表、平台默认服务费、协议与隐私披露文案
// 写成一个 JSON 文件，在服务器上用 `speedtoken import-init` 发起，超管在管理端复核整批通过后才写进各业务表。
//
// 为什么不复用各业务表各自的复核：模型目录、协议、披露文案本来没有复核（运营直接改），官方端点与费率各有一套；
// 初始化是一次性的整批数据，逐条在三个页面里复核既容易漏，也没法保证「要么全进、要么全不进」。
// 所以整批放一张待复核单（形状同 setting_change_requests：发起人、复核人不同由表约束保证），通过时在一个事务里
// 按各业务接口同一套校验（catalog、pricing、account 导出的函数）写入：端点直接写成「已复核启用」、费率写成「已生效」，
// 发起人记 created_by、复核人记 reviewed_by，与逐条复核的结果相同。
//
// 文件格式见 deploy/prod/init-import.example.json（示例，标了 example: true，不能直接导入）。价格一律写成字符串，
// 单位「元 / 百万 token」（price_unit 必须是 CNY_PER_1M_TOKENS），外币标价的模型先按 ref_fx_rate 折成人民币再填。
package initimport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// PriceUnit 是导入文件里价格的唯一单位：人民币元 / 百万 token。
const PriceUnit = "CNY_PER_1M_TOKENS"

// MaxSanePrice 是单价的合理上限（元 / 百万 token）。超过多半是把微元或「元 / 千 token」当成了元 / 百万 token。
const MaxSanePrice = 10_000

// MaxFileBytes 是导入文件（含内联的协议正文）的大小上限。
const MaxFileBytes = 8 << 20

// ExampleMarker 出现在示例模板的每段文案里；正式数据里不得出现。
const ExampleMarker = "【示例】"

// File 是导入文件的结构。所有对象都允许一个 _comment 字段写说明，其余未知字段报错（防止拼错字段名被静默忽略）。
type File struct {
	Comment     json.RawMessage `json:"_comment,omitempty"`
	Example     bool            `json:"example,omitempty"` // 示例模板标记：为 true 时拒绝导入
	PriceUnit   string          `json:"price_unit"`
	Note        string          `json:"note,omitempty"`
	Models      []ModelIn       `json:"models,omitempty"`
	Endpoints   []EndpointIn    `json:"endpoints,omitempty"`
	PlatformFee *FeeIn          `json:"platform_fee,omitempty"`
	Agreements  []AgreementIn   `json:"agreements,omitempty"`
	Disclosures []DisclosureIn  `json:"disclosures,omitempty"`
}

// ModelIn 是一个模型目录行。价格是「元 / 百万 token」的十进制字符串（最多 4 位小数），已折算成人民币。
type ModelIn struct {
	Comment            json.RawMessage `json:"_comment,omitempty"`
	ModelCode          string          `json:"model_code"`
	Aliases            []string        `json:"aliases,omitempty"`
	DisplayName        string          `json:"display_name"`
	Vendor             string          `json:"vendor"`
	Origin             string          `json:"origin"` // domestic | overseas
	FilingNo           string          `json:"filing_no,omitempty"`
	RefPriceIn         string          `json:"ref_price_in"`
	RefPriceOut        string          `json:"ref_price_out"`
	RefPriceCacheRead  *string         `json:"ref_price_cache_read,omitempty"`  // 缺省等于输入价
	RefPriceCacheWrite *string         `json:"ref_price_cache_write,omitempty"` // 缺省等于输入价
	RefCurrency        string          `json:"ref_currency,omitempty"`          // 官方标价币种，缺省 CNY
	RefFxRate          string          `json:"ref_fx_rate,omitempty"`           // 外币标价时必填
	RefSource          string          `json:"ref_source"`                      // 参考价出处（官网价格页地址、取价方式等），必填；只进内部备注 ref_note，不对外
	RefLabel           string          `json:"ref_label,omitempty"`             // 对外来源短标签（例如「DeepSeek 官网」），不含网址与待办字样；不填则前台不显示划线参考价
	RefDate            string          `json:"ref_date"`                        // 参考价取价日期 YYYY-MM-DD，必填
	GuidePriceIn       *string         `json:"guide_price_in,omitempty"`
	GuidePriceOut      *string         `json:"guide_price_out,omitempty"`
	CapRatioPPM        *int64          `json:"cap_ratio_ppm,omitempty"`   // 缺省 1,000,000（100%）
	FloorRatioPPM      *int64          `json:"floor_ratio_ppm,omitempty"` // 缺省 200,000（20%）
	ContextLength      *int32          `json:"context_length,omitempty"`
	MaxOutputTokens    *int32          `json:"max_output_tokens,omitempty"`
	Capabilities       map[string]bool `json:"capabilities,omitempty"`
	CountMethod        string          `json:"count_method"` // tokenizer | ratio
	Tokenizer          string          `json:"tokenizer,omitempty"`
	// 成本基准价：美元 / 百万 token 的十进制字符串（最多 4 位小数，与价格同精度）；填了任一项时来源、日期必填
	CostBasisUSDIn         *string `json:"cost_basis_usd_in,omitempty"`
	CostBasisUSDOut        *string `json:"cost_basis_usd_out,omitempty"`
	CostBasisUSDCacheRead  *string `json:"cost_basis_usd_cache_read,omitempty"`
	CostBasisUSDCacheWrite *string `json:"cost_basis_usd_cache_write,omitempty"`
	CostBasisSource        string  `json:"cost_basis_source,omitempty"`
	CostBasisDate          string  `json:"cost_basis_date,omitempty"` // YYYY-MM-DD
}

// EndpointIn 是一条官方端点。
type EndpointIn struct {
	Comment        json.RawMessage `json:"_comment,omitempty"`
	Vendor         string          `json:"vendor"`
	Host           string          `json:"host"`
	Protocol       string          `json:"protocol"` // openai | anthropic
	APIBase        string          `json:"api_base"`
	ProviderPrefix string          `json:"provider_prefix,omitempty"`
	ModelCodes     []string        `json:"model_codes,omitempty"`
}

// FeeIn 是平台默认服务费率。百分数字符串，如 "8" 表示 8%，最多 4 位小数。
type FeeIn struct {
	Comment        json.RawMessage `json:"_comment,omitempty"`
	RatePercent    string          `json:"rate_percent"`
	MinRatePercent string          `json:"min_rate_percent"`
	EffectiveFrom  string          `json:"effective_from,omitempty"` // RFC 3339；缺省或早于复核时刻时取复核时刻
	Note           string          `json:"note,omitempty"`
}

// AgreementIn 是一个协议版本。正文二选一：content（Markdown）或 content_file（相对导入文件所在目录的路径，发起时读入）。
type AgreementIn struct {
	Comment       json.RawMessage `json:"_comment,omitempty"`
	Kind          string          `json:"kind"` // user_service | seller | privacy
	Version       string          `json:"version"`
	Content       string          `json:"content,omitempty"`
	ContentFile   string          `json:"content_file,omitempty"`
	EffectiveFrom string          `json:"effective_from,omitempty"`
}

// DisclosureIn 是一条隐私披露文案版本（disclosure_versions）。
type DisclosureIn struct {
	Comment       json.RawMessage `json:"_comment,omitempty"`
	Code          string          `json:"code"` // 目前只有 relay_privacy
	Version       string          `json:"version"`
	Content       string          `json:"content"`
	EffectiveFrom string          `json:"effective_from,omitempty"`
}

// KnownDisclosureCodes 是代码里读取的披露代码（apikey.DisclosureCode、market.PrivacyNoticeRelay）。
var KnownDisclosureCodes = map[string]bool{"relay_privacy": true}

// Problems 是校验发现的全部问题（一次列全，不在第一个错误处停下）。
type Problems []string

func (p Problems) Error() string {
	return "导入内容有 " + strconv.Itoa(len(p)) + " 处问题：\n  - " + strings.Join(p, "\n  - ")
}

// Parse 解析导入文件原文：严格 JSON（未知字段报错）、价格必须是字符串。content_file 相对 baseDir 读入后内联进 content。
func Parse(raw []byte, baseDir string) (*File, error) {
	if len(raw) > MaxFileBytes {
		return nil, fmt.Errorf("导入文件超过 %d MB", MaxFileBytes>>20)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Value == "number" && te.Type.Kind().String() == "string" {
			return nil, fmt.Errorf("字段 %s 必须写成字符串（价格、费率一律写成带引号的十进制数，如 \"2.5\"，单位见 price_unit）", te.Field)
		}
		return nil, fmt.Errorf("导入文件不是合法的 JSON：%w", err)
	}
	if dec.More() {
		return nil, errors.New("导入文件只能有一个 JSON 对象")
	}
	for i := range f.Agreements {
		a := &f.Agreements[i]
		if a.ContentFile == "" {
			continue
		}
		if a.Content != "" {
			return nil, fmt.Errorf("agreements[%d]：content 与 content_file 只能给一个", i)
		}
		p := a.ContentFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(baseDir, p)
		}
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("agreements[%d]：读不到正文文件 %s", i, a.ContentFile)
		}
		if st.Size() > account.MaxAgreementContent {
			return nil, fmt.Errorf("agreements[%d]：正文文件超过 1MB", i)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("agreements[%d]：读正文文件：%w", i, err)
		}
		if !utf8.Valid(b) {
			return nil, fmt.Errorf("agreements[%d]：正文文件不是 UTF-8 文本", i)
		}
		a.Content, a.ContentFile = string(b), ""
	}
	return &f, nil
}

// Digest 返回导入文件原文的 SHA-256（十六进制）。
func Digest(raw []byte) string {
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

// Options 控制校验的放宽项。
type Options struct {
	// AllowExample 允许导入示例模板（example: true、ExampleMarker、dev / example 开头的版本号）。只在开发环境可用。
	AllowExample bool
	Now          time.Time
}

// Plan 是校验通过、可以直接写库的导入内容。
type Plan struct {
	Models      []PlannedModel
	Endpoints   []catalog.EndpointState
	Fee         *PlannedFee
	Agreements  []PlannedText
	Disclosures []PlannedText
}

// PlannedModel 是一行目录（已补缺省、已校验、算好低余额阈值）。
type PlannedModel struct{ *catalog.Model }

// PlannedFee 是平台默认费率。
type PlannedFee struct {
	RatePPM, MinRatePPM int64
	From                *time.Time
	Note                string
}

// PlannedText 是协议或披露文案的一个版本。协议的 Code 是 kind 英文码。
type PlannedText struct {
	Code, Version, Content string
	Kind                   enum.AgreementKind
	From                   *time.Time
}

// Summary 是各类条数（写进待复核单，管理端列表展示）。
type Summary struct {
	Models      int  `json:"models"`
	Endpoints   int  `json:"endpoints"`
	PlatformFee bool `json:"platform_fee"`
	Agreements  int  `json:"agreements"`
	Disclosures int  `json:"disclosures"`
}

// Summary 统计条数。
func (p *Plan) Summary() Summary {
	return Summary{Models: len(p.Models), Endpoints: len(p.Endpoints), PlatformFee: p.Fee != nil,
		Agreements: len(p.Agreements), Disclosures: len(p.Disclosures)}
}

var (
	reDisclosureCode = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)
	rePercent        = regexp.MustCompile(`^\d{1,3}(\.\d{1,4})?$`)
	reDevVersion     = regexp.MustCompile(`(?i)^(dev|example|test|demo)([-_.]|\d|$)`)
)

// Build 做不依赖数据库的全部校验（必填项、价格单位、取值范围、文件内重复、示例与开发占位），返回可写库的 Plan。
// 有问题时返回 Problems（列出全部问题）。
func Build(f *File, opt Options) (*Plan, error) {
	var bad Problems
	add := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }
	if f.Example && !opt.AllowExample {
		add("这是示例模板（example: true），不能导入：复制一份，按真实数据逐项填写、删掉 example 字段后再导入")
	}
	if f.PriceUnit != PriceUnit {
		add("price_unit 必须是 %q（价格单位：人民币元 / 百万 token），当前是 %q", PriceUnit, f.PriceUnit)
	}
	if utf8.RuneCountInString(f.Note) > 500 {
		add("note 不能超过 500 字")
	}
	checkText := func(where, s string) {
		if !opt.AllowExample && strings.Contains(s, ExampleMarker) {
			add("%s 里还有示例文案（%s），请换成正式内容", where, ExampleMarker)
		}
	}
	checkVersion := func(where, v string) {
		if !opt.AllowExample && reDevVersion.MatchString(v) {
			add("%s 的版本号 %q 以 dev / example / test / demo 开头，生产不接受开发或示例版本", where, v)
		}
	}
	parseTime := func(where, s string) *time.Time {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			add("%s 的 effective_from 必须是 RFC 3339 时间，如 2026-12-01T00:00:00+08:00", where)
			return nil
		}
		t = t.UTC()
		return &t
	}

	p := &Plan{}
	if len(f.Models)+len(f.Endpoints)+len(f.Agreements)+len(f.Disclosures) == 0 && f.PlatformFee == nil {
		add("导入文件是空的：models、endpoints、platform_fee、agreements、disclosures 至少要有一项")
	}

	names := map[string]string{} // 模型名与别名 → 出现位置
	for i, in := range f.Models {
		where := fmt.Sprintf("models[%d]", i)
		if c := strings.TrimSpace(in.ModelCode); c != "" {
			where += "（" + c + "）"
		}
		m, problems := buildModel(in, where, opt)
		bad = append(bad, problems...)
		if m == nil {
			continue
		}
		for _, n := range append([]string{m.Code}, m.Aliases...) {
			if prev, ok := names[n]; ok {
				add("%s：名字 %q 与 %s 重复（模型名与别名在整个目录里都不能重复）", where, n, prev)
				continue
			}
			names[n] = where
		}
		p.Models = append(p.Models, PlannedModel{m})
	}

	type hp struct {
		host string
		prot int16
	}
	seenEP := map[hp]string{}
	for i, in := range f.Endpoints {
		where := fmt.Sprintf("endpoints[%d]（%s）", i, strings.TrimSpace(in.Host))
		prot, err := enum.ParseProtocol(strings.TrimSpace(in.Protocol))
		if err != nil {
			add("%s：protocol 取 openai 或 anthropic", where)
			continue
		}
		s := catalog.EndpointState{Vendor: in.Vendor, Host: in.Host, Protocol: prot, APIBase: in.APIBase,
			ProviderPrefix: in.ProviderPrefix, ModelCodes: append([]string{}, in.ModelCodes...), Status: enum.EndpointEnabled}
		if s.ModelCodes == nil {
			s.ModelCodes = []string{}
		}
		if err := catalog.ValidateEndpoint(&s); err != nil {
			add("%s：%s", where, errMsg(err))
			continue
		}
		k := hp{s.Host, s.Protocol}
		if prev, ok := seenEP[k]; ok {
			add("%s：与 %s 重复（同一主机、同一协议只能有一条）", where, prev)
			continue
		}
		seenEP[k] = where
		p.Endpoints = append(p.Endpoints, s)
	}

	if in := f.PlatformFee; in != nil {
		rate, err1 := percentPPM(in.RatePercent)
		minRate, err2 := percentPPM(in.MinRatePercent)
		switch {
		case err1 != nil:
			add("platform_fee.rate_percent：%v", err1)
		case err2 != nil:
			add("platform_fee.min_rate_percent：%v", err2)
		default:
			if err := pricingValidate(rate, minRate); err != nil {
				add("platform_fee：%s", errMsg(err))
			}
		}
		if utf8.RuneCountInString(in.Note) > 500 {
			add("platform_fee.note 不能超过 500 字")
		}
		p.Fee = &PlannedFee{RatePPM: rate, MinRatePPM: minRate, From: parseTime("platform_fee", in.EffectiveFrom), Note: strings.TrimSpace(in.Note)}
	}

	seenKind := map[enum.AgreementKind]bool{}
	for i, in := range f.Agreements {
		where := fmt.Sprintf("agreements[%d]", i)
		k, err := enum.ParseAgreementKind(strings.TrimSpace(in.Kind))
		if err != nil {
			add("%s：kind 取 user_service、seller、privacy", where)
			continue
		}
		kind := enum.AgreementKind(k)
		where += "（" + kind.Code() + "）"
		v := strings.TrimSpace(in.Version)
		content := strings.TrimSpace(in.Content)
		switch {
		case !account.ValidAgreementVersion(v):
			add("%s：版本号 1–32 位，只含字母、数字、点、下划线、横线", where)
		case content == "":
			add("%s：正文必填（content 或 content_file）", where)
		case len(content) > account.MaxAgreementContent:
			add("%s：正文超过 1MB", where)
		case seenKind[kind]:
			add("%s：同一种协议一次只能导入一个版本", where)
		}
		checkVersion(where, v)
		checkText(where, content)
		if m := account.MissingClauses(kind, content); len(m) > 0 && !opt.AllowExample {
			add("%s：正文缺少补充条款占位 %s（AI 生成内容标识、涉税信息报送告知须写进协议，条款文案在系统设置「协议补充条款」）", where, strings.Join(m, "、"))
		}
		seenKind[kind] = true
		p.Agreements = append(p.Agreements, PlannedText{Code: kind.Code(), Kind: kind, Version: v, Content: content, From: parseTime(where, in.EffectiveFrom)})
	}

	seenCode := map[string]bool{}
	for i, in := range f.Disclosures {
		code, v, content := strings.TrimSpace(in.Code), strings.TrimSpace(in.Version), strings.TrimSpace(in.Content)
		where := fmt.Sprintf("disclosures[%d]（%s）", i, code)
		switch {
		case !reDisclosureCode.MatchString(code):
			add("%s：code 只能是小写字母、数字、下划线", where)
		case !KnownDisclosureCodes[code]:
			add("%s：未知的披露代码，代码里只读取 relay_privacy", where)
		case !account.ValidAgreementVersion(v):
			add("%s：版本号 1–32 位，只含字母、数字、点、下划线、横线", where)
		case content == "" || utf8.RuneCountInString(content) > 2000:
			add("%s：content 必填，最长 2000 字", where)
		case seenCode[code]:
			add("%s：同一代码一次只能导入一个版本", where)
		}
		checkVersion(where, v)
		checkText(where, content)
		seenCode[code] = true
		p.Disclosures = append(p.Disclosures, PlannedText{Code: code, Version: v, Content: content, From: parseTime(where, in.EffectiveFrom)})
	}

	if len(bad) > 0 {
		return nil, bad
	}
	return p, nil
}

func buildModel(in ModelIn, where string, opt Options) (*catalog.Model, Problems) {
	var bad Problems
	add := func(format string, a ...any) { bad = append(bad, where+"："+fmt.Sprintf(format, a...)) }
	m := catalog.NewModelDefaults()
	m.Code = strings.TrimSpace(in.ModelCode)
	m.DisplayName, m.Vendor = strings.TrimSpace(in.DisplayName), strings.TrimSpace(in.Vendor)
	for _, a := range in.Aliases {
		m.Aliases = append(m.Aliases, strings.TrimSpace(a))
	}
	if in.Origin == "" {
		add("origin 必填（domestic 或 overseas）")
	} else if v, err := enum.ParseOrigin(strings.TrimSpace(in.Origin)); err != nil {
		add("origin 取 domestic 或 overseas")
	} else {
		m.Origin = v
	}
	if s := strings.TrimSpace(in.FilingNo); s != "" {
		m.FilingNo = &s
	}
	price := func(name string, s string, required bool) (money.UnitPrice, bool) {
		s = strings.TrimSpace(s)
		if s == "" {
			if required {
				add("%s 必填（元 / 百万 token，写成字符串）", name)
			}
			return 0, false
		}
		v, err := money.ParseUnitPrice(s)
		if err != nil {
			add("%s=%q 不是合法的价格（元 / 百万 token，最多 4 位小数，不能为负）", name, s)
			return 0, false
		}
		if v > money.UnitPrice(MaxSanePrice)*money.UnitPrice(money.MicrosPerYuan) {
			add("%s=%s 元 / 百万 token 超过 %d，疑似单位写错（这里填元 / 百万 token，不是微元，也不是元 / 千 token）", name, s, MaxSanePrice)
			return 0, false
		}
		return v, true
	}
	m.RefPriceIn, _ = price("ref_price_in", in.RefPriceIn, true)
	m.RefPriceOut, _ = price("ref_price_out", in.RefPriceOut, true)
	var crSet, cwSet bool
	if in.RefPriceCacheRead != nil {
		m.RefPriceCacheRead, crSet = price("ref_price_cache_read", *in.RefPriceCacheRead, true)
	}
	if in.RefPriceCacheWrite != nil {
		m.RefPriceCacheWrite, cwSet = price("ref_price_cache_write", *in.RefPriceCacheWrite, true)
	}
	if in.GuidePriceIn != nil {
		if v, ok := price("guide_price_in", *in.GuidePriceIn, true); ok {
			m.GuidePriceIn = &v
		}
	}
	if in.GuidePriceOut != nil {
		if v, ok := price("guide_price_out", *in.GuidePriceOut, true); ok {
			m.GuidePriceOut = &v
		}
	}
	if c := strings.TrimSpace(in.RefCurrency); c != "" {
		m.RefCurrency = c
	}
	if fx := strings.TrimSpace(in.RefFxRate); fx != "" {
		m.RefFxRate = &fx
	}
	src := strings.TrimSpace(in.RefSource)
	if src == "" {
		add("ref_source 必填：写参考价的出处（厂商官网价格页地址、取价方式）")
	} else {
		m.RefNote = &src
		if !opt.AllowExample && (strings.Contains(src, "示例") || strings.Contains(src, ExampleMarker)) {
			add("ref_source 还是示例数据（%q），请填真实出处", src)
		}
	}
	if lb := strings.TrimSpace(in.RefLabel); lb != "" {
		if err := catalog.CheckRefLabel(lb); err != nil {
			add("ref_label：%s", errMsg(err))
		} else {
			m.RefSource = &lb
		}
	}
	if d := strings.TrimSpace(in.RefDate); d == "" {
		add("ref_date 必填（YYYY-MM-DD）")
	} else if t, err := time.Parse(time.DateOnly, d); err != nil {
		add("ref_date 格式为 YYYY-MM-DD")
	} else {
		m.RefDate = &t
	}
	if in.CapRatioPPM != nil {
		m.CapRatioPPM = money.PPM(*in.CapRatioPPM)
	}
	if in.FloorRatioPPM != nil {
		m.FloorRatioPPM = money.PPM(*in.FloorRatioPPM)
	}
	m.ContextLength, m.MaxOutputTokens = in.ContextLength, in.MaxOutputTokens
	for k, v := range in.Capabilities {
		m.Capabilities[k] = v
	}
	if in.CountMethod == "" {
		add("count_method 必填（tokenizer 或 ratio）")
	} else if v, err := enum.ParseCountMethod(strings.TrimSpace(in.CountMethod)); err != nil {
		add("count_method 取 tokenizer 或 ratio")
	} else {
		m.CountMethod = v
	}
	if t := strings.TrimSpace(in.Tokenizer); t != "" {
		m.Tokenizer = &t
	}
	basisSet := false
	for _, b := range []struct {
		name string
		s    *string
		dst  **int64
	}{{"cost_basis_usd_in", in.CostBasisUSDIn, &m.CostBasisUSDIn}, {"cost_basis_usd_out", in.CostBasisUSDOut, &m.CostBasisUSDOut},
		{"cost_basis_usd_cache_read", in.CostBasisUSDCacheRead, &m.CostBasisUSDCacheRead}, {"cost_basis_usd_cache_write", in.CostBasisUSDCacheWrite, &m.CostBasisUSDCacheWrite}} {
		if b.s == nil {
			continue
		}
		basisSet = true
		v, err := money.ParseUnitPrice(strings.TrimSpace(*b.s))
		if err != nil {
			add("%s=%q 不是合法的价格（美元 / 百万 token，最多 4 位小数，不能为负）", b.name, *b.s)
			continue
		}
		if v > money.UnitPrice(MaxSanePrice)*money.UnitPrice(money.MicrosPerYuan) {
			add("%s=%s 美元 / 百万 token 超过 %d，疑似单位写错", b.name, *b.s, MaxSanePrice)
			continue
		}
		iv := int64(v)
		*b.dst = &iv
	}
	if src := strings.TrimSpace(in.CostBasisSource); src != "" {
		m.CostBasisSource = &src
		if !opt.AllowExample && (strings.Contains(src, "示例") || strings.Contains(src, ExampleMarker)) {
			add("cost_basis_source 还是示例数据（%q），请填真实出处", src)
		}
	} else if basisSet {
		add("填了 cost_basis_usd_* 时 cost_basis_source 必填（写美元标准价的出处）")
	}
	if d := strings.TrimSpace(in.CostBasisDate); d != "" {
		if t, err := time.Parse(time.DateOnly, d); err != nil {
			add("cost_basis_date 格式为 YYYY-MM-DD")
		} else {
			m.CostBasisDate = &t
		}
	} else if basisSet {
		add("填了 cost_basis_usd_* 时 cost_basis_date 必填（YYYY-MM-DD）")
	}
	checkTexts := []string{m.DisplayName, m.Vendor}
	for _, s := range checkTexts {
		if !opt.AllowExample && strings.Contains(s, ExampleMarker) {
			add("还有示例文案（%s）", ExampleMarker)
		}
	}
	if len(bad) > 0 {
		return nil, bad
	}
	if err := catalog.PrepareModel(m, crSet, cwSet); err != nil {
		return nil, Problems{where + "：" + errMsg(err)}
	}
	return m, nil
}

// percentPPM 把百分数字符串（"8"、"7.5"）换成 ppm（80000、75000）。
func percentPPM(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if !rePercent.MatchString(s) {
		return 0, fmt.Errorf("%q 不是合法的百分数（写成字符串，如 \"8\" 表示 8%%，最多 4 位小数）", s)
	}
	ip, fp, _ := strings.Cut(s, ".")
	i, _ := strconv.ParseInt(ip, 10, 64)
	fp = (fp + "0000")[:4]
	f, _ := strconv.ParseInt(fp, 10, 64)
	v := i*10_000 + f
	if v > 1_000_000 {
		return 0, fmt.Errorf("%q 超过 100%%", s)
	}
	return v, nil
}
