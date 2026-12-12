/**
 * 管理端「买家开票」：财务批量导出给开票平台、回填发票号、退回、冲红 / 改开已处理。开具保留人工。
 * 字段以后端为准：server/internal/billing/buyerbill/http.go。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID } from '../types'
import type { BuyerBill } from '../console/billing'

export type { BuyerBill }

export type BuyerInvoiceTab = 'requested' | 'exported' | 'issued' | 'returned' | 'red' | 'all'

export interface BuyerInvoicePage {
  items: BuyerBill[]
  total: number
  page: number
  page_size: number
  /** 当前筛选下开票金额合计 */
  amount_micros: number
  /** 各页签条数 */
  counts: Partial<Record<BuyerInvoiceTab, number>>
  /** 在线申请开票是否开放（buyer_invoice_enabled；账单每月照常生成） */
  enabled: boolean
}

export const listBuyerInvoices = (q: { status?: BuyerInvoiceTab; month?: string; keyword?: string; page?: number; page_size?: number }, opts?: RequestOptions) =>
  http.get<BuyerInvoicePage>('/admin/buyer-invoices', { ...opts, query: { ...q } })
/** 不带 ids = 全部已申请（最多 500 张） */
export const exportBuyerInvoices = (ids?: ID[]) =>
  http.post<{ batch: string; count: number; download_url: string }>('/admin/buyer-invoices/export', { ids: ids ?? [] })
export const batchCSVURL = (batch: string) => `/api/admin/buyer-invoices/batches/${encodeURIComponent(batch)}`
export const issueBuyerInvoice = (id: ID, body: { invoice_no: string; file_id?: string }) => http.post<BuyerBill>(p`/admin/buyer-invoices/${id}/issue`, body)
export const returnBuyerInvoice = (id: ID, body: { reason: string }) => http.post<BuyerBill>(p`/admin/buyer-invoices/${id}/return`, body)
export const redDoneBuyerInvoice = (id: ID, body: { note: string; invoice_no?: string; file_id?: string }) =>
  http.post<BuyerBill>(p`/admin/buyer-invoices/${id}/red-done`, body)
