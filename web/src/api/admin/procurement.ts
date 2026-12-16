/**
 * 管理端「平台采购」。
 * 字段以后端 server/internal/procurement（module.go 路由表、dto.go、candidates.go、validate.go、saleprice.go、admin_pay.go）为准。
 *
 * 角色（后端 app.Operator 等；超管恒放行）：
 * - 采购工作台、新建 / 修改 / 删除草稿、提交、取消、追加预付、发起售价调整：运营
 * - 复核采购单、复核售价、登记付款 / 复核登记 / 登记失败、审批追加预付、超额开关、应付结清批次：财务
 * - 升级审批（超过预付审批线、豁免售价下限或命中关联）、终止：超管
 * - 列表、详情、台账、售价调整列表、待办计数：运营、财务
 *
 * 卖家中心「平台采购单」的接口（/api/console/sell/purchase-orders）不在这里，见 api/console 下的对应文件。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, Page, PageQuery, Ppm, SourceTag } from '../types'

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
export type POSource = 'existing_seller' | 'onboarded'
export type POPaymentKind = 'prepay' | 'refund' | 'payable_settle'
export type POPaymentStatus = 'planned' | 'due' | 'pending_review' | 'done' | 'failed' | 'canceled'
export type POLedgerKind = 'prepay' | 'consume' | 'payable' | 'overshoot' | 'offset' | 'refund' | 'payable_settle' | 'extend' | 'forfeit' | 'refund_excess'
export type ApprovalStatus = 'pending' | 'approved' | 'rejected'

/** 四项单价（微元 / 百万 token） */
export interface Prices4 {
  in_micros_per_m: MicroPerMTok
  out_micros_per_m: MicroPerMTok
  cache_read_micros_per_m: MicroPerMTok
  cache_write_micros_per_m: MicroPerMTok
}

export interface SupplierBrief {
  id: ID
  /** 卖家展示名（昵称），没有时为手机号脱敏 */
  display_name: string
}

/* ---------------- 采购工作台 ---------------- */

export interface ProcurementCandidate {
  listing_id: ID
  short_code: string
  model_code: string
  asset_id: ID
  asset_name: string
  seller: SupplierBrief
  source_tag: SourceTag
  /** 开放挂牌当前价 */
  price: Prices4
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  /** 综合（3 × 输入 + 输出）相对官方参考价的比例；参考价为 0 时 null */
  ref_discount_ppm: Ppm | null
  /** 同模型在售挂牌的最低输入价 */
  market_min_in_micros_per_m: MicroPerMTok | null
  rpm_limit: number
  tpm_limit: number
  /** 近 30 天成交额（按开放挂牌价，买家支付） */
  gross_30d_micros: Micro
  requests_30d: number
  success_rate_30d_ppm: Ppm | null
  /** 计量偏差比例（计量一致率 = 1 − 它） */
  meter_dev_ratio_30d_ppm: Ppm | null
  sample_n_30d: number
  disputes_30d: number
  disputes_upheld_30d: number
  last_verified_at: ISOTime | null
  /** 有已验证的对公收款账户（没有则提交审批会被拒） */
  has_payout_account: boolean
  /** 已挂在生效中的采购单上（不能再发起） */
  live_po_id: ID | null
}

export interface CandidateQuery extends PageQuery {
  model_code?: string
  /** 资产名、卖家昵称、挂牌短码模糊匹配 */
  q?: string
  /** suggest：建议采购（未挂采购单在前 → 卖家等级 → 近 30 天成交 → 价格相对参考价） */
  sort?: 'gross' | 'price' | 'success' | 'suggest'
}

export function listProcurementCandidates(q: CandidateQuery = {}, opts?: RequestOptions) {
  return http.get<Page<ProcurementCandidate>>('/admin/procurement/candidates', { ...opts, query: { ...q } })
}

/* ---------------- 待办计数 ---------------- */

/** 采购单复核 / 审批、付款登记复核、追加预付审批、售价复核在单管理员模式下发起即生效，不再计数 */
export interface ProcurementTodo {
  payments_due: number
  low_balance: number
  invariant_failed: number
}

export function getProcurementTodo(opts?: RequestOptions) {
  return http.get<ProcurementTodo>('/admin/procurement/todo', opts)
}

/* ---------------- 采购单 ---------------- */

export interface POSummary {
  id: ID
  po_no: string
  supplier: SupplierBrief
  supplier_type: SupplierType
  status: POStatus
  payment_terms: POPaymentTerms
  prepay_total_micros: Micro
  prepay_paid_micros: Micro
  prepay_balance_micros: Micro
  consumed_micros: Micro
  payable_balance_micros: Micro
  valid_from: ISOTime
  valid_to: ISOTime
  models: string[]
  needs_super: boolean
  /** 财务已复核（needs_super 时等超管审批） */
  reviewed: boolean
  low_balance: boolean
  invariant_failed: boolean
  created_at: ISOTime
  updated_at: ISOTime
}

export interface ApprovalDecision {
  approve: boolean
  note: string
}

export interface POListQuery extends PageQuery {
  for_me?: 1
  status?: POStatus
  supplier_id?: ID
  /** 采购单号模糊匹配 */
  q?: string
  /** review 待财务复核 / approve 待超管审批 / payment 有待付款或待复核的付款 */
  todo?: 'review' | 'approve' | 'decide' | 'payment'
}

export function listPurchaseOrders(q: POListQuery = {}, opts?: RequestOptions) {
  return http.get<Page<POSummary>>('/admin/purchase-orders', { ...opts, query: { ...q } })
}

export interface POItem {
  id: ID
  asset_id: ID
  asset_name: string
  model_code: string
  source_listing_id: ID
  source_short_code: string
  /** 采购价 */
  cost: Prices4
  /** 售价：挂牌已建时为挂牌当前生效价，否则为上线售价 */
  sale?: Prices4
  /** 供应商开放挂牌当前价 */
  open_price?: Prices4
  sale_floor_override?: boolean
  reserved_rpm: number
  reserved_tpm: number
  exclusive: boolean
  platform_listing_id?: ID
  platform_short_code?: string
  platform_listing_status?: string
  /** 有待复核的售价调整 */
  pending_sale_price_id?: ID
  scheduled_sale_effective_from?: ISOTime
  scheduled_sale?: Prices4
}

export interface POPayment {
  id: ID
  purchase_order_id: ID
  po_no?: string
  batch_no: number
  kind: POPaymentKind
  amount_micros: Micro
  status: POPaymentStatus
  due_at: ISOTime | null
  bank_ref: string | null
  voucher_key?: string | null
  paid_on: string | null
  note: string | null
  fail_reason?: string | null
  /** 追加预付 */
  top_up: boolean
  /** 追加预付待审批 */
  top_up_pending: boolean
  top_up_super?: boolean
  top_up_related?: boolean
  prepay_total_micros?: Micro
  requested_by?: ID | null
  requested_by_name?: string | null
  approved_by_name?: string | null
  registered_by_name?: string | null
  reviewed_by_name?: string | null
  approved_by?: ID | null
  registered_by?: ID | null
  registered_at?: ISOTime | null
  reviewed_by?: ID | null
  reviewed_at?: ISOTime | null
  created_at: ISOTime
  /** 退还未用预付的到账期限（生成后下一分钟内补上，过期仍未到账转追偿） */
  deadline_at?: ISOTime | null
  /** 逾期后转成的追偿扣款单（rule = refund_overdue） */
  overdue_deduction_id?: ID | null
}

export interface POEvent {
  from_status: POStatus | null
  to_status: POStatus | null
  action: string
  actor_type: string
  actor_id?: ID
  actor_name?: string | null
  note: string | null
  created_at: ISOTime
}

export interface PODaily {
  day: string
  /** 从预付抵扣 */
  consumed_micros: Micro
  /** 记应付（后付、超额、穿透） */
  payable_micros: Micro
  records: number
}

export interface PayoutSnapshot {
  payout_account_id?: ID
  holder_name?: string
  bank_name?: string
  account_no_tail?: string
}

/**
 * 数据条款（data_terms，后端只要求是 ≤4KB 的 JSON 对象）。管理端约定以下键，卖家中心按同样的键展示：
 * retention 留存方式（none 不留存 / temporary 临时留存 / stored 长期留存）、retention_days 留存天数、
 * training 是否用于训练、region 存储地域（domestic 境内 / overseas 境外）、note 补充说明。
 */
export interface PODataTerms {
  retention?: 'none' | 'temporary' | 'stored'
  retention_days?: number | null
  training?: boolean
  region?: 'domestic' | 'overseas'
  note?: string
}

export interface PODetail {
  id: ID
  po_no: string
  supplier: SupplierBrief
  source: POSource
  supplier_type: SupplierType
  status: POStatus
  payment_terms: POPaymentTerms
  prepay_total_micros: Micro
  tranche_amount_micros: Micro | null
  tranche_trigger_ppm: Ppm
  low_balance_alert_micros: Micro
  valid_from: ISOTime
  valid_to: ISOTime
  unused_policy: POUnusedPolicy
  extend_days: number
  extended_at: ISOTime | null
  overage_allowed: boolean
  quality_terms: string
  data_terms: PODataTerms | null
  remark?: string | null
  payout_account: PayoutSnapshot | null
  agreement: { id: ID; version: string } | null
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
  /** 按当前余额可用天数（预付）；没有消耗为 null */
  days_left: number | null
  sale_gross_micros?: Micro
  cost_total_micros?: Micro
  gross_margin_micros?: Micro
  created_by?: ID
  /** 系统起草（入驻通过自动生成），created_by 为空 */
  system_drafted?: boolean
  created_by_name?: string | null
  reviewed_by_name?: string | null
  approved_by_name?: string | null
  submitted_at?: ISOTime | null
  needs_super?: boolean
  reviewed_by?: ID | null
  reviewed_at?: ISOTime | null
  approved_by?: ID | null
  approved_at?: ISOTime | null
  return_reason?: string | null
  low_balance_alerted_at?: ISOTime | null
  invariant_failed_at?: ISOTime | null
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
  /** 近 30 天逐日履约（有记录的日子） */
  daily: PODaily[]
}

export interface POItemInput {
  source_listing_id: ID
  cost_in_micros_per_m: MicroPerMTok
  cost_out_micros_per_m: MicroPerMTok
  /** 缺省等于采购输入价 */
  cost_cache_read_micros_per_m?: MicroPerMTok | null
  cost_cache_write_micros_per_m?: MicroPerMTok | null
  sale_in_micros_per_m: MicroPerMTok
  sale_out_micros_per_m: MicroPerMTok
  sale_cache_read_micros_per_m?: MicroPerMTok | null
  sale_cache_write_micros_per_m?: MicroPerMTok | null
  /** 豁免「非独家售价不低于供应商开放挂牌价」（需超管审批） */
  sale_floor_override: boolean
  reserved_rpm: number
  reserved_tpm: number
  exclusive: boolean
}

export interface POInput {
  supplier_id: ID
  supplier_type?: SupplierType
  payment_terms?: POPaymentTerms
  /** 后付月结填 0 */
  prepay_total_micros: Micro
  tranche_amount_micros?: Micro | null
  /** 下一批触发线，默认 800,000（80%） */
  tranche_trigger_ppm?: Ppm | null
  low_balance_alert_micros: Micro
  valid_from: ISOTime
  valid_to: ISOTime
  unused_policy?: POUnusedPolicy
  /** 顺延天数 1～365，默认 30 */
  extend_days?: number | null
  overage_allowed: boolean
  quality_terms: string
  data_terms: PODataTerms
  remark: string
  items: POItemInput[]
}

export function getPurchaseOrder(id: ID, opts?: RequestOptions) {
  return http.get<PODetail>(p`/admin/purchase-orders/${id}`, opts)
}
export function createPurchaseOrder(body: POInput, opts?: RequestOptions) {
  return http.post<PODetail>('/admin/purchase-orders', body, opts)
}
export function updatePurchaseOrder(id: ID, body: POInput, opts?: RequestOptions) {
  return http.put<PODetail>(p`/admin/purchase-orders/${id}`, body, opts)
}
/** 只删从未提交过的草稿 */
export function deletePurchaseOrder(id: ID, opts?: RequestOptions) {
  return http.del<{ id: ID; deleted: boolean }>(p`/admin/purchase-orders/${id}`, opts)
}
export function submitPurchaseOrder(id: ID, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/submit`, {}, opts)
}
export function reviewPurchaseOrder(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<PODetail2>(p`/admin/purchase-orders/${id}/review`, body, opts)
}
export function approvePurchaseOrder(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<PODetail2>(p`/admin/purchase-orders/${id}/approve`, body, opts)
}
export function cancelPurchaseOrder(id: ID, body: { reason: string }, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/cancel`, body, opts)
}
export function terminatePurchaseOrder(id: ID, body: { reason: string }, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/terminate`, body, opts)
}
export function setPurchaseOrderOverage(id: ID, body: { allowed: boolean }, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/overage`, body, opts)
}
export function requestPrepayTopUp(id: ID, body: { amount_micros: Micro; reason: string }, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/top-ups`, body, opts)
}
export function createPayableSettlement(id: ID, body: { amount_micros: Micro; note: string }, opts?: RequestOptions) {
  return http.post<PODetail>(p`/admin/purchase-orders/${id}/payable-settlements`, body, opts)
}

export interface POLedgerRow {
  id: ID
  kind: POLedgerKind
  amount_micros: Micro
  payable_delta_micros: Micro
  balance_after_micros: Micro
  payable_after_micros: Micro
  ref_type: string | null
  ref_id: string | null
  records: number
  note: string | null
  created_at: ISOTime
}

export function listPurchaseOrderLedger(id: ID, q: PageQuery = {}, opts?: RequestOptions) {
  return http.get<Page<POLedgerRow>>(p`/admin/purchase-orders/${id}/ledger`, { ...opts, query: { ...q } })
}

/** 财务与超管按采购单核对用量成本、台账和订单余额。 */
export interface PurchaseCosts {
  records: number
  usage_cost_micros: Micro
  missing_cost_records: number
  service_fee_records: number
  prepaid_micros: Micro
  payable_micros: Micro
  overshoot_micros: Micro
  ledger_cost_micros: Micro
  ledger_prepay_balance_micros: Micro
  ledger_payable_balance_micros: Micro
  order_prepay_balance_micros: Micro
  order_payable_balance_micros: Micro
  focus?: {
    request_id: string
    request_time: ISOTime
    model_code: string
    gross_micros: Micro
    cost_micros: Micro | null
  }
}
export type PurchaseFocus = { usage_id: ID; request_time: ISOTime }

export function getPurchaseCosts(id: ID, focus?: PurchaseFocus, opts?: RequestOptions) {
  return http.get<PurchaseCosts>('/admin/overview/purchase-costs', { ...opts, query: { order_id: id, ...focus } })
}

/* ---------------- 自营售价 ---------------- */

export interface SalePriceRequest {
  id: ID
  purchase_order_id: ID
  po_no: string
  po_item_id: ID
  model_code: string
  prices: Prices4
  cost: Prices4
  floor_override: boolean
  reason: string
  status: ApprovalStatus
  requested_by: ID
  requested_by_name?: string | null
  reviewed_by_name?: string | null
  requested_at: ISOTime
  reviewed_by: ID | null
  reviewed_at: ISOTime | null
  review_note: string | null
  price_version_id: ID | null
  /** 系统按规则自动通过（reviewed_by 为空） */
  auto_rule: string | null
}

export interface SalePriceInput {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m?: MicroPerMTok | null
  price_cache_write_micros_per_m?: MicroPerMTok | null
  floor_override: boolean
  reason: string
  /** 不符合系统自动通过条件时，发起人已知悉原因、确认生效（否则 409 并返回原因） */
  confirm?: boolean
}

export function requestSalePrice(poId: ID, itemId: ID, body: SalePriceInput, opts?: RequestOptions) {
  return http.post<SalePriceRequest>(p`/admin/purchase-orders/${poId}/items/${itemId}/sale-price`, body, opts)
}
export function listSalePriceRequests(q: PageQuery & { status?: ApprovalStatus; po_id?: ID; for_me?: 1 } = {}, opts?: RequestOptions) {
  return http.get<Page<SalePriceRequest>>('/admin/procurement/sale-prices', { ...opts, query: { ...q } })
}

export function reviewSalePrice(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<SalePriceRequest>(p`/admin/procurement/sale-prices/${id}/review`, body, opts)
}
/* ---------------- 付款台账 ---------------- */

export interface POPaymentQuery extends PageQuery {
  todo?: 'payment' | 'topup'
  status?: POPaymentStatus
  kind?: POPaymentKind
  po_id?: ID
}

export function listPOPayments(q: POPaymentQuery = {}, opts?: RequestOptions) {
  return http.get<Page<POPayment>>('/admin/po-payments', { ...opts, query: { ...q } })
}
/** 登记付款 / 到账：bank_ref、paid_on 必填；单管理员模式下登记即生效 */
export function registerPOPayment(id: ID, body: { bank_ref: string; voucher_key: string; paid_on: string; note: string }, opts?: RequestOptions) {
  return http.post<POPayment>(p`/admin/po-payments/${id}/register`, body, opts)
}
export function reviewPOPayment(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<POPayment>(p`/admin/po-payments/${id}/review`, body, opts)
}
export function approvePOTopUp(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<POPayment>(p`/admin/po-payments/${id}/approve-top-up`, body, opts)
}
/** 登记失败（付错账户、退票），之后可重新登记 */
export function failPOPayment(id: ID, body: { reason: string }, opts?: RequestOptions) {
  return http.post<POPayment>(p`/admin/po-payments/${id}/fail`, body, opts)
}

/* ================================================================
 * 第二步
 * 字段以 server/internal/procurement 的 deduction.go、quality.go、recovery.go、deposit.go、statement.go、grade.go 为准；
 * 采购单扩展字段由 PODetail2 等类型提供，保留基础类型供原有调用方使用。
 *
 * 角色：
 * - 发起扣款 / 试算 / 撤回、等级复核：运营
 * - 扣款复核、申辩裁定、暂挂 / 保证金抵扣、追偿收款登记；对账单异议处理、登记发票、生成付款：财务（第二次起的对账单异议处理须超管）
 * - 超过审批线的扣款审批：超管
 * ================================================================ */

export type SupplierGradeCode = 'preferred' | 'normal' | 'watch' | 'suspended'
export interface SupplierGradeInfo {
  grade: SupplierGradeCode
  is_new: boolean
  changed_at: ISOTime | null
}

/** 结构化扣款规则（缺哪项后端补系统默认 po_quality_defaults） */
export interface POQualityRules {
  availability?: { target_ppm: Ppm; step_ppm: Ppm; deduct_ppm_per_step: Ppm; cap_ppm: Ppm }
  response?: {
    respond_hours: number
    plan_hours: number
    fix_hours: number
    respond_ppm: Ppm
    plan_ppm: Ppm
    fix_ppm: Ppm
    /** 计算基数：故障前多少天的采购成本 */
    window_days: number
  }
  substitution?: { clawback: true; penalty_ppm: Ppm }
}

export interface PODeposit {
  required_micros: Micro
  received_micros: Micro
  /** 抵扣追偿用掉的 */
  used_micros: Micro
  refunded_micros: Micro
  /** 平台手里还有的 */
  held_micros: Micro
  /** 要求了但没收齐（不能登记预付） */
  pending: boolean
}

export interface POQualitySummary {
  deduction_total_micros: Micro
  from_prepay_micros: Micro
  from_payable_micros: Micro
  to_receivable_micros: Micro
  /** 对账单负净额转成的追偿应收（不算扣款、不在上面三项里；作废重出撤回的不算） */
  stmt_recovery_micros: Micro
  /** 退还未用预付逾期转成的追偿应收（不算扣款、不在上面三项里） */
  refund_overdue_micros?: Micro
  /** 本单已逾期、未收回的追偿 */
  recovery_overdue_micros?: Micro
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

export interface POGradeInfo {
  supplier_grade: SupplierGradeInfo
  /** 预付上限等级系数（优选 2,000,000、正常 1,000,000、观察 500,000、暂停 0） */
  prepay_cap_factor_ppm: Ppm
}

export type POPriceMode = 'fixed' | 'ref_discount'

export interface POItem2 extends POItem {
  price_mode: POPriceMode
  discount_ppm: Ppm | null
  /** 参考价快照（ref_discount）；ref_locked_at 为空 = 草稿按当前参考价试算 */
  ref_snapshot: Prices4 | null
  ref_locked_at: ISOTime | null
}

export interface PODetail2 extends Omit<PODetail, 'items'> {
  quality_rules: POQualityRules
  deposit: PODeposit
  quality: POQualitySummary
  grade?: POGradeInfo
  terminate_suggested_at?: ISOTime | null
  terminate_suggest_reason?: string | null
  /** 下一批因等级系数暂不转待付款 */
  tranche_held_at?: ISOTime | null
  /** 供应商与发起运营人员（或其关联方）在同一关联账户组：非空即须超管审批，审批意见必填 */
  related_hit?: PORelatedHit | null
  /** 由供应商入驻申请生成的采购单（source = onboarded） */
  supplier_app?: { id: ID; app_no: string } | null
  /** 《平台采购协议》版本说明 */
  agreement_note?: string
  items: POItem2[]
}

export interface PORelatedHit {
  group_id: ID
  staff: { staff_id: ID; name: string; via: string[] }[]
  checked_at: ISOTime
  note: string
}

export interface POSummary2 extends POSummary {
  supplier_grade: SupplierGradeCode | ''
  terminate_suggested: boolean
  /** 系统起草（入驻通过自动生成） */
  system_drafted?: boolean
  deposit_pending: boolean
}

export interface ProcurementCandidate2 extends ProcurementCandidate {
  seller_grade: SupplierGradeInfo
  /** 「建议采购」的理由 */
  suggest_note?: string
}

export interface ProcurementTodo2 extends ProcurementTodo {
  /** 待复核的扣款单（多人模式人工发起，或系统转人工） */
  deductions_review: number
  deductions_appealed: number
  recovery_open: number
  statements_disputed: number
  /** 确认超过 30 天供应商仍没开票的对账单 */
  statements_to_invoice: number
  /** 登记发票后系统没建成付款批次的对账单 */
  statements_to_pay: number
  terminate_suggested: number
  /** 第三步：待初审的供应商申请、供应商上传待核对的发票 */
  supplier_apps_initial?: number
  supplier_invoices?: number
  /** 逾期超过 7 天、自动抵扣后仍未收回的追偿 */
  overdue_recovery?: number
}

export type POPaymentKind2 = POPaymentKind | 'deposit_in' | 'deposit_refund' | 'recovery'
export type POLedgerKind2 = POLedgerKind | 'deduct_prepay' | 'deduct_payable' | 'round_off' | 'stmt_recovery' | 'recovery_credit' | 'refund_overdue'

export interface POItemInput2 extends POItemInput {
  /** 缺省 fixed；ref_discount 时 cost_* 不用填（填了也忽略），按官方参考价 × discount_ppm，提交审批时锁定 */
  price_mode?: POPriceMode
  discount_ppm?: Ppm | null
}
export interface POInput2 extends Omit<POInput, 'items'> {
  quality_rules?: POQualityRules
  items: POItemInput2[]
}

export function getPurchaseOrder2(id: ID, opts?: RequestOptions) {
  return http.get<PODetail2>(p`/admin/purchase-orders/${id}`, opts)
}
export function createPurchaseOrder2(body: POInput2, opts?: RequestOptions) {
  return http.post<PODetail2>('/admin/purchase-orders', body, opts)
}
export function updatePurchaseOrder2(id: ID, body: POInput2, opts?: RequestOptions) {
  return http.put<PODetail2>(p`/admin/purchase-orders/${id}`, body, opts)
}
/** 提交（单管理员模式下提交即发给供应商）；命中关联或有售价下限豁免时 note 至少 5 个字（否则 400）；
 *  系统预检有黄 / 红项时 confirm=true（勾选「已知悉」）才能提交（否则 409，带原因清单） */
export function submitPurchaseOrder2(id: ID, body: { note?: string; confirm?: boolean } = {}, opts?: RequestOptions) {
  return http.post<PODetail2>(p`/admin/purchase-orders/${id}/submit`, body, opts)
}
/** 追加预付（单管理员模式下发起即转待付款）；命中关联时 reason 至少 5 个字 */
export function requestPrepayTopUp2(id: ID, body: { amount_micros: Micro; reason: string }, opts?: RequestOptions) {
  return http.post<PODetail2>(p`/admin/purchase-orders/${id}/top-ups`, body, opts)
}
export function listPurchaseOrders2(q: POListQuery = {}, opts?: RequestOptions) {
  return http.get<Page<POSummary2>>('/admin/purchase-orders', { ...opts, query: { ...q } })
}
export function listProcurementCandidates2(q: CandidateQuery = {}, opts?: RequestOptions) {
  return http.get<Page<ProcurementCandidate2>>('/admin/procurement/candidates', { ...opts, query: { ...q } })
}
export function getProcurementTodo2(opts?: RequestOptions) {
  return http.get<ProcurementTodo2>('/admin/procurement/todo', opts)
}

/* ---------------- 质量扣款与追偿 ---------------- */

/** statement：对账单负净额转追偿；refund_overdue：退还未用预付逾期转追偿。两者系统生成，不计入扣款合计、不能手工发起 */
export type PODeductionRule = 'availability' | 'response' | 'substitution' | 'other' | 'statement' | 'refund_overdue'
export type PODeductionStatus = 'pending_review' | 'pending_super' | 'notified' | 'appealed' | 'effective' | 'rejected' | 'withdrawn'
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

export interface DeductionInputs {
  /** availability 必填：认定时段实测可用率 */
  measured_availability_ppm?: Ppm
  /** response 必填：故障发生（通知供应商）时刻 */
  incident_at?: ISOTime
  responded_at?: ISOTime
  plan_at?: ISOTime
  fixed_at?: ISOTime
}

export interface DeductionInput {
  rule: PODeductionRule
  /** response 不填（按 incident_at 往前 window_days 天） */
  period_from?: ISOTime
  period_to?: ISOTime
  inputs: DeductionInputs
  /** 不能高于计算值；other 必填 */
  amount_micros?: Micro
  reason: string
  evidence: { text: string; files: string[] }
}

export interface DeductionCalc {
  rule: PODeductionRule
  period_from: ISOTime
  period_to: ISOTime
  base_cost_micros: Micro
  base_records: number
  ratio_ppm: Ppm
  calc_amount_micros: Micro
  inputs: DeductionInputs
  rule_params: unknown
  availability_steps?: number
  response_breached?: ('respond' | 'plan' | 'fix')[]
  explain: string
}

export interface RecoveryRow {
  kind: PORecoveryKind
  amount_micros: Micro
  ref_type: string | null
  ref_id: string | null
  note: string | null
  created_at: ISOTime
}

export interface PODeduction {
  id: ID
  deduction_no: string
  purchase_order_id: ID
  po_no: string
  supplier?: SupplierBrief
  rule: PODeductionRule
  status: PODeductionStatus
  /** 验真 / 抽检认定掉包时系统自动生成 */
  auto: boolean
  period_from: ISOTime
  period_to: ISOTime
  basis: DeductionCalc | null
  evidence: { text?: string; files?: string[]; [k: string]: unknown } | null
  calc_amount_micros: Micro
  amount_micros: Micro
  reason: string
  appeal_deadline: ISOTime | null
  appeal_reason: string | null
  appeal_files: string[] | null
  appealed_at: ISOTime | null
  decision_note: string | null
  decided_at: ISOTime | null
  effective_at: ISOTime | null
  /** 供应商主动确认 */
  accepted: boolean
  from_prepay_micros: Micro
  from_payable_micros: Micro
  to_receivable_micros: Micro
  /** 计入已收回的合计（含对账单作废重出时撤回的部分） */
  recovered_micros: Micro
  /** 对账单作废重出时撤回、不再追偿的部分（不是供应商付的钱） */
  withdrawn_micros: Micro
  outstanding_micros: Micro
  source_report_id?: string | null
  created_by?: ID | null
  created_by_name?: string | null
  reviewed_by_name?: string | null
  approved_by_name?: string | null
  decided_by_name?: string | null
  needs_super?: boolean
  reviewed_by?: ID | null
  reviewed_at?: ISOTime | null
  review_note?: string | null
  approved_by?: ID | null
  approved_at?: ISOTime | null
  decided_by?: ID | null
  /** 详情：追偿台账 */
  recovery?: RecoveryRow[]
  /** rule = statement时转成这笔追偿的采购对账单 */
  statement_id: ID | null
  statement_no: string | null
  /** rule = refund_overdue时逾期转成这笔追偿的退还批次 */
  refund_payment_id?: ID | null
  /** 追偿付款期限（生效后下一分钟内补上） */
  pay_due_at?: ISOTime | null
  /** 已逾期：之后自动抵扣（暂挂的开放市场收入 → 已结束采购单的保证金），未收回前供应商不能发起结算申请、不能转入余额 */
  overdue_at?: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
}

export interface DeductionQuery extends PageQuery {
  for_me?: 1
  status?: PODeductionStatus
  po_id?: ID
  supplier_id?: ID
  todo?: 'review' | 'approve' | 'decide' | 'appealed' | 'recovery' | 'overdue'
}

/* ---------------- 可用率核算 ---------------- */

export interface PlatformFault {
  kind: string
  label: string
  from: ISOTime
  to: ISOTime
  count: number
}

export interface AvailabilityMeasure {
  period_from: ISOTime
  period_to: ISOTime
  listings: ID[]
  target_ppm: Ppm
  slot_minutes: number
  total_slots: number
  excluded_slots: number
  expected_slots: number
  observed_slots: number
  min_sample_ppm: Ppm
  sample_ok: boolean
  measured_ppm: Ppm | null
  probe_calls: number
  probe_success: number
  gateway_success: number
  gateway_upstream_failed: number
  gateway_buyer_side_skipped: number
  platform_faults: PlatformFault[]
  explain: string
}

export interface AvailabilityPreview {
  measure: AvailabilityMeasure
  /** 低于目标且样本够时按合同公式的试算 */
  calc: DeductionCalc | null
  note: string
  evidence_text: string
}

export function previewAvailability(poId: ID, q: { period_from: ISOTime; period_to: ISOTime }, opts?: RequestOptions) {
  return http.get<AvailabilityPreview>(p`/admin/purchase-orders/${poId}/availability`, { ...opts, query: { ...q } })
}

export interface AvailabilityCheck {
  period_from: ISOTime
  period_to: ISOTime
  outcome: 'ok' | 'drafted' | 'few_samples' | 'no_listing' | 'no_cost' | 'switch_off' | 'covered'
  measured_ppm: Ppm | null
  target_ppm: Ppm
  observed_slots: number
  expected_slots: number
  excluded_slots: number
  deduction_id: ID | null
  created_at: ISOTime
}

export function listAvailabilityChecks(poId: ID, opts?: RequestOptions) {
  return http.get<{ items: AvailabilityCheck[] }>(p`/admin/purchase-orders/${poId}/availability-checks`, opts)
}

/* ---------------- 系统预检与核对清单 ---------------- */

export interface CheckItem {
  key: string
  label: string
  status: 'pass' | 'warn' | 'fail' | 'info'
  detail: string
  source: string
}

export interface Checklist {
  items: CheckItem[]
  all_pass: boolean
  /** 全绿时预填的意见 */
  suggest_note: string
  checked_at: ISOTime
}

/** 采购单审批页的系统预检（按当前员工判断回避与职责分离） */
export function getPOPrecheck(poId: ID, opts?: RequestOptions) {
  return http.get<Checklist>(p`/admin/purchase-orders/${poId}/precheck`, opts)
}

export function previewDeduction(poId: ID, body: DeductionInput, opts?: RequestOptions) {
  return http.post<DeductionCalc>(p`/admin/purchase-orders/${poId}/deductions/preview`, body, opts)
}
export function createDeduction(poId: ID, body: DeductionInput, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/purchase-orders/${poId}/deductions`, body, opts)
}
export function listDeductions(q: DeductionQuery = {}, opts?: RequestOptions) {
  return http.get<Page<PODeduction>>('/admin/po-deductions', { ...opts, query: { ...q } })
}
export function getDeduction(id: ID, opts?: RequestOptions) {
  return http.get<PODeduction>(p`/admin/po-deductions/${id}`, opts)
}
/** 财务复核（驳回 note 必填）：多人模式下超审批线须再经超管审批，其余通过即通知供应商 */
export function reviewDeduction(id: ID, body: { approve: boolean; note: string }, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/review`, body, opts)
}
export function approveDeduction(id: ID, body: ApprovalDecision, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/approve`, body, opts)
}
/** 申辩裁定（裁定人 ≠ 发起人）：uphold 维持 / amend 改金额（小于原金额） / withdraw 撤销；uphold、amend 即生效 */
export function decideDeduction(id: ID, body: { decision: 'uphold' | 'amend' | 'withdraw'; amount_micros?: Micro; note: string }, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/decide`, body, opts)
}
/** 撤回（运营；未生效的才能撤） */
export function withdrawDeduction(id: ID, body: { reason: string }, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/withdraw`, body, opts)
}
/** 以暂挂的开放市场收入（hold）或履约保证金（deposit）抵扣追偿应收；amount 缺省 = 能抵的最大额 */
export function offsetDeduction(id: ID, body: { source: 'hold' | 'deposit'; amount_micros?: Micro; note?: string }, opts?: RequestOptions) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/offset`, body, opts)
}
/** 追偿收款登记（生成 recovery 付款批次并登记；超 5 万元进待复核，复核走付款登记复核） */
export function registerDeductionReceipt(
  id: ID,
  body: { amount_micros: Micro; bank_ref: string; paid_on: string; voucher_key?: string; note?: string },
  opts?: RequestOptions,
) {
  return http.post<PODeduction>(p`/admin/po-deductions/${id}/receipts`, body, opts)
}

export interface RecoverySummary {
  supplier_id: ID
  /** 未结追偿应收 */
  outstanding_micros: Micro
  /** 带 po_recovery 暂挂的开放市场明细合计 */
  held_micros: Micro
  /** 其中已过账、可直接抵扣的 */
  held_posted_micros: Micro
  /** 各采购单收取、尚未抵扣或退还的保证金 */
  deposit_held_micros: Micro
  /** 卖家保证金科目余额（与开放市场共用） */
  seller_deposit_micros: Micro
}
export function getRecoverySummary(supplierId: ID, opts?: RequestOptions) {
  return http.get<RecoverySummary>('/admin/procurement/recovery', { ...opts, query: { supplier_id: supplierId } })
}

/* ---------------- 采购对账单与发票 ---------------- */

export type POStatementStatus = 'pending_confirm' | 'confirmed' | 'disputed' | 'invoiced' | 'paid' | 'voided'

export interface POStatement {
  id: ID
  statement_no: string
  purchase_order_id: ID
  po_no: string
  supplier?: SupplierBrief
  /** YYYY-MM（北京时间） */
  period: string
  period_start: string
  period_end: string
  records: number
  /** 期初应付：对账单起算时已有的应付（打开「允许超额」或第二步上线时），只在第一张上 */
  opening_micros: Micro
  cost_micros: Micro
  deductions_micros: Micro
  offsets_micros: Micro
  other_micros: Micro
  carry_in_micros: Micro
  net_payable_micros: Micro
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
  invoice_tax_rate_ppm: Ppm | null
  invoice_date: string | null
  invoice_file_key?: string | null
  payment_id: ID | null
  paid_at: ISOTime | null
  replaced_by: ID | null
  created_at: ISOTime
  updated_at: ISOTime
  /** 供应商最近一次上传的发票 */
  supplier_invoice?: POStmtInvoiceBrief | null
  /** 登记时的发票代码、税额与查验结论（旧记录为空） */
  invoice_code?: string | null
  invoice_tax_micros?: Micro | null
  invoice_verify_status?: POInvoiceVerify | null
  invoice_verify_note?: string | null
  invoice_manual_reason?: string | null
  /** （管理端）：该供应商逾期未付的平台采购款合计；不跨单自动抵账，只提示财务 */
  supplier_overdue_micros?: Micro
}

export type POInvoiceStatus = 'pending' | 'accepted' | 'rejected' | 'withdrawn'
/** 查验状态（加 invalid：作废 / 红冲 / 查无此票） */
export type POInvoiceVerify = 'pending' | 'matched' | 'mismatched' | 'failed' | 'invalid' | 'unchecked'

/** 一次发票查验记录（server/internal/procurement/invoice_check.go） */
export interface InvoiceCheck {
  id: ID
  target: 'supplier_upload' | 'admin_register'
  target_id: ID
  /** 渠道：fake（开发假实现）/ chinatax / vendor / unconfigured */
  provider: string
  outcome: 'matched' | 'mismatched' | 'void' | 'red' | 'not_found' | 'unavailable'
  outcome_text: string
  /** 不一致项、无效或不可用原因、没比的项 */
  reasons: string[]
  query: { invoice_code: string; invoice_number: string; invoice_date: string; amount_micros: Micro; tax_micros: Micro; total_micros: Micro; check_code: string }
  result: Record<string, unknown>
  actor: ID | null
  created_at: ISOTime
}
export interface POStmtInvoiceBrief {
  id: ID
  status: POInvoiceStatus
  verify_status: POInvoiceVerify
  created_at: ISOTime
}

/** 供应商自助上传的采购发票（server/internal/procurement/supplier_invoice.go） */
export interface POSupplierInvoice {
  id: ID
  statement_id: ID
  statement_no: string
  purchase_order_id: ID
  po_no: string
  supplier?: SupplierBrief
  /** 数电票没有代码，为空串 */
  invoice_code: string
  invoice_number: string
  /** 金额（不含税） */
  amount_micros: Micro
  tax_micros: Micro
  total_micros: Micro
  /** 税额 ÷ 金额，取到 0.1% */
  tax_rate_ppm: Ppm
  invoice_date: string
  file_name: string
  file_url: string
  file_key?: string
  status: POInvoiceStatus
  /** 查验状态：提交后自动查；服务不可用为 failed，财务人工查验并写原因后可确认 */
  verify_status: POInvoiceVerify
  verify_note: string | null
  manual_checked: boolean
  /** 人工查验的原因 */
  manual_reason: string | null
  has_check_code: boolean
  /** 最近一次查验（管理端） */
  last_check?: InvoiceCheck
  reviewed_by?: ID | null
  reviewed_at: ISOTime | null
  review_note: string | null
  statement_net_payable_micros: Micro
  /** 与供应商档案税率算出的税额差超过 1 元时的提示（不拦） */
  tax_warning?: string
  created_at: ISOTime
  /** 系统自动确认 / 驳回用的规则；为空 = 财务人工核对 */
  auto_rule?: string | null
  auto_rule_label?: string
  /** 被系统自动驳回后供应商申请了人工查验（回到待核对） */
  recheck_requested_at?: ISOTime | null
  recheck_reason?: string | null
  /** 供应商端：被系统自动驳回、可以申请人工查验 */
  can_recheck?: boolean
}

export function listPOSupplierInvoices(q: { status?: POInvoiceStatus; statement_id?: ID; po_id?: ID } = {}, opts?: RequestOptions) {
  return http.get<{ items: POSupplierInvoice[] }>('/admin/po-supplier-invoices', { ...opts, query: { ...q } })
}
/** 财务核对：确认 = 视同专票登记（对账单进入「已登记发票」）；只有查验一致可直接确认，查验失败 / 待查验 / 需人工核对时须 manual_checked + manual_reason（5～200 字）；
 * 查验不符、发票无效的不能确认；驳回 note 5～500 字 */
export function reviewPOSupplierInvoice(id: ID, body: { approve: boolean; note?: string; manual_checked?: boolean; manual_reason?: string }, opts?: RequestOptions) {
  // 确认时系统在同一事务生成的应付结清批次（「去登记付款」直达）
  return http.post<POSupplierInvoice & { payment_id?: ID }>(p`/admin/po-supplier-invoices/${id}/review`, body, opts)
}
/** 对待查验、查验失败的上传重新查验 */
export function reverifyPOSupplierInvoice(id: ID, opts?: RequestOptions) {
  return http.post<POSupplierInvoice>(p`/admin/po-supplier-invoices/${id}/reverify`, {}, opts)
}
/** 一张对账单的全部查验记录（新的在前，最多 50 条） */
export function listPOStatementChecks(id: ID, opts?: RequestOptions) {
  return http.get<{ items: InvoiceCheck[] }>(p`/admin/po-statements/${id}/invoice-checks`, opts)
}

export interface StatementQuery extends PageQuery {
  status?: POStatementStatus
  po_id?: ID
  supplier_id?: ID
  /** YYYY-MM */
  period?: string
}

export function listPOStatements(q: StatementQuery = {}, opts?: RequestOptions) {
  return http.get<Page<POStatement>>('/admin/po-statements', { ...opts, query: { ...q } })
}
export function getPOStatement(id: ID, opts?: RequestOptions) {
  return http.get<POStatement>(p`/admin/po-statements/${id}`, opts)
}
/** 异议处理：reissue 原单作废、按台账重出（返回原单，replaced_by 指向新单）；maintain 维持原单、回到待确认、确认期重新起算 */
export function resolvePOStatement(id: ID, body: { action: 'reissue' | 'maintain'; note: string }, opts?: RequestOptions) {
  return http.post<POStatement>(p`/admin/po-statements/${id}/resolve`, body, opts)
}
/** 登记发票（confirmed → invoiced）；金额须等于应付净额；登记前自动查验（不符、无效 409；服务不可用 400，须 manual_checked + manual_reason） */
export function invoicePOStatement(
  id: ID,
  body: {
    invoice_no: string
    amount_micros: Micro
    tax_rate_ppm: Ppm
    invoice_date: string
    file_key: string
    /** 查验用（选填）。税额不填按价税合计 × 税率 ÷ (1 + 税率) 算 */
    invoice_code?: string
    check_code?: string
    tax_micros?: Micro
    /** 查验服务不可用时：已人工查验 + 原因（5～200 字） */
    manual_checked?: boolean
    manual_reason?: string
  },
  opts?: RequestOptions,
) {
  return http.post<POStatement>(p`/admin/po-statements/${id}/invoice`, body, opts)
}
/** 生成应付结清批次（之后在付款台账登记付款，生效即 paid） */
export function payPOStatement(id: ID, opts?: RequestOptions) {
  return http.post<POStatement>(p`/admin/po-statements/${id}/pay`, {}, opts)
}
