/**
 * 申诉快捷页签「未结」与原「处理中」是同一批数据，去掉「处理中」，件数挂到「未结」上。
 * 旧链接 ?status=processing（及 open / reviewing 等未结状态）一律落到「未结」。
 */
export const APPEAL_TABS = ['pending', 'closed', 'all'] as const
export type AppealTab = (typeof APPEAL_TABS)[number]

export function appealTabOf(v: unknown): AppealTab {
  const s = typeof v === 'string' ? v : Array.isArray(v) && typeof v[0] === 'string' ? v[0] : ''
  // 旧值 processing / open / reviewing 及其他未知值都落到「未结」
  return (APPEAL_TABS as readonly string[]).includes(s) ? (s as AppealTab) : 'pending'
}
