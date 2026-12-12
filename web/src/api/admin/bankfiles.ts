/**
 * 管理端「银行文件」（后端 server/internal/bankfile）。财务、超管。
 * 待付款一键导出网银批量代发文件；付完导入回单 / 代发结果，按金额 + 收款账号尾号 + 单号自动配对，核对后一次提交；
 * 导入网银流水，对公充值配上的自动生成经办记录（复核仍要第二个人）；配不上、关单后到账的单独列出。
 * 系统不直连银行、不对外付款：文件拿到网银上传、在网银里放款。
 */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

export type PayableSource = 'settlement_request' | 'po_payment'

export interface BankPayable {
  source: PayableSource
  id: ID
  /** 写进代发「用途」的单号：结算申请号 / 采购单号-批次 */
  ref_no: string
  label: string
  amount_micros: Micro
  payee_name: string
  bank_name: string
  account_no_tail: string
  account_kind: string
  exportable: boolean
  blocked_reason: string | null
  in_batch: string | null
  /** 曾在已下载、后来作废的批次里（文件可能已交网银）；重新导出要确认已在网银核对没付过 */
  prev_downloaded_batch: string | null
  /** 系统初审通过的结算申请 */
  system_reviewed: boolean
}

export interface BankPayables {
  items: BankPayable[]
  total_micros: Micro
  exportable_count: number
  exportable_micros: Micro
}

export type BatchStatus = 'generating' | 'ready' | 'canceled' | 'failed'

export interface BankBatchItem {
  seq: number
  source: PayableSource
  source_id: ID
  ref_no: string
  amount_micros: Micro
  payee_name: string
  bank_name: string
  account_no_tail: string
  active: boolean
}

export interface BankBatch {
  id: ID
  batch_no: string
  status: BatchStatus
  item_count: number
  total_micros: Micro
  format_name: string
  created_by_name: string | null
  created_at: ISOTime
  ready_at: ISOTime | null
  error: string | null
  downloadable: boolean
  purged_at: ISOTime | null
  download_count: number
  cancel_reason: string | null
  /** 已下载批次的作废申请（另一名财务或超管确认后才作废） */
  cancel_requested_by: ID | null
  cancel_requested_by_name: string | null
  cancel_requested_at: ISOTime | null
  cancel_request_reason: string | null
  /** 已下载、还有没登记付款的单子：作废要两个人 */
  cancel_needs_two_persons: boolean
  sha256: string | null
  paid_count: number
  items?: BankBatchItem[]
}

export type ImportKind = 'receipt' | 'statement'
export type RowState = 'matched' | 'unmatched' | 'account_mismatch' | 'duplicate' | 'done' | 'late' | 'late_handled' | 'skipped' | 'entry_created'

export interface BankRow {
  id: ID
  import_id: ID
  import_no: string
  kind: ImportKind
  line: number
  serial: string
  date: string | null
  amount_micros: Micro
  account_no_tail: string
  counter_name: string
  memo: string
  result_ok: boolean
  fail_reason: string | null
  ref_type: 'settlement_request' | 'po_payment' | 'recharge_order' | null
  ref_id: string | null
  ref_no: string | null
  state: RowState
  reason: string | null
  error: string | null
  handle_note: string | null
  handled_at: ISOTime | null
  created_at: ISOTime
  /** 收款账号全号或户名确实不符，这张单子在原页面也登记不了；只有超管能标不处理 */
  blocks_manual: boolean
}

export interface BatchCheck {
  batch_no: string
  batch_count: number
  batch_total_micros: Micro
  matched_count: number
  matched_total_micros: Micro
  complete: boolean
}

export interface BankImport {
  id: ID
  import_no: string
  kind: ImportKind
  file_name: string
  format_name: string
  row_count: number
  total_micros: Micro
  declared_count: number | null
  declared_total_micros: Micro | null
  status: 'pending' | 'submitted' | 'voided'
  uploaded_by_name: string | null
  submitted_by_name: string | null
  submitted_at: ISOTime | null
  created_at: ISOTime
  counts: Partial<Record<RowState, number>>
  batches?: BatchCheck[]
  rows?: BankRow[]
}

export interface SubmitResult {
  done: number
  failed: number
  rows: { id: ID; line: number; ref_no: string; ok: boolean; note: string }[]
}

export interface BankFormats {
  payout: { name: string; bom: boolean; amount_unit: string; columns: { field: string; title: string }[]; summary: string; summary_title: string }
  receipt: { name: string; header_row: number; amount_unit: string; date_layout: string; columns: Record<string, string[]>; success_values?: string[] }
  statement: { name: string; header_row: number; amount_unit: string; date_layout: string; columns: Record<string, string[]> }
  samples: { name: string; label: string; url: string }[]
  setting_keys: string[]
  retention_hours: number
}

export const getBankPayables = (opts?: RequestOptions) => http.get<BankPayables>('/admin/bank-files/payables', opts)
export const listBankExports = (q: PageQuery, opts?: RequestOptions) => http.get<Page<BankBatch>>('/admin/bank-files/exports', { ...opts, query: { ...q } })
export const getBankExport = (id: ID, opts?: RequestOptions) => http.get<BankBatch>(`/admin/bank-files/exports/${encodeURIComponent(id)}/file`, { ...opts, query: { meta: 1 } })
export const createBankExport = (body: { items?: { source: PayableSource; id: ID }[]; all?: boolean; ack_prev_downloaded?: boolean }) =>
  http.post<BankBatch>('/admin/bank-files/exports', body)
export const cancelBankExport = (id: ID, reason: string) => http.post<BankBatch>(`/admin/bank-files/exports/${encodeURIComponent(id)}/cancel`, { reason })
export const bankExportFileURL = (id: ID) => `/api/admin/bank-files/exports/${encodeURIComponent(id)}/file`

export const listBankImports = (q: PageQuery & { kind?: ImportKind }, opts?: RequestOptions) =>
  http.get<Page<BankImport>>('/admin/bank-files/imports', { ...opts, query: { ...q } })
export const getBankImport = (id: ID, opts?: RequestOptions) => http.get<BankImport>(`/admin/bank-files/imports/${encodeURIComponent(id)}`, opts)
export function uploadBankImport(file: File, kind: ImportKind, opts?: RequestOptions) {
  const form = new FormData()
  form.append('file', file)
  form.append('kind', kind)
  return http.post<BankImport>('/admin/bank-files/imports', form, { timeoutMs: 120_000, ...opts })
}
export const submitBankImport = (id: ID, rowIds?: ID[]) =>
  http.post<SubmitResult>(`/admin/bank-files/imports/${encodeURIComponent(id)}/submit`, rowIds?.length ? { row_ids: rowIds } : {}, { timeoutMs: 120_000 })
export const voidBankImport = (id: ID) => http.post<BankImport>(`/admin/bank-files/imports/${encodeURIComponent(id)}/void`, {})

export const listBankRows = (state: 'unmatched' | 'late' | 'matched' | 'entry_created', opts?: RequestOptions) =>
  http.get<{ items: BankRow[]; total: number }>('/admin/bank-files/rows', { ...opts, query: { state } })
export const handleBankRow = (id: ID, action: 'late_credit' | 'late_return' | 'dismiss', note: string) =>
  http.post<BankRow>(`/admin/bank-files/rows/${encodeURIComponent(id)}/handle`, { action, note })

export const getBankFormats = (opts?: RequestOptions) => http.get<BankFormats>('/admin/bank-files/formats', opts)

export const ROW_STATE: Record<RowState, { label: string; color: string }> = {
  matched: { label: '配上，待提交', color: 'arcoblue' },
  unmatched: { label: '配不上', color: 'orange' },
  account_mismatch: { label: '收款账号与记录不符', color: 'red' },
  duplicate: { label: '重复', color: 'gray' },
  done: { label: '已登记', color: 'green' },
  late: { label: '关单后到账', color: 'orangered' },
  late_handled: { label: '关单后到账已处理', color: 'green' },
  skipped: { label: '不处理', color: 'gray' },
  entry_created: { label: '已生成经办，等复核', color: 'cyan' },
}

export const BATCH_STATUS: Record<BatchStatus, { label: string; color: string }> = {
  generating: { label: '生成中', color: 'arcoblue' },
  ready: { label: '可下载', color: 'green' },
  canceled: { label: '已作废', color: 'gray' },
  failed: { label: '生成失败', color: 'red' },
}
