/**
 * 卖家统一待办（草图 6.3）：GET /api/console/sell/todos 一次返回全部。
 * - todos 需要你处理（按紧急程度排好）；handling 系统正在帮你处理；banners 三类紧急横幅（被系统暂停、逾期欠款、卖出冻结）。
 * - retest_at：会自动重测的系统暂停挂牌 → 下一次自动重测时间（开关打开时才有）。
 */
import { http, type RequestOptions } from '../http'
import type { ISOTime, Micro } from '../types'
import type { OverviewTodo } from './overview'

export interface SellerBanner {
  type: 'paused_by_system' | 'arrears' | 'po_overdue' | 'sell_frozen'
  count?: number
  amount_micros?: Micro
  due_at?: ISOTime
  target: string
  note?: string
}

export interface SellerHandling {
  type: 'auto_retest' | 'statement_auto_locked'
  count: number
  next_at?: ISOTime
  target: string
  listing_id?: string
}

export interface SellerTodos {
  todos: OverviewTodo[]
  total: number
  handling: SellerHandling[]
  banners: SellerBanner[]
  is_supplier: boolean
  disputes_to_reply: number
  retest_at: Record<string, ISOTime>
  /** 暂停满多少天自动下架（设置项 pause_max_days） */
  pause_max_days: number
}

export const getSellerTodos = (opts?: RequestOptions) => http.get<SellerTodos>('/console/sell/todos', opts)
