package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
)

// 账号与 Key 的路由偏好、按模型能力选择挂牌。
//
// 候选集的筛选顺序（smartPlanEx）：拦截名单 → 本人 → 只用官方直连 → 只用自营 → 【路由偏好：放行和排除卖家、单价上限、只用不留存、只用不训练】
// → 附加提示词 → 赠金限定 → 排除已试 → 协议硬限制 → 请求长度和能力 → Responses 原生优先 → 【排序 / 缓存亲和】。
// 任何一道把候选集筛空都返回 503 并写明是哪一项（不悄悄放宽）。Key 级自定义路由里与偏好、能力冲突的挂牌跳过（同其他硬约束）。
// 「模型名@短码」是买家明确指定的挂牌，不受这些偏好与能力筛选限制（同 allow_overhead）。

// keepL 留下满足 f 的挂牌（新切片）。
func keepL(in []*Listing, f func(*Listing) bool) []*Listing {
	var out []*Listing
	for _, l := range in {
		if f(l) {
			out = append(out, l)
		}
	}
	return out
}

var (
	errPrefAllowEmpty       = newErr(httpx.CodeNoAvailableChannel, "路由配置「只选这些卖家」的放行名单为空，请添加卖家或关闭此限制")
	errPrefAllowUnavailable = newErr(httpx.CodeNoAvailableChannel, "路由配置「只选这些卖家」的放行名单中，没有符合当前条件的可用挂牌")
	errPrefExcluded         = newErr(httpx.CodeNoAvailableChannel, "路由配置「排除卖家」把该模型当前的可用挂牌全部排除了：请在「路由配置」里少排除几个卖家，或用「模型名@短码」指定挂牌")
	errPrefNoRetention      = newErr(httpx.CodeNoAvailableChannel, "已开启路由配置「只用声明不留存数据的挂牌」，该模型当前没有这样的可用挂牌（没有声明数据政策的挂牌不算）；不会改走其他挂牌")
	errPrefNoTraining       = newErr(httpx.CodeNoAvailableChannel, "已开启路由配置「只用声明不用于训练的挂牌」，该模型当前没有这样的可用挂牌（没有声明数据政策的挂牌不算）；不会改走其他挂牌")

	errCapTools  = newErr(httpx.CodeNoAvailableChannel, "请求用到了工具调用（tools），该模型当前没有支持工具调用的可用挂牌（已核实不支持的挂牌不会被选）")
	errCapVision = newErr(httpx.CodeNoAvailableChannel, "请求里有图片输入，该模型当前没有支持图片输入的可用挂牌（已核实不支持的挂牌不会被选）")
	errCapJSON   = newErr(httpx.CodeNoAvailableChannel, "请求要求 JSON 输出（response_format），该模型当前没有支持 JSON 模式的可用挂牌（已核实不支持的挂牌不会被选）")
)

// errPrefVendor 是折扣上限把候选集筛空时的错误（写明生效的折扣）。
func errPrefVendor(vendor string, ratio int64) *apiErr {
	return newErr(httpx.CodeNoAvailableChannel, fmt.Sprintf("路由配置「折扣上限」（%s 最高 %s 折）下该模型当前没有可用挂牌：请调高折扣上限，或用「模型名@短码」指定挂牌",
		vendor, discountText(ratio)))
}

// discountText 把比例 ppm 写成「N 折」的 N（步长 0.5 折：500000 → 5，650000 → 6.5）。
func discountText(ratio int64) string {
	t := ratio / 50_000 // 0.5 折的个数
	if t%2 == 0 {
		return fmt.Sprint(t / 2)
	}
	return fmt.Sprintf("%d.5", t/2)
}

// vendorCap 返回本次模型生效的折扣上限：比例（ppm）与官方参考价综合单价；不限时 ok = false。
// 综合单价权重同市场比价（composite_price_weights）；没有官方参考价（任一项为 0）的模型不受限。
func (x *exchange) vendorCap() (ratio, ref, wIn, wOut int64, ok bool) {
	ratio = x.c.Prefs.VendorCapFor(x.model.Vendor)
	if ratio <= 0 || x.model.RefIn <= 0 || x.model.RefOut <= 0 {
		return 0, 0, 0, 0, false
	}
	wIn, wOut = x.g.compositeWeights(x.ctx)
	return ratio, composite(wIn, wOut, x.model.RefIn, x.model.RefOut), wIn, wOut, true
}

// composite 是综合单价（同 market.Weights.Composite：加权平均、四舍五入）。
func composite(wIn, wOut, in, out int64) int64 {
	den := wIn + wOut
	if den <= 0 {
		return 0
	}
	return (wIn*in + wOut*out + den/2) / den
}

// discountOK 判断挂牌综合单价是否 ≤ 官方参考综合单价 × 比例（整数比较，不丢精度）。
func discountOK(l *Listing, ratio, ref, wIn, wOut int64) bool {
	return composite(wIn, wOut, l.PriceIn, l.PriceOut)*1_000_000 <= ref*ratio
}

// errPrefPrice 是单价上限把候选集筛空时的错误（写明生效的上限）。
func errPrefPrice(in, out int64) *apiErr {
	parts := ""
	if in > 0 {
		parts += "输入 ≤ ¥" + money.FormatUnitPrice(money.UnitPrice(in))
	}
	if out > 0 {
		if parts != "" {
			parts += "、"
		}
		parts += "输出 ≤ ¥" + money.FormatUnitPrice(money.UnitPrice(out))
	}
	return newErr(httpx.CodeNoAvailableChannel, fmt.Sprintf("路由配置「单价上限」（%s / 百万 token）下该模型当前没有可用挂牌：请调高上限，或用「模型名@短码」指定挂牌", parts))
}

// priceOK 判断挂牌单价是否在上限内（0 = 不限）。
func priceOK(l *Listing, in, out int64) bool {
	return (in <= 0 || l.PriceIn <= in) && (out <= 0 || l.PriceOut <= out)
}

// prefOK 判断单个挂牌是否满足买家的路由偏好（自定义路由逐个跳过时用）。
func (x *exchange) prefOK(l *Listing) bool {
	p := &x.c.Prefs
	if p.ExcludeSellers[l.RouteSellerID] || (p.AllowSellers != nil && !p.AllowSellers[l.RouteSellerID]) { // 只比路由卖家
		return false
	}
	in, out := p.CapFor(x.model.Code)
	if !priceOK(l, in, out) {
		return false
	}
	if ratio, ref, wIn, wOut, ok := x.vendorCap(); ok && !discountOK(l, ratio, ref, wIn, wOut) {
		return false
	}
	return (!p.NoRetention || l.NoRetention) && (!p.NoTraining || l.NoTraining)
}

// prefFilter 按路由偏好筛候选集；筛空时返回是哪一项。
func (x *exchange) prefFilter(c []*Listing) ([]*Listing, *apiErr) {
	p := &x.c.Prefs
	if p.AllowSellers != nil {
		if c = keepL(c, func(l *Listing) bool { return p.AllowSellers[l.RouteSellerID] }); len(c) == 0 {
			return nil, errPrefAllowUnavailable
		}
	}
	if len(p.ExcludeSellers) > 0 {
		if c = keepL(c, func(l *Listing) bool { return !p.ExcludeSellers[l.RouteSellerID] }); len(c) == 0 {
			return nil, errPrefExcluded
		}
	}
	if in, out := p.CapFor(x.model.Code); in > 0 || out > 0 {
		if c = keepL(c, func(l *Listing) bool { return priceOK(l, in, out) }); len(c) == 0 {
			return nil, errPrefPrice(in, out)
		}
	}
	if ratio, ref, wIn, wOut, ok := x.vendorCap(); ok {
		if c = keepL(c, func(l *Listing) bool { return discountOK(l, ratio, ref, wIn, wOut) }); len(c) == 0 {
			return nil, errPrefVendor(x.model.Vendor, ratio)
		}
	}
	if p.NoRetention {
		if c = keepL(c, func(l *Listing) bool { return l.NoRetention }); len(c) == 0 {
			return nil, errPrefNoRetention
		}
	}
	if p.NoTraining {
		if c = keepL(c, func(l *Listing) bool { return l.NoTraining }); len(c) == 0 {
			return nil, errPrefNoTraining
		}
	}
	return c, nil
}

// ---- 按能力路由 ----

// 能力核实状态（listings.cap_*，迁移 20261122000001 的口径）。
const (
	capUnknown     int16 = 0
	capDeclared    int16 = 1
	capVerified    int16 = 2
	capUnsupported int16 = 3
)

// needCaps 是请求用到的能力。
type needCaps struct{ tools, vision, json bool }

func (n needCaps) any() bool { return n.tools || n.vision || n.json }

// detectCaps 看请求体用到了哪些能力：工具（tools / functions 非空）、图片输入（消息内容里有 image_url / image / input_image 块）、
// JSON 模式（chat 的 response_format、Responses 的 text.format 为 json_object / json_schema）。向量、重排不看。
func detectCaps(ct int16, body map[string]json.RawMessage) needCaps {
	var n needCaps
	if enum.IsEmbedLike(ct) {
		return n
	}
	n.tools = nonEmptyArray(body["tools"]) || nonEmptyArray(body["functions"])
	switch ct {
	case enum.CallResponses:
		var t struct {
			Format struct {
				Type string `json:"type"`
			} `json:"format"`
		}
		_ = json.Unmarshal(body["text"], &t)
		n.json = t.Format.Type == "json_object" || t.Format.Type == "json_schema"
		n.vision = hasImage(body["input"])
	default:
		var rf struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(body["response_format"], &rf)
		n.json = rf.Type == "json_object" || rf.Type == "json_schema"
		n.vision = hasImage(body["messages"]) || hasImage(body["system"])
	}
	return n
}

func nonEmptyArray(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' {
		return false
	}
	return len(bytes.TrimSpace(raw[1:len(raw)-1])) > 0
}

var imageTypes = map[string]bool{"image_url": true, "image": true, "input_image": true}

// hasImage 判断内容里有没有图片块。先做子串预检（绝大多数请求没有 "image"，不必整体解析），有才按结构确认（只认 type 字段，正文里出现 image 不算）。
func hasImage(raw json.RawMessage) bool {
	if len(raw) == 0 || !bytes.Contains(raw, []byte("image")) {
		return false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	return walkImage(v, 0)
}

func walkImage(v any, depth int) bool {
	if depth > 8 {
		return false
	}
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t["type"].(string); ok && imageTypes[s] {
			return true
		}
		for _, c := range t {
			if walkImage(c, depth+1) {
				return true
			}
		}
	case []any:
		for _, c := range t {
			if walkImage(c, depth+1) {
				return true
			}
		}
	}
	return false
}

// capKeep 按一项能力筛：核实不支持（3）一律不选；有核实支持（2）的只在 2 里选；都没有 2 时退回未声明 / 待核实（0、1）。
func capKeep(c []*Listing, get func(*Listing) int16) []*Listing {
	var verified, rest []*Listing
	for _, l := range c {
		switch get(l) {
		case capUnsupported:
		case capVerified:
			verified = append(verified, l)
		default:
			rest = append(rest, l)
		}
	}
	if len(verified) > 0 {
		return verified
	}
	return rest
}

// 一项已核实的能力不能弥补另一项明确不支持的能力。先求所有硬限制的交集，
// 再按工具、图片、JSON 的顺序在能接单的挂牌里优先选已核实的。
func (n needCaps) unsupported(l *Listing) *apiErr {
	switch {
	case n.tools && l.CapTools == capUnsupported:
		return errCapTools
	case n.vision && l.CapVision == capUnsupported:
		return errCapVision
	case n.json && l.CapJSON == capUnsupported:
		return errCapJSON
	}
	return nil
}

func capFilter(c []*Listing, n needCaps) ([]*Listing, *apiErr) {
	if !n.any() {
		return c, nil
	}
	var reason *apiErr
	c = keepL(c, func(l *Listing) bool {
		err := n.unsupported(l)
		// 返回最后一道筛空候选集的能力，与挂牌顺序无关。
		if err == errCapJSON || (err == errCapVision && reason != errCapJSON) || reason == nil {
			reason = err
		}
		return err == nil
	})
	if len(c) == 0 {
		return nil, reason
	}
	if n.tools {
		c = capKeep(c, func(l *Listing) int16 { return l.CapTools })
	}
	if n.vision {
		c = capKeep(c, func(l *Listing) int16 { return l.CapVision })
	}
	if n.json {
		c = capKeep(c, func(l *Listing) int16 { return l.CapJSON })
	}
	return c, nil
}

// ---- 排序 ----

// sortCands 按排序方式给候选排序（原地，返回是否排了）：兜底层（route_tier）仍排在最后；同值按挂牌 ID。
// price：综合单价（w.In × 输入 + w.Out × 输出）从低到高；ttft：24 小时首字延迟 P50 从低到高；throughput：输出吞吐从高到低；
// stable：24 小时成功率从高到低，同成功率再按首字延迟 P50 从低到高（没有首字延迟样本的在后）。
// 没有样本（0；成功率为 -1）的排在有样本的后面。balanced 不排（原智能路由加权随机）。
func sortCands(c []*Listing, mode string, wIn, wOut int64) bool {
	var key func(l *Listing) (int64, bool) // 值、是否有值；值小的在前
	switch mode {
	case apikey.SortStable:
		// 成功率（ppm，≤ 1e6）为主键、首字延迟为次键合成一个值：-(成功率 × 2^31) + 首字延迟（没有样本记最大值排后）
		key = func(l *Listing) (int64, bool) {
			t := int64(l.TTFTp50)
			if t <= 0 {
				t = 1<<31 - 1
			}
			return -int64(l.SuccessPPM)<<31 + t, l.SuccessPPM >= 0
		}
	case apikey.SortPrice:
		key = func(l *Listing) (int64, bool) { return wIn*l.PriceIn + wOut*l.PriceOut, true }
	case apikey.SortTTFT:
		key = func(l *Listing) (int64, bool) { return int64(l.TTFTp50), l.TTFTp50 > 0 }
	case apikey.SortThroughput:
		key = func(l *Listing) (int64, bool) { return -int64(l.TPSMilli), l.TPSMilli > 0 }
	default:
		return false
	}
	sort.SliceStable(c, func(i, j int) bool {
		a, b := c[i], c[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		ka, oka := key(a)
		kb, okb := key(b)
		if oka != okb {
			return oka
		}
		if ka != kb {
			return ka < kb
		}
		return a.ID < b.ID
	})
	return true
}
