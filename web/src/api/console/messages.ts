/**
 * 消息中心（/api/console/messages*）；顶栏铃铛读未读数。
 * 字段以后端为准：server/internal/notify/messages.go（messageDTO、messagePage、readResp）、kinds.go（kind 英文码、分类、工作台口径）。
 *
 * 工作台口径 side：买入 / 卖出 / 系统。后端 category 有四类（buy/sell/funds/system），
 * 资金类按关联单据拆开：充值、退款、余额预警、欠款归买入，对账单、结算、收入转入、明细暂挂归卖出。
 * 后端返回 `side`、`unread_by_side`，并支持 `?side=` 筛选；旧后端没有这些字段时用 `messageSide()` 按 kind 推导。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Page, PageQuery } from '../types'

export type MessageCategory = 'buy' | 'sell' | 'funds' | 'system'
export type MessageSide = 'buy' | 'sell' | 'system'

export const MESSAGE_CATEGORY_LABEL: Record<MessageCategory, string> = {
  buy: '买入',
  sell: '卖出',
  funds: '资金',
  system: '系统',
}

export const MESSAGE_SIDE_LABEL: Record<MessageSide, string> = {
  buy: '买入',
  sell: '卖出',
  system: '系统',
}

/** 资金类里归买入的事件（与 server/internal/notify/kinds.go fundsBuy 一致） */
const FUNDS_BUY_KINDS = new Set(['recharge_paid', 'refund_progress', 'refund_done', 'balance_alert', 'debt_blocked'])

export interface SiteMessage {
  id: ID
  /** 事件码，如 kyc_approved、recharge_paid（notify/kinds.go） */
  kind: string
  category: MessageCategory
  /** 工作台口径 */
  side?: MessageSide
  title: string
  content: string
  /** 点击跳转的前端路由，如 /account?tab=kyc */
  target: string | null
  read: boolean
  read_at: ISOTime | null
  created_at: ISOTime
}

export type UnreadBySide = Record<MessageSide, number>

export interface MessagePage extends Page<SiteMessage> {
  /** 全部分类的未读总数 */
  unread_count: number
  /** 按工作台口径的未读数（三个键恒在） */
  unread_by_side?: UnreadBySide
}

export interface ReadResp {
  updated: number
  unread_count: number
  unread_by_side?: UnreadBySide
}

/** 消息的工作台口径：优先用后端 side，没有时按 category / kind 推导 */
export function messageSide(m: Pick<SiteMessage, 'side' | 'category' | 'kind'>): MessageSide {
  if (m.side) return m.side
  if (m.category === 'buy' || m.category === 'sell' || m.category === 'system') return m.category
  return FUNDS_BUY_KINDS.has(m.kind) ? 'buy' : 'sell'
}

export interface MessageQuery extends PageQuery {
  category?: MessageCategory
  /** 与 category 同时给时取交集 */
  side?: MessageSide
  unread?: boolean
}

export const listMessages = (q?: MessageQuery, opts?: RequestOptions) =>
  http.get<MessagePage>('/console/messages', { ...opts, query: { ...q } })
/** 幂等；返回最新未读数 */
export const markMessageRead = (id: ID, opts?: RequestOptions) => http.post<ReadResp>(p`/console/messages/${id}/read`, undefined, opts)
/** 全部（或某分类、某工作台口径）标为已读 */
export const markAllMessagesRead = (category?: MessageCategory, opts?: RequestOptions, side?: MessageSide) =>
  http.post<ReadResp>('/console/messages/read-all', undefined, { ...opts, query: { category, side } })
