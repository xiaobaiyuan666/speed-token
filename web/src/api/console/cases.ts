/**
 * 认定程序卖家端：查看已披露的证据包、截止时间，期限内申诉（可要求复测），结案后看结论。
 * 草稿、撤销的程序卖家看不到（详情 404）。字段与管理端同一 DTO（server/internal/settlement/cases.go），
 * 卖家端不带 seller_name、opened_by、pause_ref、reviews、cancel、can、conclude_blocker；conclusion、outcome 只在结案（closed）后给。
 * 申诉附件先走 POST /api/console/files（purpose=evidence），把 key 放进 file_keys（最多 10 个）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, Page, PageQuery } from '../types'
import type { CaseDTO, CaseListItem, CaseStatus } from '../admin/cases'

export type { CaseDTO, CaseListItem, CaseStatus, CaseFile, CaseSample } from '../admin/cases'

export interface SellerCaseQuery extends PageQuery {
  status?: CaseStatus
  listing_id?: ID
  /** 1：只看未结案的（挂牌详情顶部提示） */
  active?: 1
}

export interface AppealReq {
  /** 5–5000 字 */
  text: string
  file_keys: string[]
  request_retest: boolean
}

export const listSellerCases = (q?: SellerCaseQuery, opts?: RequestOptions) =>
  http.get<Page<CaseListItem>>('/console/sell/cases', { ...opts, query: { ...q } })
export const getSellerCase = (id: ID, opts?: RequestOptions) => http.get<CaseDTO>(p`/console/sell/cases/${id}`, opts)
/** 截止前可再次提交（覆盖上一次）；截止后或已出结论 409 */
export const appealCase = (id: ID, body: AppealReq, opts?: RequestOptions) => http.post<CaseDTO>(p`/console/sell/cases/${id}/appeal`, body, opts)
