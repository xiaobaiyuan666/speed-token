/**
 * 用户详情抽屉的「相关记录」：查一个人的充值、退款、调用、争议、风控、调账，不用再复制编号到各页粘贴。
 * 每个链接带 ?user=usr_…，对应页面初始化时读取作为筛选（RechargeOrders、Users/LogsTab、Disputes、Risk、Adjustments）。
 * 按目标页的角色过滤（与路由 meta.roles 一致）；纯函数，便于 node --test。
 * 卖家（开通过卖出：已通过、冻结、退出中、已退出）多给一个「作为卖家被调用的记录」（调用查询按卖家筛，?seller=usr_…），原「调用记录」改称「作为买家的调用记录」。
 * 另：抽屉标题显示企业名称（已通过企业实名）或脱敏手机号，用户编号放在后面（drawerTitle）。
 */
import type { AdminRole } from '../../../api/types'

export interface RelatedLink {
  key: string
  label: string
  to: string
}

/** 开通过卖出的卖出状态（这些用户可能有作为卖家被调用的记录） */
const SELLER_STATUSES = ['approved', 'frozen', 'exiting', 'exited']
export const isSellerStatus = (s?: string | null): boolean => !!s && SELLER_STATUSES.includes(s)

export function relatedLinks(userId: string, hasRole: (roles?: AdminRole[]) => boolean, opts: { isSeller?: boolean } = {}): RelatedLink[] {
  const u = encodeURIComponent(userId)
  const all: (RelatedLink & { roles?: AdminRole[] })[] = [
    { key: 'recharge', label: '充值记录', to: `/admin/recharge-orders?tab=all&user=${u}`, roles: ['finance'] },
    { key: 'refunds', label: '退款记录', to: `/admin/recharge-orders?tab=refunds&user=${u}`, roles: ['finance'] },
    { key: 'logs', label: opts.isSeller ? '作为买家的调用记录' : '调用记录', to: `/admin/users?tab=logs&user=${u}` },
    ...(opts.isSeller ? [{ key: 'seller_logs', label: '作为卖家被调用的记录', to: `/admin/users?tab=logs&seller=${u}` }] : []),
    { key: 'disputes', label: '争议', to: `/admin/disputes?tab=all&user=${u}`, roles: ['ops', 'finance'] },
    { key: 'risk', label: '风控事件', to: `/admin/risk?view=all&user=${u}`, roles: ['ops', 'finance'] },
    { key: 'adjustments', label: '调账记录', to: `/admin/adjustments?user=${u}`, roles: ['finance'] },
  ]
  return all.filter((l) => hasRole(l.roles)).map(({ key, label, to }) => ({ key, label, to }))
}

/** 抽屉标题里的主名称：企业名称优先，其次脱敏手机号 */
export function drawerTitle(u: { enterprise_name?: string | null; phone_masked?: string | null } | null): string {
  if (!u) return '用户详情'
  return u.enterprise_name || u.phone_masked || '用户详情'
}
