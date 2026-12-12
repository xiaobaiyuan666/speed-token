/**
 * 上架审核页签显示口径：
 * - 「已驳回与下架」「免审抽查」「暂停待复核」平时常年为空：数量为 0 时不显示；
 *   数量还没加载出来（null / undefined）时照常显示；当前正停在这个页签（从链接直接进入）时照常显示。
 * - 顶部「今日系统上架 / 系统退回或驳回 / 转人工」统计全为 0 时不显示。
 */

/** 可隐藏页签：数量为 0 且不是当前页签时隐藏 */
export function showCountTab(count: number | null | undefined, active: boolean): boolean {
  if (active) return true
  if (count === null || count === undefined) return true
  return count > 0
}

/** 已驳回 + 已下架合计；任一数量没加载出来就记为未知 */
export function closedCount(rejected: number | null, delisted: number | null): number | null {
  if (rejected === null || delisted === null) return null
  return rejected + delisted
}

export interface AutoStats {
  auto_approved: number
  auto_returned: number
  to_manual: number
  reasons?: Record<string, number> | null
}

/** 今日自动处理统计是否有内容（全为 0 时不显示这一行） */
export function hasAutoStats(s: AutoStats | null | undefined): boolean {
  if (!s) return false
  if (s.auto_approved || s.auto_returned || s.to_manual) return true
  return Object.values(s.reasons ?? {}).some((n) => n > 0)
}

/* ---------- 页面改名「挂牌管理」，默认打开「在售」 ---------- */

export type ReviewsTab = 'pending' | 'listed' | 'paused' | 'closed' | 'audits' | 'paused-review'
const REVIEWS_TABS: ReviewsTab[] = ['pending', 'listed', 'paused', 'closed', 'audits', 'paused-review']

/** 不带 tab 时的默认页签（地址栏里省略 tab 的那个） */
export const REVIEWS_DEFAULT_TAB: ReviewsTab = 'listed'

/**
 * 进入页面时的页签：地址栏 tab 合法就用它（待办、上线准备带 ?tab=pending）；不带 tab 时默认「在售」，
 * 但带 ?id=rev_…（审核单，如全局搜索）的旧链接仍落在「待审核」。
 */
export function reviewsInitialTab(query: { tab?: unknown; id?: unknown }): ReviewsTab {
  const t = String(query.tab ?? '')
  if ((REVIEWS_TABS as string[]).includes(t)) return t as ReviewsTab
  if (typeof query.id === 'string' && query.id.startsWith('rev_')) return 'pending'
  return REVIEWS_DEFAULT_TAB
}
