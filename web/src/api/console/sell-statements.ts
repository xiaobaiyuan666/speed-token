/**
 * 对账单与结算（/api/console/sell/ledger、/statements*、/settlement-requests*）。
 * 字段以后端 server/internal/settlement（http.go、dto.go、requests.go、ledger.go）为准：金额 *_micros、状态英文小写码。
 *
 * 整单转入 / 随时转入余额走 console/wallet.ts 的 createIncomeTransfer（模块），钱包卖出收入段读 getWallet。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { Dispute, SellerTrade } from './disputes'

/** 对账单状态（后端 enum.StatementStatus） */
export type StatementStatusCode = 'pending_confirm' | 'confirmed' | 'disputed' | 'locked' | 'paid' | 'voided'
/** 结算申请状态（后端 enum.SettlementStatus） */
export type SettlementStatusCode = 'invoice_pending' | 'reviewing' | 'approved' | 'done' | 'rejected' | 'failed' | 'canceled'
/** 卖出收入科目（seller_ledgers.account） */
export type SellerAccountCode = 'pending' | 'payable' | 'requested' | 'settled' | 'transferred' | 'debt' | 'deposit'
/** 科目流水类型（seller_ledgers.type） */
export type SellerLedgerTypeCode =
  | 'deal_posting'
  | 'release'
  | 'transfer'
  | 'request_hold'
  | 'request_release'
  | 'payout'
  | 'reversal'
  | 'compensation'
  | 'deposit_in'
  | 'deposit_out'
  | 'adjustment'

/** 卖出收入各科目余额（微元） */
export interface SellerBalances {
  pending_micros: Micro
  payable_micros: Micro
  requested_micros: Micro
  settled_micros: Micro
  transferred_micros: Micro
  debt_micros: Micro
  deposit_micros: Micro
  /** 待结算里属于验真补偿的部分（验真、抽检按挂牌价结给卖家，平台承担；展示口径） */
  probe_pending_micros?: Micro
}

export interface LedgerQuery extends PageQuery {
  account?: SellerAccountCode
  type?: SellerLedgerTypeCode
  /** RFC3339 或 YYYY-MM-DD */
  from?: string
  to?: string
}

export interface LedgerEntry {
  id: ID
  account: SellerAccountCode
  type: SellerLedgerTypeCode
  amount_micros: Micro
  balance_after_micros: Micro
  ref_type: string
  ref_id: string
  created_at: ISOTime
}

export interface LedgerPage extends Page<LedgerEntry> {
  balances: SellerBalances
  /** 可用中未被对账单收录、未被申请占用的部分（随时转上限的参考值） */
  free_payable_micros: Micro
}

export interface Statement {
  id: ID
  statement_no: string
  seller_id: ID
  /** YYYY-MM */
  period: string
  period_start: string
  period_end: string
  status: StatementStatusCode
  /** 结清方式：settlement 结算付款 / transfer 转入余额 */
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
  /** 本期应结（到分） */
  payable_amount_micros: Micro
  /** 尾差，滚入下期 */
  rounding_carry_micros: Micro
  deficit_to_debt_micros: Micro
  entry_count: number
  seller_dispute_note: string | null
  /** 提异议附件（文件 key） */
  seller_dispute_attachments?: string[]
  finance_note: string | null
  confirmed_at: ISOTime | null
  locked_at: ISOTime | null
  concentration_reviewed: boolean
  settlement_request_id: ID | null
  /** 已锁定、未被结算申请占用 */
  can_request: boolean
  /** 可整单转入余额 */
  can_transfer: boolean
  replaced_by: ID | null
  regenerate_reason: string | null
  created_at: ISOTime
  updated_at: ISOTime
  /** 确认时选的锁定后动作（none 自己来 / transfer 自动转入余额 / settle 自动申请结算）；还没确认为 null */
  after_lock?: AfterLockCode | null
  /** 系统执行锁定后动作的结果，或还在等什么（如账户冷却中、不足最低结算金额） */
  after_lock_note?: string | null
  after_lock_done?: boolean
  /** 进度条确认 → 锁定 → 开票 → 审核 → 付款 */
  progress?: ProgressStep[] | null
  /** 系统按《卖家服务协议》视为确认的时间 */
  deemed_confirmed_at?: ISOTime | null
  /** 待确认、视为确认对这个卖家生效时，到这个时间还没确认就视为确认 */
  deemed_deadline?: ISOTime | null
  /** 视为确认后还能提异议的截止时间 */
  late_dispute_until?: ISOTime | null
  can_late_dispute?: boolean
  late_dispute?: StatementLateDispute | null
  /** 集中度命中由系统引用人工放行结论自动放行的时间 */
  concentration_auto_at?: ISOTime | null
}

/** 锁定后动作 */
export type AfterLockCode = 'none' | 'transfer' | 'settle'

/** 对账单进度条的一步 */
export interface ProgressStep {
  key: 'confirm' | 'lock' | 'invoice' | 'review' | 'pay'
  label: string
  /** done 已完成 / current 进行中 / todo 未到 / skipped 不需要 */
  state: 'done' | 'current' | 'todo' | 'skipped'
  at: ISOTime | null
  by?: string
  /** 当前步在等谁、等什么 */
  waiting?: string
}

export interface StatementListingRow {
  listing_id: ID | null
  /** 挂牌短码与资产名（已下架的也有） */
  short_code?: string | null
  asset_name?: string | null
  model_code: string | null
  requests: number
  gross_micros: Micro
  platform_fee_micros: Micro
  seller_income_micros: Micro
  reversal_count: number
}

/** 结算明细（卖家视图：不含买家身份与支付来源） */
export interface StatementEntry {
  id: ID
  type: 'deal' | 'probe' | 'reversal' | 'rebate' | 'compensation' | 'adjustment'
  status: 'booked' | 'reconciled' | 'released' | 'reversed'
  hold_flags: string[]
  /** 卖家视图恒为 null（不暴露买家请求 ID） */
  request_id: string | null
  /** 用量记录 ID（use_…），与卖出明细 GET /sell/logs 的 id 同口径 */
  usage_record_id?: ID | null
  listing_id: ID | null
  model_code: string | null
  gross_amount_micros: Micro
  platform_fee_micros: Micro
  seller_income_micros: Micro
  fee_rate_ppm: number | null
  reverses_entry_id: ID | null
  reversal_reason: string | null
  statement_id: ID | null
  statement_no: string | null
  release_at: ISOTime | null
  released_at: ISOTime | null
  settle_at: ISOTime | null
  created_at: ISOTime
}

export interface StatementDetail extends Statement {
  listings?: StatementListingRow[]
  entries?: StatementEntry[]
}

export interface RequestStatementRef {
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
  file_keys?: string[]
  invoice_date: string | null
  verified_at: ISOTime | null
  state: 'pending' | 'verified' | 'returned'
  return_reason: string | null
  created_at: ISOTime
  tax_micros?: Micro | null
  /** 系统查验结论（matched 一致 / mismatched 不符 / void 作废 / red 红冲 / not_found 查无此票 / unavailable 服务不可用 / unchecked 需人工核对）；没查为 null */
  verify_outcome?: InvoiceVerifyOutcome | null
  verify_outcome_text?: string | null
  verify_note?: string | null
  verify_provider?: string | null
  checked_at?: ISOTime | null
  /** 系统自动过发票关 / 自动退回用的规则 */
  auto_rule?: string | null
  manual_checked?: boolean
  manual_check_note?: string | null
  /** 卖家对系统自动退回申请了人工查验 */
  recheck_requested_at?: ISOTime | null
  recheck_reason?: string | null
}

export type InvoiceVerifyOutcome = 'matched' | 'mismatched' | 'void' | 'red' | 'not_found' | 'unavailable' | 'unchecked'

export interface SettlementRequest {
  id: ID
  request_no: string
  seller_id: ID
  statements: RequestStatementRef[]
  amount_micros: Micro
  /** 提交时的收款账户快照（脱敏） */
  payout_account: {
    holder_name: string
    bank_name: string
    account_no_tail: string
    account_kind: 'corporate' | 'personal'
    payout_account_id?: ID
  }
  voucher_type: 'enterprise_invoice' | 'individual' | null
  invoice: RequestInvoice | null
  /** none 未上传 / pending 待核验 / verified 已核验 / returned 已退回 */
  invoice_state: 'none' | 'pending' | 'verified' | 'returned'
  status: SettlementStatusCode
  needs_second_review: boolean
  /** 待审核·待复核（大额，非独立状态） */
  awaiting_second_review: boolean
  review_note: string | null
  reject_reason: string | null
  fail_reason: string | null
  invoice_return_reason: string | null
  voucher_key: string | null
  /** 打款回单下载地址（财务上传了回单文件时为 /api/console/sell/settlement-requests/{id}/voucher；只登记了回单编号为 null） */
  voucher_url?: string | null
  bank_serial: string | null
  paid_on: string | null
  paid_at: ISOTime | null
  reviewed_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
  /** 待开票截止（被系统自动退回发票后至少顺延到退回后第 7 天） */
  invoice_deadline?: ISOTime | null
  /** 系统初审用的规则（「系统初审」标签）；为空 = 财务审核 */
  auto_rule?: string | null
  auto_rule_label?: string | null
  /** 没有系统初审的原因，或付款前新出现风险退回人工的原因 */
  auto_review_note?: string | null
  /** 最近一次被退回的发票（看原因、申请人工查验） */
  returned_invoice?: RequestInvoice | null
  /** 可以对系统自动退回申请人工查验 */
  can_recheck?: boolean
}

export interface InvoiceBody {
  /** /api/console/files（purpose=invoice）返回的 key；多个文件时为第一个 */
  file_key: string
  /** 全部发票文件的 key（1–3 个，与 file_key 合并去重） */
  file_keys?: string[]
  /** 发票号码（必填：8～20 位数字或字母；同一号码不能用在两个结算申请上） */
  invoice_no: string
  /** 开票日期 YYYY-MM-DD（必填，不能晚于今天） */
  invoice_date: string
  /** 价税合计（必填，必须等于申请金额） */
  amount_micros: Micro
  /** 税额（必填，免税填 0） */
  tax_micros: Micro
}

export const listLedger = (q?: LedgerQuery, opts?: RequestOptions) =>
  http.get<LedgerPage>('/console/sell/ledger', { ...opts, query: { ...q } })
export const listStatements = (q?: PageQuery & { status?: StatementStatusCode; period?: string }, opts?: RequestOptions) =>
  http.get<Page<Statement>>('/console/sell/statements', { ...opts, query: { ...q } })
export const getStatement = (id: ID, withEntries = false, opts?: RequestOptions) =>
  http.get<StatementDetail>(p`/console/sell/statements/${id}`, { ...opts, query: withEntries ? { include: 'entries' } : undefined })
/** 确认对账单；「确认并结算」可一起选锁定后动作（不带时用记住的偏好） */
export const confirmStatement = (id: ID, body?: { after_lock?: AfterLockCode; payout_account_id?: ID; remember?: boolean }, opts?: RequestOptions) =>
  http.post<Statement>(p`/console/sell/statements/${id}/confirm`, body ?? {}, opts)

/** 卖家记住的锁定后偏好 */
export interface SettlePrefs {
  after_lock: AfterLockCode
  payout_account_id: ID | null
  updated_at: ISOTime | null
}
export const getSettlePrefs = (opts?: RequestOptions) => http.get<SettlePrefs>('/console/sell/settle-prefs', opts)
export const saveSettlePrefs = (body: { after_lock: AfterLockCode; payout_account_id?: ID }, opts?: RequestOptions) =>
  http.put<SettlePrefs>('/console/sell/settle-prefs', body, opts)
/** 认为系统查验结果有误时申请人工查验（原因必填） */
export const recheckSettlementInvoice = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<SettlementRequest>(p`/console/sell/settlement-requests/${id}/invoice-recheck`, { reason }, opts)
/** 提异议：note 必填；attachments 可选，/api/console/files 返回的 key，最多 3 个 */
/** 视为确认后 5 个工作日内提异议（不改对账单状态，财务核实后更正滚入下期） */
export const lateDisputeStatement = (id: ID, body: { note: string; attachments?: string[] }, opts?: RequestOptions) =>
  http.post<Statement>(p`/console/sell/statements/${id}/late-dispute`, body, opts)
export const disputeStatement = (id: ID, body: { note: string; attachments?: string[] }, opts?: RequestOptions) =>
  http.post<Statement>(p`/console/sell/statements/${id}/dispute`, body, opts)

export const listSettlementRequests = (q?: PageQuery & { status?: SettlementStatusCode }, opts?: RequestOptions) =>
  http.get<Page<SettlementRequest>>('/console/sell/settlement-requests', { ...opts, query: { ...q } })
/** 个人卖家在 individual_settlement_enabled=false 时返回 403 individual_settlement_disabled */
export const createSettlementRequest = (body: { statement_ids: ID[]; payout_account_id: ID }, opts?: RequestOptions) =>
  http.post<SettlementRequest>('/console/sell/settlement-requests', body, { idempotencyKey: true, ...opts })
export const uploadSettlementInvoice = (id: ID, body: InvoiceBody, opts?: RequestOptions) =>
  http.post<SettlementRequest>(p`/console/sell/settlement-requests/${id}/invoice`, body, opts)
export const cancelSettlementRequest = (id: ID, opts?: RequestOptions) =>
  http.post<SettlementRequest>(p`/console/sell/settlement-requests/${id}/cancel`, {}, opts)

/** 平台开票信息（卖家向平台开票时填写的购买方四项；系统设置 platform_invoice_info，由运营填写） */
export interface PlatformInvoiceInfo {
  /** 名称（抬头） */
  name: string
  /** 纳税人识别号 */
  tax_no: string
  /** 地址、电话 */
  address_phone: string
  /** 开户行及账号 */
  bank_account: string
}
/** GET /api/console/sell/platform-invoice-info：未配置时 info 为 null（前端提示联系平台财务）；登录即可读，未开通卖出也能看 */
export const getPlatformInvoiceInfo = (opts?: RequestOptions) =>
  http.get<{ info: PlatformInvoiceInfo | null }>('/console/sell/platform-invoice-info', opts)

/** 「申请结算」的前置检查：打开页面就读，按钮置灰并写明原因；有逾期欠款时给明细与平台对公账户 */
export interface SettlePrecheck {
  can_request: boolean
  /** individual / kyc / seller_status / self_operated / debt / po_overdue / investigation */
  blocked_code: string | null
  blocked_reason: string | null
  /** 欠款（冲正扣回超出收入的部分） */
  debt_micros: Micro
  /** 平台采购逾期未付款合计 */
  po_overdue_micros: Micro
  po_overdue: { deduction_id: ID; deduction_no: string; po_no: string; outstanding_micros: Micro; pending_review_micros: Micro; pay_due_at: string | null; overdue_at: ISOTime }[]
  /** 付逾期款用的平台对公账户；没有逾期款或平台未配置为 null */
  payee: { name: string; bank: string; account: string } | null
}
export const getSettlePrecheck = (opts?: RequestOptions) => http.get<SettlePrecheck>('/console/sell/settle-precheck', opts)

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

// ---- 卖出收入「按日 × 挂牌」汇总 ----

/** 一行里各状态的应结金额（与 Statements/helpers.ts 的 entryLabel 同一归类顺序；各项之和 = income_micros） */
export interface IncomeDailyStatus {
  holding_micros: Micro
  available_micros: Micro
  on_hold_micros: Micro
  in_statement_micros: Micro
  settled_micros: Micro
  /** 全额冲正的原明细与它的冲正行，相加约为 0 */
  reversed_micros: Micro
}
export interface IncomeDailyStatement {
  id: ID
  statement_no: string
  status: StatementStatusCode
}
export interface IncomeDailyRow {
  /** 北京时间日期（按对账单期间归属时刻 settle_at） */
  day: string
  /** 服务费返还、补偿、调整没有挂牌，为 null */
  listing_id: ID | null
  short_code: string | null
  asset_name: string | null
  model_code: string | null
  req_n: number
  gross_micros: Micro
  platform_fee_micros: Micro
  /** 冲正（≤ 0） */
  reversal_micros: Micro
  adjustment_micros: Micro
  /** 应结 = 成交额 − 服务费 + 冲正 + 调整 */
  income_micros: Micro
  probe_income_micros: Micro
  status: IncomeDailyStatus
  statements: IncomeDailyStatement[]
}
export interface IncomeDailyResp {
  from: string
  to: string
  items: IncomeDailyRow[]
  summary: IncomeDailyRow
  truncated: boolean
}
/** GET /sell/income/daily：from / to 为 YYYY-MM-DD（含两端，最多 92 天，默认最近 30 天） */
export const getIncomeDaily = (q: { from?: string; to?: string }, opts?: RequestOptions) =>
  http.get<IncomeDailyResp>('/console/sell/income/daily', { ...opts, query: { ...q } })

type IncomeEntryFilter = { day: string; listing_id?: ID; model_code?: string } | { statement_id: ID }

export const listIncomeEntries = (q: PageQuery & IncomeEntryFilter, opts?: RequestOptions) =>
  http.get<Page<StatementEntry>>('/console/sell/income/entries', { ...opts, query: { ...q } })

export type TraceStatement = Pick<Statement,
  'id' | 'statement_no' | 'period' | 'status' | 'paid_via' | 'payable_amount_micros' | 'transferred_amount_micros'>

export interface TraceEntry extends Pick<StatementEntry,
  'id' | 'status' | 'hold_flags' | 'gross_amount_micros' | 'platform_fee_micros' | 'seller_income_micros' |
  'reversal_reason' | 'created_at' | 'settle_at' | 'release_at' | 'released_at'> {
  type: 'deal' | 'probe' | 'reversal'
  posted: boolean
  refunded_micros: Micro
  split: null | {
    from_pending_micros: Micro
    from_payable_micros: Micro
    from_deposit_micros: Micro
    to_debt_micros: Micro
  }
  statement: TraceStatement | null
}

export interface IncomeTrace extends Pick<SellerTrade,
  'usage_record_id' | 'in_tokens' | 'out_tokens' | 'cache_read_tokens' | 'cache_write_tokens' |
  'price_in' | 'price_out' | 'price_cache_read' | 'price_cache_write'> {
  model_code: string
  listing_short_code: string | null
  request_time: ISOTime
  ended_at: ISOTime | null
  entries: TraceEntry[]
  disputes: Pick<Dispute, 'id' | 'dispute_no' | 'status'>[]
}

export const getIncomeTrace = (usageID: ID, opts?: RequestOptions) =>
  http.get<IncomeTrace>(p`/console/sell/income/trace/${usageID}`, opts)

/** 对账单逐笔明细 CSV（UTF-8 BOM，不限条数；浏览器直接下载，带 Cookie） */
export const statementEntriesCSVURL = (id: ID) => `/api/console/sell/statements/${encodeURIComponent(id)}/entries.csv`
