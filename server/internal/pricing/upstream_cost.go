package pricing

import (
	"context"
	"errors"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing/upcost"
)

// 上游平台分组挂牌的成本与目标价（实施细则 2.4）：读一个挂牌的全部成本输入（目录基准价、分组倍率、平台汇率与加价、
// 卖家服务费率、开销系数、限价），用 upcost 的同一套算法算出成本与目标价。asset（导入预览、成本页签、按建议价改价、平台批量改价）
// 与 upstream（自动跟随、亏损判断）共用。pricing 不 import asset：直接用 SQL 读 assets、supplier_platforms。

// ErrNotUpstream 表示挂牌不属于上游平台资产。
var ErrNotUpstream = errors.New("pricing: 不是上游平台资产的挂牌")

// UpstreamCost 是一个上游平台分组挂牌的成本输入与结果。
type UpstreamCost struct {
	ListingID, AssetID, PlatformID, SellerID int64
	ModelCode                                string
	Status                                   int16
	POItem                                   bool // po_item_id 非空：不参与改价
	Follow                                   bool // listings.follow_upstream_cost
	RuleEnabled                              bool // 有启用的规则
	CacheSupported                           bool // 当前版本
	Basis                                    upcost.Basis
	MultPPM, PeakPPM                         int64 // assets.cost_mult_ppm（nil 时 0）、cost_peak_ppm
	CostSource                               int16
	CostManual                               bool
	AnomalyPending                           bool // assets.cost_anomaly_change_id 非空且未确认
	FxPPM, MarkupPPM, FeePPM, OverheadPPM    int64
	SyncMode                                 int16
	PauseOnLoss                              bool
	Bounds                                   Bounds
	Current                                  *Version // now 时生效
	Scheduled                                *Version // 尚未生效的版本（没有为 nil）
	Cost                                     upcost.Cost4
	Target                                   upcost.Target
	TargetOK                                 bool
	BelowFloor                               bool // 目标 In 或 Out 低于限价下限
}

// ModelBasis 读目录的美元基准价（微美元 / 百万 token；未填的项为 nil）。模型不存在返回 ErrModelNotFound。
func ModelBasis(ctx context.Context, q db.Querier, code string) (upcost.Basis, error) {
	var b upcost.Basis
	err := q.QueryRow(ctx, `SELECT cost_basis_usd_in, cost_basis_usd_out, cost_basis_usd_cache_read, cost_basis_usd_cache_write
		FROM models_catalog WHERE model_code = $1`, code).Scan(&b.In, &b.Out, &b.CacheRead, &b.CacheWrite)
	if db.IsNoRows(err) {
		return b, ErrModelNotFound
	}
	return b, err
}

// upstreamListingSQL 是 LoadUpstreamCost 与 LoadUpstreamCostsByAsset 共用的列（l 挂牌、a 资产、p 平台）。
const upstreamListingSQL = `SELECT l.id, l.asset_id, a.platform_id, l.seller_id, l.model_code, l.status, l.po_item_id IS NOT NULL, l.follow_upstream_cost,
	EXISTS (SELECT 1 FROM listing_price_rules r WHERE r.listing_id = l.id AND r.enabled),
	COALESCE(a.cost_mult_ppm, 0), a.cost_peak_ppm, COALESCE(a.cost_source, 0), a.cost_manual,
	a.cost_anomaly_change_id IS NOT NULL AND EXISTS (SELECT 1 FROM upstream_cost_changes c WHERE c.id = a.cost_anomaly_change_id AND c.anomaly_ack_at IS NULL),
	p.recharge_fx_ppm, COALESCE(a.cost_markup_ppm, p.markup_ppm), COALESCE(l.upstream_overhead_ppm, 0), p.sync_mode, p.pause_on_loss
	FROM listings l JOIN assets a ON a.id = l.asset_id LEFT JOIN supplier_platforms p ON p.id = a.platform_id`

func scanUpstream(row interface{ Scan(...any) error }) (*UpstreamCost, error) {
	var u UpstreamCost
	var pid *int64
	var fx, markup *int64
	var mode *int16
	var pol *bool
	if err := row.Scan(&u.ListingID, &u.AssetID, &pid, &u.SellerID, &u.ModelCode, &u.Status, &u.POItem, &u.Follow, &u.RuleEnabled,
		&u.MultPPM, &u.PeakPPM, &u.CostSource, &u.CostManual, &u.AnomalyPending, &fx, &markup, &u.OverheadPPM, &mode, &pol); err != nil {
		return nil, err
	}
	if pid == nil || fx == nil || markup == nil {
		return nil, ErrNotUpstream
	}
	u.PlatformID, u.FxPPM, u.MarkupPPM, u.SyncMode, u.PauseOnLoss = *pid, *fx, *markup, *mode, *pol
	return &u, nil
}

// fill 补齐模型、费率、价格版本并计算成本与目标价。
func (u *UpstreamCost) fill(ctx context.Context, q db.Querier, now time.Time) error {
	m, err := LoadModel(ctx, q, u.ModelCode)
	if err != nil {
		return err
	}
	u.Bounds = m.Bounds()
	if u.Basis, err = ModelBasis(ctx, q, u.ModelCode); err != nil {
		return err
	}
	// 没有生效的平台默认服务费率：按 0 费率把其余字段算完（成本本身与费率无关），最后仍返回 ErrNoPlatformRule，
	// 由调用方决定是否接受（自营毛利接受：平台自营不收服务费；改价、跟随等照旧按错误处理）
	var feeErr error
	fee, err := FeeRateAt(ctx, q, u.SellerID, now)
	switch {
	case errors.Is(err, ErrNoPlatformRule):
		feeErr = err
	case err != nil:
		return err
	default:
		u.FeePPM = int64(fee.RatePPM)
	}
	cur, err := PriceAt(ctx, q, u.ListingID, now)
	switch {
	case err == nil:
		u.Current, u.CacheSupported = cur, cur.CacheSupported
	case !errors.Is(err, ErrNoPrice):
		return err
	}
	if u.Scheduled, err = Scheduled(ctx, q, u.ListingID, now); err != nil {
		return err
	}
	u.Recompute()
	return feeErr
}

// Recompute 按当前字段（倍率、汇率、加价、费率、开销、限价）重算成本与目标价；调用方改了其中某项（如改价预览）后调用。
func (u *UpstreamCost) Recompute() {
	u.Cost = upcost.Cost(u.Basis, u.MultPPM, u.PeakPPM, u.FxPPM, u.OverheadPPM)
	u.Target, u.TargetOK = upcost.Targets(u.Cost, u.MarkupPPM, u.FeePPM, int64(u.Bounds.CapIn), int64(u.Bounds.CapOut))
	u.BelowFloor = u.TargetOK && (u.Target.Prices.In < int64(u.Bounds.FloorIn) || u.Target.Prices.Out < int64(u.Bounds.FloorOut))
}

// LoadUpstreamCost 读一个挂牌的成本输入并算出结果。挂牌不属于上游平台资产返回 ErrNotUpstream；不存在返回 db 的 no rows。
// 没有生效的平台默认服务费率时返回 ErrNoPlatformRule，同时返回按 0 费率算完的结果（成本可用，目标价不含服务费）。
func LoadUpstreamCost(ctx context.Context, q db.Querier, listingID int64, now time.Time) (*UpstreamCost, error) {
	u, err := scanUpstream(q.QueryRow(ctx, upstreamListingSQL+` WHERE l.id = $1`, listingID))
	if err != nil {
		return nil, err
	}
	return u, u.fill(ctx, q, now)
}

// LoadUpstreamCostsByAsset 读资产下挂牌的成本（只含 status 为验真中、待审、在售、暂停、草稿的挂牌，按模型名排序）。
// 资产不属于上游平台时返回 ErrNotUpstream。
func LoadUpstreamCostsByAsset(ctx context.Context, q db.Querier, assetID int64, now time.Time) ([]*UpstreamCost, error) {
	var isPlatform bool
	if err := q.QueryRow(ctx, `SELECT platform_id IS NOT NULL FROM assets WHERE id = $1`, assetID).Scan(&isPlatform); err != nil {
		return nil, err
	}
	if !isPlatform {
		return nil, ErrNotUpstream
	}
	rows, err := q.Query(ctx, upstreamListingSQL+` WHERE l.asset_id = $1 AND l.status IN ($2, $3, $4, $5, $6) ORDER BY l.model_code, l.id`,
		assetID, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused, enum.ListingDraft)
	if err != nil {
		return nil, err
	}
	var out []*UpstreamCost
	for rows.Next() {
		u, err := scanUpstream(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, u := range out {
		if err := u.fill(ctx, q, now); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Price4Of 把价格版本换成 upcost.Price4。
func Price4Of(p money.Prices) upcost.Price4 {
	return upcost.Price4{In: int64(p.In), Out: int64(p.Out), CacheRead: int64(p.CacheRead), CacheWrite: int64(p.CacheWrite)}
}

// SuggestedInput 把目标价变成 PriceInput：缓存未知或挂牌不支持缓存时沿用当前缓存价与 cache_supported（没有当前版本时按不支持缓存，
// 实施细则第 0 节第 8 条）；输入、输出都下降时套用 ClampCacheOnDecrease。TargetOK=false 返回 false。
func SuggestedInput(u *UpstreamCost) (PriceInput, bool) {
	if !u.TargetOK {
		return PriceInput{}, false
	}
	next := u.Target.Prices
	cs := u.Target.CacheKnown
	if u.Current != nil {
		cur := Price4Of(u.Current.Prices)
		if !u.Target.CacheKnown || !u.Current.CacheSupported {
			next.CacheRead, next.CacheWrite, cs = cur.CacheRead, cur.CacheWrite, u.Current.CacheSupported
		}
		if next.In <= cur.In && next.Out <= cur.Out {
			next = upcost.ClampCacheOnDecrease(next, cur)
		}
	} else if !cs {
		next.CacheRead, next.CacheWrite = next.In, next.In
	}
	cr, cw := next.CacheRead, next.CacheWrite
	return PriceInput{In: next.In, Out: next.Out, CacheRead: &cr, CacheWrite: &cw, CacheSupported: &cs}, true
}
