/**
 * 「收入流水 › 按日汇总」的纯函数（GET /sell/income/daily）。不依赖别的模块，便于 node --test 直接测。
 */

export interface DailyStatusLike {
  holding_micros: number
  available_micros: number
  on_hold_micros: number
  in_statement_micros: number
  settled_micros: number
  reversed_micros: number
}

export interface StatusPart {
  key: 'holding' | 'available' | 'on_hold' | 'in_statement' | 'settled' | 'reversed'
  label: string
  micros: number
  color: 'gray' | 'arcoblue' | 'orange' | 'green' | 'cyan'
}

/** 各状态文案（与卖出收入流水派生标签一致） */
const PARTS: { key: StatusPart['key']; label: string; color: StatusPart['color'] }[] = [
  { key: 'holding', label: '观察期中', color: 'gray' },
  // 原叫「可用」，与页首「可用」卡片（现在还能支取的，已扣掉转入余额的部分）同名不同数；明细里是「这段时间里过了观察期的」
  { key: 'available', label: '已过观察期', color: 'arcoblue' },
  { key: 'on_hold', label: '暂停结算', color: 'orange' },
  { key: 'in_statement', label: '已出对账单', color: 'cyan' },
  { key: 'settled', label: '已结清', color: 'green' },
  { key: 'reversed', label: '已冲正', color: 'gray' },
]

/**
 * 一行的状态构成：只列金额不为 0 的；「已冲正」是全额冲正的原明细与冲正行相加，通常约为 0，
 * 不足 1 分（|x| < 10000 微元）时不列，免得出现「已冲正 ¥0.00」。
 */
export function statusParts(s: DailyStatusLike | null | undefined): StatusPart[] {
  if (!s) return []
  const out: StatusPart[] = []
  for (const p of PARTS) {
    const v = s[`${p.key}_micros` as keyof DailyStatusLike] ?? 0
    if (v === 0) continue
    if (p.key === 'reversed' && Math.abs(v) < 10_000) continue
    out.push({ ...p, micros: v })
  }
  return out
}

/** 行的唯一键：日期 + 挂牌（返还、调整没有挂牌）+ 模型 */
export function dailyRowKey(r: { day: string; listing_id: string | null; model_code: string | null }): string {
  return `${r.day}|${r.listing_id ?? '-'}|${r.model_code ?? '-'}`
}

/** 调整列：冲正（≤ 0）+ 返还、补偿、调整 */
export function adjustOf(r: { reversal_micros: number; adjustment_micros: number }): number {
  return (r.reversal_micros ?? 0) + (r.adjustment_micros ?? 0)
}

/** 日汇总按对账单归属日、挂牌、模型查分录。省略挂牌和模型只查无挂牌的调整。 */
export function drillQuery(r: { day: string; listing_id: string | null; model_code: string | null }) {
  return { day: r.day, ...(r.listing_id && { listing_id: r.listing_id }), ...(r.model_code && { model_code: r.model_code }) }
}

/** 逐笔调用按开始时间查，最多 31 天。直接使用已加载报表的日期，避免表单未提交或跨月后跳错区间。 */
export function callQuery(range: { from: string; to: string }, listingId?: string) {
  const { from, to } = range
  const earliest = new Date(Date.parse(to) - 30 * 86400000).toISOString().slice(0, 10)
  return { tab: 'logs', from: from < earliest ? earliest : from, to, ...(listingId && { listing_id: listingId }) }
}
