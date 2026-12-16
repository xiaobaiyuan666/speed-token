/**
 * 结算申请审核：结算申请、对账单、结算流水、转入复核、收款账户核验。
 * 字段以后端 server/internal/settlement（requests.go、dto.go、payout.go、approvals.go）与 wallet/module.go（转入）为准。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery, Ppm } from '../types'
import type { Conforms, ConformsUnion, Expect } from '../conform'
import type * as E from '../generated/enums'
import type * as G from '../generated/settlement'

export type AdminSettlementStatus = 'invoice_pending' | 'reviewing' | 'approved' | 'done' | 'rejected' | 'failed' | 'canceled'
export type AdminStatementStatus = 'pending_confirm' | 'confirmed' | 'disputed' | 'locked' | 'paid' | 'voided'
export type AdminPayoutStatus = 'pending' | 'verified' | 'failed' | 'disabled'
export type KycTypeCode = 'none' | 'individual' | 'enterprise'
export type ApprovalStatus = 'pending' | 'approved' | 'rejected'

/** 暂挂标记（enum.HoldFlagByName） */
export type HoldFlag = 'dispute' | 'related_party' | 'concentration' | 'overdraft' | 'investigation' | 'mismatch' | 'orphan' | 'chargeback'
export type EntryType = 'deal' | 'probe' | 'reversal' | 'rebate' | 'compensation' | 'adjustment'
export type EntryStatus = 'booked' | 'reconciled' | 'released' | 'reversed'
export type ReversalReason = 'related_party' | 'self_purchase' | 'finance_void' | 'dispute' | 'chargeback' | 'overdraft_unpaid' | 'investigation' | 'other'

export interface RequestStatement {
  id: ID
  statement_no: string
  period: string
  payable_micros: Micro
}

export interface RequestInvoice {
  id: ID
  invoice_no: string | null
  amount_micros: Micro
  file_key: string
  /** 全部发票文件（1–3 个，第一个同 file_key） */
  file_keys: string[]
  invoice_date: string | null
  /** 税额（必填，旧发票可能为 null） */
  tax_micros: Micro | null
  verified_at: ISOTime | null
  state: 'pending' | 'verified' | 'returned'
  return_reason: string | null
  created_at: ISOTime
  /** 系统查验结论；没查为 null */
  verify_outcome: 'matched' | 'mismatched' | 'void' | 'red' | 'not_found' | 'unavailable' | 'unchecked' | null
  verify_outcome_text: string | null
  verify_note: string | null
  verify_provider: string | null
  checked_at: ISOTime | null
  auto_rule: string | null
  manual_checked: boolean
  manual_check_note: string | null
  recheck_requested_at: ISOTime | null
  recheck_reason: string | null
  /** 查验记录（新的在前） */
  checks?: InvoiceCheckRecord[]
}

/** 一次结算发票查验 */
export interface InvoiceCheckRecord {
  id: ID
  provider: string
  outcome: string
  outcome_text: string
  reasons: string[]
  actor: ID | null
  created_at: ISOTime
}

export interface PayoutSnapshot {
  payout_account_id?: ID
  holder_name?: string
  bank_name?: string
  account_kind?: 'corporate' | 'personal'
  account_no_tail?: string
}

export interface AdminSettlementRequest {
  id: ID
  request_no: string
  seller_id: ID
  statements: RequestStatement[] | null
  amount_micros: Micro
  payout_account: PayoutSnapshot
  voucher_type: 'enterprise_invoice' | 'individual' | null
  invoice: RequestInvoice | null
  /** none 未上传 / pending 待核验 / verified 已核验 / returned 已退回 */
  invoice_state: 'none' | 'pending' | 'verified' | 'returned'
  status: AdminSettlementStatus
  /** 大额：需要第二名财务或超管复核 */
  needs_second_review: boolean
  /** 首审已通过、待复核 */
  awaiting_second_review: boolean
  reviewer_id: ID | null
  second_reviewer_id: ID | null
  /** 后台账号显示名 */
  reviewer_name?: string
  second_reviewer_name?: string
  review_note: string | null
  reject_reason: string | null
  fail_reason: string | null
  invoice_return_reason: string | null
  voucher_key: string | null
  /** 回单是上传的文件时的管理端预览地址；登记的是回单编号时为 null */
  voucher_url: string | null
  bank_serial: string | null
  paid_on: string | null
  paid_at: ISOTime | null
  reviewed_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
  seller_name?: string
  seller_kyc_type?: KycTypeCode
  /** 系统初审（「系统初审」标签）；没初审的原因或付款前新出现风险退回人工的原因 */
  auto_rule: string | null
  auto_rule_label: string | null
  auto_review_note: string | null
  invoice_deadline: ISOTime | null
  returned_invoice: RequestInvoice | null
  /** 提交与审核时再查一次的三项 */
  risk_checks?: { open_disputes: number; debt_micros: Micro; investigation: boolean; /** 平台采购逾期未付的款项 */ po_overdue_micros: Micro }
}

export interface ConcentrationReview {
  id: ID
  statement_id: ID
  conclusion: string
  basis: string
  whitelist_buyer_id: ID | null
  status: ApprovalStatus
  applicant_id: ID
  reviewer_id: ID | null
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
}

/** 锁定时的检查结论（statements.lock_check，原样 JSON） */
export interface LockCheck {
  checked_at?: ISOTime
  related_party?: { hit_entries?: number; hit_buyers?: unknown; buyers_checked?: number }
  concentration?: {
    reviewed?: boolean
    max_buyer_ppm?: Ppm
    top3_ppm?: Ppm
    threshold_ppm?: Ppm
    top3_threshold_ppm?: Ppm
    min_amount_micros?: Micro
    max_buyer_id?: ID
  }
  open_disputes?: number
  /** 锁定被拦时后端也写 lock_check（状态不变）：blocked = true，blocked_reason 为中文原因 */
  blocked?: boolean
  blocked_reason?: string
  held_entries?: number
  /** 系统自动锁定检查（auto = true；auto_soft_block = 前欠款等拦下的旧记录；new_seller_audits = 新卖家免审待抽查，系统每小时重试） */
  auto?: boolean
  auto_soft_block?: boolean
  new_seller_audits?: number
  [k: string]: unknown
}

export interface AdminStatement {
  id: ID
  statement_no: string
  seller_id: ID
  period: string
  period_start: string
  period_end: string
  status: AdminStatementStatus
  paid_via: 'settlement' | 'transfer' | null
  gross_total_micros: Micro
  platform_fee_total_micros: Micro
  probe_total_micros: Micro
  reversal_total_micros: Micro
  adjustment_total_micros: Micro
  reversal_external_total_micros: Micro
  transferred_amount_micros: Micro
  debt_offset_micros: Micro
  carry_in_micros: Micro
  subtotal_micros: Micro
  payable_amount_micros: Micro
  rounding_carry_micros: Micro
  deficit_to_debt_micros: Micro
  entry_count: number
  seller_dispute_note: string | null
  /** 卖家提异议的附件（文件 key） */
  seller_dispute_attachments: string[]
  finance_note: string | null
  confirmed_at: ISOTime | null
  locked_at: ISOTime | null
  locked_by: ID | null
  /** 系统自动锁定（locked_by 为空） */
  auto_locked: boolean
  lock_check: LockCheck | null
  concentration_reviewed: boolean
  /** 系统按《卖家服务协议》视为确认的时间 */
  deemed_confirmed_at: ISOTime | null
  /** 待确认、视为确认对这个卖家生效时，到这个时间还没确认就视为确认 */
  deemed_deadline: ISOTime | null
  /** 视为确认后还能提异议的截止时间 */
  late_dispute_until: ISOTime | null
  can_late_dispute: boolean
  late_dispute: StatementLateDispute | null
  /** 集中度命中由系统引用人工放行结论自动放行的时间 */
  concentration_auto_at: ISOTime | null
  settlement_request_id: ID | null
  can_request: boolean
  can_transfer: boolean
  replaced_by: ID | null
  regenerate_reason: string | null
  created_at: ISOTime
  updated_at: ISOTime
  seller_name?: string
  held_entries?: number
  pending_concentration_review?: ConcentrationReview
}

export interface SettlementEntry {
  id: ID
  type: EntryType
  status: EntryStatus
  hold_flags: HoldFlag[]
  seller_id: ID
  /** 卖家是否自营（自营挂牌的赠送支付是正常的，不标红） */
  seller_self_operated?: boolean
  /** 卖家名称（企业名称 / 脱敏姓名 / 展示名 / 脱敏手机号；只在管理端明细列表） */
  seller_name?: string
  buyer_id?: ID
  request_id: string | null
  usage_record_id: ID | null
  listing_id: ID | null
  listing_short_code?: string
  model_code: string | null
  gross_amount_micros: Micro
  platform_fee_micros: Micro
  seller_income_micros: Micro
  fee_rate_ppm: Ppm | null
  paid_by_cash_refundable_micros?: Micro
  paid_by_cash_transferred_micros?: Micro
  paid_by_gift_micros?: Micro
  reverses_entry_id: ID | null
  reversal_seq: number | null
  reversal_reason: ReversalReason | null
  statement_id: ID | null
  statement_no: string | null
  release_at: ISOTime | null
  released_at: ISOTime | null
  settle_at: ISOTime | null
  posted: boolean
  /** 待超管复核的操作 */
  pending_action?: 'hold' | 'release_hold' | 'void'
  created_at: ISOTime
}

export interface EntryAction {
  id: ID
  entry_id: ID
  action: 'hold' | 'release_hold' | 'void'
  flag: HoldFlag | null
  reason: string
  status: ApprovalStatus
  applicant_id: ID
  reviewer_id: ID | null
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
}

export interface AdminIncomeTransfer {
  id: ID
  transfer_no: string
  user_id: ID
  mode: 'anytime' | 'statement'
  statement_id: ID | null
  amount_micros: Micro
  status: 'done' | 'pending_review' | 'rejected'
  available_before_micros: Micro | null
  cash_after_micros: Micro | null
  /** 命中集中度检查的原因 */
  review_reason: string | null
  reject_reason: string | null
  created_at: ISOTime
  completed_at: ISOTime | null
}

export interface AdminPayoutAccount {
  id: ID
  user_id: ID
  holder_name: string
  bank_name: string
  account_kind: 'corporate' | 'personal'
  account_no_tail: string
  status: AdminPayoutStatus
  is_default: boolean
  verified_at: ISOTime | null
  verify_method: 'voucher' | 'phone' | 'first_payment' | 'manual' | 'channel' | 'kyc_name_match' | null
  verify_note: string | null
  changed_at: ISOTime
  cooldown_until: ISOTime
  in_cooldown: boolean
  usable: boolean
  created_at: ISOTime
  subject_name?: string
  kyc_type?: KycTypeCode
  /** 户名与实名主体一致 */
  name_matches?: boolean
  /** 账户核验渠道结论（matched / mismatched / bounced / unavailable）；没核验为 null */
  channel_outcome: 'matched' | 'mismatched' | 'bounced' | 'unavailable' | null
  channel_source: 'fake' | 'unconfigured' | 'provider' | null
  channel_note: string | null
  channel_checked_at: ISOTime | null
}

export interface GenerateResult {
  period: string
  sellers: number
  created: ID[]
  created_count: number
  skipped: number
  failures: number
  payable_total_micros: Micro
  held_entries: number
}

export interface SettlementRequestQuery extends PageQuery {
  status?: AdminSettlementStatus
  /** first_review 待审核（首审未完成）/ second_review 待复核 */
  queue?: 'first_review' | 'second_review'
  seller_id?: ID
  from?: string
  to?: string
  min_amount_micros?: number
  max_amount_micros?: number
  /** 按编号只取这一张（srq_…，链接直达抽屉用） */
  id?: ID
}

// ---- 结算申请 ----
export const listAdminSettlementRequests = (q?: SettlementRequestQuery, opts?: RequestOptions) =>
  http.get<Page<AdminSettlementRequest>>('/admin/settlement-requests', { ...opts, query: { ...q } })
/** 审核通过（带风险项时 note 必填；大额首审后停在 REVIEWING 等复核） */
/** manual_checked：系统没有查验一致的发票，财务人工查验后勾选（结果写在 note） */
export const approveSettlementRequest = (id: ID, body: { note?: string; manual_checked?: boolean }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/approve`, body, opts)
/** 重新查验发票（没接查验渠道或开关关着时 409） */
export const reverifySettlementInvoice = (id: ID, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/reverify`, {}, opts)
export const rejectSettlementRequest = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/reject`, body, opts)
export const returnSettlementInvoice = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/return-invoice`, body, opts)
/** 登记打款：bank_serial、paid_on（YYYY-MM-DD）、voucher_key 必填 */
export const markSettlementPaid = (id: ID, body: { bank_serial: string; paid_on: string; voucher_key: string; note?: string }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/mark-paid`, body, { idempotencyKey: true, ...opts })
export const markSettlementFailed = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/mark-failed`, body, opts)
/** 付款失败后重试；可换卖家另一个已验证的收款账户 */
export const retrySettlementRequest = (id: ID, body: { payout_account_id?: ID }, opts?: RequestOptions) =>
  http.post<AdminSettlementRequest>(p`/admin/settlement-requests/${id}/retry`, body, opts)

// ---- 对账单 ----
/** 单条对账单（含按挂牌子表；include=entries 带逐笔明细） */
export const getAdminStatement = (id: ID, q?: { include?: 'entries' }, opts?: RequestOptions) =>
  http.get<AdminStatement>(p`/admin/statements/${id}`, { ...opts, query: { ...q } })
export const listAdminStatements = (q?: PageQuery & { status?: AdminStatementStatus | 'late_disputed'; seller_id?: ID; period?: string }, opts?: RequestOptions) =>
  http.get<Page<AdminStatement>>('/admin/statements', { ...opts, query: { ...q } })
/** 补生成：period 为 YYYY-MM（默认上一自然月），seller_id 可选 */
export const generateStatements = (body: { period?: string; seller_id?: ID }, opts?: RequestOptions) =>
  http.post<GenerateResult>('/admin/statements/generate', body, { idempotencyKey: true, ...opts })
/** 处理视为确认后的异议：correct 已调账更正（滚入下期，可填调账单号）/ maintain 维持原单 */
export const resolveLateDispute = (id: ID, body: { decision: 'correct' | 'maintain'; note: string; adjustment_id?: ID }, opts?: RequestOptions) =>
  http.post<AdminStatement>(p`/admin/statements/${id}/late-dispute/resolve`, body, opts)
/** 锁定（只对 confirmed）；关联交易或集中度命中时 409 */
export const lockStatement = (id: ID, opts?: RequestOptions) => http.post<AdminStatement>(p`/admin/statements/${id}/lock`, {}, opts)
/** 批量检查并锁定：逐张跑与「锁定」相同的检查，返回每张的结果（最多 50 张） */
export interface BatchLockItem {
  id: ID
  statement_no?: string
  locked: boolean
  reason?: string
  detail?: LockCheck
}
export const batchLockStatements = (ids: ID[], opts?: RequestOptions) =>
  http.post<{ items: BatchLockItem[]; locked: number; blocked: number }>('/admin/statements/batch-lock', { ids }, opts)
/** 处理异议：maintain 维持原单（回待确认）/ regenerate 更正重出 */
export const resolveStatementDispute = (id: ID, body: { decision: 'maintain' | 'regenerate'; note: string }, opts?: RequestOptions) =>
  http.post<AdminStatement>(p`/admin/statements/${id}/resolve-dispute`, body, opts)
/** 剔除并重出（必填依据；已锁定的不能重出） */
export const regenerateStatement = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminStatement>(p`/admin/statements/${id}/regenerate`, body, opts)
/** 集中度复核：财务提交结论（202）；超管带 decision 复核 */
export const requestConcentrationReview = (
  id: ID,
  body: { conclusion: string; basis: string; whitelist_pair?: { seller_id: ID; buyer_id: ID } },
  opts?: RequestOptions,
) => http.post<ConcentrationReview>(p`/admin/statements/${id}/concentration-review`, body, opts)
export const decideConcentrationReview = (id: ID, body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<ConcentrationReview>(p`/admin/statements/${id}/concentration-review`, body, opts)

// ---- 结算流水 ----
export interface EntryQuery extends PageQuery {
  seller_id?: ID
  buyer_id?: ID
  listing_id?: ID
  statement_id?: ID
  request_id?: string
  type?: EntryType
  status?: EntryStatus
  flag?: HoldFlag
  pending_action?: 'true'
  from?: string
  to?: string
}
export const listSettlementEntries = (q?: EntryQuery, opts?: RequestOptions) =>
  http.get<Page<SettlementEntry>>('/admin/settlement-entries', { ...opts, query: { ...q } })
/** 财务发起（202，待超管复核） */
export const holdEntry = (id: ID, body: { flag: HoldFlag; reason: string }, opts?: RequestOptions) =>
  http.post<EntryAction>(p`/admin/settlement-entries/${id}/hold`, body, opts)
export const releaseEntryHold = (id: ID, body: { flag: HoldFlag; reason: string }, opts?: RequestOptions) =>
  http.post<EntryAction>(p`/admin/settlement-entries/${id}/release-hold`, body, opts)
/** 判定不结算：生成全额冲正（finance_void），需超管复核 */
export const voidEntry = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<EntryAction>(p`/admin/settlement-entries/${id}/void`, body, opts)
/** 超管复核明细操作：action 必须与发起时一致 */
export const reviewEntryAction = (id: ID, action: 'hold' | 'release_hold' | 'void', body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) => {
  const path = action === 'hold' ? p`/admin/settlement-entries/${id}/hold` : action === 'release_hold' ? p`/admin/settlement-entries/${id}/release-hold` : p`/admin/settlement-entries/${id}/void`
  return http.post<EntryAction>(path, body, opts)
}

// ---- 收入转入余额 ----
export const listAdminIncomeTransfers = (q?: PageQuery & { status?: AdminIncomeTransfer['status']; user_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<AdminIncomeTransfer>>('/admin/income-transfers', { ...opts, query: { ...q } })
export const approveIncomeTransfer = (id: ID, opts?: RequestOptions) =>
  http.post<AdminIncomeTransfer>(p`/admin/income-transfers/${id}/approve`, {}, opts)
export const rejectIncomeTransfer = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminIncomeTransfer>(p`/admin/income-transfers/${id}/reject`, body, opts)

// ---- 收款账户核验 ----
export const listAdminPayoutAccounts = (q?: PageQuery & { status?: AdminPayoutStatus; user_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<AdminPayoutAccount>>('/admin/payout-accounts', { ...opts, query: { ...q } })
export const listAdminPayoutHistory = (id: ID, page: number, opts?: RequestOptions) =>
  http.get<Page<G.PayoutHistoryItem>>(p`/admin/payout-accounts/${id}/history`, { ...opts, query: { page, page_size: 10 } })
/** result：verified / failed（失败必填 note）；method：voucher 查询回单 / phone 电话核实 / first_payment 首笔打款验证 */
export const verifyAdminPayoutAccount = (
  id: ID,
  body: { result: 'verified' | 'failed'; method?: 'voucher' | 'phone' | 'first_payment'; note?: string; expected_changed_at: ISOTime; expected_status: AdminPayoutStatus },
  opts?: RequestOptions,
) => http.post<AdminPayoutAccount>(p`/admin/payout-accounts/${id}/verify`, body, opts)

/** 视为确认后卖家提的异议 */
export interface StatementLateDispute {
  id: ID
  statement_id: ID
  note: string
  attachments: string[]
  /** pending 待财务处理 / corrected 已调账更正（滚入下期）/ maintained 维持原单 */
  status: 'pending' | 'corrected' | 'maintained'
  resolution_note: string | null
  adjustment_id: ID | null
  resolved_at: ISOTime | null
  created_at: ISOTime
}

// ---- 出对账单前只读预览 ----

export type GeneratePreviewSkip = 'exists' | 'empty' | 'held_only' | 'failed'
export interface GeneratePreviewSeller {
  seller_id: ID
  seller_name: string | null
  /** 本次会出的张数（0 或 1） */
  statements: number
  skip?: GeneratePreviewSkip
  skip_reason?: string
  existing_statement_no?: string
  entry_count: number
  gross_micros: Micro
  platform_fee_micros: Micro
  probe_micros: Micro
  reversal_micros: Micro
  adjustment_micros: Micro
  transferred_micros: Micro
  carry_in_micros: Micro
  debt_offset_micros: Micro
  /** 小计为负、将转入欠款的金额 */
  deficit_micros: Micro
  payable_micros: Micro
  /** 本期因暂挂被排除的明细 */
  held_entries: number
  held_micros: Micro
}
export interface GeneratePreview {
  period: string
  sellers: number
  statements_count: number
  payable_total_micros: Micro
  held_entries: number
  held_micros: Micro
  skipped_exists: number
  failures: number
  items: GeneratePreviewSeller[]
}
/** 与「生成」同一套选单与计算，只读（服务端在回滚的事务里试算）；参数同 generateStatements */
export const previewGenerateStatements = (q: { period?: string; seller_id?: ID }, opts?: RequestOptions) =>
  http.get<GeneratePreview>('/admin/statements/generate-preview', { ...opts, query: { ...q } })

/** 对账单逐笔明细 CSV（管理端多买家 ID、请求 ID、支付构成；下载留审计） */
export const adminStatementEntriesCSVURL = (id: ID) => `/api/admin/statements/${encodeURIComponent(id)}/entries.csv`

// ---- 与后端生成类型的编译期一致性检查（generated/settlement.ts 由 server/cmd/tsgen 生成，规则见 api/conform.ts） ----
export type SettlementContractChecks = [
  Expect<ConformsUnion<AdminSettlementStatus, E.SettlementStatus>>,
  Expect<ConformsUnion<AdminStatementStatus, E.StatementStatus>>,
  Expect<ConformsUnion<AdminPayoutStatus, E.PayoutAccountStatus>>,
  Expect<ConformsUnion<KycTypeCode, E.KYCType>>,
  Expect<ConformsUnion<ApprovalStatus, E.ApprovalStatus>>,
  Expect<ConformsUnion<HoldFlag, E.HoldFlag>>,
  Expect<ConformsUnion<EntryType, E.EntryType>>,
  Expect<ConformsUnion<EntryStatus, E.EntryStatus>>,
  Expect<ConformsUnion<ReversalReason, E.ReversalReason>>,
  Expect<Conforms<RequestStatement, G.RequestStatement>>,
  Expect<Conforms<RequestInvoice, G.RequestInvoice>>,
  Expect<Conforms<InvoiceCheckRecord, G.InvoiceCheckRecord>>,
  Expect<Conforms<AdminSettlementRequest, G.AdminSettlementRequest>>,
  Expect<Conforms<NonNullable<AdminSettlementRequest['risk_checks']>, G.RiskChecks>>,
  Expect<Conforms<ConcentrationReview, G.ConcentrationReview>>,
  Expect<Conforms<AdminStatement, G.AdminStatement>>,
  Expect<Conforms<StatementLateDispute, G.StatementLateDispute>>,
  Expect<Conforms<SettlementEntry, G.SettlementEntry>>,
  Expect<Conforms<EntryAction, G.EntryAction>>,
  Expect<Conforms<AdminPayoutAccount, G.AdminPayoutAccount>>,
  Expect<Conforms<GeneratePreviewSeller, G.GeneratePreviewSeller>>,
  Expect<Conforms<GeneratePreview, G.GeneratePreview>>,
]
