package settlement

import (
	"context"
	"encoding/json"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// StatementDTO 是对外的对账单（详情抽屉、「对账单」页签）。金额全部微元。
type StatementDTO struct {
	ID                     string               `json:"id"`
	StatementNo            string               `json:"statement_no"`
	SellerID               string               `json:"seller_id"`
	Period                 string               `json:"period"`
	PeriodStart            string               `json:"period_start"`
	PeriodEnd              string               `json:"period_end"`
	Status                 enum.StatementStatus `json:"status"`
	PaidVia                *enum.PaidVia        `json:"paid_via"`
	GrossMicros            int64                `json:"gross_total_micros"`
	PlatformFeeMicros      int64                `json:"platform_fee_total_micros"`
	ProbeMicros            int64                `json:"probe_total_micros"`
	ReversalMicros         int64                `json:"reversal_total_micros"`
	AdjustmentMicros       int64                `json:"adjustment_total_micros"`
	ReversalExternalMicros int64                `json:"reversal_external_total_micros"`
	TransferredMicros      int64                `json:"transferred_amount_micros"`
	DebtOffsetMicros       int64                `json:"debt_offset_micros"`
	CarryInMicros          int64                `json:"carry_in_micros"`
	SubtotalMicros         int64                `json:"subtotal_micros"`
	PayableMicros          int64                `json:"payable_amount_micros"`
	RoundingCarryMicros    int64                `json:"rounding_carry_micros"`
	DeficitToDebtMicros    int64                `json:"deficit_to_debt_micros"`
	EntryCount             int                  `json:"entry_count"`
	SellerDisputeNote      *string              `json:"seller_dispute_note"`
	SellerDisputeAttach    []string             `json:"seller_dispute_attachments"` // 提异议附件（文件对象键）
	FinanceNote            *string              `json:"finance_note"`
	ConfirmedAt            *time.Time           `json:"confirmed_at"`
	LockedAt               *time.Time           `json:"locked_at"`
	LockedBy               *string              `json:"locked_by"`
	AutoLocked             bool                 `json:"auto_locked"` // 系统自动锁定（locked_by 为空）
	LockCheck              json.RawMessage      `json:"lock_check"`
	ConcentrationReviewed  bool                 `json:"concentration_reviewed"`
	SettlementRequestID    *string              `json:"settlement_request_id"`
	CanRequest             bool                 `json:"can_request"`  // 已锁定、未被申请占用
	CanTransfer            bool                 `json:"can_transfer"` // 可整单转入余额
	ReplacedBy             *string              `json:"replaced_by"`
	RegenerateReason       *string              `json:"regenerate_reason"`
	CreatedAt              time.Time            `json:"created_at"`
	UpdatedAt              time.Time            `json:"updated_at"`
	AfterLock              *string              `json:"after_lock"`      // 确认时选的锁定后动作：none / transfer / settle；为空 = 还没确认或老数据
	AfterLockNote          *string              `json:"after_lock_note"` // 系统执行结果或还在等什么
	AfterLockDone          bool                 `json:"after_lock_done"`
	Progress               []ProgressStep       `json:"progress"` // 进度条：确认 → 锁定 → 开票 → 审核 → 付款
	// 视为确认
	DeemedConfirmedAt *time.Time   `json:"deemed_confirmed_at"` // 系统按协议视为确认的时间；为空 = 卖家自己确认或还没确认
	DeemedDeadline    *time.Time   `json:"deemed_deadline"`     // 待确认、视为确认对这个卖家生效时：到这个时间还没确认就视为确认
	LateDisputeUntil  *time.Time   `json:"late_dispute_until"`  // 视为确认后还能提异议的截止时间
	CanLateDispute    bool         `json:"can_late_dispute"`
	LateDispute       *LateDispute `json:"late_dispute"` // 最近一条视为确认后的异议
	// 集中度命中由系统引用人工结论自动放行的时间
	ConcentrationAutoAt *time.Time            `json:"concentration_auto_at"`
	SellerName          *string               `json:"seller_name,omitempty"`
	HeldEntries         *int                  `json:"held_entries,omitempty"`
	PendingConcReview   *ConcentrationReview  `json:"pending_concentration_review,omitempty"`
	Listings            []StatementListingRow `json:"listings,omitempty"`
	Entries             []EntryDTO            `json:"entries,omitempty"`
}

// StatementListingRow 是对账单按挂牌汇总的子表。
type StatementListingRow struct {
	ListingID     *string `json:"listing_id"`
	ShortCode     *string `json:"short_code"` // 已下架的挂牌也有（短码不复用）
	AssetName     *string `json:"asset_name"`
	ModelCode     *string `json:"model_code"`
	Requests      int64   `json:"requests"`
	GrossMicros   int64   `json:"gross_micros"`
	FeeMicros     int64   `json:"platform_fee_micros"`
	IncomeMicros  int64   `json:"seller_income_micros"`
	ReversalCount int64   `json:"reversal_count"`
}

func dateOnly(t time.Time) string { return t.Format("2006-01-02") }

func (s *Service) statementDTO(ctx context.Context, q db.Querier, st *Statement, admin bool) (*StatementDTO, error) {
	t := st.Totals
	d := &StatementDTO{ID: ids.Format(ids.Statement, st.ID), StatementNo: st.No, SellerID: ids.Format(ids.User, st.SellerID),
		Period: st.PeriodStart.Format("2006-01"), PeriodStart: dateOnly(st.PeriodStart), PeriodEnd: dateOnly(st.PeriodEnd),
		Status: enum.StatementStatus(st.Status), GrossMicros: t.Gross, PlatformFeeMicros: t.Fee, ProbeMicros: t.Probe, ReversalMicros: t.Reversal,
		AdjustmentMicros: t.Adjustment, ReversalExternalMicros: t.External, TransferredMicros: t.Transferred, DebtOffsetMicros: t.DebtOffset,
		CarryInMicros: t.CarryIn, SubtotalMicros: t.Subtotal - t.DebtOffset, PayableMicros: t.Payable, RoundingCarryMicros: t.Carry,
		DeficitToDebtMicros: t.Deficit, EntryCount: t.Count, SellerDisputeNote: st.DisputeNote, SellerDisputeAttach: nonNilKeys(st.DisputeAttachments), FinanceNote: st.FinanceNote,
		ConfirmedAt: st.ConfirmedAt, LockedAt: st.LockedAt, LockCheck: st.LockCheck, ConcentrationReviewed: st.ConcReviewedAt != nil,
		RegenerateReason: st.RegenerateReason, CreatedAt: st.CreatedAt, UpdatedAt: st.UpdatedAt}
	if len(d.LockCheck) == 0 {
		d.LockCheck = json.RawMessage("null")
	}
	if st.PaidVia != nil {
		v := enum.PaidVia(*st.PaidVia)
		d.PaidVia = &v
	}
	if st.LockedBy != nil {
		v := ids.Format(ids.Staff, *st.LockedBy)
		d.LockedBy = &v
	} else if st.LockedAt != nil && len(st.LockCheck) > 0 {
		var lc struct {
			Auto bool `json:"auto"`
		}
		_ = json.Unmarshal(st.LockCheck, &lc)
		d.AutoLocked = lc.Auto
	}
	if st.ReplacedBy != nil {
		v := ids.Format(ids.Statement, *st.ReplacedBy)
		d.ReplacedBy = &v
	}
	var reqID int64
	err := q.QueryRow(ctx, `SELECT id FROM settlement_requests WHERE seller_id = $1 AND $2 = ANY(statement_ids)
		AND status IN ($3, $4, $5, $6) LIMIT 1`, st.SellerID, st.ID, enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved,
		enum.SettleFailed).Scan(&reqID)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	if reqID != 0 {
		v := ids.Format(ids.SettlementRequest, reqID)
		d.SettlementRequestID = &v
	}
	if st.AfterLock != nil {
		c := afterLockCodes[*st.AfterLock]
		d.AfterLock = &c
	}
	d.AfterLockNote, d.AfterLockDone = st.AfterLockNote, st.AfterLockDoneAt != nil
	if d.Progress, err = s.statementProgress(ctx, q, st, reqID); err != nil {
		return nil, err
	}
	if err := s.statementDeemedDTO(ctx, q, st, d); err != nil {
		return nil, err
	}
	d.CanRequest = st.Status == enum.StatementLocked && reqID == 0
	d.CanTransfer = d.CanRequest && t.Payable > 0
	if admin {
		name, _, err := subject(ctx, q, st.SellerID)
		if err != nil {
			return nil, err
		}
		d.SellerName = &name
		var held int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM settlement_entries WHERE statement_id = $1 AND hold_flags <> 0 AND status <> 4`, st.ID).Scan(&held); err != nil {
			return nil, err
		}
		d.HeldEntries = &held
		var rid int64
		err = q.QueryRow(ctx, `SELECT id FROM statement_concentration_reviews WHERE statement_id = $1 AND status = 1`, st.ID).Scan(&rid)
		if err == nil {
			if d.PendingConcReview, err = loadConcReview(ctx, q, rid); err != nil {
				return nil, err
			}
		} else if !db.IsNoRows(err) {
			return nil, err
		}
	}
	return d, nil
}

func statementListings(ctx context.Context, q db.Querier, statementID int64) ([]StatementListingRow, error) {
	rows, err := q.Query(ctx, `SELECT ur.listing_id, ur.model_code, count(*) FILTER (WHERE e.type IN (1, 2)),
		COALESCE(sum(e.gross_amount), 0), COALESCE(sum(e.platform_fee), 0), COALESCE(sum(e.seller_income), 0), count(*) FILTER (WHERE e.type = 3),
		(SELECT l.short_code FROM listings l WHERE l.id = ur.listing_id),
		(SELECT a.name FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = ur.listing_id)
		FROM settlement_entries e LEFT JOIN usage_records ur ON ur.id = e.usage_record_id
		WHERE e.statement_id = $1 GROUP BY ur.listing_id, ur.model_code ORDER BY 4 DESC`, statementID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StatementListingRow{}
	for rows.Next() {
		var r StatementListingRow
		var lid *int64
		if err := rows.Scan(&lid, &r.ModelCode, &r.Requests, &r.GrossMicros, &r.FeeMicros, &r.IncomeMicros, &r.ReversalCount, &r.ShortCode, &r.AssetName); err != nil {
			return nil, err
		}
		if lid != nil {
			v := ids.Format(ids.Listing, *lid)
			r.ListingID = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EntryDTO 是结算明细（「结算流水」页签；卖家侧不含买家与支付来源）。
type EntryDTO struct {
	ID                   string               `json:"id"`
	Type                 enum.EntryType       `json:"type"`
	Status               enum.EntryStatus     `json:"status"`
	HoldFlags            enum.HoldFlags       `json:"hold_flags"`
	SellerID             string               `json:"seller_id"`
	SellerSelfOperated   *bool                `json:"seller_self_operated,omitempty"` // 只给管理端：自营卖家的赠送支付是正常的（不标红）
	SellerName           *string              `json:"seller_name,omitempty"`          // 只给管理端列表：企业名称 / 脱敏姓名 / 展示名 / 脱敏手机号
	ListingShortCode     *string              `json:"listing_short_code,omitempty"`   // 只给管理端
	BuyerID              *string              `json:"buyer_id,omitempty"`
	RequestID            *string              `json:"request_id"`      // 买家请求 ID（重试时取原请求号），只给管理端；卖家侧为 null
	UsageRecordID        *string              `json:"usage_record_id"` // 用量记录 ID（use_…），与卖家侧 GET /sell/logs 的 id 同口径
	ListingID            *string              `json:"listing_id"`
	ModelCode            *string              `json:"model_code"`
	GrossMicros          int64                `json:"gross_amount_micros"`
	PlatformFeeMicros    int64                `json:"platform_fee_micros"`
	SellerIncomeMicros   int64                `json:"seller_income_micros"`
	FeeRatePPM           *int32               `json:"fee_rate_ppm"`
	PaidByCashRefundable *int64               `json:"paid_by_cash_refundable_micros,omitempty"`
	PaidByCashTransfer   *int64               `json:"paid_by_cash_transferred_micros,omitempty"`
	PaidByGift           *int64               `json:"paid_by_gift_micros,omitempty"`
	ReversesEntryID      *string              `json:"reverses_entry_id"`
	ReversalSeq          *int32               `json:"reversal_seq"`
	ReversalReason       *enum.ReversalReason `json:"reversal_reason"`
	StatementID          *string              `json:"statement_id"`
	StatementNo          *string              `json:"statement_no"`
	ReleaseAt            *time.Time           `json:"release_at"`
	ReleasedAt           *time.Time           `json:"released_at"`
	SettleAt             *time.Time           `json:"settle_at"`
	Posted               bool                 `json:"posted"`
	PendingAction        *string              `json:"pending_action,omitempty"`
	CreatedAt            time.Time            `json:"created_at"`
}

const entryListCols = `e.id, e.type, e.status, e.hold_flags, e.seller_id, e.buyer_id, COALESCE(ur.base_request_id, ur.litellm_call_id), ur.listing_id, ur.model_code,
	e.gross_amount, e.platform_fee, e.seller_income, ur.fee_rate_ppm, ur.paid_by_cash_refundable, ur.paid_by_cash_transferred, ur.paid_by_gift,
	e.reverses_entry_id, e.reversal_seq, e.reversal_reason, e.statement_id, st.statement_no, e.release_at, e.released_at, e.settle_at,
	e.posted_batch_id IS NOT NULL, (SELECT action FROM settlement_entry_actions a WHERE a.entry_id = e.id AND a.status = 1), e.created_at,
	COALESCE(e.usage_record_id, ur.id), COALESCE((SELECT sp.is_self_operated FROM seller_profiles sp WHERE sp.user_id = e.seller_id), false),
	(SELECT l.short_code FROM listings l WHERE l.id = ur.listing_id)`

const entryListFrom = ` FROM settlement_entries e LEFT JOIN usage_records ur ON ur.id = e.usage_record_id
	LEFT JOIN statements st ON st.id = e.statement_id`

type scanner interface{ Scan(dest ...any) error }

func scanEntryDTO(row scanner, admin bool) (EntryDTO, error) {
	var d EntryDTO
	var id, seller int64
	var typ, status, hold int16
	var buyer, lid, rev, stmt *int64
	var reason *int16
	var action *int16
	var usage *int64
	var selfOp bool
	var short *string
	err := row.Scan(&id, &typ, &status, &hold, &seller, &buyer, &d.RequestID, &lid, &d.ModelCode, &d.GrossMicros, &d.PlatformFeeMicros,
		&d.SellerIncomeMicros, &d.FeeRatePPM, &d.PaidByCashRefundable, &d.PaidByCashTransfer, &d.PaidByGift, &rev, &d.ReversalSeq, &reason,
		&stmt, &d.StatementNo, &d.ReleaseAt, &d.ReleasedAt, &d.SettleAt, &d.Posted, &action, &d.CreatedAt, &usage, &selfOp, &short)
	if err != nil {
		return d, err
	}
	d.ID, d.Type, d.Status, d.HoldFlags, d.SellerID = ids.Format(ids.SettlementEntry, id), enum.EntryType(typ), enum.EntryStatus(status),
		enum.HoldFlags(hold), ids.Format(ids.User, seller)
	if lid != nil {
		v := ids.Format(ids.Listing, *lid)
		d.ListingID = &v
	}
	if usage != nil {
		v := ids.Format(ids.UsageRecord, *usage)
		d.UsageRecordID = &v
	}
	if rev != nil {
		v := ids.Format(ids.SettlementEntry, *rev)
		d.ReversesEntryID = &v
	}
	if reason != nil {
		v := enum.ReversalReason(*reason)
		d.ReversalReason = &v
	}
	if stmt != nil {
		v := ids.Format(ids.Statement, *stmt)
		d.StatementID = &v
	}
	if admin {
		d.SellerSelfOperated, d.ListingShortCode = &selfOp, short
		if buyer != nil {
			v := ids.Format(ids.User, *buyer)
			d.BuyerID = &v
		}
		if action != nil {
			v := actionCode[*action]
			d.PendingAction = &v
		}
	} else {
		// 卖家侧不暴露买家请求 ID（与 GET /sell/logs 一致，买家身份线索只给管理端）
		d.PaidByCashRefundable, d.PaidByCashTransfer, d.PaidByGift, d.RequestID = nil, nil, nil, nil
	}
	return d, nil
}

// LedgerDTO 是卖出收入台账一行。
type LedgerDTO struct {
	ID                 string                `json:"id"`
	Account            enum.SellerAccount    `json:"account"`
	Type               enum.SellerLedgerType `json:"type"`
	AmountMicros       int64                 `json:"amount_micros"`
	BalanceAfterMicros int64                 `json:"balance_after_micros"`
	RefType            enum.RefType          `json:"ref_type"`
	RefID              string                `json:"ref_id"`
	CreatedAt          time.Time             `json:"created_at"`
}

var refKinds = map[int16]ids.Kind{
	enum.RefStatement: ids.Statement, enum.RefSettlementRequest: ids.SettlementRequest, enum.RefSettlementEntry: ids.SettlementEntry,
	enum.RefIncomeTransfer: ids.IncomeTransfer, enum.RefAdjustment: ids.Adjustment, enum.RefFeeRebate: ids.FeeRebate, enum.RefDispute: ids.Dispute,
}

// RefString 是单据的对外 ID（没有前缀类型的批次等用纯编码）。
func RefString(refType int16, id int64) string {
	if k, ok := refKinds[refType]; ok {
		return ids.Format(k, id)
	}
	return ids.Encode(id)
}

func nonNilKeys(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
