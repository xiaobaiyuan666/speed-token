import type { ComparisonHistory } from '../../../api/console/usage-compare'
import type { QuoteRow } from '../../../api/market'
import type { estimate, EstimateQuote } from '../../public/ModelDetail/quoteEstimate'

type Offer = EstimateQuote & Pick<QuoteRow, 'per_request_overhead_max_micros' | 'verify_status'>
export interface Comparison<T = QuoteRow> {
  rows: { quote: T; total: bigint; saving: bigint; extra: bigint; upper: bigint | null; fallback: boolean }[]
  skipped: { quote: T; reason: string }[]
}

// 任一组无法计价时整份报价退出排名，不能用部分请求对比整批历史扣费。
export async function compareBatch<T extends Offer>(history: ComparisonHistory, quotes: T[],
  maxOutput: number | null, price: typeof estimate, signal: AbortSignal): Promise<Comparison<T>> {
  if (history.over_limit || !history.kind || history.calls < 1 || !/^\d+$/.test(history.cost_micros)
    || history.groups.reduce((n, g) => n + g.calls, 0) !== history.calls) throw new Error('历史用量不完整')
  const batch = history.kind !== 'chat'
  const cost = BigInt(history.cost_micros)
  const result: Comparison<T> = { rows: [], skipped: [] }
  let steps = 0
  for (const quote of quotes) {
    if (quote.verify_status !== 'verified') {
      result.skipped.push({ quote, reason: '尚未通过验真或正在复验' })
      continue
    }
    let total = 0n, extra = 0n, fallback = false, reason = ''
    for (const group of history.groups) {
      if (++steps % 8192 === 0) await new Promise<void>(done => setTimeout(done, 0))
      if (signal.aborted) throw new Error('已取消比价')
      const line = price(quote, { ...group, batch, maxOutput })
      if (line.total === null) {
        reason = line.reason
        break
      }
      total += line.total
      extra += line.extra * BigInt(group.calls)
      fallback ||= line.fallback
    }
    if (reason) {
      result.skipped.push({ quote, reason })
      continue
    }
    const max = quote.per_request_overhead_max_micros
    const limit = quote.overhead_bearer === 'buyer' && max != null && Number.isSafeInteger(max)
      ? BigInt(max) * BigInt(history.calls) : 0n
    result.rows.push({ quote, total, extra, saving: cost - total, fallback, upper: limit > extra ? total + limit - extra : null })
  }
  result.rows.sort((a, b) => a.total === b.total ? 0 : a.total < b.total ? -1 : 1)
  return result
}
