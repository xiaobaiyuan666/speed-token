package procurement

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 银行文件（bankfile 包）用的平台采购付款批次接口：
//
//	付出去的（预付、结清应付、退还保证金）进网银批量代发文件；回单 / 代发结果导入后按金额 + 收款账号尾号 + 单号配对，
//	导入时配上的行由系统直接逐笔 RegisterFromBank（Auto，审计记规则 po_payment.bank_match 与配对依据）；登记时的硬校验照旧，
//	拦下的留在导入结果里由财务处理。单管理员模式下登记即生效；多人模式超 po_payment_review_threshold 的进待复核。
//	收进来的（供应商退还未用预付、交保证金、追偿收款）在网银流水里按附言采购单号 + 金额 + 付款户名配对，提交同样走登记。
//	单号写法：采购单号-批次号（如 PO20261116XXXX-2），写进代发「用途」。

// BankOutKinds 是平台付给供应商的付款批次类型。
var BankOutKinds = []int16{enum.POPayPrepay, enum.POPayPayableSettle, enum.POPayDepositRefund}

// BankInKinds 是供应商付给平台的批次类型。
var BankInKinds = []int16{enum.POPayRefund, enum.POPayDepositIn, enum.POPayRecovery}

// BankRef 是付款批次写进银行用途 / 附言的单号。
func BankRef(poNo string, batchNo int) string { return fmt.Sprintf("%s-%d", poNo, batchNo) }

// BankPayment 是一个付款批次的银行配对要点。
type BankPayment struct {
	ID         int64
	POID       int64
	PONo       string
	BatchNo    int
	Kind       int16
	Amount     int64
	Status     int16
	SupplierID int64
	Ref        string
	// 收款账户（平台付出去的批次：采购单审批通过时选定的供应商对公账户）
	PayoutAccountID *int64
	Holder, Bank    string
	AccountKind     int16
	AccountTail     string
	AccountHash     string
	SupplierName    string // 供应商企业实名（收进来的批次核对付款户名）
	// 不能登记 / 导出的原因（空 = 可以）
	Blocked string
}

// Outgoing 表示平台付出去的批次。
func (b *BankPayment) Outgoing() bool {
	for _, k := range BankOutKinds {
		if k == b.Kind {
			return true
		}
	}
	return false
}

// LoadBankPayments 按条件读付款批次（where 用 x. 前缀，参数从 $1 起）。
func LoadBankPayments(ctx context.Context, q db.Querier, where string, args ...any) ([]*BankPayment, error) {
	rows, err := q.Query(ctx, `SELECT x.id, x.po_id, p.po_no, x.batch_no, x.kind, x.amount, x.status, p.supplier_id, p.payout_account_id,
			COALESCE(pa.holder_name, ''), COALESCE(pa.bank_name, ''), COALESCE(pa.account_kind, 0), COALESCE(pa.account_no_tail, ''), COALESCE(pa.account_no_hash, ''),
			COALESCE((SELECT real_name FROM identity_verifications iv WHERE iv.user_id = p.supplier_id AND iv.status = 3 ORDER BY decided_at DESC NULLS LAST LIMIT 1), ''),
			x.requested_by IS NOT NULL AND x.approved_at IS NULL, p.deposit_required, p.deposit_received
		FROM po_payments x JOIN purchase_orders p ON p.id = x.po_id LEFT JOIN payout_accounts pa ON pa.id = p.payout_account_id
		WHERE `+where+` ORDER BY x.created_at, x.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BankPayment
	for rows.Next() {
		var b BankPayment
		var unapproved bool
		var depReq, depHeld int64
		if err := rows.Scan(&b.ID, &b.POID, &b.PONo, &b.BatchNo, &b.Kind, &b.Amount, &b.Status, &b.SupplierID, &b.PayoutAccountID,
			&b.Holder, &b.Bank, &b.AccountKind, &b.AccountTail, &b.AccountHash, &b.SupplierName, &unapproved, &depReq, &depHeld); err != nil {
			return nil, err
		}
		b.Ref = BankRef(b.PONo, b.BatchNo)
		switch {
		case b.Status != enum.POPayDue && b.Status != enum.POPayFailed:
			b.Blocked = "批次不在待付款 / 待到账状态"
		case unapproved:
			b.Blocked = "追加预付尚未审批"
		case b.Outgoing() && b.PayoutAccountID == nil:
			b.Blocked = "采购单没有选定供应商收款账户"
		case b.Kind == enum.POPayPrepay && depReq > 0 && depHeld < depReq:
			b.Blocked = fmt.Sprintf("履约保证金 ¥%s 尚未到账，到账后才能付预付", money.FormatYuan(money.Micros(depReq), 2))
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}

// BankRegister 是按导入的银行文件登记一个付款批次的参数。
type BankRegister struct {
	StaffID   int64
	StaffRole int16
	PaymentID int64
	BankRef   string // 银行流水号
	PaidOn    string // YYYY-MM-DD
	Voucher   string // 回单：bank_import:<导入单号>#<行号>
	Note      string
	Auto      bool           // 系统按配对结果直接登记：另记自动动作（规则 po_payment.bank_match）
	Basis     map[string]any // Auto 时写进审计的配对依据
}

// ruleBankMatch：网银回单 / 流水按单号 + 金额 + 账号（户名）配上的采购付款批次，导入时由系统直接登记。
var ruleBankMatch = automation.Define(automation.Rule{Name: "po_payment.bank_match", Version: 1, Fund: true,
	Desc:  "导入网银回单或流水后，单号、金额、收款账号（付出去的）或付款户名（收进来的）都与采购付款批次一致的，系统直接登记付款或到账；配不上、金额或账号不符、一笔对多批的留给财务。",
	Label: "网银回单配上的采购付款自动登记"})

// RegisterFromBank 按导入的回单 / 流水登记付款或到账（与手工登记同一套校验；超阈值进待复核）。
func (s *Service) RegisterFromBank(ctx context.Context, b BankRegister) (PaymentDTO, error) {
	th := settingInt(ctx, s.d.Settings, "po_payment_review_threshold", 50_000_000_000)
	in := RegisterInput{BankRef: b.BankRef, VoucherKey: b.Voucher, PaidOn: b.PaidOn, Note: strings.TrimSpace(b.Note)}
	return s.mutatePaymentByID(ctx, staff{ID: b.StaffID, Role: b.StaffRole}, b.PaymentID, "po_payment.register",
		func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
			if _, err := register(ctx, tx, p, x, st.ID, in, th, now); err != nil {
				return err
			}
			if !b.Auto {
				return nil
			}
			_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleBankMatch, ObjectType: "po_payment", ObjectID: ids.Format(ids.POPayment, x.ID),
				UserID: p.SupplierID, Amount: x.Amount, Basis: b.Basis}, now)
			return err
		})
}

// FailFromBank 按代发结果文件里的失败行登记付款失败（付错账户、退票）。
// auto = 导入代发结果时系统按「单号 + 金额 + 账号都对上」直接登记：另记自动动作，配对依据进审计。
func (s *Service) FailFromBank(ctx context.Context, staffID int64, role int16, paymentID int64, reason string, auto bool, basis map[string]any) (PaymentDTO, error) {
	return s.mutatePaymentByID(ctx, staff{ID: staffID, Role: role}, paymentID, "po_payment.fail",
		func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
			if err := fail(ctx, tx, p, x, st.ID, reason); err != nil {
				return err
			}
			if !auto {
				return nil
			}
			_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleBankMatch, ObjectType: "po_payment", ObjectID: ids.Format(ids.POPayment, x.ID),
				UserID: p.SupplierID, Amount: x.Amount, Basis: basis,
				After: map[string]any{"result": "failed", "fail_reason": reason}}, now)
			return err
		})
}
