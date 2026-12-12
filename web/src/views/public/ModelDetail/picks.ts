/**
 * 卖家报价的归纳与区分（纯逻辑，便于 node --test）：
 * - 归纳：从可调用、纯净计费、质量正常、近 7 天样本充足的挂牌里挑出「价格最低」「最稳定」「响应最快」三家（pickSellers）；
 * - 条件筛选：官方直连、声明不留存、纯净计费、支持缓存、工具调用稳定、优选卖家、企业实名（TRAITS、hasTrait），多选取交集；
 * - 每行一句与众不同之处：在哪一项上是第一，或样本较少（distinctText）。
 * 口径：除「声明不留存」来自卖家自报的数据政策外，其余都是平台实测或平台核验的结果；卖家不能自己写特点。
 * 样本口径：买家请求近 7 天满 50 次用买家口径；不满时用平台探测（满 50 次探测），两者都不满才算样本不足。
 * 样本不足的挂牌不参加「最稳定」「响应最快」的评选（几次调用碰巧全成功不算稳定），也不隐藏，行内如实标「样本较少」。
 */

/** 报价行里本文件用到的字段（QuoteRow 的子集） */
export interface PickRow {
  short_code: string
  mine: boolean
  can_buy: boolean
  source_tag: 'official' | 'relay'
  seller_kyc_type: 'none' | 'individual' | 'enterprise'
  overhead_bearer?: 'seller' | 'buyer' | null
  quality_tier: 'normal' | 'degraded' | 'fallback'
  cache_supported: boolean
  composite_micros_per_m: number
  is_lowest: boolean
  success_rate_7d_ppm: number | null
  ttft_p50_7d_ms: number | null
  sample_n_7d: number
  data_policy?: { retention: 'none' | 'temporary' | 'stored' | null } | null
  seller_grade?: { grade: string } | null
  seller_fold_key?: string
  /** 近 7 天平台探测的成功率 / 首字延迟 / 次数；买家样本不足时评选与文字用它 */
  probe_success_rate_7d_ppm?: number | null
  probe_ttft_p50_7d_ms?: number | null
  probe_n_7d?: number
  /** 近 7 天工具调用正确率达到稳定线且样本够 */
  tool_stable?: boolean
}

/** 近 7 天买家请求数达到这个数才参加「最稳定」「响应最快」的评选 */
export const PICK_MIN_SAMPLES = 50
/** 可调用的挂牌达到这个数才显示归纳卡（一两家时直接看表就够了） */
export const PICK_MIN_ROWS = 3

export type PickKind = 'lowest' | 'stable' | 'fast'
export const PICK_TITLE: Record<PickKind, string> = { lowest: '价格最低', stable: '最稳定', fast: '响应最快' }

export interface SellerPick<T extends PickRow = PickRow> {
  kind: PickKind
  row: T
  /** 比最低价高出的比例（ppm）；就是最低价那一家或算不出时为 null */
  aboveLowestPpm: number | null
}

const callable = (q: PickRow) => !q.mine && q.can_buy
const clean = (q: PickRow) => q.overhead_bearer !== 'buyer'
/** 参加评选：可调用、纯净计费、近 1 小时质量档位正常 */
const eligible = (q: PickRow) => callable(q) && clean(q) && q.quality_tier === 'normal'
/** 买家请求样本够 */
export const enoughBuyerSamples = (q: PickRow) => q.sample_n_7d >= PICK_MIN_SAMPLES
/** 参加「最稳定」「响应最快」评选的样本条件：买家请求够，或平台探测够 */
export const enoughSamples = (q: PickRow) => enoughBuyerSamples(q) || (q.probe_n_7d ?? 0) >= PICK_MIN_SAMPLES
/** 评选用的近 7 天成功率 / 首字延迟：买家样本够用买家口径，否则用平台探测 */
export const pickSuccess = (q: PickRow): number | null => (enoughBuyerSamples(q) ? q.success_rate_7d_ppm : null) ?? q.probe_success_rate_7d_ppm ?? null
export const pickTtft = (q: PickRow): number | null => (enoughBuyerSamples(q) ? q.ttft_p50_7d_ms : null) ?? q.probe_ttft_p50_7d_ms ?? null

function best<T extends PickRow>(rows: T[], better: (a: T, b: T) => number): T | null {
  let top: T | null = null
  for (const r of rows) if (!top || better(r, top) < 0 || (better(r, top) === 0 && r.composite_micros_per_m < top.composite_micros_per_m)) top = r
  return top
}

/** 三张归纳卡；可调用的挂牌不到 PICK_MIN_ROWS 家返回空数组。同一家可以同时是几项第一（如实显示） */
export function pickSellers<T extends PickRow>(items: T[]): SellerPick<T>[] {
  if (items.filter(callable).length < PICK_MIN_ROWS) return []
  const pool = items.filter(eligible)
  if (!pool.length) return []
  const lowest = pool.find((q) => q.is_lowest) ?? best(pool, (a, b) => a.composite_micros_per_m - b.composite_micros_per_m)
  const sampled = pool.filter(enoughSamples)
  const stable = best(
    sampled.filter((q) => pickSuccess(q) !== null),
    (a, b) => pickSuccess(b)! - pickSuccess(a)!,
  )
  const fast = best(
    sampled.filter((q) => pickTtft(q) !== null),
    (a, b) => pickTtft(a)! - pickTtft(b)!,
  )
  const base = lowest?.composite_micros_per_m ?? 0
  const above = (r: T) =>
    !lowest || r.short_code === lowest.short_code || !(base > 0) ? null : Math.max(0, Math.round(((r.composite_micros_per_m - base) * 1_000_000) / base))
  const out: SellerPick<T>[] = []
  if (lowest) out.push({ kind: 'lowest', row: lowest, aboveLowestPpm: null })
  if (stable) out.push({ kind: 'stable', row: stable, aboveLowestPpm: above(stable) })
  if (fast) out.push({ kind: 'fast', row: fast, aboveLowestPpm: above(fast) })
  return out
}

/** 「比最低价高 12%」；不到 1% 写「与最低价相近」；null 返回空串 */
export function aboveLowestText(ppm: number | null): string {
  if (ppm === null) return ''
  const pct = Math.round(ppm / 10_000)
  return pct < 1 ? '与最低价相近' : `比最低价高 ${pct}%`
}

/* ---- 条件筛选 ---- */

export type TraitKey = 'official' | 'no_retention' | 'clean' | 'cache' | 'tool_stable' | 'preferred' | 'enterprise'

export const TRAITS: { key: TraitKey; label: string; hint: string }[] = [
  { key: 'official', label: '官方直连', hint: '接口地址是模型厂商的官方端点，请求不经过中转站' },
  { key: 'no_retention', label: '声明不留存', hint: '卖家声明不留存请求与响应内容；这一项是卖家自报，平台无法核实' },
  { key: 'clean', label: '纯净计费', hint: '平台实测没有附加提示词，或附加部分由平台扣除、不计入费用' },
  { key: 'cache', label: '支持缓存', hint: '支持提示词缓存，命中缓存的输入按缓存价计费' },
  { key: 'tool_stable', label: '工具调用稳定', hint: '近 7 天买家请求返回的工具调用里，格式正确（工具名在请求声明内、参数是合法 JSON）的比例达到稳定线，且样本充足；适合编程代理' },
  { key: 'preferred', label: '优选卖家', hint: '近 30 天各项客观指标都达到优选线' },
  { key: 'enterprise', label: '企业实名', hint: '卖家以企业身份完成实名认证' },
]

export function hasTrait(q: PickRow, k: TraitKey): boolean {
  switch (k) {
    case 'official':
      return q.source_tag === 'official'
    case 'no_retention':
      return q.data_policy?.retention === 'none'
    case 'clean':
      return clean(q)
    case 'cache':
      return q.cache_supported
    case 'tool_stable':
      return q.tool_stable === true
    case 'preferred':
      return q.seller_grade?.grade === 'preferred'
    case 'enterprise':
      return q.seller_kyc_type === 'enterprise'
  }
}

/** 多选取交集；一个都没选时全部通过 */
export const matchTraits = (q: PickRow, keys: readonly TraitKey[]) => keys.every((k) => hasTrait(q, k))

/** 每个条件有多少家符合（筛选条上的数字；按当前模型的全部挂牌算，不随已选条件变） */
export function traitCounts(items: PickRow[]): Record<TraitKey, number> {
  const out = { official: 0, no_retention: 0, clean: 0, cache: 0, tool_stable: 0, preferred: 0, enterprise: 0 }
  for (const q of items) for (const t of TRAITS) if (hasTrait(q, t.key)) out[t.key]++
  return out
}

/* ---- 每行一句与众不同之处 ---- */

const DISTINCT: Record<PickKind, string> = { lowest: '本模型价格最低', stable: '近 7 天成功率最高', fast: '近 7 天首字延迟最低' }

/** 这一行在哪几项上是第一；没有第一、样本又不足时写「样本较少」；都没有返回空串 */
export function distinctText(q: PickRow, picks: SellerPick[]): string {
  const firsts = picks.filter((p) => p.row.short_code === q.short_code).map((p) => DISTINCT[p.kind])
  if (firsts.length) return firsts.join(' · ')
  return enoughSamples(q) ? '' : '近 7 天样本较少'
}
