/**
 * 钱包「账单与开票」页签。字段以后端为准：server/internal/billing/buyerbill/http.go（BillDTO）。
 * 开票状态：draft 未申请 / requested 已申请 / exported 已导出（财务开票中）/ issued 已开具 / returned 已退回 /
 * voided 已冲红作废（开具后这个月的消费全部退回，原票冲红、不重开）。
 * 开具保留人工（财务回填发票号）；居间模式开票口径待税务师确认。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro } from '../types'
import { statementUrl } from '@/utils/bill-projects'

export type InvoiceStatus = 'draft' | 'requested' | 'exported' | 'issued' | 'returned' | 'voided'
export type InvoiceType = 'normal' | 'special'

export interface InvoiceTitle {
  title: string
  tax_no: string
  address: string
  phone: string
  bank_name: string
  bank_account: string
  email: string
}

export interface BuyerBill {
  id: ID
  /** 账期 YYYY-MM */
  month: string
  /** 管理端才有 */
  user_id?: ID
  user_name?: string
  req_n: number
  consumed_micros: Micro
  /** 其中赠送余额抵扣（不开票） */
  gift_micros: Micro
  /** 这个月的消费后来被争议退回、不结算退回到充值余额的合计 */
  returned_micros: Micro
  invoiceable_micros: Micro
  invoice_status: InvoiceStatus
  invoice_type: InvoiceType | null
  invoice_amount_micros: Micro | null
  invoice_title: InvoiceTitle | null
  requested_at: ISOTime | null
  export_batch?: string | null
  exported_at: ISOTime | null
  issued_at: ISOTime | null
  invoice_no: string | null
  /** 买家端：/api/console/billing/bills/{id}/invoice-file；管理端：/api/admin/files/{id} */
  invoice_file_url: string | null
  return_reason: string | null
  returned_at: ISOTime | null
  /** 开具（或导出）后又有退回，需冲红 / 改开的差额 */
  red_needed_micros: Micro
  red_note: string | null
  red_flagged_at: ISOTime | null
  red_done_at: ISOTime | null
  generated_at: ISOTime
  refreshed_at: ISOTime
  can_apply: boolean
  apply_block?: string
}

export interface BillTotals {
  req_n: number
  consumed_micros: Micro
  gift_micros: Micro
  returned_micros: Micro
  invoiceable_micros: Micro
}

/**
 * 账单按项目拆分的一行：按 usage_records.project_id（请求当时 Key 所属的项目）分组，与消费合计同口径。
 * 退回、可开票金额只按账号算，不拆到项目；钱包流水（充值、退款）也只按账号记。
 */
export interface BillProjectRow {
  /** prj_…；未分组为 null */
  project_id: ID | null
  /** 未分组为「未分组」 */
  project_name: string
  archived: boolean
  req_n: number
  consumed_micros: Micro
  gift_micros: Micro
}

export interface BillsResponse {
  /** 在线申请开票是否开放（buyer_invoice_enabled）；关着时账单照常生成，只是不开放在线申请 */
  enabled: boolean
  /** 开票说明（联系方式、周期） */
  notice: string
  profile: { filled: boolean; title?: string; tax_no?: string; missing_special: string[] }
  items: BuyerBill[]
  /** 本月至今 */
  current: { month: string; totals: BillTotals }
  /** 按项目拆分（project_month 指定的月份，默认本月；按消费从高到低） */
  project_breakdown: { month: string; items: BillProjectRow[] }
}

export const listBills = (opts?: RequestOptions & { projectMonth?: string }) => {
  const { projectMonth, ...rest } = opts ?? {}
  return http.get<BillsResponse>('/console/billing/bills', { ...rest, query: projectMonth ? { project_month: projectMonth } : {} })
}
/**
 * 月度明细 CSV 地址（utils/download.ts 下载）。projectId：prj_… 只看该项目，'none' 只看未分组；不传 = 整月（含「按项目」一节）。
 * 带项目筛选时明细不含退回与可开票金额（按账号算，不拆到项目）。
 */
export const statementCSVURL = (month: string, projectId?: string) => statementUrl(month, projectId)
export const applyInvoice = (id: ID, body: { invoice_type: InvoiceType }) => http.post<BuyerBill>(p`/console/billing/bills/${id}/apply`, body)
export const cancelInvoice = (id: ID) => http.post<BuyerBill>(p`/console/billing/bills/${id}/cancel`)

export const INVOICE_STATUS_LABEL: Record<InvoiceStatus, string> = {
  draft: '未申请',
  requested: '已申请',
  exported: '开票中',
  issued: '已开具',
  returned: '已退回',
  voided: '已冲红作废',
}

export const INVOICE_TYPE_LABEL: Record<InvoiceType, string> = { normal: '电子普通发票', special: '增值税专用发票' }

/** 开票信息字段中文名（专票缺项提示用） */
export const INVOICE_FIELD_LABEL: Record<string, string> = {
  title: '发票抬头',
  tax_no: '税号',
  address: '地址',
  phone: '电话',
  bank_name: '开户行',
  bank_account: '银行账号',
  email: '收票邮箱',
}
