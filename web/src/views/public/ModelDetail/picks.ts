/**
 * 在可调用、纯净计费、质量正常的报价中比较综合单价、成功率和首字延迟。
 * 推荐卡优先使用近 7 天满 50 次的买家样本，探测补位时标明来源。
 * 按量比价的实测排序只用买家样本。卖家的不留存声明单独标注。
 */

/** 报价行里本文件用到的字段（QuoteRow 的子集） */
export interface PickRow {
  short_code: string
  mine: boolean
  self_operated?: boolean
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
  probe_ttft_n_7d?: number
  /** 近 7 天工具调用正确率达到稳定线且样本够 */
  tool_stable?: boolean
}

/** 近 7 天买家请求数达到这个数才参加「最稳定」「响应最快」的评选 */
export const PICK_MIN_SAMPLES = 50
/** 可调用的挂牌达到这个数才显示归纳卡（一两份时直接看表就够了） */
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
export function pickMetric(q: PickRow, metric: 'success' | 'ttft') {
  const real = metric === 'success' ? q.success_rate_7d_ppm : q.ttft_p50_7d_ms
  if (enoughBuyerSamples(q) && real != null) return { value: real, n: q.sample_n_7d, probe: false }
  const probe = metric === 'success' ? q.probe_success_rate_7d_ppm : q.probe_ttft_p50_7d_ms
  const n = (metric === 'ttft' ? q.probe_ttft_n_7d : q.probe_n_7d) ?? 0
  return n >= PICK_MIN_SAMPLES && probe != null ? { value: probe, n, probe: true } : null
}

export const pickSuccess = (q: PickRow) => pickMetric(q, 'success')?.value ?? null
export const pickTtft = (q: PickRow) => pickMetric(q, 'ttft')?.value ?? null

export function pickTitle(p: SellerPick) {
  if (p.kind === 'stable' && pickMetric(p.row, 'success')?.probe) return '探测成功率最高'
  if (p.kind === 'fast' && pickMetric(p.row, 'ttft')?.probe) return '探测响应最快'
  return PICK_TITLE[p.kind]
}

export function pickBasis(p: SellerPick) {
  const m = pickMetric(p.row, p.kind === 'fast' ? 'ttft' : 'success')
  if (!m) return '样本较少'
  return (m.probe ? '平台探测 ' : '买家请求 ') + m.n.toLocaleString('zh-CN') + ' 次'
}

function best<T extends PickRow>(rows: T[], better: (a: T, b: T) => number): T | null {
  let top: T | null = null
  for (const r of rows) if (!top || better(r, top) < 0 || (better(r, top) === 0 && r.composite_micros_per_m < top.composite_micros_per_m)) top = r
  return top
}

/** 三张归纳卡；可调用的挂牌不到 PICK_MIN_ROWS 份返回空数组。同一家可以同时是几项第一（如实显示） */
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

export type TraitKey = 'self' | 'official' | 'no_retention' | 'clean' | 'cache' | 'tool_stable' | 'preferred' | 'enterprise'

export const TRAITS: { key: TraitKey; label: string; hint: string }[] = [
  { key: 'self', label: '平台自营', hint: '由平台经营，赠送余额仅可用于自营报价' },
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
    case 'self':
      return q.self_operated === true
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

/** 计算当前结果中可选用的报价份数，同一卖家的多份报价分别计数。 */
export function traitCounts(items: PickRow[]): Record<TraitKey, number> {
  const out = { self: 0, official: 0, no_retention: 0, clean: 0, cache: 0, tool_stable: 0, preferred: 0, enterprise: 0 }
  for (const q of items) {
    if (callable(q)) for (const t of TRAITS) if (hasTrait(q, t.key)) out[t.key]++
  }
  return out
}

/** 没有可选报价时，列出能找回报价的最少变更。只给建议，不修改选择。 */
export function filterAlternatives(items: PickRow[], active: readonly TraitKey[], hideDegraded: boolean) {
  const options = new Map<string, { labels: string[]; keep: TraitKey[]; hideDegraded: boolean; count: number }>()
  let fewest = Infinity
  for (const q of items) {
    if (!callable(q)) continue
    const missing = TRAITS.filter(t => active.includes(t.key) && !hasTrait(q, t.key))
    const labels = missing.map(t => t.label)
    const showAll = hideDegraded && q.quality_tier !== 'normal'
    if (showAll) labels.push('隐藏降权')
    if (!labels.length) return []
    if (labels.length > fewest) continue
    if (labels.length < fewest) {
      fewest = labels.length
      options.clear()
    }
    // 全局最短的缺失集合之间不会互相包含，匹配份数可直接按集合计数。
    const key = labels.join(',')
    const prior = options.get(key)
    if (prior) prior.count++
    else options.set(key, {
      labels, count: 1, hideDegraded: hideDegraded && !showAll,
      keep: active.filter(k => !missing.some(t => t.key === k)),
    })
  }
  return [...options.values()].sort((a, b) => b.count - a.count).slice(0, 3)
}

/* ---- 每行一句与众不同之处 ---- */

const DISTINCT: Record<PickKind, string> = { lowest: '参评报价中综合单价最低', stable: '近 7 天成功率最高', fast: '近 7 天首字延迟最低' }

/** 这一行在哪几项上是第一；没有第一、样本又不足时写「样本较少」；都没有返回空串 */
export function distinctText(q: PickRow, picks: SellerPick[]): string {
  const firsts = picks.filter((p) => p.row.short_code === q.short_code).map((p) => {
    if (p.kind !== 'lowest' && pickMetric(p.row, p.kind === 'fast' ? 'ttft' : 'success')?.probe)
      return p.kind === 'fast' ? '探测首字延迟最低' : '探测成功率最高'
    return DISTINCT[p.kind]
  })
  if (firsts.length) return firsts.join(' · ')
  return enoughSamples(q) ? '' : '近 7 天样本较少'
}
