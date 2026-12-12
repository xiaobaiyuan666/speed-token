/**
 * 管理端全局搜索：GET /api/admin/search?q=，后端按角色只查能看的表，最多 20 条。
 * 落点由 utils/admin-search.ts searchTarget 按 type 拼（带 ?id= 打开对应抽屉）。
 */
import { http, type RequestOptions } from '../http'
import type { ISOTime } from '../types'

export type SearchHitType =
  | 'user'
  | 'kyc'
  | 'listing'
  | 'review'
  | 'recharge_order'
  | 'refund'
  | 'settlement_request'
  | 'statement'
  | 'dispute'
  | 'risk_event'
  | 'content_hit'
  | 'case'
  | 'trust_appeal'
  | 'supplier_app'
  | 'request'
  /** 系统设置的业务规则项，前端按中文名、说明本地匹配（仅超管；后端不返回这一类），id 是设置键 */
  | 'setting'

export interface SearchHit {
  type: SearchHitType
  /** 对应页面抽屉认的编号（充值订单是订单号，调用记录是请求 ID） */
  id: string
  title: string
  sub: string
  at?: ISOTime
}

export const searchAdmin = (q: string, opts?: RequestOptions) => http.get<{ items: SearchHit[] }>('/admin/search', { ...opts, query: { q } })
