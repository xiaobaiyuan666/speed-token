/**
 * 卖家概览「我的价格在市场里的位置」的结论。
 * 市场最低价就是我的挂牌 →「最低价 ✓」；否则按综合单价（输入价 × 权重 + 输出价 × 权重，权重取行情接口 composite_weights）
 * 比较：贵不到 1% 写「和最低价持平」，否则「比最低贵 x%」（向下取整）。市场没有最低价时为「—」。
 */
export interface Verdict {
  text: string
  tone: 'ok' | 'warn' | 'flat' | 'none'
}

export function priceVerdict(
  mine: { in: number; out: number; shortCode?: string | null },
  market: { in: number | null; out: number | null; listing?: string | null } | null,
  w: { in: number; out: number },
): Verdict {
  if (!market || market.in == null || market.out == null) return { text: '—', tone: 'none' }
  if (mine.shortCode && market.listing === mine.shortCode) return { text: '最低价 ✓', tone: 'ok' }
  const minC = market.in * w.in + market.out * w.out
  const myC = mine.in * w.in + mine.out * w.out
  const pct = minC > 0 ? Math.floor(((myC - minC) / minC) * 100 + 1e-9) : 0 // 加一点余量，免得 20% 算成 19.999…
  return pct < 1 ? { text: '和最低价持平', tone: 'flat' } : { text: `比最低贵 ${pct}%`, tone: 'warn' }
}
