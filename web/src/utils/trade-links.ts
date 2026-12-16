import { bjDate } from './content-safety'

/** 调用查询按北京时间定位原请求。冲正可能跨期，结算流水只按请求号查。 */
export function adminCallLink(requestId: string, requestTime: string) {
  return { path: '/admin/users', query: { tab: 'logs', id: requestId, date: bjDate(requestTime) } }
}

export function adminEntriesLink(requestId: string) {
  return { path: '/admin/settlements', query: { tab: 'entries', request_id: requestId } }
}

export function buyerCallLink(requestId: string, requestTime: string) {
  return { path: '/buy/usage', query: { request_id: requestId, date: bjDate(requestTime), detail: '1' } }
}
