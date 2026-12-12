/**
 * 资产详情页签（整体体验优化）：原 4 个页签（挂牌 / 验真报告 / 审核记录 / 版本历史）收成 3 个：
 * listings（挂牌与价格）/ records（运行记录：验真报告、审核记录、版本历史用分段切换，log=reports|reviews|versions）/ settings（接入配置）。
 * 地址栏 ?tab=…&log=…；老值 tab=reports|reviews|versions（原页签名）照旧可用：落到运行记录并选好对应列表。
 * 上游平台的分组资产多一个 cost（成本与同步）页签，只在资产有 platform_id 时显示（AssetDetail.vue 判断；地址栏带 tab=cost 但不是平台资产时落回挂牌与价格）。
 * 页内原来写 tab = 'reports' 的地方（查看验真报告、申请重新验真）也走 resolveTab，同样落到运行记录 · 验真报告。
 */
export type PageTab = 'listings' | 'records' | 'settings' | 'cost'
export type LogKind = 'reports' | 'reviews' | 'versions'
/** 可以跳转到的目标：新页签名，或老页签名（= 运行记录里的某个列表） */
export type TabTarget = PageTab | LogKind
/** 修改配置弹窗的分栏（弹窗本身不变，只是可以直接打开到某一栏） */
export type ConfigTab = 'basic' | 'url' | 'proxy' | 'listing' | 'policy'

export const PAGE_TABS = ['listings', 'records', 'settings', 'cost'] as const
export const LOG_KINDS = ['reports', 'reviews', 'versions'] as const
export const DEFAULT_LOG: LogKind = 'reports'

export interface TabState {
  tab: PageTab
  log: LogKind
}

/** 地址栏参数可能是数组（?tab=a&tab=b），取第一个字符串 */
function first(v: unknown): string | undefined {
  if (Array.isArray(v)) v = v[0]
  return typeof v === 'string' ? v : undefined
}

function asLog(v: unknown): LogKind | undefined {
  const s = first(v)
  return LOG_KINDS.includes(s as LogKind) ? (s as LogKind) : undefined
}

/** 跳到某个目标：老页签名映射到运行记录 + 对应列表；新页签名保留当前列表 */
export function resolveTab(t: TabTarget, curLog: LogKind = DEFAULT_LOG): TabState {
  if (LOG_KINDS.includes(t as LogKind)) return { tab: 'records', log: t as LogKind }
  return { tab: PAGE_TABS.includes(t as PageTab) ? (t as PageTab) : 'listings', log: curLog }
}

/** 从地址栏读页签；不认识的值落默认（挂牌与价格 / 验真报告） */
export function parseTabQuery(query: { tab?: unknown; log?: unknown }): TabState {
  const t = first(query.tab)
  const log = asLog(query.log) ?? DEFAULT_LOG
  if (t && (LOG_KINDS as readonly string[]).includes(t)) return resolveTab(t as LogKind)
  if (t && (PAGE_TABS as readonly string[]).includes(t)) return { tab: t as PageTab, log }
  return { tab: 'listings', log }
}

/**
 * 把页签写回地址栏：保留其他参数；默认页签不写 tab；log 只在运行记录下写。
 * 返回新的 query 对象（给 router.replace 用）。
 */
export function tabQuery(state: TabState, query: Record<string, unknown>): Record<string, unknown> {
  const q: Record<string, unknown> = { ...query }
  delete q.tab
  delete q.log
  if (state.tab !== 'listings') q.tab = state.tab
  if (state.tab === 'records') q.log = state.log
  return q
}

export function sameTabState(a: TabState, b: TabState): boolean {
  return a.tab === b.tab && a.log === b.log
}
