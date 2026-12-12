/**
 * 管理端「供应商入驻」（运营初审 → 财务复核；通过后一键生成采购单草稿）。
 * 字段以后端为准：server/internal/procurement/supplier.go。类型与卖家中心共用 api/console/sell-supplier.ts。
 * 角色：列表、详情、档案：运营、财务；初审、生成采购单草稿：运营；复核：财务（超管恒放行，但复核人不能是初审人）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, Page, PageQuery } from '../types'
import type { SupplierApp, SupplierAppBrief, SupplierAppStatus, SupplierProfile } from '../console/sell-supplier'
import type { Checklist, PODetail2 } from './procurement'

export type { SupplierApp, SupplierAppBrief, SupplierAppStatus, SupplierProfile }

export interface AdminAppQuery extends PageQuery {
  todo?: 'initial' | 'review'
  status?: SupplierAppStatus
  user_id?: ID
  q?: string
}
export const listAdminSupplierApps = (q: AdminAppQuery = {}, opts?: RequestOptions) =>
  http.get<Page<SupplierAppBrief>>('/admin/supplier-applications', { ...opts, query: { ...q } })
export const getAdminSupplierApp = (id: ID, opts?: RequestOptions) => http.get<SupplierApp>(p`/admin/supplier-applications/${id}`, opts)
/** 初审：pass 通过转财务复核；return 退回补充、reject 驳回（理由 5～500 字，供应商可见） */
export const initialSupplierApp = (id: ID, body: { action: 'pass' | 'return' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<SupplierApp>(p`/admin/supplier-applications/${id}/initial`, body, opts)
/** 复核：approve 通过（写供应商档案）；return、reject 同上 */
export const reviewSupplierApp = (id: ID, body: { action: 'approve' | 'return' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<SupplierApp>(p`/admin/supplier-applications/${id}/review`, body, opts)
export interface AppPOResult {
  purchase_order: PODetail2
  skipped: { line: number; model_code: string; reason: string }[]
}
/** 按当前档案生成采购单草稿；lines 选申请行（从 0 起），不填 = 全部 */
export const draftPOFromSupplierApp = (id: ID, lines?: number[], opts?: RequestOptions) =>
  http.post<AppPOResult>(p`/admin/supplier-applications/${id}/purchase-order`, lines ? { lines } : {}, opts)
export const listSupplierProfiles = (q: PageQuery = {}, opts?: RequestOptions) =>
  http.get<Page<SupplierProfile>>('/admin/supplier-profiles', { ...opts, query: { ...q } })

/** 审核抽屉顶部的核对清单（按实时数据，按当前员工判断回避） */
export const getSupplierAppChecklist = (id: ID, opts?: RequestOptions) => http.get<Checklist>(p`/admin/supplier-applications/${id}/checklist`, opts)
