package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
)

// POInput 是新建、修改采购单的请求体（草稿）。
type POInput struct {
	SupplierID         string               `json:"supplier_id"`
	SupplierType       *enum.SupplierType   `json:"supplier_type"`
	PaymentTerms       *enum.POPaymentTerms `json:"payment_terms"`
	PrepayTotalMicros  int64                `json:"prepay_total_micros"`
	TrancheAmount      *int64               `json:"tranche_amount_micros"`
	TrancheTriggerPPM  *int64               `json:"tranche_trigger_ppm"`
	LowBalanceAlert    int64                `json:"low_balance_alert_micros"`
	ValidFrom          time.Time            `json:"valid_from"`
	ValidTo            time.Time            `json:"valid_to"`
	UnusedPolicy       *enum.POUnusedPolicy `json:"unused_policy"`
	ExtendDays         *int                 `json:"extend_days"`
	OverageAllowed     bool                 `json:"overage_allowed"`
	QualityTerms       string               `json:"quality_terms"`
	QualityRules       json.RawMessage      `json:"quality_rules"` // 结构化质量扣款规则，缺省取系统设置 po_quality_defaults
	DataTerms          json.RawMessage      `json:"data_terms"`
	Remark             string               `json:"remark"`
	Items              []ItemInput          `json:"items"`
	rules              QualityRules
	supplierID         int64
	terms, unused, typ int16
}

// ItemInput 是一行采购明细：按供应商的开放挂牌（资产 × 模型）发起。
type ItemInput struct {
	SourceListingID   string `json:"source_listing_id"`
	CostIn            int64  `json:"cost_in_micros_per_m"`
	CostOut           int64  `json:"cost_out_micros_per_m"`
	CostCacheRead     *int64 `json:"cost_cache_read_micros_per_m"`  // 缺省等于采购输入价
	CostCacheWrite    *int64 `json:"cost_cache_write_micros_per_m"` // 缺省等于采购输入价
	SaleIn            int64  `json:"sale_in_micros_per_m"`
	SaleOut           int64  `json:"sale_out_micros_per_m"`
	SaleCacheRead     *int64 `json:"sale_cache_read_micros_per_m"`
	SaleCacheWrite    *int64 `json:"sale_cache_write_micros_per_m"`
	SaleFloorOverride bool   `json:"sale_floor_override"`
	ReservedRPM       int    `json:"reserved_rpm"`
	ReservedTPM       int    `json:"reserved_tpm"`
	Exclusive         bool   `json:"exclusive"`
	// 参考价折扣：price_mode = ref_discount 时采购价 = 官方参考价 × discount_ppm（四项逐项，四舍五入到 0.0001 元 / 百万 token），
	// 不填 cost_*；草稿按当前参考价试算，提交审批时以当时参考价锁定为采购价快照，之后参考价变动不影响已提交、已签署的单。
	PriceMode   string `json:"price_mode"` // fixed（默认）| ref_discount
	DiscountPPM *int64 `json:"discount_ppm"`
	// 解析结果
	sourceID   int64
	assetID    int64
	model      string
	cost, sale money.Prices
	mode       int16
	ref        *money.Prices
}

func or(p *int64, def int64) int64 {
	if p == nil {
		return def
	}
	return *p
}

func checkUnit(name string, v int64) error {
	if v < 0 {
		return httpx.BadRequest(name + "不能为负")
	}
	if v%int64(money.MinPriceStep) != 0 {
		return httpx.BadRequest(name + "最多 4 位小数（100 微元 / 百万 token 的整数倍）")
	}
	if v > 1_000_000_000_000 {
		return httpx.BadRequest(name + "过大")
	}
	return nil
}

// normalize 校验字段形状并解析 ID、枚举（不查库）。
func (in *POInput) normalize(now time.Time) error {
	id, err := ids.Parse(ids.User, strings.TrimSpace(in.SupplierID))
	if err != nil {
		return httpx.BadRequest("supplier_id 格式不对")
	}
	in.supplierID = id
	in.typ = enum.SupplierServiceProvider
	if in.SupplierType != nil {
		in.typ = int16(*in.SupplierType)
	}
	in.terms = enum.POPrepayTranche // 默认分批预付
	if in.PaymentTerms != nil {
		in.terms = int16(*in.PaymentTerms)
	}
	in.unused = enum.POExtendThenRefund
	if in.UnusedPolicy != nil {
		in.unused = int16(*in.UnusedPolicy)
	}
	switch in.terms {
	case enum.POPostpay:
		if in.PrepayTotalMicros != 0 {
			return httpx.BadRequest("后付月结不填预付总额")
		}
		in.TrancheAmount = nil
	case enum.POPrepayFull, enum.POPrepayTranche:
		if in.PrepayTotalMicros <= 0 || !money.IsFenMultiple(money.Micros(in.PrepayTotalMicros)) {
			return httpx.BadRequest("预付总额必填，且精确到分")
		}
		if in.terms == enum.POPrepayFull {
			in.TrancheAmount = nil
		} else {
			if in.TrancheAmount == nil || *in.TrancheAmount <= 0 || *in.TrancheAmount > in.PrepayTotalMicros || !money.IsFenMultiple(money.Micros(*in.TrancheAmount)) {
				return httpx.BadRequest("分批预付要填每批金额（精确到分，不超过预付总额）")
			}
		}
	}
	if in.TrancheTriggerPPM != nil && (*in.TrancheTriggerPPM < 1 || *in.TrancheTriggerPPM > 1_000_000) {
		return httpx.BadRequest("tranche_trigger_ppm 取 1～1,000,000")
	}
	if in.LowBalanceAlert < 0 {
		return httpx.BadRequest("最低剩余提醒线不能为负")
	}
	if in.ValidFrom.IsZero() || in.ValidTo.IsZero() || !in.ValidTo.After(in.ValidFrom) {
		return httpx.BadRequest("有效期起止必填，且结束晚于开始")
	}
	if !in.ValidTo.After(now) {
		return httpx.BadRequest("有效期结束时间已过")
	}
	if in.ExtendDays != nil && (*in.ExtendDays < 1 || *in.ExtendDays > 365) {
		return httpx.BadRequest("顺延天数取 1～365")
	}
	if len([]rune(in.QualityTerms)) > 5000 || len([]rune(in.Remark)) > 1000 {
		return httpx.BadRequest("质量条款或备注过长")
	}
	if len(in.DataTerms) == 0 || string(in.DataTerms) == "null" {
		in.DataTerms = json.RawMessage(`{}`)
	}
	var obj map[string]any
	if len(in.DataTerms) > 4096 || json.Unmarshal(in.DataTerms, &obj) != nil {
		return httpx.BadRequest("data_terms 须是不超过 4KB 的 JSON 对象")
	}
	if len(in.Items) == 0 || len(in.Items) > 50 {
		return httpx.BadRequest("采购明细 1～50 行")
	}
	seen := map[string]bool{}
	for i := range in.Items {
		it := &in.Items[i]
		lid, err := ids.Parse(ids.Listing, strings.TrimSpace(it.SourceListingID))
		if err != nil {
			return httpx.BadRequest("source_listing_id 格式不对")
		}
		if seen[it.SourceListingID] {
			return httpx.BadRequest("同一个挂牌重复出现在采购明细里")
		}
		seen[it.SourceListingID] = true
		it.sourceID = lid
		switch it.PriceMode {
		case "", "fixed":
			it.mode = PriceFixed
		case "ref_discount":
			it.mode = PriceRefDiscount
		default:
			return httpx.BadRequest("price_mode 取 fixed、ref_discount")
		}
		if it.mode == PriceRefDiscount {
			if it.DiscountPPM == nil || *it.DiscountPPM < 1 || *it.DiscountPPM > 1_000_000 {
				return httpx.BadRequest("参考价折扣定价要填 discount_ppm（1～1,000,000，85 折 = 850000）")
			}
			// 采购价在 resolveItems 里按模型参考价算；这里先放一个占位值让下面的通用校验通过
			it.CostIn, it.CostOut = int64(money.MinPriceStep), int64(money.MinPriceStep)
			it.CostCacheRead, it.CostCacheWrite = nil, nil
		} else {
			it.DiscountPPM = nil
		}
		if it.CostIn <= 0 || it.CostOut <= 0 {
			return httpx.BadRequest("采购输入价、输出价必填且不能为 0")
		}
		it.cost = money.Prices{In: money.UnitPrice(it.CostIn), Out: money.UnitPrice(it.CostOut),
			CacheRead: money.UnitPrice(or(it.CostCacheRead, it.CostIn)), CacheWrite: money.UnitPrice(or(it.CostCacheWrite, it.CostIn))}
		it.sale = money.Prices{In: money.UnitPrice(it.SaleIn), Out: money.UnitPrice(it.SaleOut),
			CacheRead: money.UnitPrice(or(it.SaleCacheRead, it.SaleIn)), CacheWrite: money.UnitPrice(or(it.SaleCacheWrite, it.SaleIn))}
		for _, c := range []struct {
			n string
			v money.UnitPrice
		}{{"采购输入价", it.cost.In}, {"采购输出价", it.cost.Out}, {"采购缓存读取价", it.cost.CacheRead}, {"采购缓存写入价", it.cost.CacheWrite},
			{"售价输入价", it.sale.In}, {"售价输出价", it.sale.Out}, {"售价缓存读取价", it.sale.CacheRead}, {"售价缓存写入价", it.sale.CacheWrite}} {
			if err := checkUnit(c.n, int64(c.v)); err != nil {
				return err
			}
		}
		if it.ReservedRPM <= 0 || it.ReservedTPM <= 0 || it.ReservedRPM > 1_000_000 || it.ReservedTPM > 1_000_000_000 {
			return httpx.BadRequest("预留 RPM、TPM 必须是正整数")
		}
	}
	return nil
}

// SaleCheck 是售价校验的输入（方案 6.2）。
type SaleCheck struct {
	ModelCode       string
	Cost, Sale      money.Prices
	Exclusive       bool
	FloorOverride   bool
	SourceListingID int64
}

// checkSale 校验平台售价：不得低于采购价（四项逐项）、不得高于模型限价上限；非独家且没有豁免时不低于供应商同资产开放挂牌的当前价（四项逐项）。
func checkSale(ctx context.Context, q db.Querier, c SaleCheck, now time.Time) error {
	if c.Sale.In <= 0 || c.Sale.Out <= 0 {
		return httpx.BadRequest(c.ModelCode + "：售价输入价、输出价必填且不能为 0")
	}
	if c.Sale.In < c.Cost.In || c.Sale.Out < c.Cost.Out || c.Sale.CacheRead < c.Cost.CacheRead || c.Sale.CacheWrite < c.Cost.CacheWrite {
		return httpx.BadRequest(c.ModelCode + "：平台售价不得低于采购价（四项单价逐项比较）")
	}
	m, err := pricing.LoadModel(ctx, q, c.ModelCode)
	if err != nil {
		return err
	}
	b := m.Bounds()
	if c.Sale.In > b.CapIn || c.Sale.Out > b.CapOut {
		return httpx.BadRequest(fmt.Sprintf("%s：售价不得高于限价上限（输入 %s、输出 %s 元 / 百万 token）", c.ModelCode,
			money.FormatUnitPrice(b.CapIn), money.FormatUnitPrice(b.CapOut)))
	}
	if c.Exclusive || c.FloorOverride {
		return nil
	}
	v, err := pricing.PriceAt(ctx, q, c.SourceListingID, now)
	if err != nil {
		return nil // 开放挂牌当前没有生效价格（已下架等）：没有可比的下限
	}
	if c.Sale.In < v.Prices.In || c.Sale.Out < v.Prices.Out || c.Sale.CacheRead < v.Prices.CacheRead || c.Sale.CacheWrite < v.Prices.CacheWrite {
		return httpx.BadRequest(fmt.Sprintf("%s：非独家采购的平台售价默认不低于该供应商同资产开放挂牌价（输入 %s、输出 %s 元 / 百万 token）；合同约定可以更低时勾选「豁免售价下限」（需超管审批）",
			c.ModelCode, money.FormatUnitPrice(v.Prices.In), money.FormatUnitPrice(v.Prices.Out)))
	}
	return nil
}

// checkSupplier 校验供应商：企业实名、卖出能力已开通、不是平台自营卖家。
func checkSupplier(ctx context.Context, q db.Querier, supplierID int64) error {
	var kyc int16
	var self bool
	err := q.QueryRow(ctx, `SELECT u.kyc_type, COALESCE(sp.is_self_operated, false) FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id
		WHERE u.id = $1`, supplierID).Scan(&kyc, &self)
	if db.IsNoRows(err) {
		return httpx.BadRequest("供应商不存在")
	}
	if err != nil {
		return err
	}
	if kyc != enum.KYCEnterprise {
		return httpx.BadRequest("平台采购只对企业实名的卖家开放")
	}
	if self {
		return httpx.BadRequest("平台自营卖家不能作为供应商")
	}
	ok, err := asset.SellerMayList(ctx, q, supplierID)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.BadRequest("供应商当前不能卖出（卖出能力未开通、已冻结或账号禁用）")
	}
	return nil
}

// resolveItems 按来源挂牌补齐资产与模型，并逐行校验（来源挂牌属于供应商、在售且验真通过；预留量；售价）。
func resolveItems(ctx context.Context, q db.Querier, supplierID int64, items []ItemInput, now time.Time) error {
	for i := range items {
		it := &items[i]
		var seller, aid int64
		var model string
		var st, vs int16
		var rpm, tpm int
		var po *int64
		err := q.QueryRow(ctx, `SELECT l.seller_id, l.asset_id, l.model_code, l.status, l.verify_status, l.rpm_limit, l.tpm_limit, l.po_item_id
			FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1 AND a.deleted_at IS NULL`, it.sourceID).
			Scan(&seller, &aid, &model, &st, &vs, &rpm, &tpm, &po)
		if db.IsNoRows(err) || (err == nil && (seller != supplierID || po != nil)) {
			return httpx.BadRequest(it.SourceListingID + "：不是该供应商的开放挂牌")
		}
		if err != nil {
			return err
		}
		if st != enum.ListingListed || vs != enum.VerifyVerified {
			return httpx.BadRequest(model + "：来源挂牌须在售且验真通过（平台采购挂牌复用它的验真结果）")
		}
		if it.Exclusive {
			if it.ReservedRPM > rpm || it.ReservedTPM > tpm {
				return httpx.BadRequest(fmt.Sprintf("%s：预留量不能超过该挂牌声明的限速（RPM %d、TPM %d）", model, rpm, tpm))
			}
		} else if it.ReservedRPM >= rpm || it.ReservedTPM >= tpm {
			return httpx.BadRequest(fmt.Sprintf("%s：非独家时预留量要小于该挂牌声明的限速（RPM %d、TPM %d），给开放挂牌留出余量", model, rpm, tpm))
		}
		it.assetID, it.model = aid, model
		if it.mode == PriceRefDiscount {
			if err := it.applyRefDiscount(ctx, q); err != nil {
				return err
			}
		}
		if err := checkSale(ctx, q, SaleCheck{ModelCode: model, Cost: it.cost, Sale: it.sale, Exclusive: it.Exclusive, FloorOverride: it.SaleFloorOverride,
			SourceListingID: it.sourceID}, now); err != nil {
			return err
		}
	}
	return nil
}

// prepayCap 是供应商未消耗预付的上限（方案 9.1）：min(po_prepay_cap, 近 30 天这些挂牌的日均成交 × po_prepay_days)；
// 近 30 天没有成交的按新供应商首单上限 po_prepay_new_cap。返回上限与近 30 天日均成交。
func prepayCap(ctx context.Context, q db.Querier, st *settings.Store, sourceListings []int64, now time.Time) (int64, int64, error) {
	capV := settingInt(ctx, st, "po_prepay_cap", 200_000_000_000)
	days := settingInt(ctx, st, "po_prepay_days", 30)
	newCap := settingInt(ctx, st, "po_prepay_new_cap", 10_000_000_000)
	var gross int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(buyer_cost), 0) FROM usage_daily WHERE listing_id = ANY($1) AND day >= $2`,
		sourceListings, now.AddDate(0, 0, -30).Format("2006-01-02")).Scan(&gross); err != nil {
		return 0, 0, err
	}
	daily := gross / 30
	if daily <= 0 {
		return newCap, 0, nil
	}
	return min(capV, daily*days), daily, nil
}

// unconsumedPrepay 是供应商其他生效中采购单的未消耗预付（预付总额 − 已抵扣）。
func unconsumedPrepay(ctx context.Context, q db.Querier, supplierID, exceptPO int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(GREATEST(prepay_total - consumed - payable_offset - refunded - forfeited, 0)), 0) FROM purchase_orders
		WHERE supplier_id = $1 AND id <> $2 AND status BETWEEN $3 AND $4`, supplierID, exceptPO, enum.POApproving, enum.POSettling).Scan(&v)
	return v, err
}

func settingInt(ctx context.Context, s *settings.Store, key string, def int64) int64 {
	if s == nil {
		return def
	}
	v, err := s.Int64(ctx, key)
	if err != nil {
		return def
	}
	return v
}

// 采购行定价方式（purchase_order_items.price_mode）。
const (
	PriceFixed       int16 = 1 // 固定四项采购价
	PriceRefDiscount int16 = 2 // 官方参考价 × 折扣
)

// RefDiscountPrice 算参考价折扣的单价：round_half_up(参考价 × ppm ÷ 1,000,000)，再四舍五入到 MinPriceStep（100 微元 / 百万 token）。
func RefDiscountPrice(ref money.UnitPrice, ppm int64) money.UnitPrice {
	if ref <= 0 || ppm <= 0 {
		return 0
	}
	step := int64(money.MinPriceStep)
	return money.UnitPrice(money.DivRoundHalfUp(int64(ref)*ppm, 1_000_000*step) * step)
}

// RefDiscountPrices 按参考价快照算四项采购价；参考价的缓存两项为 0（目录没给）时按采购输入价（与固定采购价缺省一致）。
func RefDiscountPrices(ref money.Prices, ppm int64) money.Prices {
	c := money.Prices{In: RefDiscountPrice(ref.In, ppm), Out: RefDiscountPrice(ref.Out, ppm),
		CacheRead: RefDiscountPrice(ref.CacheRead, ppm), CacheWrite: RefDiscountPrice(ref.CacheWrite, ppm)}
	if ref.CacheRead <= 0 {
		c.CacheRead = c.In
	}
	if ref.CacheWrite <= 0 {
		c.CacheWrite = c.In
	}
	return c
}

// applyRefDiscount 取模型当前参考价，算出采购价（草稿试算；提交审批时再算一次并锁定）。
func (it *ItemInput) applyRefDiscount(ctx context.Context, q db.Querier) error {
	m, err := pricing.LoadModel(ctx, q, it.model)
	if err != nil {
		return err
	}
	if m.Ref.In <= 0 || m.Ref.Out <= 0 {
		return httpx.BadRequest(it.model + "：模型没有官方参考价，不能用参考价折扣定价（改用固定采购价）")
	}
	ref := m.Ref
	it.ref = &ref
	it.cost = RefDiscountPrices(ref, *it.DiscountPPM)
	if it.cost.In <= 0 || it.cost.Out <= 0 {
		return httpx.BadRequest(it.model + "：折扣过低，采购价不足 0.0001 元 / 百万 token")
	}
	return nil
}
