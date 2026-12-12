package accounting

// 科目用途（acct_subjects.role）。生成规则只认 role；代码、名称在管理端可改。
const (
	RoleBank                   = "bank"
	RolePayWechat              = "pay_wechat"
	RolePayAlipay              = "pay_alipay"
	RolePOPrepaid              = "po_prepaid"
	RoleRecovery               = "recovery_receivable"
	RoleSellerDebt             = "seller_debt"
	RoleBadDebtAllowance       = "bad_debt_allowance"
	RoleVATInput               = "vat_input"
	RoleVATOutput              = "vat_output"
	RoleBuyerPrepaid           = "buyer_prepaid"
	RoleSellerPayable          = "seller_payable"
	RoleSellerUnposted         = "seller_unposted"
	RolePOPayable              = "po_payable"
	RoleSellerDeposit          = "seller_deposit"
	RoleSuspense               = "suspense"
	RoleClearing               = "clearing"
	RoleFeeIncome              = "fee_income"
	RoleSelfIncome             = "self_income"
	RolePOCost                 = "po_cost"
	RolePOCostDeduction        = "po_cost_deduction"
	RoleGiftExpense            = "gift_expense"
	RoleVerifyCost             = "verify_cost"
	RoleRounding               = "rounding"
	RoleBadDebtLoss            = "bad_debt_loss"
	RoleOtherIncome            = "other_income"
	RoleCompensation           = "compensation"
	RoleAdjustPL               = "adjust_pl"
	RoleForfeitLoss            = "forfeit_loss"
	categoryAsset        int16 = 1
	categoryLiab         int16 = 2
	directionDebit       int16 = 1
	directionCredit      int16 = 2
)

// BizType 是凭证的业务类型（acct_vouchers.biz_type）。值只追加；顺序即同一天里凭证的排列顺序。
type BizType int16

const (
	BizRecharge       BizType = 1  // 充值
	BizConsume        BizType = 2  // 调用扣费
	BizProbe          BizType = 3  // 验真探针
	BizReversal       BizType = 4  // 冲正与争议退款
	BizPosting        BizType = 5  // 卖家结算过账
	BizIncomeTransfer BizType = 6  // 收入转余额
	BizSellerPayout   BizType = 7  // 卖家结算付款
	BizRefund         BizType = 8  // 充值退款
	BizSellerAdjust   BizType = 9  // 卖家调整（返还、赔付、调账、出单抵欠款）
	BizWalletAdjust   BizType = 10 // 钱包调账
	BizDeposit        BizType = 11 // 保证金收退
	BizBadDebt        BizType = 12 // 坏账核销
	BizPOPrepay       BizType = 13 // 采购预付
	BizPOCost         BizType = 14 // 采购成本（抵扣、记应付）
	BizPOOffset       BizType = 15 // 预付抵扣应付
	BizPOPayment      BizType = 16 // 采购付款与退款
	BizPODeduction    BizType = 17 // 采购扣款
	BizPORecovery     BizType = 18 // 追偿与收回
	BizPOStmtRecovery BizType = 19 // 对账单负数转追偿
	BizPORounding     BizType = 20 // 尾差抹零
	BizPOForfeit      BizType = 21 // 预付作废
	BizVATInput       BizType = 22 // 进项税额
	BizVATOutput      BizType = 23 // 销项税额（月末）
)

type bizInfo struct {
	Code  string
	Label string
}

var bizTable = map[BizType]bizInfo{
	BizRecharge: {"recharge", "充值"}, BizConsume: {"consume", "调用扣费"}, BizProbe: {"probe", "平台检测费用"},
	BizReversal: {"reversal", "冲正与争议退款"}, BizPosting: {"posting", "卖家结算过账"}, BizIncomeTransfer: {"income_transfer", "收入转余额"},
	BizSellerPayout: {"seller_payout", "卖家结算付款"}, BizRefund: {"refund", "充值退款"}, BizSellerAdjust: {"seller_adjust", "卖家调整"},
	BizWalletAdjust: {"wallet_adjust", "钱包调账"}, BizDeposit: {"deposit", "保证金收退"}, BizBadDebt: {"bad_debt", "坏账核销"},
	BizPOPrepay: {"po_prepay", "采购预付"}, BizPOCost: {"po_cost", "采购成本"}, BizPOOffset: {"po_offset", "预付抵扣应付"},
	BizPOPayment: {"po_payment", "采购付款与退款"}, BizPODeduction: {"po_deduction", "采购扣款"}, BizPORecovery: {"po_recovery", "追偿与收回"},
	BizPOStmtRecovery: {"po_stmt_recovery", "对账单负数转追偿"}, BizPORounding: {"po_rounding", "尾差抹零"}, BizPOForfeit: {"po_forfeit", "预付作废"},
	BizVATInput: {"vat_input", "进项税额"}, BizVATOutput: {"vat_output", "销项税额"},
}

// Code 是英文码（接口用）。
func (b BizType) Code() string { return bizTable[b].Code }

// Label 是中文名。
func (b BizType) Label() string {
	if v, ok := bizTable[b]; ok {
		return v.Label
	}
	return "未知业务"
}

// ParseBiz 解析英文码。
func ParseBiz(code string) (BizType, bool) {
	for k, v := range bizTable {
		if v.Code == code {
			return k, true
		}
	}
	return 0, false
}

// BizTypes 返回全部业务类型（按顺序）。
func BizTypes() []BizType {
	out := make([]BizType, 0, len(bizTable))
	for b := BizRecharge; b <= BizVATOutput; b++ {
		if _, ok := bizTable[b]; ok {
			out = append(out, b)
		}
	}
	return out
}
