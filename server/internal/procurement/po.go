package procurement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// PO 是 purchase_orders 的一行。
type PO struct {
	ID                   int64
	No                   string
	SupplierID           int64
	Source, SupplierType int16
	Status               int16
	Terms                int16
	PrepayTotal          int64
	TrancheAmount        *int64
	TrancheTriggerPPM    int64
	LowBalanceAlert      int64
	ValidFrom, ValidTo   time.Time
	UnusedPolicy         int16
	ExtendDays           int
	ExtendedAt           *time.Time
	OverageAllowed       bool
	QualityTerms         string
	DataTerms            json.RawMessage
	Remark               string
	PayoutAccountID      *int64
	PayoutSnapshot       json.RawMessage
	CreatedBy            int64 // 0 = 系统起草
	SubmittedAt          *time.Time
	NeedsSuper           bool
	ReviewedBy           *int64
	ReviewedAt           *time.Time
	ApprovedBy           *int64
	ApprovedAt           *time.Time
	ReturnReason         *string
	AgreementID          *int64
	AgreementVersion     *string
	SupplierConfirmedAt  *time.Time
	SupplierSignedBy     *int64
	SupplierRejectReason *string
	DisplayConsent       bool
	DisplayName          *string
	PrepayPaid           int64
	Consumed             int64
	Refunded             int64
	Forfeited            int64
	Recovered            int64
	PrepayBalance        int64
	PayableTotal         int64
	PayableOffset        int64
	PayableSettled       int64
	PayableBalance       int64
	OvershootTotal       int64
	SaleGross            int64
	LowBalanceAlertedAt  *time.Time
	InvariantFailedAt    *time.Time
	ConfirmDeadline      *time.Time
	GoingLiveAt          *time.Time
	ActivatedAt          *time.Time
	ExhaustedAt          *time.Time
	SettlingAt           *time.Time
	ClosedAt             *time.Time
	TerminatedAt         *time.Time
	TerminateReason      *string
	CanceledAt           *time.Time
	CancelReason         *string
	Version              int64
	CreatedAt, UpdatedAt time.Time
	// 第二步
	QualityRules           json.RawMessage
	PayableDeducted        int64
	DeductionTotal         int64
	DepositRequired        int64
	DepositReceived        int64
	DepositUsed            int64
	DepositRefunded        int64
	TerminateSuggestedAt   *time.Time
	TerminateSuggestReason *string
	TrancheHeldAt          *time.Time
	// 审查修正：采购对账单起算点与期初应付
	StmtSince   *time.Time
	StmtOpening int64
	// 尾差抹零累计（有正负，= round_off 台账之和）、期末对账单已出的时刻、存量修复标记
	PrepayRoundOff  int64
	PayableRoundOff int64
	StmtFinalAt     *time.Time
	LegacyTailFix   bool
	// 对账单负净额转追偿与已收回追偿抵入新单的应付累计（= 台账 stmt_recovery、recovery_credit 的 payable_delta 之和）
	PayableStmtRecovery int64
}

// DepositHeld 是还在平台手里的履约保证金（已收 − 抵扣追偿 − 已退还）。
func (p *PO) DepositHeld() int64 { return p.DepositReceived - p.DepositUsed - p.DepositRefunded }

const poCols = `id, po_no, supplier_id, source, supplier_type, status, payment_terms, prepay_total, tranche_amount, tranche_trigger_ppm,
	low_balance_alert, valid_from, valid_to, unused_policy, extend_days, extended_at, overage_allowed, quality_terms, data_terms, remark,
	payout_account_id, payout_snapshot, created_by, submitted_at, needs_super, reviewed_by, reviewed_at, approved_by, approved_at, return_reason,
	agreement_id, agreement_version, supplier_confirmed_at, supplier_signed_by, supplier_reject_reason, display_consent, display_name,
	prepay_paid, consumed, refunded, forfeited, recovered, prepay_balance, payable_total, payable_offset, payable_settled, payable_balance,
	overshoot_total, sale_gross, low_balance_alerted_at, invariant_failed_at, confirm_deadline, going_live_at, activated_at, exhausted_at,
	settling_at, closed_at, terminated_at, terminate_reason, canceled_at, cancel_reason, version, created_at, updated_at,
	quality_rules, payable_deducted, deduction_total, deposit_required, deposit_received, deposit_used, deposit_refunded,
	terminate_suggested_at, terminate_suggest_reason, tranche_held_at, stmt_since, stmt_opening,
	prepay_round_off, payable_round_off, stmt_final_at, legacy_tail_fix, payable_stmt_recovery`

type scanner interface{ Scan(...any) error }

func scanPO(row scanner) (*PO, error) {
	var p PO
	var createdBy *int64 // 为空 = 系统起草，读成 0
	err := row.Scan(&p.ID, &p.No, &p.SupplierID, &p.Source, &p.SupplierType, &p.Status, &p.Terms, &p.PrepayTotal, &p.TrancheAmount, &p.TrancheTriggerPPM,
		&p.LowBalanceAlert, &p.ValidFrom, &p.ValidTo, &p.UnusedPolicy, &p.ExtendDays, &p.ExtendedAt, &p.OverageAllowed, &p.QualityTerms, &p.DataTerms, &p.Remark,
		&p.PayoutAccountID, &p.PayoutSnapshot, &createdBy, &p.SubmittedAt, &p.NeedsSuper, &p.ReviewedBy, &p.ReviewedAt, &p.ApprovedBy, &p.ApprovedAt, &p.ReturnReason,
		&p.AgreementID, &p.AgreementVersion, &p.SupplierConfirmedAt, &p.SupplierSignedBy, &p.SupplierRejectReason, &p.DisplayConsent, &p.DisplayName,
		&p.PrepayPaid, &p.Consumed, &p.Refunded, &p.Forfeited, &p.Recovered, &p.PrepayBalance, &p.PayableTotal, &p.PayableOffset, &p.PayableSettled, &p.PayableBalance,
		&p.OvershootTotal, &p.SaleGross, &p.LowBalanceAlertedAt, &p.InvariantFailedAt, &p.ConfirmDeadline, &p.GoingLiveAt, &p.ActivatedAt, &p.ExhaustedAt,
		&p.SettlingAt, &p.ClosedAt, &p.TerminatedAt, &p.TerminateReason, &p.CanceledAt, &p.CancelReason, &p.Version, &p.CreatedAt, &p.UpdatedAt,
		&p.QualityRules, &p.PayableDeducted, &p.DeductionTotal, &p.DepositRequired, &p.DepositReceived, &p.DepositUsed, &p.DepositRefunded,
		&p.TerminateSuggestedAt, &p.TerminateSuggestReason, &p.TrancheHeldAt, &p.StmtSince, &p.StmtOpening,
		&p.PrepayRoundOff, &p.PayableRoundOff, &p.StmtFinalAt, &p.LegacyTailFix, &p.PayableStmtRecovery)
	if err != nil {
		return nil, err
	}
	if createdBy != nil {
		p.CreatedBy = *createdBy
	}
	return &p, nil
}

// ErrNotFound 表示采购单不存在。
var ErrNotFound = errors.New("procurement: 采购单不存在")

// GetPO 读一张采购单；forUpdate 时加行锁（q 必须是事务）。
func GetPO(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*PO, error) {
	sql := `SELECT ` + poCols + ` FROM purchase_orders WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	p, err := scanPO(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return p, err
}

// Prepay 报告是否预付（A、B）。
func (p *PO) Prepay() bool { return p.Terms != enum.POPostpay }

// Item 是 purchase_order_items 的一行。
type Item struct {
	ID                int64
	POID              int64
	AssetID           int64
	ModelCode         string
	SourceListingID   int64
	PriceMode         int16
	Cost              money.Prices
	Sale              money.Prices
	SaleFloorOverride bool
	ReservedRPM       int
	ReservedTPM       int
	Exclusive         bool
	Live              bool
	ReserveActive     bool
	PlatformListingID *int64
	CreatedAt         time.Time
	// 参考价折扣（price_mode = 2）：参考价快照与折扣；提交审批时锁定
	DiscountPPM *int64
	Ref         *money.Prices
	RefLockedAt *time.Time
}

const itemCols = `id, po_id, asset_id, model_code, source_listing_id, price_mode, cost_in, cost_out, cost_cache_read, cost_cache_write,
	sale_in, sale_out, sale_cache_read, sale_cache_write, sale_floor_override, reserved_rpm, reserved_tpm, exclusive, live, reserve_active,
	platform_listing_id, created_at, discount_ppm, ref_in, ref_out, ref_cache_read, ref_cache_write, ref_locked_at`

func scanItem(row scanner) (*Item, error) {
	var it Item
	var ci, co, ccr, ccw, si, so, scr, scw int64
	var ri, ro, rcr, rcw *int64
	if err := row.Scan(&it.ID, &it.POID, &it.AssetID, &it.ModelCode, &it.SourceListingID, &it.PriceMode, &ci, &co, &ccr, &ccw,
		&si, &so, &scr, &scw, &it.SaleFloorOverride, &it.ReservedRPM, &it.ReservedTPM, &it.Exclusive, &it.Live, &it.ReserveActive,
		&it.PlatformListingID, &it.CreatedAt, &it.DiscountPPM, &ri, &ro, &rcr, &rcw, &it.RefLockedAt); err != nil {
		return nil, err
	}
	if ri != nil && ro != nil {
		it.Ref = &money.Prices{In: money.UnitPrice(*ri), Out: money.UnitPrice(*ro), CacheRead: money.UnitPrice(deref64(rcr)), CacheWrite: money.UnitPrice(deref64(rcw))}
	}
	it.Cost = money.Prices{In: money.UnitPrice(ci), Out: money.UnitPrice(co), CacheRead: money.UnitPrice(ccr), CacheWrite: money.UnitPrice(ccw)}
	it.Sale = money.Prices{In: money.UnitPrice(si), Out: money.UnitPrice(so), CacheRead: money.UnitPrice(scr), CacheWrite: money.UnitPrice(scw)}
	return &it, nil
}

// Items 读采购单的全部采购行（按模型、资产排序）。
func Items(ctx context.Context, q db.Querier, poID int64) ([]*Item, error) {
	rows, err := q.Query(ctx, `SELECT `+itemCols+` FROM purchase_order_items WHERE po_id = $1 ORDER BY model_code, asset_id`, poID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// GetItem 读一个采购行。
func GetItem(ctx context.Context, q db.Querier, id int64) (*Item, error) {
	it, err := scanItem(q.QueryRow(ctx, `SELECT `+itemCols+` FROM purchase_order_items WHERE id = $1`, id))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return it, err
}

// event 写状态时间线（po_events）。from 为 0 表示没有状态变化。
func event(ctx context.Context, q db.Querier, poID int64, from, to int16, action string, actorType int16, actorID int64, note string) error {
	var f, t, a, n any
	if from != 0 {
		f = from
	}
	if to != 0 {
		t = to
	}
	if actorID != 0 {
		a = actorID
	}
	if note != "" {
		n = note
	}
	_, err := q.Exec(ctx, `INSERT INTO po_events (id, po_id, from_status, to_status, action, actor_type, actor_id, note) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		ids.New(), poID, f, t, action, actorType, a, n)
	return err
}

// allowedPO 是采购单的合法迁移（方案第 4 节）。
var allowedPO = map[[2]int16]bool{
	{enum.PODraft, enum.POApproving}:              true,
	{enum.POApproving, enum.PODraft}:              true,
	{enum.POApproving, enum.POSupplierConfirming}: true,
	{enum.POSupplierConfirming, enum.POPaying}:    true,
	{enum.POSupplierConfirming, enum.POGoingLive}: true,
	{enum.POSupplierConfirming, enum.POCanceled}:  true,
	{enum.PODraft, enum.POCanceled}:               true,
	{enum.POApproving, enum.POCanceled}:           true,
	{enum.POPaying, enum.POCanceled}:              true,
	{enum.POPaying, enum.POGoingLive}:             true,
	{enum.POGoingLive, enum.POActive}:             true,
	{enum.POGoingLive, enum.POTerminated}:         true,
	{enum.POActive, enum.POExhausted}:             true,
	{enum.POExhausted, enum.POActive}:             true,
	{enum.POActive, enum.POSettling}:              true,
	{enum.POExhausted, enum.POSettling}:           true,
	{enum.POSettling, enum.POClosed}:              true,
	{enum.POActive, enum.POTerminated}:            true,
	{enum.POExhausted, enum.POTerminated}:         true,
	{enum.POPaying, enum.POTerminated}:            true,
	{enum.POTerminated, enum.POClosed}:            true,
}

// ErrBadTransition 表示当前状态不允许该操作。
var ErrBadTransition = errors.New("procurement: 当前状态不允许该操作")

// statusTime 是进入某状态时要写的时间列。
var statusTime = map[int16]string{
	enum.POGoingLive: "going_live_at", enum.POActive: "activated_at", enum.POExhausted: "exhausted_at", enum.POSettling: "settling_at",
	enum.POClosed: "closed_at", enum.POTerminated: "terminated_at", enum.POCanceled: "canceled_at",
}

// moveStatus 改采购单状态并写时间线（p 必须是 FOR UPDATE 读出的行；成功后 p.Status 为新状态）。
// 进入 approving～settling 的单子采购行 live = true，回到草稿或进入终态的 live = false（关闭、取消；终止要等结清，见 releaseItems）。
func moveStatus(ctx context.Context, q db.Querier, p *PO, to int16, action string, actorType int16, actorID int64, note string, now time.Time) error {
	if !allowedPO[[2]int16{p.Status, to}] {
		return fmt.Errorf("%w：%s → %s", ErrBadTransition, enum.POStatus(p.Status).Code(), enum.POStatus(to).Code())
	}
	args := []any{p.ID, to}
	set := ``
	if col, ok := statusTime[to]; ok {
		set, args = `, `+col+` = $3`, append(args, now)
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET status = $2, version = version + 1`+set+` WHERE id = $1`, args...); err != nil {
		return err
	}
	switch to {
	case enum.POApproving:
		if _, err := q.Exec(ctx, `UPDATE purchase_order_items SET live = true WHERE po_id = $1`, p.ID); err != nil {
			if db.IsUniqueViolation(err, "purchase_order_items_live_uq") {
				return ErrOverlap
			}
			return err
		}
	case enum.PODraft, enum.POCanceled, enum.POClosed:
		if _, err := q.Exec(ctx, `UPDATE purchase_order_items SET live = false, reserve_active = false WHERE po_id = $1`, p.ID); err != nil {
			return err
		}
	}
	if err := event(ctx, q, p.ID, p.Status, to, action, actorType, actorID, note); err != nil {
		return err
	}
	p.Status = to
	p.Version++
	return nil
}

// ErrOverlap 表示采购行的资产 × 模型已挂在另一张生效中的采购单上（方案第 3 节：同一时间只能挂一张）。
var ErrOverlap = errors.New("procurement: 资产 × 模型已在另一张生效中的采购单上")

func deref64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
