/**
 * 收入页页签：3 个页签 flow（收入明细）/ payouts（结算与转入记录）/ statements（对账单）。
 * 老地址里的 tab=requests、tab=transfers（原「结算申请」「转入记录」页签，站内信、待办、后端 help 都可能带）照旧可用：
 * 落到「结算与转入记录」并选好方式。
 */
export type TabKey = 'flow' | 'payouts' | 'statements'
export type PayoutKind = 'requests' | 'transfers'
export const TAB_KEYS = ['flow', 'payouts', 'statements'] as const

export function parseTab(t: unknown): { tab: TabKey; kind?: PayoutKind } | null {
  if (t === 'requests' || t === 'transfers') return { tab: 'payouts', kind: t }
  return TAB_KEYS.includes(t as TabKey) ? { tab: t as TabKey } : null
}

/** 地址栏没写 tab 时：带 statement= 落对账单，带 invoice= 落结算与转入记录·结算到银行，其余落收入明细 */
export function initialTab(query: { tab?: unknown; statement?: unknown; invoice?: unknown }): { tab: TabKey; kind: PayoutKind } {
  const p = parseTab(query.tab)
  const hasInvoice = typeof query.invoice === 'string'
  const tab: TabKey = p?.tab ?? (typeof query.statement === 'string' ? 'statements' : hasInvoice ? 'payouts' : 'flow')
  return { tab, kind: p?.kind ?? (hasInvoice ? 'requests' : 'transfers') }
}
