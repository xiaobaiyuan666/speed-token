/**
 * 管理端「会计分录」（后端 server/internal/accounting）。财务、超管。
 * 凭证按北京自然日、一天一类业务一张从现有台账生成；导出通用凭证 CSV（金蝶 / 用友列头），月度试算平衡表，每日不变式第 14 项。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, PageQuery } from '../types'

export interface AcctBiz {
  code: string
  label: string
}

export interface AcctCheckItem {
  key: string
  name: string
  ledger_micros: Micro
  gl_micros: Micro
  diff_micros: Micro
  ok: boolean
  note?: string
}
export interface AcctCheck {
  day: string
  cutoff: ISOTime
  ok: boolean
  items: AcctCheckItem[]
  gaps: string[]
  unbalanced: number
  first_day: string
  checked_at: ISOTime
}

export interface AcctStatus {
  first_day: string | null
  last_day: string | null
  last_check: AcctCheck | null
  vat_rate_ppm: number
  biz_types: AcctBiz[]
  max_rebuild_days: number
}

export interface AcctDay {
  day: string
  cutoff: ISOTime
  /** 当天没结束时手工生成的（第二天任务按全天重算） */
  partial: boolean
  vouchers: number
  lines: number
  debit_micros: Micro
  credit_micros: Micro
  source_rows: number
  generated_by: ID | null
  generated_at: ISOTime
  check_ok: boolean | null
  checked_at: ISOTime | null
}

export interface AcctSubject {
  role: string
  code: string
  name: string
  category: 'asset' | 'liability' | 'equity' | 'cost' | 'pnl'
  direction: 'debit' | 'credit'
  note: string
  updated_by: ID | null
  updated_at: ISOTime
}

export interface AcctLine {
  line_no: number
  role: string
  subject_code: string
  subject_name: string
  memo: string
  debit_micros: Micro
  credit_micros: Micro
}
export interface AcctVoucher {
  id: ID
  /** 记-0001（按月从 1 起，按日期、业务类型排） */
  voucher_no: string
  period: string
  day: string
  biz_type: string
  biz_label: string
  summary: string
  debit_micros: Micro
  credit_micros: Micro
  source_rows: number
  /** 所在那天还没结束（只生成到当时），之后按全天重算，金额与凭证号可能变；导出时跳过 */
  partial: boolean
  lines: AcctLine[]
}

export interface VoucherQuery extends PageQuery {
  from?: string
  to?: string
  biz_type?: string
  subject?: string
}
export interface VoucherPage {
  items: AcctVoucher[]
  total: number
  page: number
  page_size: number
  subject_total?: { debit_micros: Micro; credit_micros: Micro }
}

export interface TrialRow {
  role: string
  subject_code: string
  subject_name: string
  opening_debit_micros: Micro
  opening_credit_micros: Micro
  debit_micros: Micro
  credit_micros: Micro
  closing_debit_micros: Micro
  closing_credit_micros: Micro
}
export interface TrialBalance {
  month: string
  rows: TrialRow[]
  total: TrialRow
  balanced: boolean
  /** 这个月每天都按全天生成了 */
  complete: boolean
}

export const getAcctStatus = (opts?: RequestOptions) => http.get<AcctStatus>('/admin/accounting/status', opts)
export const listAcctDays = (q: { from?: string; to?: string } = {}, opts?: RequestOptions) =>
  http.get<{ items: AcctDay[] }>('/admin/accounting/days', { ...opts, query: { ...q } })
export const listAcctSubjects = (opts?: RequestOptions) => http.get<{ items: AcctSubject[] }>('/admin/accounting/subjects', opts)
export const updateAcctSubject = (role: string, body: { code: string; name: string }, opts?: RequestOptions) =>
  http.put<AcctSubject>(p`/admin/accounting/subjects/${role}`, body, opts)
export const listAcctVouchers = (q: VoucherQuery = {}, opts?: RequestOptions) =>
  http.get<VoucherPage>('/admin/accounting/vouchers', { ...opts, query: { ...q } })
export const getTrialBalance = (month: string, opts?: RequestOptions) =>
  http.get<TrialBalance>('/admin/accounting/trial-balance', { ...opts, query: { month } })
/** 重新生成 [from, to]（北京时间日期，含两端，最多 92 天，可含今天）；返回各天与核对结果 */
export const rebuildAcct = (body: { from: string; to: string; confirm_exported?: boolean }, opts?: RequestOptions) =>
  http.post<{ days: AcctDay[]; check: AcctCheck | null }>('/admin/accounting/rebuild', body, { timeoutMs: 120_000, ...opts })
export const checkAcct = (opts?: RequestOptions) => http.post<AcctCheck>('/admin/accounting/check', {}, opts)

/** 导出时跳过的一天（当天未结束、还没生成、或同月前面有日子没按全天生成——凭证号以后会变） */
export interface AcctSkippedDay {
  day: string
  reason: string
}
export interface AcctExportFilter {
  from: string
  to: string
  biz_type?: string
  subject?: string
}
/** 导出前预检：能导出几张凭证、跳过哪些日子（导出接口本身出错只会显示在新标签页里，所以先走这个拿到错误提示） */
export const checkAcctExport = (q: AcctExportFilter, opts?: RequestOptions) =>
  http.get<{ from: string; to: string; vouchers: number; skipped: AcctSkippedDay[] }>('/admin/accounting/export/check', { ...opts, query: { ...q } })
/** 导出链接（GET，同源 Cookie 鉴权）：format = generic 通用 / kingdee 金蝶 / yonyou 用友；条件与凭证列表相同（含科目） */
export function acctExportURL(q: AcctExportFilter & { format: 'generic' | 'kingdee' | 'yonyou' }): string {
  const s = new URLSearchParams({ from: q.from, to: q.to, format: q.format })
  if (q.biz_type) s.set('biz_type', q.biz_type)
  if (q.subject) s.set('subject', q.subject)
  return `/api/admin/accounting/export?${s.toString()}`
}
export const trialBalanceCSVURL = (month: string) => `/api/admin/accounting/trial-balance?${new URLSearchParams({ month, format: 'csv' }).toString()}`

/* ---------------- 本月状态与月度导出包 ---------------- */

export type AcctFormat = 'generic' | 'kingdee' | 'yonyou'

export interface MonthExport {
  month: string
  ready_at: ISOTime
  vouchers: number
  debit_micros: Micro
  credit_micros: Micro
  balanced: boolean
  format: AcctFormat
  exported_at: ISOTime | null
  exported_format: AcctFormat | null
  /** 导出后又重新生成过该月某天：须整月重导 */
  stale_at: ISOTime | null
  stale_days: string[]
}

export interface MonthStatus {
  month: string
  generated_to: string | null
  partial_day: string | null
  missing_days: string[]
  last_check: AcctCheck | null
  last_month: string
  package: MonthExport | null
  package_note: string
  package_block: string
  recent: MonthExport[]
  default_format: AcctFormat
  auto_package: boolean
}

export const getAcctMonthStatus = (opts?: RequestOptions) => http.get<MonthStatus>('/admin/accounting/month-status', opts)
/** 月度导出包下载链接（zip：凭证 CSV + 试算平衡表 CSV；下载即记「已导出」） */
export const acctMonthPackageURL = (month: string, format: AcctFormat) =>
  `/api/admin/accounting/month-package?${new URLSearchParams({ month, format }).toString()}`
