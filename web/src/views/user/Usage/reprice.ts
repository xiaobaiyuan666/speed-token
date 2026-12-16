import type { CallLogDetail } from '../../../api/console/usage'
import type { Workload } from '../../public/ModelDetail/quoteEstimate'

const validCount = (value: number) => Number.isSafeInteger(value) && value >= 0
const inputOrder = ['cache_write', 'input', 'cache_read'] as const

/** 用已入账的计费分项还原一次请求，当前挂牌的附加成本由 estimate 单独计算。 */
export function repriceWorkload(d: Pick<CallLogDetail,
  'success' | 'billing_state' | 'usage_source' | 'call_type' | 'input_tokens' | 'output_tokens' |
  'cache_read_tokens' | 'cache_write_tokens' | 'overhead_tokens' | 'overhead_bearer' | 'items'
>): Workload | null {
  // 平台改判时缓存量已经按比例调整。直接用账单，不能再用原始上游或平台计数替换。
  const charged = d.billing_state === 'charged' && d.usage_source === 'upstream'
  const rebilled = d.billing_state === 'charged_platform' && d.usage_source === 'platform'
  if (d.success !== true || (!charged && !rebilled)) return null

  const batch = d.call_type === 'embeddings' || d.call_type === 'rerank'
  if (!batch && !['chat', 'messages', 'responses'].includes(d.call_type)) return null
  const tokens = { input: d.input_tokens, cache_read: d.cache_read_tokens, cache_write: d.cache_write_tokens }
  const output = d.output_tokens
  if (![...Object.values(tokens), output].every(validCount)) return null
  // 向量与重排在服务端已经把缓存并入普通输入，只按输入计费。
  if (batch && (output || tokens.cache_read || tokens.cache_write)) return null

  const total = tokens.input + tokens.cache_read + tokens.cache_write
  if (!Number.isSafeInteger(total) || total === 0) return null
  const bearer = d.overhead_bearer
  const overhead = d.overhead_tokens === undefined && bearer == null ? 0 : d.overhead_tokens
  if (overhead === undefined || !validCount(overhead)) return null
  if (bearer !== 'buyer' && bearer !== 'seller' && (bearer != null || overhead > 0)) return null

  // 卖家承担时已净扣。买家承担时按历史价格重放 overhead.Deduct 的扣减顺序，
  // 高价优先，同价按缓存写、普通输入、缓存读。只有一项有用量时无需历史单价。
  if (bearer === 'buyer' && overhead > 0) {
    if (overhead >= total) return null
    const parts = inputOrder.filter(key => tokens[key] > 0)
    if (parts.length > 1) {
      if (!Array.isArray(d.items)) return null
      const prices = { input: 0, cache_read: 0, cache_write: 0 }
      for (const key of parts) {
        const rows = d.items.filter(row => row?.item === key)
        if (rows.length !== 1 || rows[0].tokens !== tokens[key] || !validCount(rows[0].unit_price_micros_per_m)) return null
        prices[key] = rows[0].unit_price_micros_per_m
      }
      parts.sort((a, b) => prices[b] - prices[a])
    }
    let remaining = overhead
    for (const key of parts) {
      const take = Math.min(tokens[key], remaining)
      tokens[key] -= take
      remaining -= take
    }
  }

  const read = tokens.cache_read
  const write = tokens.cache_write
  const work = { input: tokens.input + read + write, output, read, write, calls: 1 }
  return batch ? { ...work, batch: true } : work
}
