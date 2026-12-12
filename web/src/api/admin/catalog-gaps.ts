/**
 * 目录缺口与上新向导、用户留言。
 * 字段以后端为准：server/internal/catalog/gaps.go、report/contact.go。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Page, PageQuery } from '../types'
import type { ContactItem } from '../console/contact'

export type GapStatus = 'open' | 'added' | 'ignored'
export interface CatalogGap {
  name: string
  status: GapStatus
  /** 涉及卖家数 */
  sellers: number
  occurrences: number
  /** 有卖家主动申请加入目录 */
  requested: boolean
  notes: string[]
  first_seen_at: ISOTime
  last_seen_at: ISOTime
  model_code: string | null
  note: string | null
  handled_at: ISOTime | null
  /** 待处理缺口去掉前缀等写法差异后像目录里的哪个模型；旧后端没有 */
  suggestions?: { model_code: string; display_name: string }[]
}
export const listCatalogGaps = (q?: PageQuery & { status?: GapStatus }, o?: RequestOptions) =>
  http.get<Page<CatalogGap>>('/admin/catalog-gaps', { ...o, query: { ...q } })
export const ignoreCatalogGap = (name: string, note: string) => http.post<{ status: GapStatus }>(p`/admin/catalog-gaps/${name}/ignore`, { note })
export const reopenCatalogGap = (name: string) => http.post<{ status: GapStatus }>(p`/admin/catalog-gaps/${name}/reopen`, {})
/** 把上游模型名设为目录里某个模型的别名，缺口随即标「已收录」 */
export const aliasCatalogGap = (name: string, modelCode: string) =>
  http.post<{ status: GapStatus; model_code: string }>(p`/admin/catalog-gaps/${name}/alias`, { model_code: modelCode })

export interface OnboardingStep {
  key: 'created' | 'ref_price' | 'endpoint' | 'baseline_collected' | 'baseline_selected' | 'enabled'
  title: string
  done: boolean
  detail: string
  /** register_baseline：登记基线（向导内弹窗处理） */
  action?: 'edit' | 'endpoint' | 'register_baseline' | 'baseline' | 'enable'
  /** 这一步要调用真实接口、会花钱（运营手动触发，系统不自动做） */
  cost?: boolean
}
export interface Onboarding {
  model_code: string
  steps: OnboardingStep[]
  listable: boolean
  missing: string[]
  gap_sellers: number
}
export const getOnboarding = (code: string, o?: RequestOptions) => http.get<Onboarding>(p`/admin/models/${code}/onboarding`, o)

export const listContactRequests = (q?: PageQuery & { status?: 'open' | 'replied' | 'closed' }, o?: RequestOptions) =>
  http.get<Page<ContactItem>>('/admin/contact-requests', { ...o, query: { ...q } })
export const replyContactRequest = (id: ID, body: { reply: string; close?: boolean }) =>
  http.post<{ status: string }>(p`/admin/contact-requests/${id}/reply`, body)
