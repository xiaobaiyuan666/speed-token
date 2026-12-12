/**
 * 卖家中心「平台采购单」（/api/console/sell/purchase-orders*）。
 * 供应商只看到发给自己、已过平台审批的采购单（待确认起）；看采购价、预留容量、条款与履约，不看平台售价、毛利和审批人。
 * 字段以后端为准：server/internal/procurement/seller.go、dto.go；状态等英文码见 platform/enum/procurement.go。
 * 列表、详情任何登录用户可调；签署、拒绝要求卖出能力正常（否则 403，带后端中文原因）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, Page, PageQuery } from '../types'

/** 采购单状态（状态机） */
export type POStatus =
  | 'draft'
  | 'approving'
  | 'supplier_confirming'
  | 'paying'
  | 'going_live'
  | 'active'
  | 'exhausted'
  | 'settling'
  | 'closed'
  | 'terminated'
  | 'canceled'
export type POPaymentTerms = 'prepay_full' | 'prepay_tranche' | 'postpay_monthly'
export type POUnusedPolicy = 'extend_then_refund' | 'refund' | 'forfeit'
export type SupplierType = 'vendor' | 'cloud' | 'service_provider'
export type POPaymentKind = 'prepay' | 'refund' | 'payable_settle' | 'deposit_in' | 'deposit_refund' | 'recovery'
export type POPaymentStatus = 'planned' | 'due' | 'pending_review' | 'done' | 'failed' | 'canceled'

/** 列表页签：待确认 / 执行中（待付款～到期结清）/ 已关闭（关闭、终止、确认后取消） */
export type POTab = 'pending' | 'active' | 'closed'

export interface SellerPOSummary {
  id: ID
  po_no: string
  status: POStatus
  payment_terms: POPaymentTerms
  prepay_total_micros: Micro
  /** 已收预付 */
  prepay_paid_micros: Micro
  /** 已履约（预付抵扣 + 应付累计） */
  fulfilled_micros: Micro
  prepay_balance_micros: Micro
  /** 平台应付未付 */
  payable_balance_micros: Micro
  valid_from: ISOTime
  valid_to: ISOTime
  models: string[]
  confirm_deadline: ISOTime | null
  created_at: ISOTime
}

/** 四项单价（微元 / 百万 token） */
export interface Prices4 {
  in_micros_per_m: MicroPerMTok
  out_micros_per_m: MicroPerMTok
  cache_read_micros_per_m: MicroPerMTok
  cache_write_micros_per_m: MicroPerMTok
}

/** 一行采购明细（供应商视角：不含平台售价、平台挂牌） */
export interface POItem {
  id: ID
  asset_id: ID
  asset_name: string
  model_code: string
  /** 供应商自己的开放挂牌 */
  source_listing_id: ID
  source_short_code: string
  /** 采购价 */
  cost: Prices4
  reserved_rpm: number
  reserved_tpm: number
  /** 独家：采购期间暂停供应商同资产 × 模型的开放挂牌 */
  exclusive: boolean
  /** 定价方式：fixed 固定价 / ref_discount 官方参考价 × 折扣 */
  price_mode?: 'fixed' | 'ref_discount'
  discount_ppm?: number | null
  /** 提交审批时锁定的参考价快照（之后参考价变动不影响本单） */
  ref_snapshot?: Prices4 | null
  ref_locked_at?: ISOTime | null
}

export interface POPayment {
  id: ID
  purchase_order_id: ID
  batch_no: number
  kind: POPaymentKind
  amount_micros: Micro
  status: POPaymentStatus
  due_at: ISOTime | null
  bank_ref: string | null
  /** YYYY-MM-DD */
  paid_on: string | null
  note: string | null
  top_up: boolean
  top_up_pending: boolean
  created_at: ISOTime
  /** 退还未用预付的到账期限：过期仍未到账转为追偿，从开放市场收入抵扣 */
  deadline_at?: ISOTime | null
  /** 逾期后转成的追偿扣款单 */
  overdue_deduction_id?: ID | null
}

export interface POEvent {
  from_status: POStatus | null
  to_status: POStatus | null
  action: string
  actor_type: string
  note: string | null
  created_at: ISOTime
}

/** 逐日履约（北京自然日，近 30 天有记录的日子） */
export interface PODaily {
  day: string
  /** 从预付抵扣 */
  consumed_micros: Micro
  /** 记应付（后付、超额、用完后的穿透） */
  payable_micros: Micro
  records: number
}

export interface AgreementRef {
  id: ID
  version: string
}

/** 收款账户快照（户名、开户行、尾号）；审批通过前为 null */
export interface PayoutSnapshot {
  payout_account_id?: ID
  holder_name?: string
  bank_name?: string
  account_no_tail?: string
}

export interface SellerPODetail extends SellerPODetail2 {
  id: ID
  po_no: string
  supplier: { id: ID; display_name: string }
  source: 'existing_seller' | 'onboarded'
  supplier_type: SupplierType
  status: POStatus
  payment_terms: POPaymentTerms
  prepay_total_micros: Micro
  /** 分批预付每批金额（分批时有） */
  tranche_amount_micros: Micro | null
  /** 已付预付用到这个比例（ppm）时下一批到期 */
  tranche_trigger_ppm: number
  low_balance_alert_micros: Micro
  valid_from: ISOTime
  valid_to: ISOTime
  unused_policy: POUnusedPolicy
  extend_days: number
  extended_at: ISOTime | null
  overage_allowed: boolean
  quality_terms: string
  /** 数据条款（键值对象，可能为空对象） */
  data_terms: Record<string, unknown> | null
  payout_account: PayoutSnapshot | null
  /** 已签署的协议版本 */
  agreement: AgreementRef | null
  supplier_confirmed_at: ISOTime | null
  supplier_reject_reason: string | null
  display_consent: boolean
  display_name: string | null
  confirm_deadline: ISOTime | null
  prepay_paid_micros: Micro
  consumed_micros: Micro
  refunded_micros: Micro
  forfeited_micros: Micro
  prepay_balance_micros: Micro
  payable_total_micros: Micro
  payable_offset_micros: Micro
  payable_settled_micros: Micro
  payable_balance_micros: Micro
  overshoot_total_micros: Micro
  /** 近 7 天日均采购成本；没有消耗为 null */
  daily_avg_7d_micros: Micro | null
  /** 按当前余额可用天数（预付才有） */
  days_left: number | null
  going_live_at: ISOTime | null
  activated_at: ISOTime | null
  exhausted_at: ISOTime | null
  settling_at: ISOTime | null
  closed_at: ISOTime | null
  terminated_at: ISOTime | null
  terminate_reason: string | null
  canceled_at: ISOTime | null
  cancel_reason: string | null
  version: number
  created_at: ISOTime
  updated_at: ISOTime
  items: POItem[]
  payments: POPayment[]
  events: POEvent[]
  daily: PODaily[]
  /** 当前生效的《平台采购协议》（待确认时签它）；未发布为 null */
  current_agreement: AgreementRef | null
}

export interface SellerPOQuery extends PageQuery {
  tab?: POTab
}

export interface ConfirmPOReq {
  /** 必须是当前生效的《平台采购协议》 */
  agreement_id: ID
  /** 同意在买家端展示「供货：XX · 类型」 */
  display_consent: boolean
  /** 展示名（≤ 40 字），缺省取卖家展示名 */
  display_name?: string | null
  /** 页面展示的协议摘要版本 */
  summary_version?: string
}

export const listSellerPOs = (q: SellerPOQuery = {}, opts?: RequestOptions) =>
  http.get<Page<SellerPOSummary>>('/console/sell/purchase-orders', { ...opts, query: { ...q } })
export const getSellerPO = (id: ID, opts?: RequestOptions) => http.get<SellerPODetail>(p`/console/sell/purchase-orders/${id}`, opts)
export const confirmSellerPO = (id: ID, body: ConfirmPOReq, opts?: RequestOptions) =>
  http.post<SellerPODetail>(p`/console/sell/purchase-orders/${id}/confirm`, body, opts)
export const rejectSellerPO = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<SellerPODetail>(p`/console/sell/purchase-orders/${id}/reject`, { reason }, opts)

/** 协议正文地址（Markdown 或 PDF，按版本；任何版本都可以看） */
export const agreementContentUrl = (id: ID) => `/api/agreements/${encodeURIComponent(id)}/content`

/* ======================================================================
 * 第二步：
 * 质量扣款与申辩、追偿应收、履约保证金、后付采购对账单与发票。
 * 供应商只看到复核通过、已通知的扣款单；内部审批人、备注不下发。
 * ==================================================================== */

/** 扣款规则：可用性不达标 / 故障响应超时 / 掉包或降级 / 其他约定 */
export type PODeductionRule = 'availability' | 'response' | 'substitution' | 'other' | 'statement' | 'refund_overdue'
/** 扣款单状态（供应商看到的从 notified 起；pending_review / pending_super / rejected 只在管理端） */
export type PODeductionStatus = 'pending_review' | 'pending_super' | 'notified' | 'appealed' | 'effective' | 'rejected' | 'withdrawn'
/** 追偿台账：receivable 记应收（+），cash 收款 / deposit 保证金抵扣 / hold_offset 暂挂收入抵扣 / withdrawn 对账单重出撤回（−） */
export type PORecoveryKind = 'receivable' | 'cash' | 'deposit' | 'hold_offset' | 'round_off' | 'withdrawn'
/** 对账单负净额转成的追偿应收（扣款单 rule = statement，详情页看追偿台账） */
export interface POStmtRecoveryBrief {
  deduction_id: ID
  deduction_no: string
  status: PODeductionStatus
  /** 转追偿金额 */
  amount_micros: Micro
  /** 已收回（含作废重出时撤回的部分） */
  recovered_micros: Micro
  /** 作废重出时撤回的未收回部分 */
  withdrawn_micros: Micro
  outstanding_micros: Micro
}
export type POStatementStatus = 'pending_confirm' | 'confirmed' | 'disputed' | 'invoiced' | 'paid' | 'voided'

/** 结构化质量扣款规则（采购单 quality_rules；比例均为 ppm） */
export interface POQualityRules {
  availability?: { target_ppm: number; step_ppm: number; deduct_ppm_per_step: number; cap_ppm: number }
  response?: {
    respond_hours: number
    plan_hours: number
    fix_hours: number
    respond_ppm: number
    plan_ppm: number
    fix_ppm: number
    window_days: number
  }
  substitution?: { clawback: boolean; penalty_ppm: number }
}

/** 履约保证金（记在你卖家账户的保证金科目） */
export interface PODeposit {
  required_micros: Micro
  received_micros: Micro
  /** 已用于抵扣追偿 */
  used_micros: Micro
  refunded_micros: Micro
  /** 平台手里还有的 */
  held_micros: Micro
  /** 要求了但没收齐：平台不能登记预付 */
  pending: boolean
}

/** 本单扣款与追偿汇总 */
export interface POQuality {
  deduction_total_micros: Micro
  from_prepay_micros: Micro
  from_payable_micros: Micro
  to_receivable_micros: Micro
  /** 对账单负净额转成的追偿应收（不算扣款、不在上面三项里；作废重出撤回的不算） */
  stmt_recovery_micros: Micro
  /** 本单追偿应收未收回（你在开放市场的应结收入按此金额暂挂） */
  recovery_outstanding_micros: Micro
  open_deductions: number
  open_statements: number
  /** 按月出采购对账单（后付、允许超额、打开过超额）：应付只按对账单付款，不能直接建应付结清批次 */
  statement_scope: boolean
  /** 对账单起算时刻（null = 按上线时间） */
  statement_since: ISOTime | null
  /** 起算时已有的应付，记第一张对账单的期初 */
  statement_opening_micros: Micro
}

/** 卖家中心采购单详情的第二步字段（后端已下发；旧数据可能缺，按可选处理） */
export interface SellerPODetail2 {
  quality_rules?: POQualityRules | null
  deposit?: PODeposit | null
  quality?: POQuality | null
}

/** 扣款计算依据（= 管理端 Calc） */
export interface PODeductionBasis {
  rule: PODeductionRule
  period_from: ISOTime
  period_to: ISOTime
  /** 计算基数：认定时段的采购成本 */
  base_cost_micros: Micro
  base_records: number
  ratio_ppm: number
  calc_amount_micros: Micro
  inputs?: {
    measured_availability_ppm?: number
    incident_at?: ISOTime
    responded_at?: ISOTime
    plan_at?: ISOTime
    fixed_at?: ISOTime
  }
  rule_params?: unknown
  availability_steps?: number
  /** respond / plan / fix */
  response_breached?: string[]
  explain?: string
}

export interface PORecoveryRow {
  kind: PORecoveryKind
  amount_micros: Micro
  ref_type: string | null
  ref_id: string | null
  note: string | null
  created_at: ISOTime
}

export interface SellerPODeduction {
  id: ID
  deduction_no: string
  purchase_order_id: ID
  po_no: string
  rule: PODeductionRule
  status: PODeductionStatus
  /** 验真 / 抽检认定掉包时系统自动生成 */
  auto: boolean
  period_from: ISOTime
  period_to: ISOTime
  basis: PODeductionBasis | null
  evidence: { text?: string; files?: string[] } | null
  calc_amount_micros: Micro
  amount_micros: Micro
  reason: string
  appeal_deadline: ISOTime | null
  appeal_reason: string | null
  appeal_files: string[]
  appealed_at: ISOTime | null
  decision_note: string | null
  decided_at: ISOTime | null
  effective_at: ISOTime | null
  /** 你主动确认 */
  accepted: boolean
  /** 从预付余额扣（= 你需多履约或多退还） */
  from_prepay_micros: Micro
  /** 冲抵平台应付 */
  from_payable_micros: Micro
  /** 记追偿应收（待你支付） */
  to_receivable_micros: Micro
  /** 计入已收回的合计（含对账单作废重出时撤回的部分） */
  recovered_micros: Micro
  /** 对账单作废重出时撤回、不再追偿的部分（不是你付的钱） */
  withdrawn_micros: Micro
  outstanding_micros: Micro
  /** 详情才有 */
  recovery?: PORecoveryRow[]
  /** rule = statement时：净额为负、转成这笔追偿的采购对账单 */
  statement_id: ID | null
  statement_no: string | null
  /** rule = refund_overdue时：逾期没退、转成这笔追偿的退还批次 */
  refund_payment_id?: ID | null
  /** 付款期限 */
  pay_due_at?: ISOTime | null
  /** 已逾期：平台自动抵扣，结清前不能发起结算申请、不能转入余额 */
  overdue_at?: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
}

/** 平台采购逾期款概况（卖家中心顶部提示） */
export interface SellerPORecovery {
  /** 未结追偿应收合计（含未逾期的） */
  outstanding_micros: Micro
  /** 其中已逾期 */
  overdue_micros: Micro
  overdue_deductions: number
  /** 有逾期未收回：不能发起结算申请、不能转入余额 */
  settlement_blocked: boolean
  /** 被追偿暂挂的开放市场收入 */
  held_micros: Micro
  /** 未逾期的最近一个付款期限 */
  next_due_at: ISOTime | null
  /** 待退还的未用预付（未逾期） */
  refunds_due_micros: Micro
}
export const getSellerPORecovery = (opts?: RequestOptions) => http.get<SellerPORecovery>('/console/sell/po-recovery', opts)

export interface SellerPOStatement {
  id: ID
  statement_no: string
  purchase_order_id: ID
  po_no: string
  /** YYYY-MM（北京时间） */
  period: string
  period_start: string
  period_end: string
  records: number
  /** 期初应付：对账单起算时已有、还没付的应付，只在第一张上 */
  opening_micros: Micro
  cost_micros: Micro
  deductions_micros: Micro
  offsets_micros: Micro
  other_micros: Micro
  /** 上期结转（负数 = 上期扣款多于应付，本期抵减） */
  carry_in_micros: Micro
  net_payable_micros: Micro
  /** 结转下期（负数） */
  carry_out_micros: Micro
  /** 应付净额四舍五入到分的差额（净额 − 未舍入金额，±0.5 分以内；同额记台账「尾差抹零」） */
  rounding_micros: Micro
  /** 期末对账单：采购单终止或到期结清时立即出，覆盖 cover_from ～ cover_to（月度单为 false、两个时刻为 null） */
  is_final: boolean
  cover_from: ISOTime | null
  cover_to: ISOTime | null
  /** 净额为负、确认时转成的追偿应收（> 0 时净额 0、对账单已结清，追偿见 recovery） */
  to_recovery_micros: Micro
  /** 作废重出时原单已收回的追偿，抵入本单（计入应付） */
  recovery_credit_micros: Micro
  recovery: POStmtRecoveryBrief | null
  status: POStatementStatus
  confirm_deadline: ISOTime
  confirmed_at: ISOTime | null
  /** 逾期视为确认 */
  auto_confirmed: boolean
  dispute_reason: string | null
  dispute_count: number
  resolve_note: string | null
  invoice_no: string | null
  invoice_amount_micros: Micro | null
  invoice_tax_rate_ppm: number | null
  invoice_date: string | null
  payment_id: ID | null
  paid_at: ISOTime | null
  replaced_by: ID | null
  created_at: ISOTime
  updated_at: ISOTime
}

export interface SellerDeductionQuery extends PageQuery {
  status?: PODeductionStatus
  po_id?: ID
}
export interface SellerStatementQuery extends PageQuery {
  status?: POStatementStatus
  po_id?: ID
  /** YYYY-MM */
  period?: string
}

export const listSellerDeductions = (q: SellerDeductionQuery = {}, opts?: RequestOptions) =>
  http.get<Page<SellerPODeduction>>('/console/sell/po-deductions', { ...opts, query: { ...q } })
export const getSellerDeduction = (id: ID, opts?: RequestOptions) => http.get<SellerPODeduction>(p`/console/sell/po-deductions/${id}`, opts)
/** 申辩：申辩期内，理由 ≤ 2000 字，附件（上传后的对象键）≤ 10 个 */
export const appealSellerDeduction = (id: ID, body: { reason: string; files?: string[] }, opts?: RequestOptions) =>
  http.post<SellerPODeduction>(p`/console/sell/po-deductions/${id}/appeal`, body, opts)
/** 确认扣款：立即生效 */
export const acceptSellerDeduction = (id: ID, opts?: RequestOptions) =>
  http.post<SellerPODeduction>(p`/console/sell/po-deductions/${id}/accept`, {}, opts)

export const listSellerStatements = (q: SellerStatementQuery = {}, opts?: RequestOptions) =>
  http.get<Page<SellerPOStatement>>('/console/sell/po-statements', { ...opts, query: { ...q } })
export const getSellerStatement = (id: ID, opts?: RequestOptions) => http.get<SellerPOStatement>(p`/console/sell/po-statements/${id}`, opts)
/** 确认对账单（净额为 0 的直接已付款） */
export const confirmSellerStatement = (id: ID, opts?: RequestOptions) =>
  http.post<SellerPOStatement>(p`/console/sell/po-statements/${id}/confirm`, {}, opts)
/** 提异议（确认期内） */
export const disputeSellerStatement = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<SellerPOStatement>(p`/console/sell/po-statements/${id}/dispute`, { reason }, opts)
