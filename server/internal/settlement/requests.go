package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"speedtoken/server/internal/bankfile/guard"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

// 结算申请。
//
// 状态机：INVOICE_PENDING →（上传发票）REVIEWING →（财务通过）APPROVED →（登记打款）DONE；REVIEWING → REJECTED；
// INVOICE_PENDING / REVIEWING → CANCELED（卖家取消；待开票超过 settle_invoice_timeout_days 自动取消）；APPROVED → FAILED →（重试）APPROVED；
// FAILED → CANCELED；REVIEWING →（退回发票）INVOICE_PENDING。大额（> settle_review_threshold）首审通过后仍停在 REVIEWING，
// 由第二名财务或超管复核后才进入 APPROVED。
//
// 记账：提交 payable → requested；驳回、取消 requested → payable；付款 requested → settled，对账单置 PAID（结算付款）。

// RequestStatement 是申请包含的一张对账单。
type RequestStatement struct {
	ID            string `json:"id"`
	No            string `json:"statement_no"`
	Period        string `json:"period"`
	PayableMicros int64  `json:"payable_micros"`
}

// RequestInvoice 是申请的发票。
type RequestInvoice struct {
	ID           string     `json:"id"`
	InvoiceNo    *string    `json:"invoice_no"`
	AmountMicros int64      `json:"amount_micros"`
	FileKey      string     `json:"file_key"`
	FileKeys     []string   `json:"file_keys"` // 全部发票文件（第一个同 file_key）
	InvoiceDate  *string    `json:"invoice_date"`
	TaxMicros    *int64     `json:"tax_micros"` // 税额；老发票为空
	VerifiedAt   *time.Time `json:"verified_at"`
	State        string     `json:"state"` // pending 待核验 / verified 已核验 / returned 已退回
	ReturnReason *string    `json:"return_reason"`
	CreatedAt    time.Time  `json:"created_at"`
	// 系统查验结论（为空 = 没查）
	VerifyOutcome   *string           `json:"verify_outcome"` // matched / mismatched / void / red / not_found / unavailable / unchecked
	VerifyText      *string           `json:"verify_outcome_text"`
	VerifyNote      *string           `json:"verify_note"`
	VerifyProvider  *string           `json:"verify_provider"`
	CheckedAt       *time.Time        `json:"checked_at"`
	AutoRule        *string           `json:"auto_rule"` // 系统自动过发票关 / 自动退回用的规则
	ManualChecked   bool              `json:"manual_checked"`
	ManualCheckNote *string           `json:"manual_check_note"`
	RecheckAt       *time.Time        `json:"recheck_requested_at"` // 卖家对自动退回申请人工查验
	RecheckReason   *string           `json:"recheck_reason"`
	Checks          []InvoiceCheckDTO `json:"checks,omitempty"` // 管理端：查验记录（新的在前）
}

// RiskChecks 是提交与审核时再查一次的三项。
type RiskChecks struct {
	OpenDisputes  int   `json:"open_disputes"`
	DebtMicros    int64 `json:"debt_micros"`
	Investigation bool  `json:"investigation"`
	// 平台采购逾期未付的款项（退还未用预付逾期转的追偿、逾期的质量追偿）；大于 0 时不能发起新的结算申请
	POOverdueMicros int64 `json:"po_overdue_micros"`
}

// SettlementRequest 是对外的结算申请。
type SettlementRequest struct {
	ID                string                `json:"id"`
	RequestNo         string                `json:"request_no"`
	SellerID          string                `json:"seller_id"`
	Statements        []RequestStatement    `json:"statements" ts:"RequestStatement[] | null"` // 没有对账单时为 null
	AmountMicros      int64                 `json:"amount_micros"`
	PayoutAccount     map[string]any        `json:"payout_account"`
	VoucherType       *enum.VoucherType     `json:"voucher_type"`
	Invoice           *RequestInvoice       `json:"invoice"`
	InvoiceState      string                `json:"invoice_state"` // none 未上传 / pending 待核验 / verified 已核验 / returned 已退回
	Status            enum.SettlementStatus `json:"status"`
	NeedsSecondReview bool                  `json:"needs_second_review"`
	AwaitingSecond    bool                  `json:"awaiting_second_review"`
	ReviewerID        *string               `json:"reviewer_id"`
	SecondReviewerID  *string               `json:"second_reviewer_id"`
	ReviewerName      *string               `json:"reviewer_name,omitempty"`        // 只给管理端：后台账号显示名
	SecondReviewerNm  *string               `json:"second_reviewer_name,omitempty"` // 只给管理端
	ReviewNote        *string               `json:"review_note"`
	RejectReason      *string               `json:"reject_reason"`
	FailReason        *string               `json:"fail_reason"`
	InvoiceReturn     *string               `json:"invoice_return_reason"`
	VoucherKey        *string               `json:"voucher_key"`
	VoucherURL        *string               `json:"voucher_url"` // 回单是管理端上传的文件时的下载地址（卖家 /sell/settlement-requests/{id}/voucher，管理端 /admin/files/{id}）；登记的是回单编号时为 null
	BankSerial        *string               `json:"bank_serial"`
	PaidOn            *string               `json:"paid_on"`
	PaidAt            *time.Time            `json:"paid_at"`
	ReviewedAt        *time.Time            `json:"reviewed_at"`
	CreatedAt         time.Time             `json:"created_at"`
	UpdatedAt         time.Time             `json:"updated_at"`
	InvoiceDeadline   *time.Time            `json:"invoice_deadline"` // 待开票截止（被系统自动退回发票后至少顺延到退回后第 7 天）
	AutoRule          *string               `json:"auto_rule"`        // 系统初审用的规则；为空 = 财务审核
	AutoLabel         *string               `json:"auto_rule_label"`  // 「系统初审」标签
	AutoReviewNote    *string               `json:"auto_review_note"` // 没有系统初审的原因，或付款前新出现风险退回人工的原因
	ReturnedInvoice   *RequestInvoice       `json:"returned_invoice"` // 最近一次被退回的发票（看原因、申请人工查验）
	CanRecheck        bool                  `json:"can_recheck"`      // 卖家可对系统自动退回申请人工查验
	// 管理端补充
	SellerName *string       `json:"seller_name,omitempty"`
	SellerKYC  *enum.KYCType `json:"seller_kyc_type,omitempty"`
	RiskChecks *RiskChecks   `json:"risk_checks,omitempty"`
}

type reqRow struct {
	ID, SellerID             int64
	No                       string
	StatementIDs             []int64
	Amount                   int64
	Snapshot                 []byte
	VoucherType              *int16
	InvoiceID                *int64
	Status                   int16
	Reviewer, Second         *int64
	RejectReason, VoucherKey *string
	PaidAt                   *time.Time
	BankSerial               *string
	PaidOn                   *time.Time
	FailReason, ReviewNote   *string
	ReviewedAt, SecondAt     *time.Time
	InvoiceReturn            *string
	CreatedAt, UpdatedAt     time.Time
	InvoiceDeadline          *time.Time // 被自动退回发票后顺延的开票截止
	AutoRule                 *string    // 系统初审用的规则
	AutoReviewAt             *time.Time
	AutoReviewNote           *string
}

const reqCols = `id, seller_id, request_no, statement_ids, amount, payout_account_snapshot, voucher_type, invoice_id, status, reviewer_id,
	second_reviewer_id, reject_reason, voucher_key, paid_at, bank_serial, paid_on, fail_reason, review_note, reviewed_at, second_reviewed_at,
	invoice_return_reason, created_at, updated_at, invoice_deadline, auto_rule, auto_review_at, auto_review_note`

func scanReq(row pgx.Row) (*reqRow, error) {
	var r reqRow
	err := row.Scan(&r.ID, &r.SellerID, &r.No, &r.StatementIDs, &r.Amount, &r.Snapshot, &r.VoucherType, &r.InvoiceID, &r.Status, &r.Reviewer,
		&r.Second, &r.RejectReason, &r.VoucherKey, &r.PaidAt, &r.BankSerial, &r.PaidOn, &r.FailReason, &r.ReviewNote, &r.ReviewedAt, &r.SecondAt,
		&r.InvoiceReturn, &r.CreatedAt, &r.UpdatedAt, &r.InvoiceDeadline, &r.AutoRule, &r.AutoReviewAt, &r.AutoReviewNote)
	return &r, err
}

func (s *Service) loadReq(ctx context.Context, q db.Querier, id int64, lock bool) (*reqRow, error) {
	sql := `SELECT ` + reqCols + ` FROM settlement_requests WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	r, err := scanReq(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("结算申请不存在")
	}
	return r, err
}

func (s *Service) reviewThreshold(ctx context.Context) int64 {
	return s.int64Setting(ctx, settings.SettleReviewThreshold, 50_000_000_000)
}

func (s *Service) reqDTO(ctx context.Context, q db.Querier, r *reqRow, admin bool) (*SettlementRequest, error) {
	out := &SettlementRequest{ID: ids.Format(ids.SettlementRequest, r.ID), RequestNo: r.No, SellerID: ids.Format(ids.User, r.SellerID),
		AmountMicros: r.Amount, Status: enum.SettlementStatus(r.Status), ReviewNote: r.ReviewNote, RejectReason: r.RejectReason,
		FailReason: r.FailReason, InvoiceReturn: r.InvoiceReturn, VoucherKey: r.VoucherKey, BankSerial: r.BankSerial, PaidAt: r.PaidAt,
		ReviewedAt: r.ReviewedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, InvoiceState: "none"}
	out.NeedsSecondReview = r.Amount > s.reviewThreshold(ctx)
	out.AwaitingSecond = r.Status == enum.SettleReviewing && r.Reviewer != nil && r.Second == nil && out.NeedsSecondReview
	if r.VoucherType != nil {
		v := enum.VoucherType(*r.VoucherType)
		out.VoucherType = &v
	}
	if r.Reviewer != nil {
		v := ids.Format(ids.Staff, *r.Reviewer)
		out.ReviewerID = &v
	}
	if r.Second != nil {
		v := ids.Format(ids.Staff, *r.Second)
		out.SecondReviewerID = &v
	}
	if r.PaidOn != nil {
		v := r.PaidOn.Format("2006-01-02")
		out.PaidOn = &v
	}
	snap := map[string]any{}
	_ = json.Unmarshal(r.Snapshot, &snap)
	delete(snap, "account_no_enc")
	out.PayoutAccount = snap
	rows, err := q.Query(ctx, `SELECT id, statement_no, period_start, payable_amount FROM statements WHERE id = ANY($1) ORDER BY period_start`, r.StatementIDs)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, amt int64
		var no string
		var ps time.Time
		if err := rows.Scan(&id, &no, &ps, &amt); err != nil {
			rows.Close()
			return nil, err
		}
		out.Statements = append(out.Statements, RequestStatement{ID: ids.Format(ids.Statement, id), No: no, Period: ps.Format("2006-01"), PayableMicros: amt})
	}
	rows.Close()
	if r.InvoiceID != nil {
		inv, err := loadInvoice(ctx, q, *r.InvoiceID, admin)
		if err != nil {
			return nil, err
		}
		if inv != nil {
			out.Invoice = inv
			out.InvoiceState = inv.State
		}
	} else if r.InvoiceReturn != nil {
		out.InvoiceState = "returned"
	}
	if r.InvoiceID == nil {
		var last int64
		err := q.QueryRow(ctx, `SELECT id FROM seller_invoices WHERE settlement_request_id = $1 AND returned_at IS NOT NULL ORDER BY created_at DESC LIMIT 1`, r.ID).Scan(&last)
		if err != nil && !db.IsNoRows(err) {
			return nil, err
		}
		if last != 0 {
			if out.ReturnedInvoice, err = loadInvoice(ctx, q, last, admin); err != nil {
				return nil, err
			}
			ri := out.ReturnedInvoice
			out.CanRecheck = r.Status == enum.SettleInvoicePending && ri != nil && ri.AutoRule != nil && *ri.AutoRule == ruleInvoiceReturn.Name && ri.RecheckAt == nil
		}
	}
	dl := InvoiceDeadline(r.CreatedAt, InvoiceTimeoutDays(ctx, s.Settings))
	if r.InvoiceDeadline != nil && r.InvoiceDeadline.After(dl) {
		dl = *r.InvoiceDeadline
	}
	out.InvoiceDeadline = &dl
	out.AutoRule, out.AutoLabel, out.AutoReviewNote = r.AutoRule, ruleLabelPtr(r.AutoRule), r.AutoReviewNote
	if f, ok, err := voucherFile(ctx, q, r); err != nil {
		return nil, err
	} else if ok {
		u := "/api/console/sell/settlement-requests/" + out.ID + "/voucher"
		if admin {
			u = file.AdminURL(f.ID)
		}
		out.VoucherURL = &u
	}
	if admin && (r.Reviewer != nil || r.Second != nil) {
		if err := q.QueryRow(ctx, `SELECT `+StaffNameSQL("$1::bigint")+`, `+StaffNameSQL("$2::bigint"), r.Reviewer, r.Second).
			Scan(&out.ReviewerName, &out.SecondReviewerNm); err != nil {
			return nil, err
		}
	}
	if admin {
		name, kt, err := subject(ctx, q, r.SellerID)
		if err != nil {
			return nil, err
		}
		k := enum.KYCType(kt)
		out.SellerName, out.SellerKYC = &name, &k
		rc, err := riskChecks(ctx, q, r.SellerID)
		if err != nil {
			return nil, err
		}
		out.RiskChecks = rc
	}
	return out, nil
}

func riskChecks(ctx context.Context, q db.Querier, sellerID int64) (*RiskChecks, error) {
	var rc RiskChecks
	err := q.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM disputes WHERE seller_id = $1 AND status IN ($2, $3, $4)),
		COALESCE((SELECT debt FROM seller_balances WHERE seller_id = $1), 0),
		EXISTS (SELECT 1 FROM settlement_entries WHERE seller_id = $1 AND hold_flags & $5 <> 0 AND status <> 4)`,
		sellerID, enum.DisputeOpen, enum.DisputeSellerReply, enum.DisputeArbitrating, enum.HoldInvestigation).
		Scan(&rc.OpenDisputes, &rc.DebtMicros, &rc.Investigation)
	if err != nil {
		return &rc, err
	}
	rc.POOverdueMicros, err = wallet.POOverdueOwed(ctx, q, sellerID) // 扣掉待复核的追偿收款登记
	return &rc, err
}

// CreateRequestInput 是发起结算申请的请求。
type CreateRequestInput struct {
	StatementIDs    []int64
	PayoutAccountID int64
}

// CreateRequest 发起结算申请（自动校验不通过直接返回原因，不生成申请）。
func (s *Service) CreateRequest(ctx context.Context, sellerID int64, in CreateRequestInput) (*SettlementRequest, error) {
	return s.createRequest(ctx, sellerID, in, nil, nil)
}

// createRequest 是发起结算申请的实现。auto 非空时是系统代卖家提交：审计改记 automation.Done（actor=系统 + 规则），
// after 在同一事务里执行（标记对账单、发站内信）。所有前置校验与卖家自己提交完全相同。
func (s *Service) createRequest(ctx context.Context, sellerID int64, in CreateRequestInput, auto *automation.Action,
	after func(tx pgx.Tx, reqNo, reqExt string) error) (*SettlementRequest, error) {
	if len(in.StatementIDs) == 0 {
		return nil, httpx.BadRequest("至少选择一张对账单")
	}
	if len(in.StatementIDs) > 24 {
		return nil, httpx.BadRequest("一次最多选择 24 张对账单")
	}
	seen := map[int64]bool{}
	for _, id := range in.StatementIDs {
		if seen[id] {
			return nil, httpx.BadRequest("对账单重复")
		}
		seen[id] = true
	}
	var out *SettlementRequest
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if b, err := s.settleBlock(ctx, tx, sellerID); err != nil {
			return err
		} else if b != nil {
			return b.err
		}
		_, kycType, err := subject(ctx, tx, sellerID)
		if err != nil {
			return err
		}
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 AND user_id = $2`, in.PayoutAccountID, sellerID))
		if db.IsNoRows(err) {
			return httpx.BadRequest("收款账户不存在")
		}
		if err != nil {
			return err
		}
		if p.Status != enum.PayoutVerified {
			return httpx.Conflict("收款账户未通过验证")
		}
		if s.now().Before(p.ChangedAt.Add(s.cooldown(ctx))) {
			return httpx.Conflict("收款账户变更后在冷却期内，暂不能发起结算申请")
		}
		k, err := openBook(ctx, tx, sellerID)
		if err != nil {
			return err
		}
		// 锁住卖家余额后整套再查一次，以加锁后的结果为准（审查修正）：逾期任务把扣款单置逾期后在同一事务里锁同一行（holdOffset），
		// 加锁前那次可能读到对方未提交的旧值；READ COMMITTED 下这里的新语句能读到对方刚提交的逾期款、认定程序与欠款。
		if b, err := s.settleBlock(ctx, tx, sellerID); err != nil {
			return err
		} else if b != nil {
			return b.err
		}
		if k.bal.Debt > 0 {
			return httpx.Conflict("有欠款未抵扣，不能发起结算申请")
		}
		var total int64
		rows, err := tx.Query(ctx, `SELECT id, seller_id, status, payable_amount FROM statements WHERE id = ANY($1) ORDER BY id FOR UPDATE`, in.StatementIDs)
		if err != nil {
			return err
		}
		n := 0
		for rows.Next() {
			var id, sid, amt int64
			var st int16
			if err := rows.Scan(&id, &sid, &st, &amt); err != nil {
				rows.Close()
				return err
			}
			n++
			if sid != sellerID {
				rows.Close()
				return httpx.BadRequest("对账单不存在")
			}
			if st != enum.StatementLocked {
				rows.Close()
				return httpx.Conflict("所选对账单必须都是已锁定状态")
			}
			total += amt
		}
		rows.Close()
		if n != len(in.StatementIDs) {
			return httpx.BadRequest("对账单不存在")
		}
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_requests WHERE seller_id = $1 AND statement_ids && $2
			AND status IN ($3, $4, $5, $6))`, sellerID, in.StatementIDs, enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved,
			enum.SettleFailed).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return httpx.Conflict("所选对账单已被其他结算申请占用")
		}
		if minAmt := s.int64Setting(ctx, settings.SettleMin, 100_000_000); total < minAmt {
			return httpx.Conflict(fmt.Sprintf("合计金额低于最低结算金额 %s 元，累积到下期再申请", money.FormatYuan(money.Micros(minAmt), 2)))
		}
		if !money.IsFenMultiple(money.Micros(total)) {
			return fmt.Errorf("settlement: 对账单应结金额不是分的整数倍")
		}
		id := ids.New()
		snap, _ := json.Marshal(payoutSnapshot(p))
		vt := enum.VoucherEnterpriseInvoice
		status := enum.SettleInvoicePending
		if kycType == enum.KYCIndividual {
			// 个人卖家开不出发票：申请直接进待审核（系统初审 RunAutoReview、财务审核 ApproveRequest、进度条「不用发票」都按这个口径写），
			// 不进开票提醒与超时取消。开关 individual_settlement_enabled 在税务师确认凭证与代扣代缴做法前保持关闭；
			// 若结论是「卖家代开发票」再改回待开票
			vt = enum.VoucherIndividual
			status = enum.SettleReviewing
		}
		if _, err := tx.Exec(ctx, `INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot,
			voucher_type, status, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, ids.NewNo("SR"), sellerID, in.StatementIDs, total,
			snap, vt, status, s.now()); err != nil {
			return err
		}
		if err := k.move(ctx, enum.SAPayable, enum.SARequested, total, enum.SLRequestHold, enum.RefSettlementRequest, id); err != nil {
			if errors.Is(err, ErrInsufficient) {
				return httpx.Conflict("可用收入不足（有未过账的冲正扣回），请稍后再试")
			}
			return err
		}
		ext := ids.Format(ids.SettlementRequest, id)
		if auto != nil {
			a := *auto
			a.ObjectType, a.ObjectID = "settlement_request", ext
			a.After = map[string]any{"amount_micros": total, "statements": len(in.StatementIDs)}
			if _, err := automation.Done(ctx, tx, a, s.now()); err != nil {
				return err
			}
		} else if err := audit.Write(ctx, tx, audit.Entry{Action: "settlement_request.create", ObjectType: "settlement_request",
			ObjectID: ext, After: map[string]any{"amount_micros": total, "statements": len(in.StatementIDs)}}); err != nil {
			return err
		}
		r, err := s.loadReq(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if after != nil {
			if err := after(tx, r.No, ext); err != nil {
				return err
			}
		}
		out, err = s.reqDTO(ctx, tx, r, false)
		return err
	})
	return out, err
}

// releaseRequest 把申请占用的金额退回 payable（驳回、取消）。
func (s *Service) releaseRequest(ctx context.Context, tx pgx.Tx, r *reqRow) error {
	k, err := openBook(ctx, tx, r.SellerID)
	if err != nil {
		return err
	}
	if err := k.move(ctx, enum.SARequested, enum.SAPayable, r.Amount, enum.SLRequestRelease, enum.RefSettlementRequest, r.ID); err != nil {
		return err
	}
	// 系统按卖家选择自动申请过的对账单，申请被驳回或取消后不再自动重新申请，写明由卖家自己处理
	_, err = tx.Exec(ctx, `UPDATE statements SET after_lock_note = $2 WHERE id = ANY($1) AND after_lock = 2 AND after_lock_done_at IS NOT NULL`,
		r.StatementIDs, "结算申请 "+r.No+" 没有完成（被驳回或取消），系统不再自动申请。请按原因处理后自己重新申请，或整单转入余额")
	return err
}

// InvoiceInput 是卖家上传的结算发票（号码、开票日期、价税合计、税额都必填）。
type InvoiceInput struct {
	No          string
	Date        string // YYYY-MM-DD
	TotalMicros int64  // 价税合计，必须等于申请金额
	TaxMicros   *int64 // 税额（≥ 0，小于价税合计；免税发票填 0）
	FileKeys    []string
}

// reInvoiceNo 是发票号码：全电发票 20 位、纸质 / 老版电子发票 8 位号码，统一按 8～20 位数字或大写字母收。
var reInvoiceNo = regexp.MustCompile(`^[0-9A-Z]{8,20}$`)

// checkInvoiceInput 是提交前就能判断的格式校验（金额是否等于申请金额在事务里比）。
func (s *Service) checkInvoiceInput(in *InvoiceInput) (time.Time, error) {
	in.No = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(in.No), " ", ""))
	if in.No == "" {
		return time.Time{}, httpx.BadRequest("请填写发票号码")
	}
	if !reInvoiceNo.MatchString(in.No) {
		return time.Time{}, httpx.BadRequest("发票号码为 8～20 位数字或字母（全电发票 20 位）")
	}
	if strings.TrimSpace(in.Date) == "" {
		return time.Time{}, httpx.BadRequest("请填写开票日期")
	}
	date, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(in.Date), clock.Shanghai)
	if err != nil {
		return time.Time{}, httpx.BadRequest("开票日期格式为 YYYY-MM-DD")
	}
	if date.After(s.now().In(clock.Shanghai)) {
		return time.Time{}, httpx.BadRequest("开票日期不能晚于今天")
	}
	if in.TotalMicros <= 0 {
		return time.Time{}, httpx.BadRequest("请填写价税合计")
	}
	if in.TaxMicros == nil {
		return time.Time{}, httpx.BadRequest("请填写税额（免税发票填 0）")
	}
	if *in.TaxMicros < 0 || *in.TaxMicros >= in.TotalMicros {
		return time.Time{}, httpx.BadRequest("税额不能为负，也不能大于等于价税合计")
	}
	if !money.IsFenMultiple(money.Micros(in.TotalMicros)) || !money.IsFenMultiple(money.Micros(*in.TaxMicros)) {
		return time.Time{}, httpx.BadRequest("金额、税额精确到分")
	}
	return date, nil
}

// LockInvoiceNo 按发票号码取事务级咨询锁。结算申请上传发票与平台采购（供应商上传、财务确认 / 自动确认、手工登记专票）共用同一个 key，
// 两条路径并发登记同一号码时排队（审查修正：原来两边 key 不同，互不阻塞）。号码去空格、转大写后再算 key。
func LockInvoiceNo(ctx context.Context, tx pgx.Tx, no string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('invoice_no:' || upper(replace(btrim($1), ' ', ''))))`, no)
	return err
}

// SellerInvoiceTaken 查结算申请里有没有正在用或已付款的同号发票（退回的、申请已取消 / 驳回的不算），返回申请号与卖家；exceptReq 为本次申请。
// 平台采购那边登记专票前也调它（两边互查，审查修正）。号码按大写比。
func SellerInvoiceTaken(ctx context.Context, q db.Querier, no string, exceptReq int64) (requestNo string, sellerID int64, found bool, err error) {
	err = q.QueryRow(ctx, `SELECT sr.request_no, sr.seller_id FROM seller_invoices si JOIN settlement_requests sr ON sr.id = si.settlement_request_id
		WHERE upper(si.invoice_no) = upper(replace(btrim($1), ' ', '')) AND si.returned_at IS NULL AND sr.id <> $2 AND sr.status IN ($3, $4, $5, $6) LIMIT 1`,
		no, exceptReq, enum.SettleReviewing, enum.SettleApproved, enum.SettleDone, enum.SettleFailed).Scan(&requestNo, &sellerID)
	if db.IsNoRows(err) {
		return "", 0, false, nil
	}
	return requestNo, sellerID, err == nil, err
}

// invoiceNoTaken 查发票号码是否已被占用：别的结算申请正在用或已付款的发票，
// 以及平台采购里已登记的专票——对账单上已开票 / 已付款登记的号码（含财务手工登记）、供应商上传待核对或已确认的。调用前已 LockInvoiceNo。
func invoiceNoTaken(ctx context.Context, tx pgx.Tx, no string, reqID int64) (string, error) {
	if ref, _, found, err := SellerInvoiceTaken(ctx, tx, no, reqID); err != nil || found {
		if found {
			return "结算申请 " + ref, nil
		}
		return "", err
	}
	var n int64
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM po_supplier_invoices WHERE upper(invoice_number) = $1 AND status IN ($2, $3))
		+ (SELECT count(*) FROM po_statements WHERE upper(invoice_no) = $1 AND status IN ($4, $5))`,
		no, enum.POInvPending, enum.POInvAccepted, enum.POStmtInvoiced, enum.POStmtPaid).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "平台采购发票", nil
	}
	return "", nil
}

// UploadInvoice 卖家上传发票：INVOICE_PENDING → REVIEWING。
func (s *Service) UploadInvoice(ctx context.Context, sellerID, id int64, in InvoiceInput) (*SettlementRequest, error) {
	keys := normalizeKeys(in.FileKeys...)
	if len(keys) == 0 {
		return nil, httpx.BadRequest("请上传发票文件（先经 /api/console/files 上传）")
	}
	if len(keys) > MaxAttachments {
		return nil, httpx.BadRequest("发票文件最多 3 个")
	}
	date, err := s.checkInvoiceInput(&in)
	if err != nil {
		return nil, err
	}
	out, err := s.mutateReq(ctx, id, sellerID, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleInvoicePending {
			return "", httpx.Conflict("只有待开票的申请可以上传发票")
		}
		if in.TotalMicros != r.Amount {
			return "", httpx.BadRequest(fmt.Sprintf("价税合计必须等于申请金额 ¥%s", money.FormatYuan(money.Micros(r.Amount), 2)))
		}
		if err := requireOwnedKeys(ctx, tx, sellerID, keys); err != nil {
			return "", httpx.BadRequest("文件不存在")
		}
		if err := LockInvoiceNo(ctx, tx, in.No); err != nil {
			return "", err
		}
		if used, err := invoiceNoTaken(ctx, tx, in.No, r.ID); err != nil {
			return "", err
		} else if used != "" {
			return "", httpx.Conflict(fmt.Sprintf("发票号码 %s 已用于%s，同一张发票不能重复提交", in.No, used))
		}
		iid := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO seller_invoices (id, seller_id, settlement_request_id, invoice_no, amount, tax_amount, file_key, invoice_date, file_keys)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, iid, sellerID, r.ID, in.No, r.Amount, *in.TaxMicros, keys[0], date, keys); err != nil {
			return "", err
		}
		// 换了发票就按新发票重新系统初审
		_, err := tx.Exec(ctx, `UPDATE settlement_requests SET invoice_id = $2, status = $3, invoice_return_reason = NULL, auto_review_at = NULL,
			auto_review_note = NULL WHERE id = $1`, r.ID, iid, enum.SettleReviewing)
		return "settlement_request.invoice", err
	})
	if err != nil {
		return nil, err
	}
	// 提交后（事务外）系统查验发票；查验出错不影响提交，留给财务人工查验
	if verr := s.VerifySellerInvoice(ctx, id, nil); verr != nil {
		s.Log.Warn("settlement: 结算发票查验失败，留给财务", "request", id, "err", verr)
		return out, nil
	}
	r, lerr := s.loadReq(ctx, s.DB, id, false)
	if lerr != nil {
		return out, nil
	}
	return s.reqDTO(ctx, s.DB, r, false)
}

// CancelRequest 卖家取消：待开票、待审核（审核前）、付款失败可取消；金额退回 payable。
func (s *Service) CancelRequest(ctx context.Context, sellerID, id int64) (*SettlementRequest, error) {
	return s.mutateReq(ctx, id, sellerID, func(tx pgx.Tx, r *reqRow) (string, error) {
		switch {
		case r.Status == enum.SettleInvoicePending, r.Status == enum.SettleFailed:
		case r.Status == enum.SettleReviewing && r.Reviewer == nil:
		default:
			return "", httpx.Conflict("当前状态不能取消")
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2 WHERE id = $1`, r.ID, enum.SettleCanceled); err != nil {
			return "", err
		}
		return "settlement_request.cancel", s.releaseRequest(ctx, tx, r)
	})
}

// mutateReq 在事务里锁申请、执行 fn、写审计并返回新状态。sellerID 非 0 时校验归属；fn 返回的 action 为空则不写审计。
func (s *Service) mutateReq(ctx context.Context, id, sellerID int64, fn func(tx pgx.Tx, r *reqRow) (string, error)) (*SettlementRequest, error) {
	var out *SettlementRequest
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		r, err := s.loadReq(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if sellerID != 0 && r.SellerID != sellerID {
			return httpx.NotFound("结算申请不存在")
		}
		before := enum.SettlementStatus(r.Status).Code()
		action, err := fn(tx, r)
		if err != nil {
			return err
		}
		nr, err := s.loadReq(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if action != "" {
			if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "settlement_request", ObjectID: ids.Format(ids.SettlementRequest, id),
				Before: map[string]any{"status": before}, After: map[string]any{"status": enum.SettlementStatus(nr.Status).Code()}}); err != nil {
				return err
			}
		}
		out, err = s.reqDTO(ctx, tx, nr, sellerID == 0)
		return err
	})
	return out, err
}

// AdminRequestAction 是管理端对结算申请的操作参数。
type AdminRequestAction struct {
	Note            string
	VoucherKey      string
	BankSerial      string
	PaidOn          string
	FailReason      string
	PayoutAccountID int64
	ManualChecked   bool // 发票没有查验一致（服务不可用、需人工核对、卖家申请人工查验）时，财务勾「已人工查验」，原因写在 Note
}

// ApproveRequest 财务审核通过：企业卖家须已上传发票（通过时记为已核验）。大额首审后停在 REVIEWING 等第二名财务或超管复核。
func (s *Service) ApproveRequest(ctx context.Context, staff Staff, id int64, a AdminRequestAction) (*SettlementRequest, error) {
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleReviewing {
			return "", httpx.Conflict("只有待审核的申请可以审核")
		}
		if r.InvoiceID == nil && (r.VoucherType == nil || *r.VoucherType == enum.VoucherEnterpriseInvoice) {
			return "", httpx.Conflict("尚未上传发票")
		}
		// 系统查过、但不是「查验一致」的发票，首审要勾「已人工查验」并写原因（同）
		if r.Reviewer == nil && r.InvoiceID != nil {
			var outcome *int16
			if err := tx.QueryRow(ctx, `SELECT verify_outcome FROM seller_invoices WHERE id = $1`, *r.InvoiceID).Scan(&outcome); err != nil {
				return "", err
			}
			if outcome != nil && *outcome != 1 {
				if !a.ManualChecked || strings.TrimSpace(a.Note) == "" {
					return "", httpx.BadRequest("系统没有查验一致这张发票，请到国税平台人工查验后勾选「已人工查验」并写明查验结果")
				}
				if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET manual_checked_by = $2, manual_check_note = $3 WHERE id = $1`,
					*r.InvoiceID, staff.ID, strings.TrimSpace(a.Note)); err != nil {
					return "", err
				}
			}
		}
		rc, err := riskChecks(ctx, tx, r.SellerID)
		if err != nil {
			return "", err
		}
		risky := rc.OpenDisputes > 0 || rc.DebtMicros > 0 || rc.Investigation || rc.POOverdueMicros > 0
		if risky && strings.TrimSpace(a.Note) == "" {
			return "", httpx.BadRequest("带风险项通过时必须填写审核意见")
		}
		now := s.now()
		big := r.Amount > s.reviewThreshold(ctx)
		if r.Reviewer == nil {
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET reviewer_id = $2, reviewed_at = $3, review_note = $4 WHERE id = $1`,
				r.ID, staff.ID, now, nilIfEmpty(a.Note)); err != nil {
				return "", err
			}
			if r.InvoiceID != nil {
				if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET verified_by = $2, verified_at = COALESCE(verified_at, $3) WHERE id = $1`, *r.InvoiceID, staff.ID, now); err != nil {
					return "", err
				}
			}
			if big {
				if !approval.OneStep(ctx, tx) {
					return "settlement_request.approve_first", nil
				}
				// 单管理员模式下大额不再停在 REVIEWING 等复核，首审即复核（复核人记同一人），同一次点击直接到待付款
				if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET second_reviewer_id = $2, second_reviewed_at = $3 WHERE id = $1`,
					r.ID, staff.ID, now); err != nil {
					return "", err
				}
				if err := approval.RecordOneStep(ctx, tx, "settlement_request.second_review", "settlement_request", ids.Format(ids.SettlementRequest, r.ID)); err != nil {
					return "", err
				}
			}
		} else {
			if !big || r.Second != nil {
				return "", httpx.Conflict("该申请已审核")
			}
			if *r.Reviewer == staff.ID {
				// 单管理员模式下这一步是存量收口 / 大额不再等第二人，首审人即复核人，记 approval.one_step；
				// 关掉单管理员模式时照旧由 approval.Self 放行并记 approval.single_admin_self
				if approval.OneStep(ctx, tx) {
					if err := approval.RecordOneStep(ctx, tx, "settlement_request.second_review", "settlement_request", ids.Format(ids.SettlementRequest, r.ID)); err != nil {
						return "", err
					}
				} else if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "首审人不能复核自己审核的单"), "settlement_request.second_review", "settlement_request", ids.Format(ids.SettlementRequest, r.ID)); err != nil {
					return "", err
				}
			}
			if staff.Role != enum.RoleFinance && staff.Role != enum.RoleSuper {
				return "", httpx.E(httpx.CodeForbidden, "复核需要财务或超管")
			}
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET second_reviewer_id = $2, second_reviewed_at = $3,
				review_note = COALESCE($4, review_note) WHERE id = $1`, r.ID, staff.ID, now, nilIfEmpty(a.Note)); err != nil {
				return "", err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE settlement_requests SET status = $2 WHERE id = $1`, r.ID, enum.SettleApproved)
		return "settlement_request.approve", err
	})
}

// RejectRequest 财务驳回（必填原因）：金额退回 payable，对账单仍为 LOCKED 可再申请。
func (s *Service) RejectRequest(ctx context.Context, staff Staff, id int64, reason string) (*SettlementRequest, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, httpx.BadRequest("驳回必须填写原因")
	}
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleReviewing {
			return "", httpx.Conflict("只有待审核的申请可以驳回")
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, reject_reason = $3, reviewer_id = COALESCE(reviewer_id, $4),
			reviewed_at = $5 WHERE id = $1`, r.ID, enum.SettleRejected, strings.TrimSpace(reason), staff.ID, s.now()); err != nil {
			return "", err
		}
		if err := s.releaseRequest(ctx, tx, r); err != nil {
			return "", err
		}
		_, err := notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindSettleRejected, Title: "结算申请被驳回",
			Body: fmt.Sprintf("结算申请 %s 被驳回：%s。金额已退回可用，可重新发起。", r.No, strings.TrimSpace(reason)), Target: "/sell/statements?tab=requests"})
		return "settlement_request.reject", err
	})
}

// ReturnInvoice 退回发票（必填原因）：REVIEWING → INVOICE_PENDING。
func (s *Service) ReturnInvoice(ctx context.Context, staff Staff, id int64, reason string) (*SettlementRequest, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("退回发票必须填写原因")
	}
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleReviewing {
			return "", httpx.Conflict("只有待审核的申请可以退回发票")
		}
		if r.InvoiceID == nil {
			return "", httpx.Conflict("这张申请没有发票（个人卖家不开票），不能退回发票；有问题请驳回申请")
		}
		if r.InvoiceID != nil {
			if _, err := tx.Exec(ctx, `UPDATE seller_invoices SET returned_at = $2, return_reason = $3, verified_at = NULL, verified_by = NULL
				WHERE id = $1`, *r.InvoiceID, s.now(), reason); err != nil {
				return "", err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, invoice_id = NULL, invoice_return_reason = $3,
			reviewer_id = NULL, reviewed_at = NULL, auto_review_at = NULL, auto_review_note = NULL WHERE id = $1`, r.ID, enum.SettleInvoicePending, reason); err != nil {
			return "", err
		}
		_, err := notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindSettleRejected, Title: "发票被退回",
			Body: fmt.Sprintf("结算申请 %s 的发票被退回：%s。请重新开具后上传。", r.No, reason), Target: "/sell/statements?tab=requests"})
		return "settlement_request.return_invoice", err
	})
}

// MarkPaid 登记打款：APPROVED → DONE。必填银行流水号、打款日期、回单（对象键）。requested → settled，对账单置 PAID。
func (s *Service) MarkPaid(ctx context.Context, staff Staff, id int64, a AdminRequestAction) (*SettlementRequest, error) {
	if strings.TrimSpace(a.BankSerial) == "" || strings.TrimSpace(a.VoucherKey) == "" || a.PaidOn == "" {
		return nil, httpx.BadRequest("bank_serial、paid_on、voucher_key 必填")
	}
	paidOn, err := time.Parse("2006-01-02", a.PaidOn)
	if err != nil {
		return nil, httpx.BadRequest("paid_on 格式为 YYYY-MM-DD")
	}
	// 登记付款是记录已经在网银发生的付款，不再在这里把单退回审核、拒绝登记。真正的拦截在付款前：
	// 任务每轮把新出现风险的系统初审单退回人工审核（付款页不再显示）。登记时如果卖家现在有风险项，或这张单在财务打款后
	// 被系统退回了审核，要求写一句说明，风险项与说明记进审计。
	note := strings.TrimSpace(a.Note)
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		reverted := r.Status == enum.SettleReviewing && r.Reviewer == nil && r.AutoReviewNote != nil && strings.HasPrefix(*r.AutoReviewNote, "系统初审后新出现")
		if r.Status != enum.SettleApproved && !reverted {
			return "", httpx.Conflict("只有待付款的申请可以登记打款")
		}
		// 导入的回单显示收款账号全号或户名与记录不符时，原页面也不能登记已付
		if why, err := guard.MismatchBlock(ctx, tx, guard.SourceSettlement, r.ID); err != nil {
			return "", err
		} else if why != "" {
			return "", httpx.Conflict(why)
		}
		if r.AutoRule != nil || reverted {
			rc, err := riskChecks(ctx, tx, r.SellerID)
			if err != nil {
				return "", err
			}
			why := riskReasons(rc)
			if len(why) > 0 || reverted {
				if note == "" {
					msg := "这张单系统初审后卖家新出现风险，已退回人工审核"
					if len(why) > 0 {
						msg = "卖家现在有：" + strings.Join(why, "；")
					}
					return "", httpx.Conflict(msg + "。还没付款请先别付、回到审核；如果钱已经付出，请在「说明」里写一句再登记")
				}
				if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff.ID, Action: "settlement_request.mark_paid_with_risk",
					ObjectType: "settlement_request", ObjectID: ids.Format(ids.SettlementRequest, r.ID),
					After: map[string]any{"risk_reasons": why, "risk_checks": rc, "note": note, "reverted_by_system": reverted}}); err != nil {
					return "", err
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, bank_serial = $3, paid_on = $4, voucher_key = $5, paid_at = $6
			WHERE id = $1`, r.ID, enum.SettleDone, strings.TrimSpace(a.BankSerial), paidOn, strings.TrimSpace(a.VoucherKey), s.now()); err != nil {
			return "", err
		}
		k, err := openBook(ctx, tx, r.SellerID)
		if err != nil {
			return "", err
		}
		if err := k.move(ctx, enum.SARequested, enum.SASettled, r.Amount, enum.SLPayout, enum.RefSettlementRequest, r.ID); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, paid_via = $3 WHERE id = ANY($1) AND status = $4`, r.StatementIDs,
			enum.StatementPaid, enum.PaidViaSettlement, enum.StatementLocked); err != nil {
			return "", err
		}
		_, err = notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindPayoutDone, Title: "结算款已付款",
			Body: fmt.Sprintf("结算申请 %s 已付款 %s 元，可在「对账单与结算」查看回单。", r.No, money.FormatYuan(money.Micros(r.Amount), 2)), Target: "/sell/statements?tab=requests"})
		return "settlement_request.mark_paid", err
	})
}

// MarkFailed 登记付款失败（必填原因）：APPROVED → FAILED，金额仍在 requested。
func (s *Service) MarkFailed(ctx context.Context, staff Staff, id int64, reason string) (*SettlementRequest, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, httpx.BadRequest("必须填写失败原因")
	}
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleApproved {
			return "", httpx.Conflict("只有待付款的申请可以登记失败")
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, fail_reason = $3, fail_count = fail_count + 1, failed_at = $4 WHERE id = $1`,
			r.ID, enum.SettleFailed, strings.TrimSpace(reason), s.now()); err != nil {
			return "", err
		}
		// 移出有效代发批次（重试后可单独重新导出，不用作废整批）
		if err := guard.Release(ctx, tx, guard.SourceSettlement, r.ID, staff.ID); err != nil {
			return "", err
		}
		// 能自动重试的把更正账户的做法告诉卖家；冻结、销户等要财务核实的不要承诺自动重试
		body := fmt.Sprintf("结算申请 %s 付款失败：%s。请在「收款账户」中核对；这种情况需要财务核实后处理，也可以取消申请。", r.No, strings.TrimSpace(reason))
		if blockReason := strings.TrimSpace(reason); !failedRetryBlocked(blockReason) {
			body = fmt.Sprintf("结算申请 %s 付款失败：%s。请在「收款账户」中更正，账户核验通过、过了变更冷却期后系统自动重新付款；也可以取消申请。", r.No, blockReason)
		}
		_, err := notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindPayoutFailed, Title: "结算付款失败",
			Body: body, Target: "/sell/profile?tab=payout"})
		return "settlement_request.mark_failed", err
	})
}

// RetryRequest 付款失败后重试：FAILED → APPROVED；可换成卖家已验证、不在冷却期的另一个收款账户。
func (s *Service) RetryRequest(ctx context.Context, staff Staff, id int64, a AdminRequestAction) (*SettlementRequest, error) {
	return s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
		if r.Status != enum.SettleFailed {
			return "", httpx.Conflict("只有付款失败的申请可以重试")
		}
		snapID := ""
		var snap map[string]any
		_ = json.Unmarshal(r.Snapshot, &snap)
		if v, ok := snap["payout_account_id"].(string); ok {
			snapID = v
		}
		accID := a.PayoutAccountID
		if accID == 0 {
			if pid, err := ids.Parse(ids.PayoutAccount, snapID); err == nil {
				accID = pid
			}
		}
		p, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+` FROM payout_accounts WHERE id = $1 AND user_id = $2`, accID, r.SellerID))
		if db.IsNoRows(err) {
			return "", httpx.BadRequest("收款账户不存在")
		}
		if err != nil {
			return "", err
		}
		if p.Status != enum.PayoutVerified {
			return "", httpx.Conflict("收款账户未通过验证，请卖家更正后再重试")
		}
		ns, _ := json.Marshal(payoutSnapshot(p))
		_, err = tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, payout_account_snapshot = $3, fail_reason = NULL WHERE id = $1`,
			r.ID, enum.SettleApproved, ns)
		return "settlement_request.retry", err
	})
}

// InvoiceTimeoutDays 是待开票的期限（settle_invoice_timeout_days，默认 30 天；从发起申请算起）。
func InvoiceTimeoutDays(ctx context.Context, st *settings.Store) int {
	if st != nil {
		if v, err := st.Int64(ctx, keyInvoiceTimeoutDays); err == nil && v > 0 {
			return int(v)
		}
	}
	return 30
}

// InvoiceDeadline 是待开票申请被自动取消的时间。
func InvoiceDeadline(createdAt time.Time, timeoutDays int) time.Time {
	return createdAt.AddDate(0, 0, timeoutDays)
}

// invoiceRemindDays 是待开票提醒的天数（从发起申请算起）：默认期限 30 天时为第 7、20、27 天。
// 期限改了按「第 7 天、到期前 10 天、到期前 3 天」换算，落在第 1 天之前或重复的去掉。
func invoiceRemindDays(timeout int) []int {
	out := []int{}
	for _, d := range []int{7, timeout - 10, timeout - 3} {
		if d >= 1 && d < timeout && (len(out) == 0 || d > out[len(out)-1]) {
			out = append(out, d)
		}
	}
	return out
}

// SendInvoiceReminders 给待开票的结算申请发提醒：第 7、20、27 天各一次（站内信按「申请 + 天数」去重，任务重跑不重发）。
// 只提醒还在待开票的；任务停了几天再跑时只发最近的一档，不补发已错过的几档。
func (s *Service) SendInvoiceReminders(ctx context.Context) error {
	timeout := InvoiceTimeoutDays(ctx, s.Settings)
	days := invoiceRemindDays(timeout)
	if len(days) == 0 {
		return nil
	}
	now := s.now()
	// 已过开票期限的不提醒（同一轮接着就会被 ExpireInvoicePending 取消，审查修正：任务停过几天后不能先发「约 N 天后取消」再马上取消）
	rows, err := s.DB.Query(ctx, `SELECT id, seller_id, request_no, amount, created_at, invoice_deadline FROM settlement_requests
		WHERE status = $1 AND created_at <= $2 AND (created_at >= $3 OR invoice_deadline > now())`,
		enum.SettleInvoicePending, now.AddDate(0, 0, -days[0]), now.AddDate(0, 0, -timeout))
	if err != nil {
		return err
	}
	type rem struct {
		id, seller, amount int64
		no                 string
		at                 time.Time
		ext                *time.Time
	}
	var list []rem
	for rows.Next() {
		var r rem
		if err := rows.Scan(&r.id, &r.seller, &r.no, &r.amount, &r.at, &r.ext); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		day := 0
		for _, d := range days {
			if !now.Before(r.at.AddDate(0, 0, d)) {
				day = d
			}
		}
		if day == 0 {
			continue
		}
		deadline := InvoiceDeadline(r.at, timeout)
		if r.ext != nil && r.ext.After(deadline) {
			deadline = *r.ext // 自动退回发票后顺延的截止
		}
		if !now.Before(deadline) {
			continue
		}
		left := int((deadline.Sub(now) + 24*time.Hour - 1) / (24 * time.Hour)) // 按离截止还剩多久现算，不足一天按一天
		ext := ids.Format(ids.SettlementRequest, r.id)
		if _, err := notify.Send(ctx, s.DB, notify.Message{UserID: r.seller, Kind: notify.KindSettleInvoiceRemind, Title: "结算申请待上传发票",
			Body: fmt.Sprintf("结算申请 %s（¥%s）还没上传发票，%s 前（约 %d 天后）不上传会被自动取消，金额退回可用收入，之后可以重新申请。",
				r.no, money.FormatYuan(money.Micros(r.amount), 2), deadline.In(clock.Shanghai).Format("2006-01-02 15:04"), left),
			Target:    "/sell/statements?tab=requests&invoice=" + ext,
			DedupeKey: "sr:" + ext + ":invoice_remind:" + strconv.Itoa(day)}); err != nil {
			return err
		}
	}
	return nil
}

// ExpireInvoicePending 自动取消超过 settle_invoice_timeout_days 未开票的申请，并站内信告诉卖家可以重新申请。
func (s *Service) ExpireInvoicePending(ctx context.Context) (int, error) {
	days := InvoiceTimeoutDays(ctx, s.Settings)
	// 被系统自动退回发票的，截止时间至少顺延到退回后第 7 天（invoice_deadline）
	rows, err := s.DB.Query(ctx, `SELECT id FROM settlement_requests WHERE status = $1 AND created_at < $2
		AND (invoice_deadline IS NULL OR invoice_deadline < $3)`, enum.SettleInvoicePending, s.now().AddDate(0, 0, -days), s.now())
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	n := 0
	for _, id := range list {
		_, err := s.mutateReq(ctx, id, 0, func(tx pgx.Tx, r *reqRow) (string, error) {
			if r.Status != enum.SettleInvoicePending {
				return "", nil
			}
			if _, err := tx.Exec(ctx, `UPDATE settlement_requests SET status = $2, review_note = '超过开票期限自动取消' WHERE id = $1`,
				r.ID, enum.SettleCanceled); err != nil {
				return "", err
			}
			if err := s.releaseRequest(ctx, tx, r); err != nil {
				return "", err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: r.SellerID, Kind: notify.KindSettleAutoCanceled, Title: "结算申请已超期取消",
				Body: fmt.Sprintf("结算申请 %s（¥%s）超过 %d 天没有上传发票，已自动取消，金额已退回可用收入。对账单仍是已锁定，可以重新发起结算申请（或整单转入余额）。",
					r.No, money.FormatYuan(money.Micros(r.Amount), 2), days),
				Target: "/sell/statements?tab=statements", DedupeKey: "sr:" + ids.Format(ids.SettlementRequest, r.ID) + ":auto_cancel"}); err != nil {
				return "", err
			}
			return "settlement_request.auto_cancel", nil
		})
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// voucherFile 查打款回单对应的文件：voucher_key 是后台上传的打款回单（POST /api/admin/files，purpose=payout_voucher）时返回它；
// 登记的是回单编号等普通文本时 ok=false。
func voucherFile(ctx context.Context, q db.Querier, r *reqRow) (file.File, bool, error) {
	if r.VoucherKey == nil || *r.VoucherKey == "" {
		return file.File{}, false, nil
	}
	m, err := file.ByKeys(ctx, q, []string{*r.VoucherKey})
	if err != nil {
		return file.File{}, false, err
	}
	f, ok := m[*r.VoucherKey]
	if !ok || f.OwnerType != enum.FileOwnerStaff || f.Purpose != enum.FilePayoutVchr {
		return file.File{}, false, nil
	}
	return f, true, nil
}
