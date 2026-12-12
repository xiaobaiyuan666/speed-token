package asset

import (
	"context"
	"errors"
	"time"

	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/pricing"
)

// 平台采购挂牌。procurement 调这里建挂牌、暂停与恢复，listing 的写操作仍只在本包。
//
//   - 平台采购挂牌的主体是平台内部卖家（自营），asset_id 引用供应商资产（同一个接口地址与 Key，Key 仍由 KMS 加密、平台不另存）；
//   - 上线时复用供应商同资产 × 模型开放挂牌的验真结果、上游模型名与附加量，状态 PENDING_REVIEW 且请求上架，由引擎同步注册、回读后置 LISTED；
//   - 限速按采购行预留：平台采购挂牌的 rpm / tpm = 预留量；供应商开放挂牌写进引擎的 rpm / tpm = 声明值 − 生效中的预留量（不低于 1），
//     卖家看到的声明值不变（buildSpec 里扣）；
//   - 卖家视角（资产详情、资产级操作、版本快照）不含平台采购挂牌；有生效采购单时卖家不能做资产级下架。

// PONew 是建平台采购挂牌的输入。
type PONew struct {
	ItemID          int64
	PlatformSeller  int64
	SourceListingID int64 // 供应商开放挂牌（复用验真结果、上游模型名、附加量）
	RPM, TPM        int
	Price           pricing.Checked
	CreatedBy       int64 // staff.id（价格版本 created_by）；0 = 系统
	Now             time.Time
}

// ErrSourceNotVerified 表示供应商开放挂牌当前没有可复用的验真结果（未验真、复测中或已暂停验真）。
var ErrSourceNotVerified = errors.New("asset: 供应商开放挂牌没有可复用的验真结果")

// CreatePOListing 建平台采购挂牌并请求上架（tx 必须是事务）。返回挂牌 ID。
func CreatePOListing(ctx context.Context, tx db.Querier, in PONew) (int64, error) {
	src, err := GetListing(ctx, tx, in.SourceListingID, true)
	if err != nil {
		return 0, err
	}
	if src.POItemID != nil {
		return 0, errors.New("asset: 来源挂牌不能是平台采购挂牌")
	}
	if src.VerifyStatus != enum.VerifyVerified || (src.Status != enum.ListingListed && src.Status != enum.ListingPaused) {
		return 0, ErrSourceNotVerified
	}
	a, err := GetAsset(ctx, tx, src.AssetID, false)
	if err != nil {
		return 0, err
	}
	sc, err := shortCode(ctx, tx)
	if err != nil {
		return 0, err
	}
	lid := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code,
		status, verify_status, last_verified_at, last_report_id, rpm_limit, tpm_limit, weight, route_tier, created_at, updated_at, status_changed_at,
		activation_requested_at, overhead_bearer, overhead_in_tokens, overhead_baseline_tokens, overhead_last_tokens, overhead_measured_at,
		overhead_min_tokens, overhead_median_tokens, overhead_cache_ppm, overhead_cache_source, po_item_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,1,$15,$16,$16,$16,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)`,
		lid, src.AssetID, in.PlatformSeller, src.ModelCode, src.UpstreamModel, a.Protocol, a.SourceTag, sc,
		enum.ListingPendingReview, enum.VerifyVerified, src.LastVerifiedAt, src.LastReportID, in.RPM, in.TPM, enum.TierNormal, in.Now,
		src.OverheadBearer, src.OverheadIn, src.OverheadBaseline, src.OverheadLast, src.OverheadMeasuredAt,
		src.OverheadMin, src.OverheadMedian, src.OverheadCachePPM, src.OverheadCacheSrc, in.ItemID); err != nil {
		return 0, err
	}
	if _, err := pricing.SetDraftPrice(ctx, tx, lid, in.Price, in.Now, in.CreatedBy); err != nil {
		return 0, err
	}
	if _, err := listingsync.Enqueue(ctx, tx, lid, outbox.KindDeploymentUpsert, "po_go_live"); err != nil {
		return 0, err
	}
	return lid, audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.po_create", ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, lid), After: map[string]any{"po_item_id": ids.Format(ids.POItem, in.ItemID),
			"asset_id": ids.Format(ids.Asset, src.AssetID), "model_code": src.ModelCode, "source_listing_id": ids.Format(ids.Listing, src.ID),
			"rpm_limit": in.RPM, "tpm_limit": in.TPM}})
}

// POPause 由系统暂停挂牌（采购单用完、独家、供应商不可卖出）。只对 LISTED 生效，其他状态不动、返回 false。
func POPause(ctx context.Context, tx db.Querier, listingID int64, reason, note string, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.Status != enum.ListingListed {
		return false, nil
	}
	return true, Transition(ctx, tx, l, Move{To: enum.ListingPaused, ActorType: enum.ActorSystem, PausedBy: enum.PausedBySystem,
		PauseReason: reason, Note: note, Now: now, Action: "listing.po_pause"})
}

// poHoldExhausted：平台采购挂牌要从暂停恢复在售时，若所属采购单处于「已用完暂停」，不恢复，暂停原因改为 po_exhausted
// （续付或改为允许超额后由 procurement 的 resumeActive 恢复）。返回是否拦下。
func poHoldExhausted(ctx context.Context, q db.Querier, l *Listing) (bool, error) {
	var st int16
	err := q.QueryRow(ctx, `SELECT p.status FROM purchase_order_items i JOIN purchase_orders p ON p.id = i.po_id WHERE i.id = $1`, *l.POItemID).Scan(&st)
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil || st != enum.POExhausted {
		return false, err
	}
	before := stateSnap{Status: enum.ListingStatus(l.Status), PauseReason: l.PauseReason, Note: l.PauseNote}
	reason, note := enum.PausePOExhausted, "采购单预付已用完，续付后自动恢复"
	if _, err := q.Exec(ctx, `UPDATE listings SET pause_reason = $2, pause_note = $3, paused_by = $4 WHERE id = $1`, l.ID, reason, note, enum.PausedBySystem); err != nil {
		return false, err
	}
	if err := audit.Write(ctx, q, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.po_hold", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, l.ID),
		Before: before, After: stateSnap{Status: enum.ListingStatus(l.Status), PauseReason: &reason, Note: &note}}); err != nil {
		return false, err
	}
	pb := enum.PausedBySystem
	l.PauseReason, l.PauseNote, l.PausedBy = &reason, &note, &pb
	return true, nil
}

// HasLivePOFor 报告资产 × 模型上是否有生效中的采购行（供应商确认后到结清前）。
func HasLivePOFor(ctx context.Context, q db.Querier, assetID int64, modelCode string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM purchase_order_items i JOIN purchase_orders p ON p.id = i.po_id
		WHERE i.asset_id = $1 AND i.model_code = $2 AND i.live AND p.status >= $3)`, assetID, modelCode, enum.POSupplierConfirming).Scan(&ok)
	return ok, err
}

// POResume 恢复由 POPause 以 reason 暂停的挂牌（其他原因暂停的不动）。返回是否恢复。
func POResume(ctx context.Context, tx db.Querier, listingID int64, reason string, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != reason {
		return false, nil
	}
	return true, Transition(ctx, tx, l, Move{To: enum.ListingListed, ActorType: enum.ActorSystem, Now: now, Action: "listing.po_resume"})
}

// PODelist 下架平台采购挂牌（采购单到期、终止、取消）：在售、暂停的走下架；尚未生效的（待上架）撤回草稿。返回是否有变化。
func PODelist(ctx context.Context, tx db.Querier, listingID int64, note string, now time.Time) (bool, error) {
	l, err := GetListing(ctx, tx, listingID, true)
	if err != nil {
		return false, err
	}
	if l.POItemID == nil {
		return false, errors.New("asset: 不是平台采购挂牌")
	}
	switch l.Status {
	case enum.ListingListed, enum.ListingPaused:
		if err := Transition(ctx, tx, l, Move{To: enum.ListingDelisted, ActorType: enum.ActorSystem, Note: note, Now: now, Action: "listing.po_delist"}); err != nil {
			return false, err
		}
		return true, CancelVerification(ctx, tx, l.ID, "delisted")
	case enum.ListingPendingReview, enum.ListingVerifying:
		return true, Transition(ctx, tx, l, Move{To: enum.ListingDraft, ActorType: enum.ActorSystem, Note: note, Now: now, Action: "listing.po_withdraw"})
	}
	return false, nil
}

// RefreshReserve 让供应商开放挂牌按新的预留量重新写引擎（预留开始、结束时调用；tx 必须是事务）。
func RefreshReserve(ctx context.Context, tx db.Querier, assetID int64, modelCode string) error {
	var lid int64
	var st int16
	err := tx.QueryRow(ctx, `SELECT id, status FROM listings WHERE asset_id = $1 AND model_code = $2 AND po_item_id IS NULL`, assetID, modelCode).Scan(&lid, &st)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if st != enum.ListingListed && st != enum.ListingPaused {
		return nil
	}
	_, err = listingsync.Enqueue(ctx, tx, lid, outbox.KindDeploymentUpsert, "po_reserve")
	return err
}

// reservedFor 返回开放挂牌被生效中的采购行预留的 rpm、tpm 合计。
func reservedFor(ctx context.Context, q db.Querier, assetID int64, modelCode string) (rpm, tpm int, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE(sum(reserved_rpm), 0), COALESCE(sum(reserved_tpm), 0) FROM purchase_order_items
		WHERE asset_id = $1 AND model_code = $2 AND reserve_active`, assetID, modelCode).Scan(&rpm, &tpm)
	return
}

// EffectiveLimits 是开放挂牌写进引擎的限速：声明值 − 生效中的预留量（不低于 1）。平台采购挂牌原样返回。
func EffectiveLimits(ctx context.Context, q db.Querier, l *Listing, rpm, tpm int) (int, int, error) {
	if l.POItemID != nil {
		return rpm, tpm, nil
	}
	rr, rt, err := reservedFor(ctx, q, l.AssetID, l.ModelCode)
	if err != nil {
		return 0, 0, err
	}
	return max(rpm-rr, 1), max(tpm-rt, 1), nil
}

// POReservation 是卖家中心资产页的平台采购预留提示（方案 10.2）。
type POReservation struct {
	PurchaseOrderID string `json:"purchase_order_id"`
	PONo            string `json:"po_no"`
	ModelCode       string `json:"model_code"`
	ReservedRPM     int    `json:"reserved_rpm"`
	ReservedTPM     int    `json:"reserved_tpm"`
	Exclusive       bool   `json:"exclusive"`
}

// POReservationsOfAsset 列出资产上生效中（approving～settling）的采购行。
func POReservationsOfAsset(ctx context.Context, q db.Querier, assetID int64) ([]POReservation, error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.po_no, i.model_code, i.reserved_rpm, i.reserved_tpm, i.exclusive
		FROM purchase_order_items i JOIN purchase_orders p ON p.id = i.po_id
		WHERE i.asset_id = $1 AND i.live AND p.status >= $2 ORDER BY i.model_code`, assetID, enum.POSupplierConfirming)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []POReservation{}
	for rows.Next() {
		var x POReservation
		var pid int64
		if err := rows.Scan(&pid, &x.PONo, &x.ModelCode, &x.ReservedRPM, &x.ReservedTPM, &x.Exclusive); err != nil {
			return nil, err
		}
		x.PurchaseOrderID = ids.Format(ids.PurchaseOrder, pid)
		out = append(out, x)
	}
	return out, rows.Err()
}

// HasLivePO 报告资产上是否有生效中的采购行（供应商确认后到结清前）。
func HasLivePO(ctx context.Context, q db.Querier, assetID int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM purchase_order_items i JOIN purchase_orders p ON p.id = i.po_id
		WHERE i.asset_id = $1 AND i.live AND p.status >= $2)`, assetID, enum.POSupplierConfirming).Scan(&ok)
	return ok, err
}

// sellerDelistAsset 是资产级下架：资产有生效的平台采购单时不能直接下架（方案第 12 节，须先协商终止或到期）。
func sellerDelistAsset(ctx context.Context, tx db.Querier, l *Listing, now time.Time) error {
	live, err := HasLivePO(ctx, tx, l.AssetID)
	if err != nil {
		return err
	}
	if live {
		return httpx.Conflict("该资产有生效的平台采购单，不能整体下架；请先与平台协商终止采购单或等采购单到期")
	}
	return sellerDelist(ctx, tx, l, now)
}
