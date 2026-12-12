package enum

// 自营集中采购。码表登记在 codes.go 末尾的 tables。

// POStatus 是 purchase_orders.status（方案第 4 节状态机）。
const (
	PODraft              int16 = 1  // draft 草稿
	POApproving          int16 = 2  // approving 待审批（财务复核，超阈值再经超管）
	POSupplierConfirming int16 = 3  // supplier_confirming 待供应商确认
	POPaying             int16 = 4  // paying 待付款（预付）
	POGoingLive          int16 = 5  // going_live 上线验真
	POActive             int16 = 6  // active 执行中
	POExhausted          int16 = 7  // exhausted 已用完暂停
	POSettling           int16 = 8  // settling 到期结清
	POClosed             int16 = 9  // closed 已关闭
	POTerminated         int16 = 10 // terminated 已终止
	POCanceled           int16 = 11 // canceled 已取消
)

// POSource 是 purchase_orders.source。
const (
	POSourceExistingSeller int16 = 1 // existing_seller 运营在采购工作台直接选现有卖家
	POSourceOnboarded      int16 = 2 // onboarded 新供应商入驻（第三步）
)

// SupplierType 是 purchase_orders.supplier_type（买家端「供货：XX · 类型」）。
const (
	SupplierVendor          int16 = 1 // vendor 原厂
	SupplierCloud           int16 = 2 // cloud 云厂商
	SupplierServiceProvider int16 = 3 // service_provider 服务商
)

// POPaymentTerms 是 purchase_orders.payment_terms。
const (
	POPrepayFull    int16 = 1 // prepay_full 全额预付
	POPrepayTranche int16 = 2 // prepay_tranche 分批预付（默认）
	POPostpay       int16 = 3 // postpay_monthly 后付月结
)

// POUnusedPolicy 是 purchase_orders.unused_policy（到期没用完怎么办）。
const (
	POExtendThenRefund int16 = 1 // extend_then_refund 顺延一次再退还（默认）
	PORefund           int16 = 2 // refund 直接退还
	POForfeit          int16 = 3 // forfeit 作废
)

// POPaymentKind 是 po_payments.kind。
const (
	POPayPrepay        int16 = 1 // prepay 预付
	POPayRefund        int16 = 2 // refund 供应商退还未用预付
	POPayPayableSettle int16 = 3 // payable_settle 结清应付（后付、超额、穿透）
	POPayDepositIn     int16 = 4 // deposit_in 收取履约保证金（供应商付给平台）
	POPayDepositRefund int16 = 5 // deposit_refund 退还履约保证金
	POPayRecovery      int16 = 6 // recovery 追偿收款（供应商付给平台的质量扣款）
)

// POPaymentStatus 是 po_payments.status。
const (
	POPayPlanned       int16 = 1 // planned 计划中（分批预付未到触发线）
	POPayDue           int16 = 2 // due 待付款 / 待到账
	POPayPendingReview int16 = 3 // pending_review 已登记，待第二人复核（超 po_payment_review_threshold）
	POPayDone          int16 = 4 // done 已完成
	POPayFailed        int16 = 5 // failed 失败（付错账户、退票），修正后重新登记
	POPayCanceled      int16 = 6 // canceled 已取消（采购单终止、关闭时未付的批次）
)

// POLedgerKind 是 po_ledger.kind。
const (
	POLedPrepay         int16 = 1  // prepay 预付到账 +余额
	POLedConsume        int16 = 2  // consume 调用抵扣 −余额
	POLedPayable        int16 = 3  // payable 后付或允许超额：记应付 +应付
	POLedOvershoot      int16 = 4  // overshoot 用完后的穿透（不允许超额）+应付
	POLedOffset         int16 = 5  // offset 预付到账时抵扣应付 −余额 −应付
	POLedRefund         int16 = 6  // refund 退还未用预付 −余额
	POLedPayableSettle  int16 = 7  // payable_settle 应付付款结清 −应付
	POLedExtend         int16 = 8  // extend 到期顺延（0 元，记事）
	POLedForfeit        int16 = 9  // forfeit 到期作废 −余额
	POLedRefundExcess   int16 = 10 // refund_excess 供应商退还超过复核时的预付余额（复核期间在途调用已抵扣），多退部分记应付 +应付（不计采购成本）
	POLedDeductPrepay   int16 = 11 // deduct_prepay 质量扣款从预付余额扣（供应商要多履约或多退还）+余额
	POLedDeductPayable  int16 = 12 // deduct_payable 质量扣款冲抵平台应付 −应付
	POLedRoundOff       int16 = 13 // round_off 尾差抹零：采购对账单净额四舍五入到分的差额（±应付）；关单时不足一分的预付余额、应付余额抹零
	POLedStmtRecovery   int16 = 14 // stmt_recovery 对账单负净额转追偿：+应付（转出的负数）；作废重出时冲回 −
	POLedRecoveryCredit int16 = 15 // recovery_credit 已收回追偿抵入新单：+应付（原单作废时已收回的追偿）；新单再作废时冲回 −
	POLedRefundOverdue  int16 = 16 // refund_overdue 退还未用预付逾期，转成追偿应收：−余额
)

// 平台采购挂牌、供应商开放挂牌的暂停原因（listings.pause_reason）。
const (
	PausePOExhausted = "po_exhausted" // 采购单预付用完（不允许超额），续付或改为允许超额后自动恢复
	PausePOExclusive = "po_exclusive" // 独家采购期间暂停供应商同资产 × 模型的开放挂牌，采购单结束后自动恢复
	PausePOSupplier  = "po_supplier"  // 供应商卖出能力冻结、账号禁用，恢复后自动恢复
)

// AgreementPlatformProcurement 是 agreements.kind：《平台采购协议》（供应商签，版本入库）。
const AgreementPlatformProcurement int16 = 4

// POStatus 的具名类型。
type POStatus int16

var tPOStatus = newTable("POStatus", []pair{{PODraft, "draft"}, {POApproving, "approving"}, {POSupplierConfirming, "supplier_confirming"},
	{POPaying, "paying"}, {POGoingLive, "going_live"}, {POActive, "active"}, {POExhausted, "exhausted"}, {POSettling, "settling"},
	{POClosed, "closed"}, {POTerminated, "terminated"}, {POCanceled, "canceled"}})

func (v POStatus) String() string                { return tPOStatus.str(int16(v)) }
func (v POStatus) Code() string                  { return tPOStatus.code(int16(v)) }
func (v POStatus) Valid() bool                   { return tPOStatus.valid(int16(v)) }
func (v POStatus) MarshalJSON() ([]byte, error)  { return tPOStatus.marshalJSON(int16(v)) }
func (v *POStatus) UnmarshalJSON(b []byte) error { return tPOStatus.unmarshalJSON(b, (*int16)(v)) }
func (v POStatus) MarshalText() ([]byte, error)  { return tPOStatus.marshalText(int16(v)) }
func (v *POStatus) UnmarshalText(b []byte) error { return tPOStatus.unmarshalText(b, (*int16)(v)) }

// ParsePOStatus 把英文码解析为库里的 int16；POStatusCodes 返回全部英文码。
func ParsePOStatus(code string) (int16, error) { return tPOStatus.parse(code) }
func POStatusCodes() []string                  { return tPOStatus.codes() }

// POSource 的具名类型。
type POSource int16

var tPOSource = newTable("POSource", []pair{{POSourceExistingSeller, "existing_seller"}, {POSourceOnboarded, "onboarded"}})

func (v POSource) String() string                { return tPOSource.str(int16(v)) }
func (v POSource) Code() string                  { return tPOSource.code(int16(v)) }
func (v POSource) Valid() bool                   { return tPOSource.valid(int16(v)) }
func (v POSource) MarshalJSON() ([]byte, error)  { return tPOSource.marshalJSON(int16(v)) }
func (v *POSource) UnmarshalJSON(b []byte) error { return tPOSource.unmarshalJSON(b, (*int16)(v)) }
func (v POSource) MarshalText() ([]byte, error)  { return tPOSource.marshalText(int16(v)) }
func (v *POSource) UnmarshalText(b []byte) error { return tPOSource.unmarshalText(b, (*int16)(v)) }

// SupplierType 的具名类型。
type SupplierType int16

var tSupplierType = newTable("SupplierType", []pair{{SupplierVendor, "vendor"}, {SupplierCloud, "cloud"}, {SupplierServiceProvider, "service_provider"}})

func (v SupplierType) String() string               { return tSupplierType.str(int16(v)) }
func (v SupplierType) Code() string                 { return tSupplierType.code(int16(v)) }
func (v SupplierType) Valid() bool                  { return tSupplierType.valid(int16(v)) }
func (v SupplierType) MarshalJSON() ([]byte, error) { return tSupplierType.marshalJSON(int16(v)) }
func (v *SupplierType) UnmarshalJSON(b []byte) error {
	return tSupplierType.unmarshalJSON(b, (*int16)(v))
}
func (v SupplierType) MarshalText() ([]byte, error) { return tSupplierType.marshalText(int16(v)) }
func (v *SupplierType) UnmarshalText(b []byte) error {
	return tSupplierType.unmarshalText(b, (*int16)(v))
}

// POPaymentTerms 的具名类型。
type POPaymentTerms int16

var tPOPaymentTerms = newTable("POPaymentTerms", []pair{{POPrepayFull, "prepay_full"}, {POPrepayTranche, "prepay_tranche"}, {POPostpay, "postpay_monthly"}})

func (v POPaymentTerms) String() string               { return tPOPaymentTerms.str(int16(v)) }
func (v POPaymentTerms) Code() string                 { return tPOPaymentTerms.code(int16(v)) }
func (v POPaymentTerms) Valid() bool                  { return tPOPaymentTerms.valid(int16(v)) }
func (v POPaymentTerms) MarshalJSON() ([]byte, error) { return tPOPaymentTerms.marshalJSON(int16(v)) }
func (v *POPaymentTerms) UnmarshalJSON(b []byte) error {
	return tPOPaymentTerms.unmarshalJSON(b, (*int16)(v))
}
func (v POPaymentTerms) MarshalText() ([]byte, error) { return tPOPaymentTerms.marshalText(int16(v)) }
func (v *POPaymentTerms) UnmarshalText(b []byte) error {
	return tPOPaymentTerms.unmarshalText(b, (*int16)(v))
}

// POUnusedPolicy 的具名类型。
type POUnusedPolicy int16

var tPOUnusedPolicy = newTable("POUnusedPolicy", []pair{{POExtendThenRefund, "extend_then_refund"}, {PORefund, "refund"}, {POForfeit, "forfeit"}})

func (v POUnusedPolicy) String() string               { return tPOUnusedPolicy.str(int16(v)) }
func (v POUnusedPolicy) Code() string                 { return tPOUnusedPolicy.code(int16(v)) }
func (v POUnusedPolicy) Valid() bool                  { return tPOUnusedPolicy.valid(int16(v)) }
func (v POUnusedPolicy) MarshalJSON() ([]byte, error) { return tPOUnusedPolicy.marshalJSON(int16(v)) }
func (v *POUnusedPolicy) UnmarshalJSON(b []byte) error {
	return tPOUnusedPolicy.unmarshalJSON(b, (*int16)(v))
}
func (v POUnusedPolicy) MarshalText() ([]byte, error) { return tPOUnusedPolicy.marshalText(int16(v)) }
func (v *POUnusedPolicy) UnmarshalText(b []byte) error {
	return tPOUnusedPolicy.unmarshalText(b, (*int16)(v))
}

// POPaymentKind 的具名类型。
type POPaymentKind int16

var tPOPaymentKind = newTable("POPaymentKind", []pair{{POPayPrepay, "prepay"}, {POPayRefund, "refund"}, {POPayPayableSettle, "payable_settle"},
	{POPayDepositIn, "deposit_in"}, {POPayDepositRefund, "deposit_refund"}, {POPayRecovery, "recovery"}})

func (v POPaymentKind) String() string               { return tPOPaymentKind.str(int16(v)) }
func (v POPaymentKind) Code() string                 { return tPOPaymentKind.code(int16(v)) }
func (v POPaymentKind) Valid() bool                  { return tPOPaymentKind.valid(int16(v)) }
func (v POPaymentKind) MarshalJSON() ([]byte, error) { return tPOPaymentKind.marshalJSON(int16(v)) }
func (v *POPaymentKind) UnmarshalJSON(b []byte) error {
	return tPOPaymentKind.unmarshalJSON(b, (*int16)(v))
}
func (v POPaymentKind) MarshalText() ([]byte, error) { return tPOPaymentKind.marshalText(int16(v)) }
func (v *POPaymentKind) UnmarshalText(b []byte) error {
	return tPOPaymentKind.unmarshalText(b, (*int16)(v))
}

// ParsePOPaymentKind 把英文码解析为库里的 int16。
func ParsePOPaymentKind(code string) (int16, error) { return tPOPaymentKind.parse(code) }

// POPaymentStatus 的具名类型。
type POPaymentStatus int16

var tPOPaymentStatus = newTable("POPaymentStatus", []pair{{POPayPlanned, "planned"}, {POPayDue, "due"}, {POPayPendingReview, "pending_review"},
	{POPayDone, "done"}, {POPayFailed, "failed"}, {POPayCanceled, "canceled"}})

func (v POPaymentStatus) String() string               { return tPOPaymentStatus.str(int16(v)) }
func (v POPaymentStatus) Code() string                 { return tPOPaymentStatus.code(int16(v)) }
func (v POPaymentStatus) Valid() bool                  { return tPOPaymentStatus.valid(int16(v)) }
func (v POPaymentStatus) MarshalJSON() ([]byte, error) { return tPOPaymentStatus.marshalJSON(int16(v)) }
func (v *POPaymentStatus) UnmarshalJSON(b []byte) error {
	return tPOPaymentStatus.unmarshalJSON(b, (*int16)(v))
}
func (v POPaymentStatus) MarshalText() ([]byte, error) { return tPOPaymentStatus.marshalText(int16(v)) }
func (v *POPaymentStatus) UnmarshalText(b []byte) error {
	return tPOPaymentStatus.unmarshalText(b, (*int16)(v))
}

// ParsePOPaymentStatus 把英文码解析为库里的 int16。
func ParsePOPaymentStatus(code string) (int16, error) { return tPOPaymentStatus.parse(code) }

// POLedgerKind 的具名类型。
type POLedgerKind int16

var tPOLedgerKind = newTable("POLedgerKind", []pair{{POLedPrepay, "prepay"}, {POLedConsume, "consume"}, {POLedPayable, "payable"},
	{POLedOvershoot, "overshoot"}, {POLedOffset, "offset"}, {POLedRefund, "refund"}, {POLedPayableSettle, "payable_settle"},
	{POLedExtend, "extend"}, {POLedForfeit, "forfeit"}, {POLedRefundExcess, "refund_excess"},
	{POLedDeductPrepay, "deduct_prepay"}, {POLedDeductPayable, "deduct_payable"}, {POLedRoundOff, "round_off"},
	{POLedStmtRecovery, "stmt_recovery"}, {POLedRecoveryCredit, "recovery_credit"}, {POLedRefundOverdue, "refund_overdue"}})

func (v POLedgerKind) String() string               { return tPOLedgerKind.str(int16(v)) }
func (v POLedgerKind) Code() string                 { return tPOLedgerKind.code(int16(v)) }
func (v POLedgerKind) Valid() bool                  { return tPOLedgerKind.valid(int16(v)) }
func (v POLedgerKind) MarshalJSON() ([]byte, error) { return tPOLedgerKind.marshalJSON(int16(v)) }
func (v *POLedgerKind) UnmarshalJSON(b []byte) error {
	return tPOLedgerKind.unmarshalJSON(b, (*int16)(v))
}
func (v POLedgerKind) MarshalText() ([]byte, error) { return tPOLedgerKind.marshalText(int16(v)) }
func (v *POLedgerKind) UnmarshalText(b []byte) error {
	return tPOLedgerKind.unmarshalText(b, (*int16)(v))
}

// ---- 第二步：质量扣款、追偿、采购对账单 ----

// PODeductionRule 是 po_deductions.rule。
const (
	PODedAvailability  int16 = 1 // availability 可用性不达标（测试回验不达标）
	PODedResponse      int16 = 2 // response 故障响应超时（4h 响应 / 24h 方案 / 72h 修复）
	PODedSubstitution  int16 = 3 // substitution 掉包 / 降级（验真、抽检认定）
	PODedOther         int16 = 4 // other 其他合同约定
	PODedStatement     int16 = 5 // statement 对账单负净额转追偿（系统生成，不计入 deduction_total）
	PODedRefundOverdue int16 = 6 // refund_overdue 退还未用预付逾期转追偿（系统生成，不计入 deduction_total）
)

// PODeductionStatus 是 po_deductions.status。
const (
	PODedPendingReview int16 = 1 // pending_review 待财务复核
	PODedPendingSuper  int16 = 2 // pending_super 待超管审批（超 po_deduction_super_threshold）
	PODedNotified      int16 = 3 // notified 已通知供应商，申辩期内
	PODedAppealed      int16 = 4 // appealed 供应商已申辩，待平台裁定
	PODedEffective     int16 = 5 // effective 已生效
	PODedRejected      int16 = 6 // rejected 复核驳回
	PODedWithdrawn     int16 = 7 // withdrawn 已撤销（申辩成立等）
)

// PORecoveryKind 是 po_recovery_ledger.kind。
const (
	PORecReceivable int16 = 1 // receivable 记追偿应收 +
	PORecCash       int16 = 2 // cash 供应商付款收回 −
	PORecDeposit    int16 = 3 // deposit 履约保证金抵扣 −
	PORecHoldOffset int16 = 4 // hold_offset 开放市场暂挂收入抵扣 −
	PORecRoundOff   int16 = 5 // round_off 关单时不足一分的追偿应收抹零 −
	PORecWithdrawn  int16 = 6 // withdrawn 对账单作废重出，撤回未收回的追偿 −
)

// POStatementStatus 是 po_statements.status。
const (
	POStmtPendingConfirm int16 = 1 // pending_confirm 待供应商确认
	POStmtConfirmed      int16 = 2 // confirmed 已确认（含逾期视为确认）
	POStmtDisputed       int16 = 3 // disputed 有异议
	POStmtInvoiced       int16 = 4 // invoiced 已登记发票
	POStmtPaid           int16 = 5 // paid 已付款
	POStmtVoided         int16 = 6 // voided 已作废（重出后的原单）
)

// PODeductionRule 的具名类型。
type PODeductionRule int16

var tPODeductionRule = newTable("PODeductionRule", []pair{{PODedAvailability, "availability"}, {PODedResponse, "response"},
	{PODedSubstitution, "substitution"}, {PODedOther, "other"}, {PODedStatement, "statement"}, {PODedRefundOverdue, "refund_overdue"}})

func (v PODeductionRule) String() string               { return tPODeductionRule.str(int16(v)) }
func (v PODeductionRule) Code() string                 { return tPODeductionRule.code(int16(v)) }
func (v PODeductionRule) Valid() bool                  { return tPODeductionRule.valid(int16(v)) }
func (v PODeductionRule) MarshalJSON() ([]byte, error) { return tPODeductionRule.marshalJSON(int16(v)) }
func (v *PODeductionRule) UnmarshalJSON(b []byte) error {
	return tPODeductionRule.unmarshalJSON(b, (*int16)(v))
}
func (v PODeductionRule) MarshalText() ([]byte, error) { return tPODeductionRule.marshalText(int16(v)) }
func (v *PODeductionRule) UnmarshalText(b []byte) error {
	return tPODeductionRule.unmarshalText(b, (*int16)(v))
}

// ParsePODeductionRule 把英文码解析为库里的 int16。
func ParsePODeductionRule(code string) (int16, error) { return tPODeductionRule.parse(code) }

// PODeductionStatus 的具名类型。
type PODeductionStatus int16

var tPODeductionStatus = newTable("PODeductionStatus", []pair{{PODedPendingReview, "pending_review"}, {PODedPendingSuper, "pending_super"},
	{PODedNotified, "notified"}, {PODedAppealed, "appealed"}, {PODedEffective, "effective"}, {PODedRejected, "rejected"}, {PODedWithdrawn, "withdrawn"}})

func (v PODeductionStatus) String() string { return tPODeductionStatus.str(int16(v)) }
func (v PODeductionStatus) Code() string   { return tPODeductionStatus.code(int16(v)) }
func (v PODeductionStatus) Valid() bool    { return tPODeductionStatus.valid(int16(v)) }
func (v PODeductionStatus) MarshalJSON() ([]byte, error) {
	return tPODeductionStatus.marshalJSON(int16(v))
}
func (v *PODeductionStatus) UnmarshalJSON(b []byte) error {
	return tPODeductionStatus.unmarshalJSON(b, (*int16)(v))
}
func (v PODeductionStatus) MarshalText() ([]byte, error) {
	return tPODeductionStatus.marshalText(int16(v))
}
func (v *PODeductionStatus) UnmarshalText(b []byte) error {
	return tPODeductionStatus.unmarshalText(b, (*int16)(v))
}

// ParsePODeductionStatus 把英文码解析为库里的 int16。
func ParsePODeductionStatus(code string) (int16, error) { return tPODeductionStatus.parse(code) }

// PORecoveryKind 的具名类型。
type PORecoveryKind int16

var tPORecoveryKind = newTable("PORecoveryKind", []pair{{PORecReceivable, "receivable"}, {PORecCash, "cash"}, {PORecDeposit, "deposit"},
	{PORecHoldOffset, "hold_offset"}, {PORecRoundOff, "round_off"}, {PORecWithdrawn, "withdrawn"}})

func (v PORecoveryKind) String() string               { return tPORecoveryKind.str(int16(v)) }
func (v PORecoveryKind) Code() string                 { return tPORecoveryKind.code(int16(v)) }
func (v PORecoveryKind) Valid() bool                  { return tPORecoveryKind.valid(int16(v)) }
func (v PORecoveryKind) MarshalJSON() ([]byte, error) { return tPORecoveryKind.marshalJSON(int16(v)) }
func (v *PORecoveryKind) UnmarshalJSON(b []byte) error {
	return tPORecoveryKind.unmarshalJSON(b, (*int16)(v))
}
func (v PORecoveryKind) MarshalText() ([]byte, error) { return tPORecoveryKind.marshalText(int16(v)) }
func (v *PORecoveryKind) UnmarshalText(b []byte) error {
	return tPORecoveryKind.unmarshalText(b, (*int16)(v))
}

// POStatementStatus 的具名类型。
type POStatementStatus int16

var tPOStatementStatus = newTable("POStatementStatus", []pair{{POStmtPendingConfirm, "pending_confirm"}, {POStmtConfirmed, "confirmed"},
	{POStmtDisputed, "disputed"}, {POStmtInvoiced, "invoiced"}, {POStmtPaid, "paid"}, {POStmtVoided, "voided"}})

func (v POStatementStatus) String() string { return tPOStatementStatus.str(int16(v)) }
func (v POStatementStatus) Code() string   { return tPOStatementStatus.code(int16(v)) }
func (v POStatementStatus) Valid() bool    { return tPOStatementStatus.valid(int16(v)) }
func (v POStatementStatus) MarshalJSON() ([]byte, error) {
	return tPOStatementStatus.marshalJSON(int16(v))
}
func (v *POStatementStatus) UnmarshalJSON(b []byte) error {
	return tPOStatementStatus.unmarshalJSON(b, (*int16)(v))
}
func (v POStatementStatus) MarshalText() ([]byte, error) {
	return tPOStatementStatus.marshalText(int16(v))
}
func (v *POStatementStatus) UnmarshalText(b []byte) error {
	return tPOStatementStatus.unmarshalText(b, (*int16)(v))
}

// ParsePOStatementStatus 把英文码解析为库里的 int16。
func ParsePOStatementStatus(code string) (int16, error) { return tPOStatementStatus.parse(code) }

// 供应商入驻与供应商上传发票。

// SupplierAppKind 是 supplier_applications.kind。
const (
	SupplierAppOnboard int16 = 1 // onboard 入驻
	SupplierAppChange  int16 = 2 // change 资料变更
)

// SupplierAppStatus 是 supplier_applications.status。
const (
	SupplierAppDraft          int16 = 1 // draft 草稿
	SupplierAppPendingInitial int16 = 2 // pending_initial 待运营初审
	SupplierAppPendingReview  int16 = 3 // pending_review 待财务复核
	SupplierAppReturned       int16 = 4 // returned 退回补充
	SupplierAppApproved       int16 = 5 // approved 已通过
	SupplierAppRejected       int16 = 6 // rejected 已驳回
	SupplierAppDiscarded      int16 = 7 // discarded 已放弃
)

// POInvoiceStatus 是 po_supplier_invoices.status。
const (
	POInvPending   int16 = 1 // pending 待财务核对
	POInvAccepted  int16 = 2 // accepted 已确认（视同专票登记）
	POInvRejected  int16 = 3 // rejected 已驳回
	POInvWithdrawn int16 = 4 // withdrawn 供应商已撤回
)

// POInvoiceVerify 是 po_supplier_invoices.verify_status（发票查验模块回写）。
const (
	POInvVerifyPending   int16 = 1 // pending 待查验
	POInvVerifyMatched   int16 = 2 // matched 查验一致
	POInvVerifyMismatch  int16 = 3 // mismatched 查验不符
	POInvVerifyFailed    int16 = 4 // failed 查验失败（接口出错，可重试或人工查验）
	POInvVerifyInvalid   int16 = 5 // invalid 发票无效（作废、红冲、查无此票）
	POInvVerifyUnchecked int16 = 6 // unchecked 需人工核对（真票、金额一致，但没有供应商档案或没设平台开票信息，开票方或购买方没比）
)

// SupplierAppKind 的具名类型。
type SupplierAppKind int16

var tSupplierAppKind = newTable("SupplierAppKind", []pair{{SupplierAppOnboard, "onboard"}, {SupplierAppChange, "change"}})

func (v SupplierAppKind) String() string               { return tSupplierAppKind.str(int16(v)) }
func (v SupplierAppKind) Code() string                 { return tSupplierAppKind.code(int16(v)) }
func (v SupplierAppKind) MarshalJSON() ([]byte, error) { return tSupplierAppKind.marshalJSON(int16(v)) }
func (v *SupplierAppKind) UnmarshalJSON(b []byte) error {
	return tSupplierAppKind.unmarshalJSON(b, (*int16)(v))
}

// SupplierAppStatus 的具名类型。
type SupplierAppStatus int16

var tSupplierAppStatus = newTable("SupplierAppStatus", []pair{{SupplierAppDraft, "draft"}, {SupplierAppPendingInitial, "pending_initial"},
	{SupplierAppPendingReview, "pending_review"}, {SupplierAppReturned, "returned"}, {SupplierAppApproved, "approved"},
	{SupplierAppRejected, "rejected"}, {SupplierAppDiscarded, "discarded"}})

func (v SupplierAppStatus) String() string { return tSupplierAppStatus.str(int16(v)) }
func (v SupplierAppStatus) Code() string   { return tSupplierAppStatus.code(int16(v)) }
func (v SupplierAppStatus) MarshalJSON() ([]byte, error) {
	return tSupplierAppStatus.marshalJSON(int16(v))
}
func (v *SupplierAppStatus) UnmarshalJSON(b []byte) error {
	return tSupplierAppStatus.unmarshalJSON(b, (*int16)(v))
}

// ParseSupplierAppStatus 把英文码解析为库里的 int16。
func ParseSupplierAppStatus(code string) (int16, error) { return tSupplierAppStatus.parse(code) }

// POInvoiceStatus 的具名类型。
type POInvoiceStatus int16

var tPOInvoiceStatus = newTable("POInvoiceStatus", []pair{{POInvPending, "pending"}, {POInvAccepted, "accepted"},
	{POInvRejected, "rejected"}, {POInvWithdrawn, "withdrawn"}})

func (v POInvoiceStatus) String() string               { return tPOInvoiceStatus.str(int16(v)) }
func (v POInvoiceStatus) Code() string                 { return tPOInvoiceStatus.code(int16(v)) }
func (v POInvoiceStatus) MarshalJSON() ([]byte, error) { return tPOInvoiceStatus.marshalJSON(int16(v)) }
func (v *POInvoiceStatus) UnmarshalJSON(b []byte) error {
	return tPOInvoiceStatus.unmarshalJSON(b, (*int16)(v))
}

// ParsePOInvoiceStatus 把英文码解析为库里的 int16。
func ParsePOInvoiceStatus(code string) (int16, error) { return tPOInvoiceStatus.parse(code) }

// POInvoiceVerify 的具名类型。
type POInvoiceVerify int16

var tPOInvoiceVerify = newTable("POInvoiceVerify", []pair{{POInvVerifyPending, "pending"}, {POInvVerifyMatched, "matched"},
	{POInvVerifyMismatch, "mismatched"}, {POInvVerifyFailed, "failed"}, {POInvVerifyInvalid, "invalid"}, {POInvVerifyUnchecked, "unchecked"}})

func (v POInvoiceVerify) String() string               { return tPOInvoiceVerify.str(int16(v)) }
func (v POInvoiceVerify) Code() string                 { return tPOInvoiceVerify.code(int16(v)) }
func (v POInvoiceVerify) MarshalJSON() ([]byte, error) { return tPOInvoiceVerify.marshalJSON(int16(v)) }
func (v *POInvoiceVerify) UnmarshalJSON(b []byte) error {
	return tPOInvoiceVerify.unmarshalJSON(b, (*int16)(v))
}

func (v SupplierAppKind) Valid() bool   { return tSupplierAppKind.valid(int16(v)) }
func (v SupplierAppStatus) Valid() bool { return tSupplierAppStatus.valid(int16(v)) }
func (v POInvoiceStatus) Valid() bool   { return tPOInvoiceStatus.valid(int16(v)) }
func (v POInvoiceVerify) Valid() bool   { return tPOInvoiceVerify.valid(int16(v)) }
