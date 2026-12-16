package procurement

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// Prices4 是四项单价（微元 / 百万 token）。
type Prices4 struct {
	In         int64 `json:"in_micros_per_m"`
	Out        int64 `json:"out_micros_per_m"`
	CacheRead  int64 `json:"cache_read_micros_per_m"`
	CacheWrite int64 `json:"cache_write_micros_per_m"`
}

func p4(p money.Prices) Prices4 {
	return Prices4{In: int64(p.In), Out: int64(p.Out), CacheRead: int64(p.CacheRead), CacheWrite: int64(p.CacheWrite)}
}

// SupplierBrief 是供应商简要信息。
type SupplierBrief struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"` // 昵称 → 企业实名名称 → 脱敏手机号 → 账号 ID
}

// POSummary 是采购单列表的一行（管理端）。
type POSummary struct {
	ID              string              `json:"id"`
	PONo            string              `json:"po_no"`
	Supplier        SupplierBrief       `json:"supplier"`
	SupplierType    enum.SupplierType   `json:"supplier_type"`
	Status          enum.POStatus       `json:"status"`
	PaymentTerms    enum.POPaymentTerms `json:"payment_terms"`
	PrepayTotal     int64               `json:"prepay_total_micros"`
	PrepayPaid      int64               `json:"prepay_paid_micros"`
	PrepayBalance   int64               `json:"prepay_balance_micros"`
	Consumed        int64               `json:"consumed_micros"`
	PayableBalance  int64               `json:"payable_balance_micros"`
	ValidFrom       time.Time           `json:"valid_from"`
	ValidTo         time.Time           `json:"valid_to"`
	Models          []string            `json:"models"`
	NeedsSuper      bool                `json:"needs_super"`
	Reviewed        bool                `json:"reviewed"` // 财务已复核（needs_super 时等超管审批）
	LowBalance      bool                `json:"low_balance"`
	InvariantFailed bool                `json:"invariant_failed"`
	CreatedAt       time.Time           `json:"created_at"`
	UpdatedAt       time.Time           `json:"updated_at"`
	// 第二步
	SupplierGrade      string `json:"supplier_grade"` // preferred / normal / watch / suspended
	TerminateSuggested bool   `json:"terminate_suggested"`
	DepositPending     bool   `json:"deposit_pending"`
	SystemDrafted      bool   `json:"system_drafted"` // 系统起草（入驻通过自动生成）
}

// ItemDTO 是一行采购明细。
type ItemDTO struct {
	ID                  string     `json:"id"`
	AssetID             string     `json:"asset_id"`
	AssetName           string     `json:"asset_name"`
	ModelCode           string     `json:"model_code"`
	SourceListingID     string     `json:"source_listing_id"`
	SourceShortCode     string     `json:"source_short_code"`
	Cost                Prices4    `json:"cost"`
	Sale                *Prices4   `json:"sale,omitempty"`       // 管理端：上线时的售价（挂牌已建时为挂牌当前生效价）
	OpenPrice           *Prices4   `json:"open_price,omitempty"` // 管理端：供应商开放挂牌当前价
	SaleFloorOverride   *bool      `json:"sale_floor_override,omitempty"`
	ReservedRPM         int        `json:"reserved_rpm"`
	ReservedTPM         int        `json:"reserved_tpm"`
	Exclusive           bool       `json:"exclusive"`
	PlatformListingID   *string    `json:"platform_listing_id,omitempty"` // 管理端
	PlatformShortCode   *string    `json:"platform_short_code,omitempty"`
	PlatformStatus      *string    `json:"platform_listing_status,omitempty"`
	PendingSalePriceID  *string    `json:"pending_sale_price_id,omitempty"`
	ScheduledSaleFrom   *time.Time `json:"scheduled_sale_effective_from,omitempty"`
	ScheduledSalePrices *Prices4   `json:"scheduled_sale,omitempty"`
	// 参考价折扣：price_mode = ref_discount 时 cost = ref_snapshot × discount_ppm；ref_locked_at 为空 = 草稿按当前参考价试算
	PriceMode   string     `json:"price_mode"` // fixed / ref_discount
	DiscountPPM *int64     `json:"discount_ppm"`
	RefSnapshot *Prices4   `json:"ref_snapshot"`
	RefLockedAt *time.Time `json:"ref_locked_at"`
}

// DepositDTO 是采购单的履约保证金。
type DepositDTO struct {
	Required int64 `json:"required_micros"`
	Received int64 `json:"received_micros"`
	Used     int64 `json:"used_micros"` // 抵扣追偿
	Refunded int64 `json:"refunded_micros"`
	Held     int64 `json:"held_micros"` // 平台手里还有的
	Pending  bool  `json:"pending"`     // 要求了但没收齐（不能登记预付）
}

// QualityDTO 是采购单的扣款与追偿汇总。
type QualityDTO struct {
	DeductionTotal      int64 `json:"deduction_total_micros"`      // 已生效扣款合计
	FromPrepay          int64 `json:"from_prepay_micros"`          // 其中从预付余额扣（= recovered）
	FromPayable         int64 `json:"from_payable_micros"`         // 其中冲抵应付
	ToReceivable        int64 `json:"to_receivable_micros"`        // 其中记追偿应收
	StmtRecovery        int64 `json:"stmt_recovery_micros"`        // 对账单负净额转成的追偿应收（不算扣款，不在上面三项里；作废重出撤回的不算）
	RefundOverdue       int64 `json:"refund_overdue_micros"`       // 退还未用预付逾期转成的追偿应收（不算扣款，不在上面三项里）
	RecoveryOverdue     int64 `json:"recovery_overdue_micros"`     // 本单已逾期、未收回的追偿
	RecoveryOutstanding int64 `json:"recovery_outstanding_micros"` // 本单追偿应收未收回（含对账单负净额转的）
	Open                int64 `json:"open_deductions"`             // 未生效的扣款单数：管理端含复核中、待超管；供应商视角只数已通知他的（待回应、已申辩）
	StatementsOpen      int64 `json:"open_statements"`             // 未付款的采购对账单数
	// 按月出采购对账单（后付、允许超额、打开过超额）：应付只按对账单付款，不能直接建应付结清批次
	StatementScope bool       `json:"statement_scope"`
	StmtSince      *time.Time `json:"statement_since"`          // 对账单起算时刻（后付为空 = 按上线时间）
	StmtOpening    int64      `json:"statement_opening_micros"` // 起算时已有的应付（第一张对账单的期初）
}

// PaymentDTO 是一个付款批次。
type PaymentDTO struct {
	ID              string               `json:"id"`
	PurchaseOrderID string               `json:"purchase_order_id"`
	PONo            string               `json:"po_no,omitempty"`
	BatchNo         int                  `json:"batch_no"`
	Kind            enum.POPaymentKind   `json:"kind"`
	Amount          int64                `json:"amount_micros"`
	Status          enum.POPaymentStatus `json:"status"`
	DueAt           *time.Time           `json:"due_at"`
	BankRef         *string              `json:"bank_ref"`
	VoucherKey      *string              `json:"voucher_key,omitempty"` // 只给管理端
	PaidOn          *string              `json:"paid_on"`
	Note            *string              `json:"note"`
	FailReason      *string              `json:"fail_reason,omitempty"`
	TopUp           bool                 `json:"top_up"`                 // 追加预付
	TopUpPending    bool                 `json:"top_up_pending"`         // 追加预付待审批
	TopUpSuper      bool                 `json:"top_up_super,omitempty"` // 管理端付款列表，追加金额或关联关系要求超管处理
	TopUpRelated    bool                 `json:"top_up_related,omitempty"`
	PrepayTotal     *int64               `json:"prepay_total_micros,omitempty"`
	RequestedBy     *string              `json:"requested_by,omitempty"`
	ApprovedBy      *string              `json:"approved_by,omitempty"`
	RegisteredBy    *string              `json:"registered_by,omitempty"`
	RegisteredAt    *time.Time           `json:"registered_at,omitempty"`
	ReviewedBy      *string              `json:"reviewed_by,omitempty"`
	// 后台账号显示名（管理端；界面显示姓名，不显示 stf_… 编号）
	RequestedByName  *string    `json:"requested_by_name,omitempty"`
	ApprovedByName   *string    `json:"approved_by_name,omitempty"`
	RegisteredByName *string    `json:"registered_by_name,omitempty"`
	ReviewedByName   *string    `json:"reviewed_by_name,omitempty"`
	ReviewedAt       *time.Time `json:"reviewed_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	// 退还未用预付的到账期限；逾期后转成的追偿扣款单
	DeadlineAt         *time.Time `json:"deadline_at"`
	OverdueDeductionID *string    `json:"overdue_deduction_id"`
}

func staffRef(id *int64) *string {
	if id == nil {
		return nil
	}
	s := ids.Format(ids.Staff, *id)
	return &s
}

func paymentDTO(x *Payment, admin bool) PaymentDTO {
	o := PaymentDTO{ID: ids.Format(ids.POPayment, x.ID), PurchaseOrderID: ids.Format(ids.PurchaseOrder, x.POID), BatchNo: x.BatchNo,
		Kind: enum.POPaymentKind(x.Kind), Amount: x.Amount, Status: enum.POPaymentStatus(x.Status), DueAt: x.DueAt, BankRef: x.BankRef, Note: x.Note,
		TopUp: x.RequestedBy != nil, TopUpPending: x.RequestedBy != nil && x.ApprovedAt == nil && x.Status == enum.POPayPlanned, CreatedAt: x.CreatedAt, DeadlineAt: x.DeadlineAt}
	if x.OverdueDeductionID != nil {
		v := ids.Format(ids.PODeduction, *x.OverdueDeductionID)
		o.OverdueDeductionID = &v
	}
	if x.PaidOn != nil {
		s := x.PaidOn.Format("2006-01-02")
		o.PaidOn = &s
	}
	if admin {
		o.VoucherKey, o.FailReason = x.VoucherKey, x.FailReason
		o.RequestedBy, o.ApprovedBy, o.RegisteredBy, o.ReviewedBy = staffRef(x.RequestedBy), staffRef(x.ApprovedBy), staffRef(x.RegisteredBy), staffRef(x.ReviewedBy)
		o.RegisteredAt, o.ReviewedAt = x.RegisteredAt, x.ReviewedAt
	}
	return o
}

// EventDTO 是状态时间线的一条。
type EventDTO struct {
	FromStatus *enum.POStatus `json:"from_status"`
	ToStatus   *enum.POStatus `json:"to_status"`
	Action     string         `json:"action"`
	ActorType  enum.ActorType `json:"actor_type"`
	ActorID    *string        `json:"actor_id,omitempty"`   // 管理端
	ActorName  *string        `json:"actor_name,omitempty"` // 管理端：后台账号显示名
	Note       *string        `json:"note"`
	CreatedAt  time.Time      `json:"created_at"`
}

// DailyDTO 是逐日履约（北京自然日）。
type DailyDTO struct {
	Day      string `json:"day"`
	Consumed int64  `json:"consumed_micros"` // 从预付抵扣
	Payable  int64  `json:"payable_micros"`  // 记应付（后付、超额、穿透）
	Records  int64  `json:"records"`
}

// PODetail 是采购单详情。管理端与卖家中心共用，卖家中心不含售价、毛利、审批人与内部字段。
type PODetail struct {
	ID                   string              `json:"id"`
	PONo                 string              `json:"po_no"`
	Supplier             SupplierBrief       `json:"supplier"`
	Source               enum.POSource       `json:"source"`
	SupplierType         enum.SupplierType   `json:"supplier_type"`
	Status               enum.POStatus       `json:"status"`
	PaymentTerms         enum.POPaymentTerms `json:"payment_terms"`
	PrepayTotal          int64               `json:"prepay_total_micros"`
	TrancheAmount        *int64              `json:"tranche_amount_micros"`
	TrancheTriggerPPM    int64               `json:"tranche_trigger_ppm"`
	LowBalanceAlert      int64               `json:"low_balance_alert_micros"`
	ValidFrom            time.Time           `json:"valid_from"`
	ValidTo              time.Time           `json:"valid_to"`
	UnusedPolicy         enum.POUnusedPolicy `json:"unused_policy"`
	ExtendDays           int                 `json:"extend_days"`
	ExtendedAt           *time.Time          `json:"extended_at"`
	OverageAllowed       bool                `json:"overage_allowed"`
	QualityTerms         string              `json:"quality_terms"`
	DataTerms            json.RawMessage     `json:"data_terms"`
	Remark               *string             `json:"remark,omitempty"`
	PayoutAccount        json.RawMessage     `json:"payout_account"` // 收款账户快照（户名、开户行、尾号）；审批通过前为 null
	Agreement            *AgreementRef       `json:"agreement"`
	SupplierConfirmedAt  *time.Time          `json:"supplier_confirmed_at"`
	SupplierRejectReason *string             `json:"supplier_reject_reason"`
	DisplayConsent       bool                `json:"display_consent"`
	DisplayName          *string             `json:"display_name"`
	ConfirmDeadline      *time.Time          `json:"confirm_deadline"`
	// 余额（微元）
	PrepayPaid     int64 `json:"prepay_paid_micros"`
	Consumed       int64 `json:"consumed_micros"`
	Refunded       int64 `json:"refunded_micros"`
	Forfeited      int64 `json:"forfeited_micros"`
	PrepayBalance  int64 `json:"prepay_balance_micros"`
	PayableTotal   int64 `json:"payable_total_micros"`
	PayableOffset  int64 `json:"payable_offset_micros"`
	PayableSettled int64 `json:"payable_settled_micros"`
	PayableBalance int64 `json:"payable_balance_micros"`
	OvershootTotal int64 `json:"overshoot_total_micros"`
	// 估算：近 7 天日均采购成本、按当前余额可用天数（没有消耗为 null）
	DailyAvg7d *int64 `json:"daily_avg_7d_micros"`
	DaysLeft   *int64 `json:"days_left"`
	// 管理端：销售额、毛利（= 销售额 − 采购成本合计；采购成本 = 预付抵扣 + 应付累计）
	SaleGross   *int64 `json:"sale_gross_micros,omitempty"`
	CostTotal   *int64 `json:"cost_total_micros,omitempty"`
	GrossMargin *int64 `json:"gross_margin_micros,omitempty"`
	// 管理端：审批
	CreatedBy           *string    `json:"created_by,omitempty"`
	CreatedByName       *string    `json:"created_by_name,omitempty"`
	ReviewedByName      *string    `json:"reviewed_by_name,omitempty"`
	ApprovedByName      *string    `json:"approved_by_name,omitempty"`
	SystemDrafted       *bool      `json:"system_drafted,omitempty"` // 系统起草（入驻通过自动生成），created_by 为空
	SubmittedAt         *time.Time `json:"submitted_at,omitempty"`
	NeedsSuper          *bool      `json:"needs_super,omitempty"`
	ReviewedBy          *string    `json:"reviewed_by,omitempty"`
	ReviewedAt          *time.Time `json:"reviewed_at,omitempty"`
	ApprovedBy          *string    `json:"approved_by,omitempty"`
	ApprovedAt          *time.Time `json:"approved_at,omitempty"`
	ReturnReason        *string    `json:"return_reason,omitempty"`
	LowBalanceAlertedAt *time.Time `json:"low_balance_alerted_at,omitempty"`
	InvariantFailedAt   *time.Time `json:"invariant_failed_at,omitempty"`
	// 状态时间点
	GoingLiveAt     *time.Time `json:"going_live_at"`
	ActivatedAt     *time.Time `json:"activated_at"`
	ExhaustedAt     *time.Time `json:"exhausted_at"`
	SettlingAt      *time.Time `json:"settling_at"`
	ClosedAt        *time.Time `json:"closed_at"`
	TerminatedAt    *time.Time `json:"terminated_at"`
	TerminateReason *string    `json:"terminate_reason"`
	CanceledAt      *time.Time `json:"canceled_at"`
	CancelReason    *string    `json:"cancel_reason"`
	Version         int64      `json:"version"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`

	// 第二步
	QualityRules           json.RawMessage `json:"quality_rules"`
	Deposit                DepositDTO      `json:"deposit"`
	Quality                QualityDTO      `json:"quality"`
	Grade                  *GradeInfo      `json:"grade,omitempty"`                    // 管理端：供应商卖家等级与复核要求
	RelatedHit             json.RawMessage `json:"related_hit,omitempty"`              // 管理端：供应商与发起人的关联命中，非空即须超管审批
	TerminateSuggestedAt   *time.Time      `json:"terminate_suggested_at,omitempty"`   // 管理端：建议发起终止
	TerminateSuggestReason *string         `json:"terminate_suggest_reason,omitempty"` // 管理端
	TrancheHeldAt          *time.Time      `json:"tranche_held_at,omitempty"`          // 管理端：下一批因等级系数暂不转待付款
	// 第三步：由供应商入驻申请生成的采购单
	SupplierApp   *SupplierAppRef `json:"supplier_app,omitempty"` // 管理端：来源申请
	AgreementNote string          `json:"agreement_note"`         // 《平台采购协议》版本说明

	Items    []ItemDTO    `json:"items"`
	Payments []PaymentDTO `json:"payments"`
	Events   []EventDTO   `json:"events"`
	Daily    []DailyDTO   `json:"daily"` // 近 30 天逐日履约（有记录的日子）
}

// SupplierAppRef 是采购单的来源申请。
type SupplierAppRef struct {
	ID    string `json:"id"`
	AppNo string `json:"app_no"`
}

// AgreementRef 是采购单签署的协议版本（正文经 GET /api/agreements/{id}/content 下载）。
type AgreementRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

// supplierBrief 给管理端与供应商本人看的账号简要信息：昵称 → 企业实名名称 → 脱敏手机号 → 账号 ID（market.AdminAccountNameSQL 同口径）。
func supplierBrief(ctx context.Context, q db.Querier, uid int64) SupplierBrief {
	var name *string
	_ = q.QueryRow(ctx, `SELECT `+market.AdminAccountNameSQL("$1::bigint"), uid).Scan(&name)
	return SupplierBrief{ID: ids.Format(ids.User, uid), DisplayName: market.AccountLabel(name, uid)}
}

// publicDefaultName 是供应商同意公开展示时的默认展示名（会出现在公开页）：昵称 → 脱敏手机号 → 账号 ID，不默认公开企业名称。
func publicDefaultName(ctx context.Context, q db.Querier, uid int64) string {
	var nick *string
	var phone string
	if err := q.QueryRow(ctx, `SELECT NULLIF(nickname, ''), COALESCE(phone, '') FROM users WHERE id = $1`, uid).Scan(&nick, &phone); err == nil {
		switch {
		case nick != nil:
			return *nick
		case len(phone) >= 7:
			return phone[:3] + "****" + phone[len(phone)-4:]
		}
	}
	return ids.Format(ids.User, uid)
}

// buildDetail 组装详情。admin=false 为供应商视角。
func buildDetail(ctx context.Context, q db.Querier, p *PO, admin bool, now time.Time) (*PODetail, error) {
	o := &PODetail{ID: ids.Format(ids.PurchaseOrder, p.ID), PONo: p.No, Supplier: supplierBrief(ctx, q, p.SupplierID), Source: enum.POSource(p.Source),
		SupplierType: enum.SupplierType(p.SupplierType), Status: enum.POStatus(p.Status), PaymentTerms: enum.POPaymentTerms(p.Terms),
		PrepayTotal: p.PrepayTotal, TrancheAmount: p.TrancheAmount, TrancheTriggerPPM: p.TrancheTriggerPPM, LowBalanceAlert: p.LowBalanceAlert,
		ValidFrom: p.ValidFrom, ValidTo: p.ValidTo, UnusedPolicy: enum.POUnusedPolicy(p.UnusedPolicy), ExtendDays: p.ExtendDays, ExtendedAt: p.ExtendedAt,
		OverageAllowed: p.OverageAllowed, QualityTerms: p.QualityTerms, DataTerms: p.DataTerms, PayoutAccount: p.PayoutSnapshot,
		SupplierConfirmedAt: p.SupplierConfirmedAt, SupplierRejectReason: p.SupplierRejectReason, DisplayConsent: p.DisplayConsent, DisplayName: p.DisplayName,
		ConfirmDeadline: p.ConfirmDeadline, PrepayPaid: p.PrepayPaid, Consumed: p.Consumed, Refunded: p.Refunded, Forfeited: p.Forfeited,
		PrepayBalance: p.PrepayBalance, PayableTotal: p.PayableTotal, PayableOffset: p.PayableOffset, PayableSettled: p.PayableSettled,
		PayableBalance: p.PayableBalance, OvershootTotal: p.OvershootTotal,
		GoingLiveAt: p.GoingLiveAt, ActivatedAt: p.ActivatedAt, ExhaustedAt: p.ExhaustedAt, SettlingAt: p.SettlingAt, ClosedAt: p.ClosedAt,
		TerminatedAt: p.TerminatedAt, TerminateReason: p.TerminateReason, CanceledAt: p.CanceledAt, CancelReason: p.CancelReason,
		Version: p.Version, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, Items: []ItemDTO{}, Payments: []PaymentDTO{}, Events: []EventDTO{}, Daily: []DailyDTO{}}
	if len(o.PayoutAccount) == 0 {
		o.PayoutAccount = json.RawMessage(`null`)
	}
	o.AgreementNote = AgreementNote
	if admin {
		var ref SupplierAppRef
		var aid int64
		if err := q.QueryRow(ctx, `SELECT a.id, a.app_no FROM purchase_orders p JOIN supplier_applications a ON a.id = p.supplier_app_id WHERE p.id = $1`,
			p.ID).Scan(&aid, &ref.AppNo); err == nil {
			ref.ID = ids.Format(ids.SupplierApp, aid)
			o.SupplierApp = &ref
		}
	}
	o.QualityRules = p.QualityRules
	if len(o.QualityRules) == 0 {
		o.QualityRules = json.RawMessage(`{}`)
	}
	o.Deposit = DepositDTO{Required: p.DepositRequired, Received: p.DepositReceived, Used: p.DepositUsed, Refunded: p.DepositRefunded,
		Held: p.DepositHeld(), Pending: depositPending(p)}
	o.Quality.DeductionTotal = p.DeductionTotal
	o.Quality.StatementScope, o.Quality.StmtSince, o.Quality.StmtOpening = statementScope(p), p.StmtSince, p.StmtOpening
	// 未生效扣款单数：管理端含内部复核中的；供应商只数已通知他的（待回应、已申辩），复核中的他看不到
	openSts := []int16{enum.PODedNotified, enum.PODedAppealed}
	if admin {
		openSts = append(openSts, enum.PODedPendingReview, enum.PODedPendingSuper)
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(from_prepay) FILTER (WHERE status = $2), 0), COALESCE(sum(from_payable) FILTER (WHERE status = $2), 0),
		COALESCE(sum(to_receivable) FILTER (WHERE status = $2 AND statement_id IS NULL AND refund_payment_id IS NULL), 0), COALESCE(sum(to_receivable - recovered) FILTER (WHERE status = $2), 0),
		COALESCE(sum(to_receivable) FILTER (WHERE status = $2 AND statement_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM po_statements s WHERE s.id = po_deductions.statement_id AND s.status <> $8)), 0),
		count(*) FILTER (WHERE status = ANY($3)),
		(SELECT count(*) FROM po_statements WHERE po_id = $1 AND status IN ($4, $5, $6, $7)),
		COALESCE(sum(to_receivable) FILTER (WHERE status = $2 AND refund_payment_id IS NOT NULL), 0),
		COALESCE(sum(to_receivable - recovered) FILTER (WHERE status = $2 AND overdue_at IS NOT NULL), 0)
		FROM po_deductions WHERE po_id = $1`, p.ID, enum.PODedEffective, openSts,
		enum.POStmtPendingConfirm, enum.POStmtConfirmed, enum.POStmtDisputed, enum.POStmtInvoiced, enum.POStmtVoided).
		Scan(&o.Quality.FromPrepay, &o.Quality.FromPayable, &o.Quality.ToReceivable, &o.Quality.RecoveryOutstanding, &o.Quality.StmtRecovery, &o.Quality.Open, &o.Quality.StatementsOpen,
			&o.Quality.RefundOverdue, &o.Quality.RecoveryOverdue); err != nil {
		return nil, err
	}
	if p.AgreementID != nil && p.AgreementVersion != nil {
		o.Agreement = &AgreementRef{ID: ids.Format(ids.Agreement, *p.AgreementID), Version: *p.AgreementVersion}
	}
	if admin {
		r := p.Remark
		o.Remark = &r
		cost := p.Consumed + p.PayableTotal
		margin := p.SaleGross - cost
		sg := p.SaleGross
		o.SaleGross, o.CostTotal, o.GrossMargin = &sg, &cost, &margin
		if p.CreatedBy != 0 {
			cb := ids.Format(ids.Staff, p.CreatedBy)
			o.CreatedBy = &cb
		}
		sys := p.CreatedBy == 0
		ns := p.NeedsSuper
		o.SystemDrafted, o.SubmittedAt, o.NeedsSuper = &sys, p.SubmittedAt, &ns
		o.ReviewedBy, o.ReviewedAt, o.ApprovedBy, o.ApprovedAt, o.ReturnReason = staffRef(p.ReviewedBy), p.ReviewedAt, staffRef(p.ApprovedBy), p.ApprovedAt, p.ReturnReason
		o.LowBalanceAlertedAt, o.InvariantFailedAt = p.LowBalanceAlertedAt, p.InvariantFailedAt
		o.TerminateSuggestedAt, o.TerminateSuggestReason, o.TrancheHeldAt = p.TerminateSuggestedAt, p.TerminateSuggestReason, p.TrancheHeldAt
	}
	// 近 7 天日均采购成本（预付抵扣 + 应付）与可用天数
	var c7 int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(-amount) FILTER (WHERE kind = $2), 0) + COALESCE(sum(payable_delta) FILTER (WHERE kind IN ($3, $4)), 0)
		FROM po_ledger WHERE po_id = $1 AND created_at >= $5`, p.ID, enum.POLedConsume, enum.POLedPayable, enum.POLedOvershoot, now.Add(-7*24*time.Hour)).Scan(&c7); err != nil {
		return nil, err
	}
	if c7 > 0 {
		avg := (c7 + 6) / 7
		o.DailyAvg7d = &avg
		if p.Prepay() {
			d := p.PrepayBalance / avg
			o.DaysLeft = &d
		}
	}
	items, err := Items(ctx, q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		x := ItemDTO{ID: ids.Format(ids.POItem, it.ID), AssetID: ids.Format(ids.Asset, it.AssetID), ModelCode: it.ModelCode,
			SourceListingID: ids.Format(ids.Listing, it.SourceListingID), Cost: p4(it.Cost), ReservedRPM: it.ReservedRPM, ReservedTPM: it.ReservedTPM,
			Exclusive: it.Exclusive, PriceMode: "fixed", RefLockedAt: it.RefLockedAt}
		if it.PriceMode == PriceRefDiscount {
			x.PriceMode, x.DiscountPPM = "ref_discount", it.DiscountPPM
			if it.Ref != nil {
				r := p4(*it.Ref)
				x.RefSnapshot = &r
			}
		}
		_ = q.QueryRow(ctx, `SELECT a.name, l.short_code FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, it.SourceListingID).
			Scan(&x.AssetName, &x.SourceShortCode)
		if admin {
			sale := p4(it.Sale)
			fo := it.SaleFloorOverride
			x.Sale, x.SaleFloorOverride = &sale, &fo
			if v, err := priceNow(ctx, q, it.SourceListingID, now); err == nil {
				op := p4(v)
				x.OpenPrice = &op
			}
			if it.PlatformListingID != nil {
				lid := ids.Format(ids.Listing, *it.PlatformListingID)
				var sc string
				var st int16
				if err := q.QueryRow(ctx, `SELECT short_code, status FROM listings WHERE id = $1`, *it.PlatformListingID).Scan(&sc, &st); err == nil {
					code := enum.ListingStatus(st).Code()
					x.PlatformListingID, x.PlatformShortCode, x.PlatformStatus = &lid, &sc, &code
				}
				if v, err := priceNow(ctx, q, *it.PlatformListingID, now); err == nil {
					cur := p4(v)
					x.Sale = &cur
				}
				var from time.Time
				var in, out, cr, cw int64
				if err := q.QueryRow(ctx, `SELECT effective_from, price_in, price_out, price_cache_read, price_cache_write FROM listing_prices
					WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from > $2 ORDER BY effective_from LIMIT 1`, *it.PlatformListingID, now).
					Scan(&from, &in, &out, &cr, &cw); err == nil {
					x.ScheduledSaleFrom = &from
					x.ScheduledSalePrices = &Prices4{In: in, Out: out, CacheRead: cr, CacheWrite: cw}
				}
			}
			var sp int64
			if err := q.QueryRow(ctx, `SELECT id FROM po_sale_price_requests WHERE po_item_id = $1 AND status = $2`, it.ID, enum.ApprovalPending).Scan(&sp); err == nil {
				s := ids.Format(ids.POSalePrice, sp)
				x.PendingSalePriceID = &s
			}
		}
		o.Items = append(o.Items, x)
	}
	pays, err := Payments(ctx, q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, x := range pays {
		if !admin && (x.Status == enum.POPayPlanned || x.Status == enum.POPayCanceled || (x.RequestedBy != nil && x.ApprovedAt == nil)) {
			continue
		}
		o.Payments = append(o.Payments, paymentDTO(x, admin))
	}
	rows, err := q.Query(ctx, `SELECT from_status, to_status, action, actor_type, actor_id, note, created_at FROM po_events WHERE po_id = $1 ORDER BY created_at, id`, p.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e EventDTO
		var from, to *int16
		var at int16
		var aid *int64
		if err := rows.Scan(&from, &to, &e.Action, &at, &aid, &e.Note, &e.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		if from != nil {
			v := enum.POStatus(*from)
			e.FromStatus = &v
		}
		if to != nil {
			v := enum.POStatus(*to)
			e.ToStatus = &v
		}
		e.ActorType = enum.ActorType(at)
		if admin && aid != nil {
			k := ids.Staff
			if at == enum.ActorUser {
				k = ids.User
			}
			s := ids.Format(k, *aid)
			e.ActorID = &s
		}
		if !admin && !supplierEvent(&e) {
			continue
		}
		o.Events = append(o.Events, e)
	}
	rows.Close()
	if admin {
		refs := []nameRef{{o.CreatedBy, &o.CreatedByName}, {o.ReviewedBy, &o.ReviewedByName}, {o.ApprovedBy, &o.ApprovedByName}}
		for i := range o.Payments {
			refs = append(refs, paymentNameRefs(&o.Payments[i])...)
		}
		for i := range o.Events {
			if o.Events[i].ActorType == enum.ActorType(enum.ActorStaff) {
				refs = append(refs, nameRef{o.Events[i].ActorID, &o.Events[i].ActorName})
			}
		}
		if err := fillStaffNames(ctx, q, refs...); err != nil {
			return nil, err
		}
	}
	drows, err := q.Query(ctx, `SELECT (created_at AT TIME ZONE 'Asia/Shanghai')::date::text AS d,
		COALESCE(sum(-amount) FILTER (WHERE kind = $2), 0), COALESCE(sum(payable_delta) FILTER (WHERE kind IN ($3, $4)), 0),
		COALESCE(sum(record_n) FILTER (WHERE kind IN ($2, $3, $4)), 0)
		FROM po_ledger WHERE po_id = $1 AND kind IN ($2, $3, $4) AND created_at >= $5 GROUP BY d ORDER BY d`,
		p.ID, enum.POLedConsume, enum.POLedPayable, enum.POLedOvershoot, now.In(clock.Shanghai).AddDate(0, 0, -30))
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var d DailyDTO
		if err := drows.Scan(&d.Day, &d.Consumed, &d.Payable, &d.Records); err != nil {
			return nil, err
		}
		o.Daily = append(o.Daily, d)
	}
	return o, drows.Err()
}

func priceNow(ctx context.Context, q db.Querier, listingID int64, now time.Time) (money.Prices, error) {
	var in, out, cr, cw int64
	err := q.QueryRow(ctx, `SELECT price_in, price_out, price_cache_read, price_cache_write FROM listing_prices
		WHERE listing_id = $1 AND canceled_at IS NULL AND effective_from <= $2 AND (effective_to IS NULL OR effective_to > $2)
		ORDER BY effective_from DESC LIMIT 1`, listingID, now).Scan(&in, &out, &cr, &cw)
	return money.Prices{In: money.UnitPrice(in), Out: money.UnitPrice(out), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}, err
}

// supplierEvent 决定供应商视角的时间线：平台内部动作（起草、审批往返、追加预付申请与审批、自营售价调整）整条不给；
// 付款复核驳回只留批次与金额，不带内部备注。返回是否保留。
func supplierEvent(e *EventDTO) bool {
	switch {
	case e.Action == "approved":
		e.Note = nil // 审批备注是内部的；供应商只需知道「发给你确认」
		return true
	case e.Action == "created", e.Action == "updated", e.Action == "submitted", e.Action == "reviewed", e.Action == "returned",
		strings.HasPrefix(e.Action, "top_up_"), strings.HasPrefix(e.Action, "sale_price_"):
		return false
	// 第二步的内部动作：扣款单起草、财务复核 / 驳回、通知前撤销、等级复核意见、建议终止、按等级暂缓下一批（供应商只看到通知之后的扣款动作）
	case e.Action == "deduction_created", e.Action == "deduction_reviewed", e.Action == "deduction_rejected", e.Action == "deduction_discarded",
		e.Action == "grade_reviewed", e.Action == "terminate_suggested", e.Action == "tranche_held",
		// 提交说明（关联、售价下限豁免、系统预检已知悉的项）、扣款转人工的原因、开票提醒记录也是平台内部的
		e.Action == "related_note", e.Action == "override_note", e.Action == "precheck_acked", e.Action == "deduction_manual",
		e.Action == "statement_invoice_reminded", e.Action == "statement_payment_manual", e.Action == "approval_note":
		return false
	case e.Action == "payment_review_rejected" && e.Note != nil:
		if i := strings.Index(*e.Note, "："); i >= 0 {
			n := (*e.Note)[:i]
			e.Note = &n
		}
	}
	return true
}
