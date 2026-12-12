package settlement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 「申请结算」的前置检查：卖家中心打开页面时就读，按钮置灰并写明原因，不再点了才被拒。
// 发起结算申请（CreateRequest）用同一个函数，两处口径一致。

// individualSettleText 是个人卖家不能发起结算申请时给用户看的话（不对外说内部待定事项）。
const individualSettleText = "个人卖家暂不支持提现到银行卡，卖出收入可转入余额在平台消费"

// SettleBlock 是发起结算申请被拦的原因（主体层面的，不含所选对账单与收款账户）。
type SettleBlock struct {
	Code   string // individual / kyc / seller_status / self_operated / debt / po_overdue / investigation
	Reason string
	err    error
}

// settleBlock 按发起结算申请的顺序检查：实名类型、卖出能力、自营、欠款、认定程序、平台采购逾期款。都通过返回 nil。
func (s *Service) settleBlock(ctx context.Context, q db.Querier, sellerID int64) (*SettleBlock, error) {
	_, kycType, err := subject(ctx, q, sellerID)
	if err != nil {
		return nil, err
	}
	if kycType == enum.KYCIndividual && !s.boolSetting(ctx, settings.IndividualSettlementEnabled) {
		return &SettleBlock{Code: "individual", Reason: individualSettleText, err: httpx.E(httpx.CodeIndividualSettlementDisabled, individualSettleText)}, nil
	}
	if kycType == enum.KYCNone {
		msg := "发起结算申请需要先完成实名认证"
		return &SettleBlock{Code: "kyc", Reason: msg, err: httpx.E(httpx.CodeKYCRequired, msg).WithNext("kyc")}, nil
	}
	var sellerStatus int16
	var selfOp bool
	err = q.QueryRow(ctx, `SELECT status, is_self_operated FROM seller_profiles WHERE user_id = $1`, sellerID).Scan(&sellerStatus, &selfOp)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	if sellerStatus != enum.SellerApproved {
		msg := "卖出能力不是已通过状态，不能发起结算申请"
		if sellerStatus == enum.SellerFrozen {
			msg = "卖出能力已冻结，暂不能发起结算申请"
		}
		return &SettleBlock{Code: "seller_status", Reason: msg, err: httpx.E(httpx.CodeForbidden, msg)}, nil
	}
	if selfOp {
		msg := "平台自营收入不走结算申请"
		return &SettleBlock{Code: "self_operated", Reason: msg, err: httpx.E(httpx.CodeForbidden, msg)}, nil
	}
	rc, err := riskChecks(ctx, q, sellerID)
	if err != nil {
		return nil, err
	}
	if rc.DebtMicros > 0 {
		msg := fmt.Sprintf("有欠款 ¥%s 未抵扣（冲正扣回超出收入的部分），抵扣前不能发起结算申请", money.FormatYuan(money.Micros(rc.DebtMicros), 2))
		return &SettleBlock{Code: "debt", Reason: msg, err: httpx.Conflict(msg)}, nil
	}
	if rc.Investigation {
		msg := "有进行中的违约认定，不能发起新的结算申请"
		return &SettleBlock{Code: "investigation", Reason: msg, err: httpx.Conflict(msg)}, nil
	}
	if rc.POOverdueMicros > 0 { // 「仍不足记欠款并限制其发起新结算」
		msg := fmt.Sprintf("有逾期未付的平台采购款 ¥%s（退还未用预付或追偿），结清前不能发起结算申请", money.FormatYuan(money.Micros(rc.POOverdueMicros), 2))
		return &SettleBlock{Code: "po_overdue", Reason: msg, err: httpx.Conflict(msg)}, nil
	}
	return nil, nil
}

// OverdueItem 是一笔逾期未付的平台采购款（追偿扣款单）。
type OverdueItem struct {
	DeductionID         string    `json:"deduction_id"`
	DeductionNo         string    `json:"deduction_no"`
	PONo                string    `json:"po_no"`
	OutstandingMicros   int64     `json:"outstanding_micros"`    // 还要付的：未收回 − 已登记待复核的追偿收款，与横幅合计同口径
	PendingReviewMicros int64     `json:"pending_review_micros"` // 已登记付款、等财务复核的部分
	PayDueAt            *string   `json:"pay_due_at"`            // 付款期限（北京时间日期）
	OverdueAt           time.Time `json:"overdue_at"`
}

// Payee 是平台对公收款账户（与充值的对公转账同一个设置 offline_payee）。
type Payee struct {
	Name    string `json:"name"`
	Bank    string `json:"bank"`
	Account string `json:"account"`
}

func (s *Service) offlinePayee(ctx context.Context) *Payee {
	if s.Settings == nil {
		return nil
	}
	var p Payee
	if err := s.Settings.Get(ctx, "offline_payee", &p); err != nil {
		return nil
	}
	p.Name, p.Bank, p.Account = strings.TrimSpace(p.Name), strings.TrimSpace(p.Bank), strings.TrimSpace(p.Account)
	if p.Name == "" || p.Bank == "" || p.Account == "" {
		return nil
	}
	return &p
}

// SettlePrecheck 是 GET /api/console/sell/settle-precheck 的响应。
type SettlePrecheck struct {
	CanRequest      bool          `json:"can_request"`
	BlockedCode     *string       `json:"blocked_code"`
	BlockedReason   *string       `json:"blocked_reason"`
	DebtMicros      int64         `json:"debt_micros"`
	POOverdueMicros int64         `json:"po_overdue_micros"`
	POOverdue       []OverdueItem `json:"po_overdue"`
	// Payee 是付逾期款用的平台对公账户；没有逾期款或平台未配置为 null
	Payee *Payee `json:"payee"`
}

// OverdueItems 列卖家逾期未付的平台采购追偿扣款单（最多 20 张）。逐单未付与横幅合计（wallet.POOverdueOwed）同口径：
// 扣掉已登记、待复核的追偿收款（审查修正），扣完为 0 的不列。
func OverdueItems(ctx context.Context, q db.Querier, uid int64) ([]OverdueItem, error) {
	rows, err := q.Query(ctx, `SELECT id, deduction_no, po_no, owed, pending, pay_due_at, overdue_at FROM (
		SELECT d.id, d.deduction_no, p.po_no, d.pay_due_at, d.overdue_at, x.pending,
			GREATEST(d.to_receivable - d.recovered - x.pending, 0) AS owed
		FROM po_deductions d JOIN purchase_orders p ON p.id = d.po_id
		CROSS JOIN LATERAL (SELECT COALESCE(sum(y.amount), 0)::bigint AS pending FROM po_payments y
			WHERE y.deduction_id = d.id AND y.kind = $3 AND y.status = $4) x
		WHERE d.supplier_id = $1 AND d.status = $2 AND d.recovered < d.to_receivable AND d.overdue_at IS NOT NULL) t
		WHERE owed > 0 ORDER BY overdue_at LIMIT 20`,
		uid, enum.PODedEffective, enum.POPayRecovery, enum.POPayPendingReview)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OverdueItem{}
	for rows.Next() {
		var id int64
		var it OverdueItem
		var due *time.Time
		if err := rows.Scan(&id, &it.DeductionNo, &it.PONo, &it.OutstandingMicros, &it.PendingReviewMicros, &due, &it.OverdueAt); err != nil {
			return nil, err
		}
		it.DeductionID = ids.Format(ids.PODeduction, id)
		if due != nil {
			d := due.In(clock.Shanghai).Format("2006-01-02")
			it.PayDueAt = &d
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Service) handleSettlePrecheck(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	out := SettlePrecheck{CanRequest: true, POOverdue: []OverdueItem{}}
	b, err := s.settleBlock(ctx, s.DB, uid)
	if err != nil {
		return err
	}
	if b != nil {
		out.CanRequest, out.BlockedCode, out.BlockedReason = false, &b.Code, &b.Reason
	}
	rc, err := riskChecks(ctx, s.DB, uid)
	if err != nil {
		return err
	}
	out.DebtMicros, out.POOverdueMicros = rc.DebtMicros, rc.POOverdueMicros
	if rc.POOverdueMicros > 0 {
		if out.POOverdue, err = OverdueItems(ctx, s.DB, uid); err != nil {
			return err
		}
		out.Payee = s.offlinePayee(ctx)
	}
	httpx.OK(w, out)
	return nil
}
