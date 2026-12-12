/**
 * 顶栏全局搜索的纯函数：结果类型的中文名、落点（带 ?id= 直达抽屉）、输入提示、快捷键判断。
 * 不依赖 store，便于 node --test。
 */
import type { SearchHit, SearchHitType } from '../api/admin/search'
import type { SystemSetting } from '../api/admin/users'

/**
 * 在业务规则项里按中文名、说明匹配（超管才有；GlobalSearch 先去掉在其他分区编辑的项再传进来）。
 * 名称命中排在说明命中前面，最多 limit 条；落点是「系统设置 › 业务规则」并定位到该项。
 */
export function settingHits(items: Pick<SystemSetting, 'key' | 'label' | 'description'>[], q: string, limit = 5): SearchHit[] {
  const kw = q.trim().toLowerCase()
  if ([...kw].length < 2 || /^\d+$/.test(kw)) return []
  const byLabel = items.filter((s) => s.label.toLowerCase().includes(kw))
  const byDesc = items.filter((s) => !byLabel.includes(s) && s.description.toLowerCase().includes(kw))
  return [...byLabel, ...byDesc].slice(0, limit).map((s) => ({ type: 'setting' as const, id: s.key, title: s.label, sub: '系统设置 › 业务规则' }))
}

export const SEARCH_TYPE_LABEL: Record<SearchHitType, string> = {
  user: '用户',
  kyc: '实名',
  listing: '挂牌',
  review: '上架审核',
  recharge_order: '充值订单',
  refund: '退款',
  settlement_request: '结算申请',
  statement: '对账单',
  dispute: '争议',
  risk_event: '风控事件',
  content_hit: '内容安全',
  case: '违约认定',
  trust_appeal: '申诉',
  supplier_app: '供应商入驻',
  request: '调用记录',
  setting: '设置项',
}

/** 北京时间日期（YYYY-MM-DD），调用查询按这一天前后各一天查 */
function shanghaiDate(iso: string): string {
  const d = new Date(new Date(iso).getTime() + 8 * 3600_000)
  return Number.isNaN(d.getTime()) ? '' : d.toISOString().slice(0, 10)
}

/** 结果 → 落点（路径 + 查询参数） */
export function searchTarget(h: Pick<SearchHit, 'type' | 'id' | 'at'>): string {
  const id = encodeURIComponent(h.id)
  switch (h.type) {
    case 'user':
      return `/admin/users?id=${id}`
    case 'kyc':
      return `/admin/kyc?id=${id}`
    case 'listing':
    case 'review':
      return `/admin/reviews?id=${id}`
    case 'recharge_order':
      return `/admin/recharge-orders?id=${id}`
    case 'refund':
      return `/admin/recharge-orders?tab=refunds&id=${id}`
    case 'settlement_request':
      return `/admin/settlements?tab=requests&id=${id}`
    case 'statement':
      return `/admin/settlements?tab=statements&id=${id}`
    case 'dispute':
      return `/admin/disputes?id=${id}`
    case 'risk_event':
      return `/admin/risk?id=${id}`
    case 'content_hit':
      return `/admin/content-safety?id=${id}`
    case 'case':
      return `/admin/cases?id=${id}`
    case 'trust_appeal':
      return `/admin/seller-grades?tab=appeals&id=${id}`
    case 'supplier_app':
      return `/admin/suppliers?id=${id}`
    case 'request': {
      const date = h.at ? shanghaiDate(h.at) : ''
      return `/admin/users?tab=logs&id=${id}${date ? `&date=${date}` : ''}`
    }
    case 'setting':
      return `/admin/settings?tab=rules&key=${id}`
  }
}

/** 运行监控里自动处理对象类型（utils/auto-basis.ts OBJECT_TYPE_LABEL 的键）→ 全局搜索的结果类型，用同一套落点直达抽屉 */
const AUTO_OBJECT_HIT: Partial<Record<string, SearchHitType>> = {
  user: 'user',
  wallet: 'user',
  identity_verification: 'kyc',
  listing: 'listing',
  listing_review: 'review',
  recharge_order: 'recharge_order',
  recharge_refund: 'refund',
  settlement_request: 'settlement_request',
  statement: 'statement',
  dispute: 'dispute',
  risk_event: 'risk_event',
  trust_appeal: 'trust_appeal',
  supplier_application: 'supplier_app',
}

/**
 * 自动处理记录、复核申请里的对象编号 → 办理页面（带 ?id= 打开抽屉）；没有对应办理页的类型返回 null（只显示编号）。
 */
export function autoObjectTarget(objectType: string | null | undefined, objectId: string | null | undefined): string | null {
  const t = objectType ? AUTO_OBJECT_HIT[objectType] : undefined
  if (!t || !objectId) return null
  return searchTarget({ type: t, id: objectId })
}

/** 输入框下方的提示：认不出时告诉员工能输入什么 */
export const SEARCH_HINT = '可输入手机号、手机尾号 4 位、用户 ID、订单号、挂牌短码、结算申请 / 对账单 / 争议 / 风控 / 认定编号、请求 ID'

/** 前端先判断值不值得发请求（与后端 searchKind 同口径的粗筛）：空、单个字、不是 4 / 6 / 11 位的纯数字不发 */
export function searchable(q: string): boolean {
  const s = q.trim()
  if (!s) return false
  if (/^\d+$/.test(s)) return [4, 6, 11].includes(s.length)
  return [...s].length >= 2
}

/** 打开搜索的快捷键：「/」（焦点不在输入框里时）或 Ctrl / ⌘ + K */
export function isSearchShortcut(e: { key: string; ctrlKey?: boolean; metaKey?: boolean; target?: unknown }): boolean {
  if ((e.ctrlKey || e.metaKey) && (e.key === 'k' || e.key === 'K')) return true
  if (e.key !== '/') return false
  const t = e.target as { tagName?: string; isContentEditable?: boolean } | null | undefined
  const tag = (t?.tagName ?? '').toUpperCase()
  return !(tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || t?.isContentEditable)
}
