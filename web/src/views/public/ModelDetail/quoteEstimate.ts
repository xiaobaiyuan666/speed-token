import type { QuoteRow } from '../../../api/market'
import type { QuoteDelivery, QuoteDeliveryReport } from '../../../api/listing-delivery'

export interface Workload {
  input: number
  output: number
  read: number
  write: number
  calls: number
  batch?: boolean
  maxOutput?: number | null
}

export function workloadError(w: Workload): string {
  const { input, output, read, write, calls } = w
  if (![input, output, read, write].every(v => Number.isSafeInteger(v) && v >= 0)) return 'Token 数请填非负整数'
  if (input === 0) return '输入至少为 1 个 Token'
  if (read + write > input) return '缓存读写合计不能超过输入总量'
  if (!Number.isSafeInteger(calls) || calls < 1) return '调用次数请填正整数'
  return ''
}

export type EstimateQuote = Pick<QuoteRow, 'price_in_micros_per_m' | 'price_out_micros_per_m' |
  'cache_supported' | 'price_cache_read_micros_per_m' | 'price_cache_write_micros_per_m' |
  'overhead_bearer' | 'overhead_in_tokens' | 'per_request_overhead_micros' |
  'available_context_tokens' | 'can_buy' | 'mine'> & {
  promise?: Pick<NonNullable<QuoteRow['promise']>, 'context_length' | 'max_output'>
}

type Estimate = { reason: string; unit: null; total: null } |
  { reason: ''; unit: bigint; total: bigint; extra: bigint; fallback: boolean }

function unavailable(reason: string): Estimate {
  return { reason, unit: null, total: null }
}

const valid = (n: number) => Number.isSafeInteger(n) && n >= 0

/** 缓存无单独定价时，历史报价对比与按用量试算都按普通输入价处理。 */
export function quoteRates(q: EstimateQuote) {
  const input = q.price_in_micros_per_m
  return {
    input, output: q.price_out_micros_per_m,
    cache_read: q.cache_supported ? q.price_cache_read_micros_per_m ?? input : input,
    cache_write: q.cache_supported ? q.price_cache_write_micros_per_m ?? input : input,
  }
}

/** 复用挂牌的附加成本预估。普通四项按 money.Cost 每次合计后取整，避免跨请求合计再舍入。 */
export function estimate(q: EstimateQuote, w: Workload): Estimate {
  const error = workloadError(w)
  if (error) return unavailable(error)
  if (q.mine) return unavailable('自己的挂牌')
  if (!q.can_buy) return unavailable('暂不可选')
  // 网关对向量与重排按整批计量，单条上限不能拿整批总数判断。
  if (!w.batch) {
    const ctx = q.promise?.context_length
    const max = q.promise?.max_output
    if (ctx != null && ctx > 0 && w.input > ctx) return unavailable('输入超出卖家声明的上下文')
    if (max != null && max > 0 && w.output > max) return unavailable('预计输出超出卖家声明上限')
    if (w.maxOutput != null && w.maxOutput > 0 && w.output > w.maxOutput) return unavailable('预计输出超出模型上限')
    if (q.available_context_tokens != null && w.input + w.output > q.available_context_tokens)
      return unavailable('超出可用上下文')
  }
  const { input: pi, output: po, cache_read: pr, cache_write: pw } = quoteRates(q)
  if (![pi, po, pr, pw].every(valid)) return unavailable('单价不完整')
  const overhead = q.overhead_bearer === 'buyer' ? q.per_request_overhead_micros : 0
  if (overhead == null || !valid(overhead) || (q.overhead_bearer === 'buyer' && q.overhead_in_tokens == null))
    return unavailable('附加成本待实测')
  const base = BigInt(w.input - w.read - w.write) * BigInt(pi) + BigInt(w.output) * BigInt(po)
    + BigInt(w.read) * BigInt(pr) + BigInt(w.write) * BigInt(pw)
  const unit = (base + 500000n) / 1000000n + BigInt(overhead)
  if (unit > 9_223_372_036_854_775_807n) return unavailable('单次估算超过计费上限')
  const fallback = (w.read > 0 && (!q.cache_supported || q.price_cache_read_micros_per_m == null))
    || (w.write > 0 && (!q.cache_supported || q.price_cache_write_micros_per_m == null))
  return { reason: '', unit, total: unit * BigInt(w.calls), extra: BigInt(overhead), fallback }
}

export function rankedQuotes<T extends EstimateQuote>(quotes: T[], w: Workload) {
  return quotes.map(quote => ({ quote, cost: estimate(quote, w) })).sort((a,b) => {
    const left = a.cost.total
    const right = b.cost.total
    if (left === right) return 0
    if (left === null || (right !== null && left > right)) return 1
    return -1
  })
}

type OfferIdentity = Partial<Pick<QuoteRow, 'listing_id' | 'short_code' | 'model_param'>>

export function offerModel(q?: OfferIdentity) {
  if (!q?.short_code || !q.model_param?.endsWith('@' + q.short_code)) return ''
  return q.model_param.slice(0, -q.short_code.length - 1)
}

// 交付按同一模型、同一挂牌的最终请求计算。缺项和样本不足不能用计费成功率或平台探测填补。
export function indexDelivery(data: QuoteDeliveryReport, model: string) {
  if (!model || data?.model_code !== model || !Array.isArray(data.items) || !valid(data.min_samples)
    || Date.parse(data.as_of) - Date.parse(data.from) !== 7 * 86400_000) return
  const min = Math.max(1, data.min_samples)
  const rows = new Map<string, QuoteDelivery>()
  const codes = new Set<string>()
  for (const item of data.items) {
    if (!item?.listing_id || !item.short_code || rows.has(item.listing_id) || codes.has(item.short_code)
      || !valid(item.requests)) return
    const { delivered, requests, limited, stream_errors: stream, delivery_rate_ppm: rate } = item
    if (requests < min) {
      if ([delivered, limited, stream, rate].some(v => v !== null)) return
    } else if (delivered === null || limited === null || stream === null || rate === null ||
      ![delivered, limited, stream, rate].every(valid) || delivered + limited + stream > requests ||
      BigInt(rate) !== BigInt(delivered) * 1_000_000n / BigInt(requests)) return
    rows.set(item.listing_id, item)
    codes.add(item.short_code)
  }
  return { model, min, asOf: data.as_of, rows }
}

export type DeliveryIndex = ReturnType<typeof indexDelivery>

export function deliveryOf(q: OfferIdentity, index: DeliveryIndex) {
  if (!index || !q.listing_id || offerModel(q) !== index.model) return
  const row = index.rows.get(q.listing_id)
  if (row && row.short_code === q.short_code) return row
}

export function missingDelivery(row?: QuoteDelivery) {
  if (!row) return '暂无对应挂牌的交付记录'
  return row.requests ? '完整交付样本不足' : '近 7 天无买家请求'
}

export type QuotePriority = 'cost' | 'delivery' | 'success' | 'latency'
type Comparable = EstimateQuote & OfferIdentity & Pick<QuoteRow, 'sample_n_7d' | 'success_rate_7d_ppm' | 'ttft_p50_7d_ms' | 'per_request_overhead_max_micros'>
type Priced = Extract<Estimate, { total: bigint }>

/** 试算排序只用这份报价的买家请求。缺少实测的报价仍可按总价比较。 */
export function matchQuotes<T extends Comparable>(
  quotes: T[], usage: Workload, priority: QuotePriority, budget: bigint | null, minSamples: number,
  deliveryIndex?: DeliveryIndex,
) {
  const matches: { quote: T; cost: Priced; upper: bigint | null; measured: boolean; delivery?: QuoteDelivery }[] = []
  const skipped: { quote: T; reason: string; difference?: bigint }[] = []
  let cheapest: Priced | undefined
  let unmeasured = 0
  let affordable = 0
  for (const { quote, cost } of rankedQuotes(quotes, usage)) {
    if (cost.total === null) {
      skipped.push({ quote, reason: cost.reason })
      continue
    }
    const measured = quote.sample_n_7d >= minSamples
    const within = budget === null || cost.total <= budget
    if (within) affordable++
    const delivery = priority === 'delivery' ? deliveryOf(quote, deliveryIndex) : undefined
    const missing = priority === 'delivery' && delivery?.delivery_rate_ppm == null ? missingDelivery(delivery)
      : priority === 'success' && (!measured || quote.success_rate_7d_ppm == null) ? '买家成功率样本不足'
      : priority === 'latency' && (!measured || quote.ttft_p50_7d_ms == null) ? '买家首字延迟样本不足' : ''
    if (missing) {
      skipped.push({ quote, reason: missing })
      unmeasured++
      continue
    }
    cheapest ??= cost
    if (budget !== null && cost.total > budget) {
      skipped.push({ quote, reason: '超出预算', difference: cost.total - budget })
      continue
    }
    const max = quote.per_request_overhead_max_micros
    const upper = quote.overhead_bearer === 'buyer' && max != null && valid(max) && BigInt(max) > cost.extra
      ? cost.total + (BigInt(max) - cost.extra) * BigInt(usage.calls) : null
    matches.push({ quote, cost, upper, measured, delivery })
  }

  // 同一实测值下保留预估总价从低到高的顺序。
  if (priority === 'delivery') matches.sort((a, b) => b.delivery!.delivery_rate_ppm! - a.delivery!.delivery_rate_ppm!)
  if (priority === 'success') matches.sort((a, b) => b.quote.success_rate_7d_ppm! - a.quote.success_rate_7d_ppm!)
  if (priority === 'latency') matches.sort((a, b) => a.quote.ttft_p50_7d_ms! - b.quote.ttft_p50_7d_ms!)
  const gap = budget !== null && cheapest && cheapest.total > budget
    ? { total: cheapest.total, difference: cheapest.total - budget, calls: Number(budget / cheapest.unit) }
    : null
  return { matches, skipped, gap, unmeasured, affordable }
}
