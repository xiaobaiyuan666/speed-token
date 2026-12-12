package procurement

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

// 自营售价调整自动通过。
//
// 运营发起调价的同一事务里，下面全部满足时系统直接通过（复核人为空 = 系统，auto_rule 记规则），按现有改价规则生效：
//
//	① 四项单价都不低于采购价、输入 / 输出不高于模型限价上限（checkSale 已在发起时校验，不过的发起即被拦）；
//	② 四项都不低于供应商同资产开放挂牌的当前价（独家采购也比——独家时开放挂牌被暂停，但它的价格仍是市场参照）；
//	   开放挂牌当前没有生效价格的，比不了，转人工；
//	③ 单次降价不超过 20%：与当前平台售价（挂牌已建取挂牌当前生效价，没建取采购行上的上线售价）逐项比，任何一项降幅超过 20% 转人工；
//	④ 不要求售价下限豁免（豁免照旧经超管复核）；
//	⑤ 同一采购行 7 天内已被系统自动通过 3 次的，第 4 次起转人工（第 2 节第 4 条「反复出现」）。
//
// 不满足的照旧待财务复核，转人工的原因记进采购单时间线。每次自动通过写审计（操作人系统 + 规则 + 依据数值）。
// 售价是平台自己的定价（不是对用户的处罚或扣减），不开放人工复核申请；财务对自动通过的价格有异议的，按原流程再发起一次调价。
// 规则内置、没有开关。单管理员模式下不满足②～⑤的不再进财务复核，而在发起时提示原因、发起人勾选「已知悉」（confirm）后直接生效
// （依据写进审计与时间线）；不勾选的整笔不写入，返回原因。①（成本底线、限价上限）仍是发起时的硬拦截。
var ruleSalePriceAuto = automation.Define(automation.Rule{Name: "po_sale_price.auto_approve", Version: 1, Desc: "自营售价调整同时满足不低于采购价、不低于开放挂牌价、不高于限价上限、单次降价不超过 20% 且不豁免下限时，系统直接通过。",
	Label: "自营售价调整符合规则自动通过"})

// salePriceMaxDropPPM 是单次降价的上限（20%）。
const salePriceMaxDropPPM = 200_000

// salePriceRule 判断一次调价能否自动通过；不能时返回原因（中文，记时间线）。basis 是写进审计的依据。
func salePriceRule(ctx context.Context, tx pgx.Tx, it *Item, sale money.Prices, override bool, now time.Time) (bool, string, map[string]any, error) {
	basis := map[string]any{"new": priceMap(sale), "cost": priceMap(it.Cost), "max_drop_ppm": salePriceMaxDropPPM, "floor_override": override}
	if override {
		return false, "要求豁免售价下限，须超管复核", basis, nil
	}
	open, err := pricing.PriceAt(ctx, tx, it.SourceListingID, now)
	if err != nil {
		return false, "供应商同资产开放挂牌当前没有生效价格，比不了开放挂牌价，转财务复核", basis, nil
	}
	basis["open_listing"] = priceMap(open.Prices)
	type pair struct {
		name     string
		new, ref money.UnitPrice
	}
	lower := []string{}
	for _, x := range []pair{{"输入价", sale.In, open.Prices.In}, {"输出价", sale.Out, open.Prices.Out}, {"缓存读取价", sale.CacheRead, open.Prices.CacheRead},
		{"缓存写入价", sale.CacheWrite, open.Prices.CacheWrite}} {
		if x.new < x.ref {
			lower = append(lower, x.name)
		}
	}
	if len(lower) > 0 {
		return false, strings.Join(lower, "、") + "低于供应商开放挂牌价，转财务复核", basis, nil
	}
	cur := it.Sale
	if it.PlatformListingID != nil {
		if v, err := pricing.PriceAt(ctx, tx, *it.PlatformListingID, now); err == nil {
			cur = v.Prices
		}
	}
	basis["current"] = priceMap(cur)
	drops := []string{}
	var maxDrop int64
	for _, x := range []pair{{"输入价", sale.In, cur.In}, {"输出价", sale.Out, cur.Out}, {"缓存读取价", sale.CacheRead, cur.CacheRead},
		{"缓存写入价", sale.CacheWrite, cur.CacheWrite}} {
		if x.ref <= 0 || x.new >= x.ref {
			continue
		}
		d := int64(x.ref-x.new) * 1_000_000 / int64(x.ref)
		maxDrop = max(maxDrop, d)
		if d > salePriceMaxDropPPM {
			drops = append(drops, fmt.Sprintf("%s降 %.1f%%", x.name, float64(d)/1e4))
		}
	}
	basis["max_drop_seen_ppm"] = maxDrop
	if len(drops) > 0 {
		return false, "单次降价超过 20%（" + strings.Join(drops, "、") + "），转财务复核", basis, nil
	}
	return true, "", basis, nil
}

func priceMap(p money.Prices) map[string]int64 {
	return map[string]int64{"in": int64(p.In), "out": int64(p.Out), "cache_read": int64(p.CacheRead), "cache_write": int64(p.CacheWrite)}
}

// autoSalePrice 在发起调价的事务里做。返回是否已自动通过；没通过时返回原因（已记进时间线）。
func (s *Service) autoSalePrice(ctx context.Context, tx pgx.Tx, p *PO, it *Item, reqID int64, sale money.Prices, override bool, requester int64, now time.Time) (bool, string, error) {
	ok, why, basis, err := salePriceRule(ctx, tx, it, sale, override, now)
	if err != nil {
		return false, "", err
	}
	objID := ids.Format(ids.POSalePrice, reqID)
	act := automation.Action{Rule: ruleSalePriceAuto, ObjectType: "po_sale_price", ObjectID: objID, RepeatKey: "po_item:" + ids.Format(ids.POItem, it.ID),
		AuditAction: "po_sale_price.review", Basis: basis}
	if !ok {
		return false, why, event(ctx, tx, p.ID, 0, 0, "sale_price_manual", enum.ActorSystem, 0, it.ModelCode+"：系统未自动通过——"+why)
	}
	info, err := automation.Repeated(ctx, tx, s.settings(), ruleSalePriceAuto, act.RepeatKey, now)
	if err != nil {
		return false, "", err
	}
	if info.Over() {
		if err := automation.Escalate(ctx, tx, act, info, now); err != nil {
			return false, "", err
		}
		why = fmt.Sprintf("7 天内已被系统自动通过 %d 次（反复出现）", info.Count)
		return false, why, event(ctx, tx, p.ID, 0, 0, "sale_price_manual", enum.ActorSystem, 0, it.ModelCode+"："+why+"，这次转人工确认")
	}
	pv, err := s.applySalePrice(ctx, tx, it, sale, false, requester, now)
	if err != nil {
		return false, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE po_sale_price_requests SET status = $2, reviewed_by = NULL, reviewed_at = $3, review_note = $4, price_version_id = $5,
		auto_rule = $6 WHERE id = $1`, reqID, enum.ApprovalApproved, now, "系统按规则自动通过", pv, ruleSalePriceAuto.Name); err != nil {
		return false, "", err
	}
	if err := event(ctx, tx, p.ID, 0, 0, "sale_price_approved", enum.ActorSystem, 0, it.ModelCode+"：系统按规则自动通过（不低于采购价与开放挂牌价、不高于限价上限、单次降价不超过 20%）"); err != nil {
		return false, "", err
	}
	act.Before = map[string]any{"status": enum.ApprovalStatus(enum.ApprovalPending)}
	act.After = map[string]any{"status": enum.ApprovalStatus(enum.ApprovalApproved), "prices": priceMap(sale)}
	_, err = automation.Done(ctx, tx, act, now)
	return err == nil, "", err
}
