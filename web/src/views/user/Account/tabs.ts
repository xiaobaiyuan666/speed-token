/**
 * 账号页签「人工复核申请」多数用户用不到，只在用得上时显示——
 * 有可以申请复核的系统结论、有过申请记录、地址里已经是 ?tab=auto-reviews（站内信「申请人工复核」链接，带 object_type / object_id），
 * 或者本次打开页面后进过这个页签（切走后不消失）。计数还没取回来时不显示（深链接除外）；取数失败按没有处理。
 * 页签名称、key、顺序不变，老地址照旧可用。
 * 「开票信息」并入钱包「账单与发票」页签；/account?tab=invoice 由路由重定向到 /wallet?tab=bills&section=invoice。
 */

export const ACCOUNT_TABS = [
  { key: 'profile', title: '基本资料' },
  { key: 'kyc', title: '实名认证' },
  { key: 'notify', title: '通知设置' },
  { key: 'auto-reviews', title: '人工复核申请' },
] as const
export type AccountTabKey = (typeof ACCOUNT_TABS)[number]['key']

/** 地址里的 ?tab= 换成页签 key；不认识的落到基本资料 */
export function parseAccountTab(q: unknown): AccountTabKey {
  return ACCOUNT_TABS.find((t) => t.key === q)?.key ?? 'profile'
}

export interface AutoReviewPresence {
  /** 可以申请复核的系统结论条数；null = 还没取回来或取数失败 */
  eligible: number | null
  /** 过去的申请条数；null = 还没取回来或取数失败 */
  requests: number | null
}

/** 「人工复核申请」页签是否显示 */
export function showAutoReviewTab(current: AccountTabKey, presence: AutoReviewPresence, visited: boolean): boolean {
  if (current === 'auto-reviews' || visited) return true
  return (presence.eligible ?? 0) > 0 || (presence.requests ?? 0) > 0
}

/** 实际显示的页签（顺序不变，只按上面的规则收起「人工复核申请」） */
export function visibleAccountTabs(current: AccountTabKey, presence: AutoReviewPresence, visited: boolean) {
  const showAr = showAutoReviewTab(current, presence, visited)
  return ACCOUNT_TABS.filter((t) => t.key !== 'auto-reviews' || showAr)
}
