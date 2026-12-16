import type { Workload } from '../../public/ModelDetail/quoteEstimate'

export interface Offer {
  key: string
  name: string
  model?: string | null
  input: number | null
  output: number | null
  cacheRead?: number | null
  cacheWrite?: number | null
  fee: number | null
  inputOnly?: boolean
  cost?: { in: number | null; out: number | null; cache_read?: number | null; cache_write?: number | null }
  buyerOverhead?: boolean
  context?: number | null
  maxOutput?: number | null
  invalidPrice?: boolean
}

const valid = (n: number | null | undefined): n is number => n != null && Number.isSafeInteger(n) && n >= 0
const round = (v: bigint) => (v + 500_000n) / 1_000_000n

export function limitReason(usage: Workload, context?: number | null, maxOutput?: number | null) {
  if (usage.batch) return ''
  if (maxOutput && usage.output > maxOutput) return '预计输出超出模型或挂牌上限'
  if (context && usage.input + usage.output > context) return '预计用量超出上下文上限'
  return ''
}

/** 分账先对每笔服务费取整，再按调用次数合计。 */
export function splitEstimate(unit: bigint, calls: number, rate: number | null) {
  if (!valid(rate) || rate > 1_000_000 || !valid(calls) || !calls || unit < 0n) return null
  const perCall = round(unit * BigInt(rate))
  return { fee: perCall * BigInt(calls), income: (unit - perCall) * BigInt(calls) }
}

/** 使用单次四项计价与分账结果乘以调用次数，避免合计后再取整。缓存单价未单独设置时跟随输入价，上游成本未知时不能这样推断。 */
export function estimateUsage(offer: Offer, usage: Workload) {
  const { input, output, read, write, calls } = usage
  if (![input, output, read, write, calls].every(valid) || !calls || !input || read + write > input) return null
  if (offer.invalidPrice || (offer.inputOnly && (output || read || write))) return null
  if (limitReason(usage, offer.context, offer.maxOutput)) return null
  const tokens = [input - read - write, output, read, write]
  const amount = (prices: (number | null | undefined)[]) => {
    let numerator = 0n
    for (const [index, count] of tokens.entries()) {
      if (!count) continue
      const price = prices[index]
      if (!valid(price)) return null
      numerator += BigInt(count) * BigInt(price)
    }
    const unit = round(numerator)
    return unit <= 9_223_372_036_854_775_807n ? unit : null
  }
  const unit = amount([offer.input, offer.output, offer.cacheRead ?? offer.input, offer.cacheWrite ?? offer.input])
  if (unit === null) return null
  const n = BigInt(calls)
  const gross = unit * n
  const { fee = null, income = null } = splitEstimate(unit, calls, offer.fee) ?? {}
  const p = offer.cost
  const unitCost = p ? amount([p.in, p.out, p.cache_read, p.cache_write]) : null
  const cost = unitCost === null ? null : unitCost * n
  const profit = income === null || cost === null ? null : income - cost
  return { gross, fee, income, cost, profit }
}

export function estimate(offer: Offer, input: number, output: number) {
  return estimateUsage(offer, { input, output: offer.inputOnly ? 0 : output, read: 0, write: 0, calls: 1, batch: offer.inputOnly })
}
