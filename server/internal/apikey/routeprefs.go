package apikey

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 路由偏好由账号和 Key 分别存储，Key 按字段覆盖账号。
// 字段为 nil 时继承，显式设置的 0、false 和空数组均生效。
//
//   - 两份名单按路由卖家筛选。普通挂牌归资产所有者，采购挂牌归平台自营，
//     选择自营会覆盖平台自有及全部采购挂牌，不涉及供应商单独销售的挂牌。
//     买家用挂牌短码或 lst_ ID 选择，存储时解析为路由卖家 ID，对外只返回短码与展示名。
//     放行名单默认不限，显式空数组禁止自动选路。两份名单重叠时排除优先。
//   - 单价上限按输入和输出分别设置，单位为微元 / 百万 token。模型设置覆盖全局，0 表示不限。
//     折扣上限按厂商设置，比较挂牌与模型官方参考价的综合单价，权重同市场比价。
//     两种上限均按挂牌标价计算，不含附加提示词。缺少官方参考价时跳过折扣上限。
//   - 可要求挂牌明确声明不留存或不用于训练。Key 自定义路由按其优先级及权重排序。
//
// 排序方式。
const (
	SortBalanced   = "balanced"
	SortPrice      = "price"
	SortTTFT       = "ttft"
	SortThroughput = "throughput"
	SortStable     = "stable" // 稳定优先
)

// 上限。
const (
	MaxRouteSellers   = 50
	MaxModelCaps      = 50
	MaxPriceCap       = 1_000_000_000_000 // 每百万 token 100 万元，防误填
	MaxFallbackModels = 2                 // 跨模型回退链：每个模型最多 2 个备用模型
	MaxVendorCaps     = 50
	// 折扣上限：比例 ppm 的范围与步长（1～10 折，步长 0.5 折）；VendorCapNone = 10 折 = 不限。
	VendorCapMin  = 100_000
	VendorCapNone = 1_000_000
	VendorCapStep = 50_000
)

// RouteSeller 是卖家名单中的一个路由主体。
type RouteSeller struct {
	SellerID int64  `json:"seller_id"`
	Via      string `json:"via"` // 挑选时用的挂牌短码（展示用）
}

// PriceCap 是一个模型的单价上限（0 = 该项不限）。
type PriceCap struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// RoutePrefs 是 route_prefs 列的存储形状；nil 字段 = 没设（Key 级时沿用账号级）。
type RoutePrefs struct {
	AllowSellers   *[]RouteSeller       `json:"allow_sellers,omitempty"`
	ExcludeSellers *[]RouteSeller       `json:"exclude_sellers,omitempty"`
	MaxPriceIn     *int64               `json:"max_price_in,omitempty"`
	MaxPriceOut    *int64               `json:"max_price_out,omitempty"`
	ModelCaps      *map[string]PriceCap `json:"model_caps,omitempty"`
	Sort           *string              `json:"sort,omitempty"`
	NoRetention    *bool                `json:"no_retention,omitempty"`
	NoTraining     *bool                `json:"no_training,omitempty"`
	VendorCaps     *map[string]int64    `json:"vendor_caps,omitempty"` // 厂商 → 比例 ppm
}

// Empty 报告一项都没设。
func (p *RoutePrefs) Empty() bool {
	return p == nil || (p.AllowSellers == nil && p.ExcludeSellers == nil && p.MaxPriceIn == nil && p.MaxPriceOut == nil && p.ModelCaps == nil &&
		p.Sort == nil && p.NoRetention == nil && p.NoTraining == nil && p.VendorCaps == nil)
}

// ParseRoutePrefs 宽松解析库里的 JSON（NULL / 坏数据按没设处理，不因此拒绝调用）。
func ParseRoutePrefs(raw []byte) *RoutePrefs {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var p RoutePrefs
	if json.Unmarshal(raw, &p) != nil || p.Empty() {
		return nil
	}
	return &p
}

// marshalPrefs 编码存库（全空返回 nil = SQL NULL）。
func marshalPrefs(p *RoutePrefs) any {
	if p.Empty() {
		return nil
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// EffectivePrefs 是合并后的生效偏好（网关用）。
type EffectivePrefs struct {
	AllowSellers   map[int64]bool // nil 为不限，空 map 仍是一份生效中的名单
	ExcludeSellers map[int64]bool
	MaxIn, MaxOut  int64
	ModelCaps      map[string]PriceCap
	Sort           string
	NoRetention    bool
	NoTraining     bool
	VendorCaps     map[string]int64 // 只含生效的上限（< 10 折）
}

// MergePrefs 按「Key 级逐项覆盖账号级」合并。
func MergePrefs(acct, key *RoutePrefs) EffectivePrefs {
	e := EffectivePrefs{Sort: SortBalanced}
	pick := func(f func(*RoutePrefs) bool) *RoutePrefs {
		if key != nil && f(key) {
			return key
		}
		if acct != nil && f(acct) {
			return acct
		}
		return nil
	}
	if p := pick(func(p *RoutePrefs) bool { return p.AllowSellers != nil }); p != nil {
		e.AllowSellers = map[int64]bool{}
		for _, s := range *p.AllowSellers {
			e.AllowSellers[s.SellerID] = true
		}
	}
	if p := pick(func(p *RoutePrefs) bool { return p.ExcludeSellers != nil }); p != nil && len(*p.ExcludeSellers) > 0 {
		e.ExcludeSellers = map[int64]bool{}
		for _, s := range *p.ExcludeSellers {
			e.ExcludeSellers[s.SellerID] = true
		}
	}
	if p := pick(func(p *RoutePrefs) bool { return p.MaxPriceIn != nil }); p != nil {
		e.MaxIn = max(*p.MaxPriceIn, 0)
	}
	if p := pick(func(p *RoutePrefs) bool { return p.MaxPriceOut != nil }); p != nil {
		e.MaxOut = max(*p.MaxPriceOut, 0)
	}
	if p := pick(func(p *RoutePrefs) bool { return p.ModelCaps != nil }); p != nil && len(*p.ModelCaps) > 0 {
		e.ModelCaps = *p.ModelCaps
	}
	if p := pick(func(p *RoutePrefs) bool { return p.Sort != nil }); p != nil && validSort(*p.Sort) {
		e.Sort = *p.Sort
	}
	if p := pick(func(p *RoutePrefs) bool { return p.NoRetention != nil }); p != nil {
		e.NoRetention = *p.NoRetention
	}
	if p := pick(func(p *RoutePrefs) bool { return p.NoTraining != nil }); p != nil {
		e.NoTraining = *p.NoTraining
	}
	if p := pick(func(p *RoutePrefs) bool { return p.VendorCaps != nil }); p != nil {
		for v, r := range *p.VendorCaps {
			if r >= VendorCapMin && r < VendorCapNone {
				if e.VendorCaps == nil {
					e.VendorCaps = map[string]int64{}
				}
				e.VendorCaps[v] = r
			}
		}
	}
	return e
}

// VendorCapFor 返回某厂商的折扣上限比例（ppm；0 = 不限）。
func (e *EffectivePrefs) VendorCapFor(vendor string) int64 { return e.VendorCaps[vendor] }

// CapFor 返回某个模型的单价上限（0 = 不限）：设了按模型上限的用它，否则全局。
func (e *EffectivePrefs) CapFor(model string) (in, out int64) {
	if c, ok := e.ModelCaps[model]; ok {
		return c.In, c.Out
	}
	return e.MaxIn, e.MaxOut
}

func validSort(s string) bool {
	switch s {
	case SortBalanced, SortPrice, SortTTFT, SortThroughput, SortStable:
		return true
	}
	return false
}

// ---- 读写接口的请求与展示 ----

// ModelCapInput 是按模型单价上限的一条输入 / 展示。
type ModelCapInput struct {
	ModelCode string `json:"model_code"`
	In        int64  `json:"in_micros_per_m"`
	Out       int64  `json:"out_micros_per_m"`
}

// PrefsInput 是 PUT 的部分更新：字段不出现 = 不改；出现且为 null = 清除（账号级回到默认，Key 级回到沿用账号级）。
type PrefsInput struct {
	AllowSellers   json.RawMessage `json:"allow_sellers"`
	ExcludeSellers json.RawMessage `json:"exclude_sellers"` // ["短码" | "lst_…"]
	MaxPriceIn     json.RawMessage `json:"max_price_in_micros_per_m"`
	MaxPriceOut    json.RawMessage `json:"max_price_out_micros_per_m"`
	ModelCaps      json.RawMessage `json:"model_caps"` // [ModelCapInput]
	Sort           json.RawMessage `json:"sort"`
	NoRetention    json.RawMessage `json:"no_retention"`
	NoTraining     json.RawMessage `json:"no_training"`
	VendorCaps     json.RawMessage `json:"vendor_caps"` // {"厂商": 比例 ppm}
}

// Any 报告请求里有没有任何一项偏好字段。
func (in *PrefsInput) Any() bool {
	return in.AllowSellers != nil || in.ExcludeSellers != nil || in.MaxPriceIn != nil || in.MaxPriceOut != nil || in.ModelCaps != nil ||
		in.Sort != nil || in.NoRetention != nil || in.NoTraining != nil || in.VendorCaps != nil
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// ApplyPrefsInput 把部分更新应用到 base 上（base 不改，返回新的）。uid 是买家本人（不能排除自己 —— 本来就不会路由到自己）。
func ApplyPrefsInput(ctx context.Context, q db.Querier, uid int64, base *RoutePrefs, in PrefsInput) (*RoutePrefs, error) {
	out := RoutePrefs{}
	if base != nil {
		out = *base
	}
	price := func(raw json.RawMessage, name string) (*int64, error) {
		if isNull(raw) {
			return nil, nil
		}
		var v int64
		if json.Unmarshal(raw, &v) != nil || v < 0 || v > MaxPriceCap {
			return nil, httpx.BadRequest(name + " 须是 0（不限）或正整数（微元 / 百万 token）")
		}
		return &v, nil
	}
	boolean := func(raw json.RawMessage, name string) (*bool, error) {
		if isNull(raw) {
			return nil, nil
		}
		var v bool
		if json.Unmarshal(raw, &v) != nil {
			return nil, httpx.BadRequest(name + " 须是布尔值或 null")
		}
		return &v, nil
	}
	var err error
	if in.MaxPriceIn != nil {
		if out.MaxPriceIn, err = price(in.MaxPriceIn, "max_price_in_micros_per_m"); err != nil {
			return nil, err
		}
	}
	if in.MaxPriceOut != nil {
		if out.MaxPriceOut, err = price(in.MaxPriceOut, "max_price_out_micros_per_m"); err != nil {
			return nil, err
		}
	}
	if in.NoRetention != nil {
		if out.NoRetention, err = boolean(in.NoRetention, "no_retention"); err != nil {
			return nil, err
		}
	}
	if in.NoTraining != nil {
		if out.NoTraining, err = boolean(in.NoTraining, "no_training"); err != nil {
			return nil, err
		}
	}
	if in.Sort != nil {
		out.Sort = nil
		if !isNull(in.Sort) {
			var s string
			if json.Unmarshal(in.Sort, &s) != nil || !validSort(s) {
				return nil, httpx.BadRequest("sort 只能是 balanced（智能均衡）、price（低价优先）、stable（稳定优先）、ttft（首 Token 延迟优先）、throughput（吞吐优先）")
			}
			out.Sort = &s
		}
	}
	if in.ModelCaps != nil {
		out.ModelCaps = nil
		if !isNull(in.ModelCaps) {
			var list []ModelCapInput
			if json.Unmarshal(in.ModelCaps, &list) != nil {
				return nil, httpx.BadRequest("model_caps 须是数组：[{model_code, in_micros_per_m, out_micros_per_m}]")
			}
			if len(list) > MaxModelCaps {
				return nil, httpx.BadRequest(fmt.Sprintf("按模型的单价上限最多 %d 个模型", MaxModelCaps))
			}
			m := map[string]PriceCap{}
			codes := []string{}
			for _, c := range list {
				code := strings.TrimSpace(c.ModelCode)
				if code == "" {
					return nil, httpx.BadRequest("model_caps.model_code 不能为空")
				}
				if _, dup := m[code]; dup {
					return nil, httpx.BadRequest("model_caps 里模型 " + code + " 重复")
				}
				if c.In < 0 || c.Out < 0 || c.In > MaxPriceCap || c.Out > MaxPriceCap {
					return nil, httpx.BadRequest("model_caps 的单价上限须是 0（不限）或正整数")
				}
				m[code] = PriceCap{In: c.In, Out: c.Out}
				codes = append(codes, code)
			}
			if _, err := normalizeScope(ctx, q, codes); err != nil {
				return nil, err
			}
			out.ModelCaps = &m
		}
	}
	if in.VendorCaps != nil {
		out.VendorCaps = nil
		if !isNull(in.VendorCaps) {
			m, err := parseVendorCaps(ctx, q, in.VendorCaps)
			if err != nil {
				return nil, err
			}
			out.VendorCaps = &m
		}
	}
	applySellers := func(field string, raw json.RawMessage, dst **[]RouteSeller) error {
		if raw == nil {
			return nil
		}
		if isNull(raw) {
			*dst = nil
			return nil
		}
		var refs []string
		if json.Unmarshal(raw, &refs) != nil {
			return httpx.BadRequest(field + " 须是挂牌短码数组（从报价表或「用过的卖家」里选）")
		}
		if field == "allow_sellers" {
			for _, ref := range refs {
				if strings.TrimSpace(ref) == "" {
					return httpx.BadRequest("放行名单的挂牌短码不能为空")
				}
			}
		}
		list, err := resolveSellerRefs(ctx, q, uid, refs)
		if err != nil {
			return err
		}
		*dst = &list
		return nil
	}
	if err := applySellers("allow_sellers", in.AllowSellers, &out.AllowSellers); err != nil {
		return nil, err
	}
	if err := applySellers("exclude_sellers", in.ExcludeSellers, &out.ExcludeSellers); err != nil {
		return nil, err
	}
	return &out, nil
}

// parseVendorCaps 校验折扣上限输入：厂商须是模型目录里的厂商；比例 100000～1000000 且是 50000 的整数倍；
// 10 折（1000000 = 不限）的项不存。返回的可能是空 map（Key 级时表示「不限」覆盖账号级）。
func parseVendorCaps(ctx context.Context, q db.Querier, raw json.RawMessage) (map[string]int64, error) {
	var in map[string]int64
	if json.Unmarshal(raw, &in) != nil {
		return nil, httpx.BadRequest("vendor_caps 须是对象：{\"厂商\": 比例（ppm，100000～1000000）}")
	}
	if len(in) > MaxVendorCaps {
		return nil, httpx.BadRequest(fmt.Sprintf("折扣上限最多设 %d 个厂商", MaxVendorCaps))
	}
	out := map[string]int64{}
	names := []string{}
	for v, r := range in {
		name := strings.TrimSpace(v)
		if name == "" {
			return nil, httpx.BadRequest("折扣上限的厂商不能为空")
		}
		if r < VendorCapMin || r > VendorCapNone || r%VendorCapStep != 0 {
			return nil, httpx.BadRequest("折扣上限须在 1～10 折之间、以 0.5 折为单位（比例 100000～1000000、50000 的整数倍）")
		}
		if contains(names, name) {
			return nil, httpx.BadRequest("折扣上限里厂商 " + name + " 重复")
		}
		names = append(names, name)
		if r < VendorCapNone {
			out[name] = r
		}
	}
	if len(names) > 0 {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(DISTINCT vendor) FROM models_catalog WHERE vendor = ANY($1)`, names).Scan(&n); err != nil {
			return nil, err
		}
		if n != len(names) {
			return nil, httpx.BadRequest("折扣上限里有模型目录中不存在的厂商")
		}
	}
	return out, nil
}

// resolveSellerRefs 把挂牌短码 / lst_ ID 解析成路由卖家（同一卖家只留第一条）。
func resolveSellerRefs(ctx context.Context, q db.Querier, uid int64, refs []string) ([]RouteSeller, error) {
	var lids []int64
	var shorts []string
	clean := make([]string, 0, len(refs))
	for _, r := range refs {
		s := strings.TrimSpace(r)
		if s == "" {
			continue
		}
		clean = append(clean, s)
		if id, err := ids.Parse(ids.Listing, s); err == nil {
			lids = append(lids, id)
		} else {
			shorts = append(shorts, strings.ToLower(s))
		}
	}
	if len(clean) > MaxRouteSellers {
		return nil, httpx.BadRequest(fmt.Sprintf("每份名单最多 %d 个卖家", MaxRouteSellers))
	}
	if shorts == nil {
		shorts = []string{}
	}
	byID, byShort, err := loadListings(ctx, q, lids, shorts)
	if err != nil {
		return nil, err
	}
	out := []RouteSeller{}
	seen := map[int64]bool{}
	for _, s := range clean {
		var l *listingRow
		if id, err := ids.Parse(ids.Listing, s); err == nil {
			l = byID[id]
		} else {
			l = byShort[strings.ToLower(s)]
		}
		if l == nil {
			return nil, httpx.BadRequest("挂牌 " + s + " 不存在：请从报价表或「用过的卖家」里选")
		}
		if l.OwnerID == uid || l.SellerID == uid {
			return nil, httpx.BadRequest("不能选择自己，智能路由不会选自己的挂牌")
		}
		if seen[l.RouteSellerID] {
			continue
		}
		seen[l.RouteSellerID] = true
		out = append(out, RouteSeller{SellerID: l.RouteSellerID, Via: l.ShortCode})
	}
	return out, nil
}

// SellerRef 是展示给买家的一个卖家（不含卖家 ID）：ref 是挂牌短码，display_name 同报价表的卖家展示名。
type SellerRef struct {
	Ref         string `json:"ref"`
	DisplayName string `json:"display_name"`
}

// RouteSellerSQL 是卖家名单用的「路由卖家」（要求查询里 l = listings、a = assets）：平台采购挂牌（po_item_id 非空）
// 取挂牌主体 = 平台自营卖家，其余取资产所有者。网关在售表（gateway.Listing.RouteSellerID）用同一表达式，两边只比这一个身份。
const RouteSellerSQL = `CASE WHEN l.po_item_id IS NOT NULL THEN l.seller_id ELSE COALESCE(a.seller_id, l.seller_id) END`

// sellerDisplaySQL 是名单里的卖家展示名（要求查询里 u = 挂牌卖家 users、a = assets、sp = 挂牌卖家 seller_profiles）：
// 自营（平台采购挂牌，或挂牌卖家是平台自营卖家）一律为平台账号昵称，没有时「SpeedToken 自营」——同一个路由卖家只有一个名字；
// 其余同报价表（market.poAssetName）：昵称，没有时用资产名。
const sellerDisplaySQL = `CASE WHEN l.po_item_id IS NOT NULL OR COALESCE(sp.is_self_operated, false)
	THEN COALESCE(NULLIF(u.nickname, ''), 'SpeedToken 自营') ELSE COALESCE(NULLIF(u.nickname, ''), a.name) END`

// SellerDisplayNames 按挂牌短码取卖家展示名。
func SellerDisplayNames(ctx context.Context, q db.Querier, shorts []string) (map[string]string, error) {
	out := map[string]string{}
	if len(shorts) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT l.short_code, `+sellerDisplaySQL+`
		FROM listings l JOIN users u ON u.id = l.seller_id LEFT JOIN assets a ON a.id = l.asset_id
		LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		WHERE l.short_code = ANY($1)`, shorts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s, n string
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}

// RecentSeller 是「用过的卖家」一行。
type RecentSeller struct {
	SellerRef
	Models []string `json:"models"`
	Calls  int64    `json:"calls"`
	// SelfOperated：这一行是平台自营（平台自有资产挂牌与平台采购挂牌合并成一行）；排除它 = 排除全部自营挂牌。
	SelfOperated bool `json:"self_operated"`
}

// RecentSellers 返回买家最近 30 天调用过的卖家（按路由卖家 RouteSellerSQL 合并：平台采购挂牌归到平台自营那一行，
// 不归到供应商，不会把供应商与自营并成一行而暴露货源；调用次数多的在前，最多 50 个）。只看最近 5000 次调用，不扫全表。
func RecentSellers(ctx context.Context, q db.Querier, uid int64) ([]RecentSeller, error) {
	rows, err := q.Query(ctx, `
		WITH recent AS (
		  SELECT listing_id FROM usage_records
		   WHERE user_id = $1 AND listing_id IS NOT NULL AND request_time > now() - interval '30 days'
		   ORDER BY request_time DESC LIMIT 5000),
		per AS (SELECT listing_id, count(*) AS n FROM recent GROUP BY listing_id)
		SELECT `+RouteSellerSQL+`, COALESCE(a.seller_id, l.seller_id), l.short_code, l.model_code, `+sellerDisplaySQL+`,
		       (l.po_item_id IS NOT NULL OR COALESCE(sp.is_self_operated, false)), per.n
		  FROM per JOIN listings l ON l.id = per.listing_id
		  JOIN users u ON u.id = l.seller_id
		  LEFT JOIN assets a ON a.id = l.asset_id
		  LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		 ORDER BY per.n DESC, l.id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idx := map[int64]int{}
	out := []RecentSeller{}
	for rows.Next() {
		var owner, assetOwner, n int64
		var short, model, name string
		var selfOp bool
		if err := rows.Scan(&owner, &assetOwner, &short, &model, &name, &selfOp, &n); err != nil {
			return nil, err
		}
		if owner == uid || assetOwner == uid {
			continue // 自己的挂牌（含自己供货的平台采购挂牌）：智能路由本来就不选
		}
		i, ok := idx[owner]
		if !ok {
			if len(out) >= MaxRouteSellers {
				continue
			}
			idx[owner] = len(out)
			out = append(out, RecentSeller{SellerRef: SellerRef{Ref: short, DisplayName: name}, Models: []string{}, SelfOperated: selfOp})
			i = len(out) - 1
		}
		out[i].Calls += n
		if !contains(out[i].Models, model) {
			out[i].Models = append(out[i].Models, model)
		}
	}
	return out, rows.Err()
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// RoutePrefsDTO 是一份偏好的展示（null = 没设）。
type RoutePrefsDTO struct {
	AllowSellers   []SellerRef      `json:"allow_sellers"`
	ExcludeSellers []SellerRef      `json:"exclude_sellers"`
	MaxPriceIn     *int64           `json:"max_price_in_micros_per_m"`
	MaxPriceOut    *int64           `json:"max_price_out_micros_per_m"`
	ModelCaps      []ModelCapInput  `json:"model_caps"`
	Sort           *string          `json:"sort"`
	NoRetention    *bool            `json:"no_retention"`
	NoTraining     *bool            `json:"no_training"`
	VendorCaps     map[string]int64 `json:"vendor_caps"` // 厂商 → 比例 ppm（只含 < 10 折的项）；null = 没设
}

// PrefsView 把存储形状转成展示（卖家名单补上展示名）。
func PrefsView(ctx context.Context, q db.Querier, p *RoutePrefs) (RoutePrefsDTO, error) {
	var out RoutePrefsDTO
	if p == nil {
		return out, nil
	}
	out.MaxPriceIn, out.MaxPriceOut, out.Sort, out.NoRetention, out.NoTraining = p.MaxPriceIn, p.MaxPriceOut, p.Sort, p.NoRetention, p.NoTraining
	if p.VendorCaps != nil {
		out.VendorCaps = map[string]int64{}
		for v, r := range *p.VendorCaps {
			out.VendorCaps[v] = r
		}
	}
	if p.ModelCaps != nil {
		out.ModelCaps = []ModelCapInput{}
		for code, c := range *p.ModelCaps {
			out.ModelCaps = append(out.ModelCaps, ModelCapInput{ModelCode: code, In: c.In, Out: c.Out})
		}
		sort.Slice(out.ModelCaps, func(i, j int) bool { return out.ModelCaps[i].ModelCode < out.ModelCaps[j].ModelCode })
	}
	if p.AllowSellers != nil || p.ExcludeSellers != nil {
		var shorts []string
		for _, list := range []*[]RouteSeller{p.AllowSellers, p.ExcludeSellers} {
			if list != nil {
				for _, seller := range *list {
					shorts = append(shorts, seller.Via)
				}
			}
		}
		names, err := SellerDisplayNames(ctx, q, shorts)
		if err != nil {
			return out, err
		}
		refs := func(list *[]RouteSeller) []SellerRef {
			if list == nil {
				return nil
			}
			out := make([]SellerRef, 0, len(*list))
			for _, s := range *list {
				out = append(out, SellerRef{Ref: s.Via, DisplayName: names[s.Via]})
			}
			return out
		}
		out.AllowSellers, out.ExcludeSellers = refs(p.AllowSellers), refs(p.ExcludeSellers)
	}
	return out, nil
}

// AccountRoutePrefs 读账号级 route_prefs（没有行或没设为 nil）。
func AccountRoutePrefs(ctx context.Context, q db.Querier, uid int64) (*RoutePrefs, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT route_prefs FROM routing_prefs WHERE user_id = $1`, uid).Scan(&raw)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseRoutePrefs(raw), nil
}

// SaveAccountRoutePrefs 写账号级 route_prefs（没有 routing_prefs 行时按默认值建一行）。
func SaveAccountRoutePrefs(ctx context.Context, q db.Querier, uid int64, p *RoutePrefs) error {
	_, err := q.Exec(ctx, `INSERT INTO routing_prefs (user_id, route_source, allow_overhead, self_only, route_prefs)
		VALUES ($1, $2, false, false, $3::jsonb)
		ON CONFLICT (user_id) DO UPDATE SET route_prefs = $3::jsonb, updated_at = now()`, uid, enum.RouteAny, marshalPrefs(p))
	return err
}

// ---- Key 级接口：GET / PUT /api/console/buy/keys/{id}/route-prefs ----

// KeyPrefsDTO 是 Key 级偏好的展示：key 是这把 Key 自己设的（null 项 = 沿用账号级），account 是账号级，effective 是合并后的生效值。
type KeyPrefsDTO struct {
	KeyID     string        `json:"key_id"`
	Key       RoutePrefsDTO `json:"key"`
	Account   RoutePrefsDTO `json:"account"`
	Effective RoutePrefsDTO `json:"effective"`
}

type keyPrefsReq struct {
	PrefsInput
	Reset bool `json:"reset"` // true：清空 Key 级（全部沿用账号级），其余字段忽略
}

func keyRoutePrefs(ctx context.Context, q db.Querier, keyID int64, forUpdate bool) (*RoutePrefs, error) {
	sql := `SELECT route_prefs FROM api_keys WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	var raw []byte
	if err := q.QueryRow(ctx, sql, keyID).Scan(&raw); err != nil {
		return nil, err
	}
	return ParseRoutePrefs(raw), nil
}

// effectiveView 是合并后的生效值展示（每一项都给出值）。
func effectiveView(ctx context.Context, q db.Querier, acct, key *RoutePrefs) (RoutePrefsDTO, error) {
	merged := RoutePrefs{}
	pickAll := func(get func(*RoutePrefs) bool) *RoutePrefs {
		if key != nil && get(key) {
			return key
		}
		if acct != nil && get(acct) {
			return acct
		}
		return nil
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.AllowSellers != nil }); p != nil {
		merged.AllowSellers = p.AllowSellers
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.ExcludeSellers != nil }); p != nil {
		merged.ExcludeSellers = p.ExcludeSellers
	} else {
		merged.ExcludeSellers = &[]RouteSeller{}
	}
	zero, f, bal := int64(0), false, SortBalanced
	merged.MaxPriceIn, merged.MaxPriceOut, merged.Sort, merged.NoRetention, merged.NoTraining = &zero, &zero, &bal, &f, &f
	if p := pickAll(func(p *RoutePrefs) bool { return p.MaxPriceIn != nil }); p != nil {
		merged.MaxPriceIn = p.MaxPriceIn
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.MaxPriceOut != nil }); p != nil {
		merged.MaxPriceOut = p.MaxPriceOut
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.ModelCaps != nil }); p != nil {
		merged.ModelCaps = p.ModelCaps
	} else {
		merged.ModelCaps = &map[string]PriceCap{}
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.Sort != nil }); p != nil {
		merged.Sort = p.Sort
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.NoRetention != nil }); p != nil {
		merged.NoRetention = p.NoRetention
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.NoTraining != nil }); p != nil {
		merged.NoTraining = p.NoTraining
	}
	if p := pickAll(func(p *RoutePrefs) bool { return p.VendorCaps != nil }); p != nil {
		merged.VendorCaps = p.VendorCaps
	} else {
		merged.VendorCaps = &map[string]int64{}
	}
	return PrefsView(ctx, q, &merged)
}

func (s *service) keyPrefsView(ctx context.Context, k *Key, keyPrefs *RoutePrefs) (KeyPrefsDTO, error) {
	out := KeyPrefsDTO{KeyID: ids.Format(ids.APIKey, k.ID)}
	acct, err := AccountRoutePrefs(ctx, s.d.DB, k.UserID)
	if err != nil {
		return out, err
	}
	if out.Key, err = PrefsView(ctx, s.d.DB, keyPrefs); err != nil {
		return out, err
	}
	if out.Account, err = PrefsView(ctx, s.d.DB, acct); err != nil {
		return out, err
	}
	out.Effective, err = effectiveView(ctx, s.d.DB, acct, keyPrefs)
	return out, err
}

func (s *service) getKeyPrefs(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	k, err := get(r.Context(), s.d.DB, uid, kid, false)
	if err != nil {
		return err
	}
	kp, err := keyRoutePrefs(r.Context(), s.d.DB, k.ID, false)
	if err != nil {
		return err
	}
	v, err := s.keyPrefsView(r.Context(), k, kp)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

// putKeyPrefs 部分更新这把 Key 的路由偏好（字段出现且为 null = 改回沿用账号级；reset = 全部沿用账号级）。
func (s *service) putKeyPrefs(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	var req keyPrefsReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	if !req.Reset && !req.Any() {
		return httpx.BadRequest("至少传一项偏好，或 reset: true")
	}
	ctx := r.Context()
	var k *Key
	var next *RoutePrefs
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var err error
		if k, err = get(ctx, tx, uid, kid, true); err != nil {
			return err
		}
		before, err := keyRoutePrefs(ctx, tx, k.ID, false)
		if err != nil {
			return err
		}
		if req.Reset {
			next = nil
		} else if next, err = ApplyPrefsInput(ctx, tx, uid, before, req.PrefsInput); err != nil {
			return err
		}
		if next.Empty() {
			next = nil
		}
		if _, err := tx.Exec(ctx, `UPDATE api_keys SET route_prefs = $2::jsonb, version = version + 1, updated_at = now() WHERE id = $1`,
			k.ID, marshalPrefs(next)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "api_key.route_prefs", ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, k.ID),
			Before: map[string]any{"route_prefs": before}, After: map[string]any{"route_prefs": next}})
	})
	if err != nil {
		return err
	}
	v, err := s.keyPrefsView(ctx, k, next)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}
