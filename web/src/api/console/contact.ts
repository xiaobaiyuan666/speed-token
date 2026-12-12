/** 联系平台：留言自动带当前页面与对象编号，运营回复以站内信发回。server/internal/report/contact.go */
import { http, type RequestOptions } from '../http'
import type { ID, ISOTime } from '../types'

export type ContactTopic =
  | 'recharge'
  | 'call_error'
  | 'account_security'
  | 'complaint'
  | 'sell_frozen'
  | 'catalog'
  | 'listing_limit'
  | 'listing_pause'
  | 'settlement'
  | 'invoice'
  | 'kyc'
  | 'other'

/** 主题（下拉按这个顺序）：买家常用的排前面，卖家类其后，「其他」最后。与 server/internal/report/contact.go 同步 */
export const CONTACT_TOPICS: Record<ContactTopic, string> = {
  recharge: '充值与退款',
  call_error: '调用报错',
  account_security: '账号与安全',
  complaint: '投诉与申诉',
  sell_frozen: '卖出能力冻结',
  catalog: '目录里没有的模型',
  listing_limit: '在售挂牌上限',
  listing_pause: '挂牌被运营暂停',
  settlement: '对账与结算',
  invoice: '开票',
  kyc: '实名认证',
  other: '其他',
}

export interface ContactItem {
  id: ID
  topic: ContactTopic
  topic_label: string
  page: string
  object_ref: string | null
  body: string
  status: 'open' | 'replied' | 'closed'
  reply: string | null
  handled_at: ISOTime | null
  created_at: ISOTime
  user_id?: ID
  user_name?: string
}

export const createContact = (body: { topic: ContactTopic; page: string; object_ref?: string; body: string }, o?: RequestOptions) =>
  http.post<{ id: ID; status: string; message: string }>('/console/contact', body, o)
export const listMyContacts = (o?: RequestOptions) => http.get<{ items: ContactItem[] }>('/console/contact', o)
