import type { CallLogDetail, LogLineItem } from '../../../api/console/usage'
import type { QuoteRow } from '../../../api/market'

type Original = Pick<CallLogDetail, 'listing_id' | 'listing_short_code'>
type Identity = Pick<QuoteRow, 'listing_id' | 'short_code' | 'mine' | 'can_buy'>

/** 只允许实际成交的挂牌再次接入。不能根据卖家名称、短码或试算排名替换原单。 */
export function deliveredQuote<T extends Identity>(original: Original, quotes: readonly T[]) {
  if (!original.listing_id || !original.listing_short_code) return null
  const matches = quotes.filter(q => q.short_code === original.listing_short_code)
  return matches.length === 1 && matches[0].listing_id === original.listing_id ? matches[0] : null
}

/** 与原始消费金额比较，已发生的售后退款不影响挂牌定价。 */
export function estimateChange(original: number, estimate: bigint | null) {
  if (estimate === null || !Number.isSafeInteger(original) || original < 0) return null
  const diff = estimate - BigInt(original)
  return { direction: diff > 0n ? '多' : diff < 0n ? '少' : '持平', amount: diff < 0n ? -diff : diff }
}

const fields = [
  ['input', '输入'], ['output', '输出'], ['cache_read', '缓存读'], ['cache_write', '缓存写'],
] as const

/** 仅比较能从原账单还原的计价项。预估总额还会受附加量和缓存计价影响。 */
export function compareRates(items: readonly LogLineItem[], rates: Record<LogLineItem['item'], number>) {
  return fields.flatMap(([item, label]) => {
    const rows = items.filter(it => it.item === item && it.tokens > 0)
    if (rows.length !== 1) return []
    const before = rows[0].unit_price_micros_per_m
    const now = rates[item]
    if (![before, now].every(value => Number.isSafeInteger(value) && value >= 0)) return []
    return [{ item, label, before, now, direction: now === before ? '持平' : now > before ? '上调' : '下调' }]
  })
}
