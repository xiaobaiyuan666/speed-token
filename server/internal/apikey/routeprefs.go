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

// 路由偏好：账号级（routing_prefs.route_prefs）与 Key 级（api_keys.route_prefs）。
//
//   - 排除卖家：按「路由卖家」（RouteSellerSQL）排除：普通挂牌 = 资产所有者；平台采购挂牌 = 平台自营卖家（不是供应商）。
//     平台采购挂牌对买家展示为「SpeedToken 自营」、不公开供应商（02 §自营，照词元所），所以排除它就是排除整个自营
//     （平台自有资产挂牌与各供应商的采购挂牌一起），不会连带排除供应商自己开的挂牌，也不能借此反推供应商。
//     买家从「用过的卖家」或模型详情报价表里挑，传的是挂牌短码（或 lst_ ID），这里解析成路由卖家存下，via 留着那个短码只做展示（卖家 ID 不对买家公开）。
//   - 单价上限：输入、输出单价（微元 / 百万 token）各一个全局上限，另可按模型设（按模型的覆盖全局；0 = 不限）。
//   - 排序：balanced（默认 = 原智能路由权重）/ price（综合单价从低到高）/ ttft（24 小时首字延迟 P50 从低到高）/ throughput（输出吞吐从高到低）。
//     Key 级自定义路由的优先级与权重优先于排序。
//   - 只用数据政策声明「不留存」/「不用于训练」的挂牌（未声明的不算）。
//   -：排序新增 stable（稳定优先：同一层级内 24 小时成功率从高到低、再首字延迟 P50 从低到高）；
//     折扣上限 vendor_caps（厂商 → 比例 ppm，100000～1000000、步长 50000，即 1～10 折、步长 0.5 折）：挂牌综合单价（同市场比价权重，
//     与「单价上限」一样按挂牌标价，不含附加提示词）超过「该模型官方参考价综合单价 × 比例」的不参与路由；厂商取模型目录 vendor 原值；
//     比例 1000000（10 折）= 不限，存库时去掉；没有官方参考价（输入或输出参考价为 0）的模型不受限。
//
// Key 级逐项覆盖账号级：某项在 Key 级出现（含 0、false、空数组）就以 Key 级为准，没出现沿用账号级。
// 网关在鉴权那一次查询里把两份 JSON 一起读出，用 EffectivePrefs 合并；挂牌被偏好筛空时返回 503 并写明是哪一项（不悄悄放宽）。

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
	MaxExcludeSellers = 50
	MaxModelCaps      = 50
	MaxPriceCap       = 1_000_000_000_000 // 每百万 token 100 万元，防误填
	MaxFallbackModels = 2                 // 跨模型回退链：每个模型最多 2 个备用模型
	MaxVendorCaps     = 50
	// 折扣上限：比例 ppm 的范围与步长（1～10 折，步长 0.5 折）；VendorCapNone = 10 折 = 不限。
	VendorCapMin  = 100_000
	VendorCapNone = 1_000_000
	VendorCapStep = 50_000
)

// ExcludedSeller 是一条「排除卖家」。
type ExcludedSeller struct {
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
	ExcludeSellers *[]ExcludedSeller    `json:"exclude_sellers,omitempty"`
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
	return p == nil || (p.ExcludeSellers == nil && p.MaxPriceIn == nil && p.MaxPriceOut == nil && p.ModelCaps == nil &&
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
	return in.ExcludeSellers != nil || in.MaxPriceIn != nil || in.MaxPriceOut != nil || in.ModelCaps != nil ||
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
	if in.ExcludeSellers != nil {
		out.ExcludeSellers = nil
		if !isNull(in.ExcludeSellers) {
			var refs []string
			if json.Unmarshal(in.ExcludeSellers, &refs) != nil {
				return nil, httpx.BadRequest("exclude_sellers 须是挂牌短码数组（从报价表或「用过的卖家」里选）")
			}
			list, err := resolveSellerRefs(ctx, q, uid, refs)
			if err != nil {
				return nil, err
			}
			out.ExcludeSellers = &list
		}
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

// resolveSellerRefs 把挂牌短码 / lst_ ID 解析成资产所有者（同一所有者只留第一条）。
func resolveSellerRefs(ctx context.Context, q db.Querier, uid int64, refs []string) ([]ExcludedSeller, error) {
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
	if len(clean) > MaxExcludeSellers {
		return nil, httpx.BadRequest(fmt.Sprintf("排除的卖家最多 %d 个", MaxExcludeSellers))
	}
	if shorts == nil {
		shorts = []string{}
	}
	byID, byShort, err := loadListings(ctx, q, lids, shorts)
	if err != nil {
		return nil, err
	}
	out := []ExcludedSeller{}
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
			return nil, httpx.BadRequest("不需要排除自己：智能路由本来就不会选自己的挂牌")
		}
		if seen[l.RouteSellerID] {
			continue
		}
		seen[l.RouteSellerID] = true
		out = append(out, ExcludedSeller{SellerID: l.RouteSellerID, Via: l.ShortCode})
	}
	return out, nil
}

// SellerRef 是展示给买家的一个卖家（不含卖家 ID）：ref 是挂牌短码，display_name 同报价表的卖家展示名。
type SellerRef struct {
	Ref         string `json:"ref"`
	DisplayName string `json:"display_name"`
}

// RouteSellerSQL 是排除卖家用的「路由卖家」（要求查询里 l = listings、a = assets）：平台采购挂牌（po_item_id 非空）
// 取挂牌主体 = 平台自营卖家，其余取资产所有者。网关在售表（gateway.Listing.RouteSellerID）用同一表达式，两边只比这一个身份。
const RouteSellerSQL = `CASE WHEN l.po_item_id IS NOT NULL THEN l.seller_id ELSE COALESCE(a.seller_id, l.seller_id) END`

// sellerDisplaySQL 是「排除卖家」里的卖家展示名（要求查询里 u = 挂牌卖家 users、a = assets、sp = 挂牌卖家 seller_profiles）：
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
			if len(out) >= MaxExcludeSellers {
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
	ExcludeSellers []SellerRef      `json:"exclude_sellers"`
	MaxPriceIn     *int64           `json:"max_price_in_micros_per_m"`
	MaxPriceOut    *int64           `json:"max_price_out_micros_per_m"`
	ModelCaps      []ModelCapInput  `json:"model_caps"`
	Sort           *string          `json:"sort"`
	NoRetention    *bool            `json:"no_retention"`
	NoTraining     *bool            `json:"no_training"`
	VendorCaps     map[string]int64 `json:"vendor_caps"` // 厂商 → 比例 ppm（只含 < 10 折的项）；null = 没设
}

// PrefsView 把存储形状转成展示（排除卖家补上展示名）。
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
	if p.ExcludeSellers != nil {
		out.ExcludeSellers = []SellerRef{}
		shorts := make([]string, 0, len(*p.ExcludeSellers))
		for _, s := range *p.ExcludeSellers {
			shorts = append(shorts, s.Via)
		}
		names, err := SellerDisplayNames(ctx, q, shorts)
		if err != nil {
			return out, err
		}
		for _, s := range *p.ExcludeSellers {
			out.ExcludeSellers = append(out.ExcludeSellers, SellerRef{Ref: s.Via, DisplayName: names[s.Via]})
		}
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
	if p := pickAll(func(p *RoutePrefs) bool { return p.ExcludeSellers != nil }); p != nil {
		merged.ExcludeSellers = p.ExcludeSellers
	} else {
		merged.ExcludeSellers = &[]ExcludedSeller{}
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
