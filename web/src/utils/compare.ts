/**
 * 勾选 2～4 个模型，并排比较价格、缓存价、上下文、成功率、首字延迟、来源与数据政策。
 * 页面 /compare?items=gpt-4o,claude-sonnet-4@AB12CD：不带 @ 的是模型（取在售最低价挂牌的那一套价格），带 @ 的是指定挂牌（模型名@短码，与 API 里 model 的写法一致）。
 * 数据都来自公开接口：GET /api/market/ticker（模型级成功率、首字延迟、来源数）、/models/{code}（上下文）、/models/{code}/quotes（各挂牌价格、缓存价、数据政策）。
 * 本文件只有纯函数（node 单测 tests/compare.test.ts）。
 */
import type { DataPolicy, SourceTag } from '@/api/types'

/** 数据政策一句话的格式化函数（页面传 utils/datapolicy 的 policyBrief；这里不直接引用，便于 node 单测） */
export type PolicyBrief = (p: DataPolicy | null | undefined) => string
const plainBrief: PolicyBrief = (p) => (p ? '已声明' : '未声明')

export const MIN_COMPARE = 2
export const MAX_COMPARE = 4

/** 一个对比项的键：模型名，或「模型名@短码」 */
export function parseItemKey(key: string): { model: string; listing: string | null } {
  const i = key.lastIndexOf('@')
  if (i <= 0) return { model: key, listing: null }
  return { model: key.slice(0, i), listing: key.slice(i + 1) || null }
}

/** 解析地址里的 items（逗号分隔；去空白、去重、最多 4 个） */
export function parseCompareQuery(q: unknown): string[] {
  const raw = Array.isArray(q) ? q.join(',') : typeof q === 'string' ? q : ''
  const out: string[] = []
  for (const s of raw.split(',')) {
    const k = s.trim()
    if (k && !out.includes(k) && out.length < MAX_COMPARE) out.push(k)
  }
  return out
}

/** 勾选 / 取消；超过 4 个时不加并返回提示 */
export function toggleCompare(list: readonly string[], key: string): { list: string[]; error: string } {
  if (list.includes(key)) return { list: list.filter((k) => k !== key), error: '' }
  if (list.length >= MAX_COMPARE) return { list: [...list], error: `最多对比 ${MAX_COMPARE} 个` }
  return { list: [...list, key], error: '' }
}

/* ---------------- 列数据 ---------------- */

/** 模型列表一行里对比要用的字段（TickerRow 的子集） */
export interface CompareTickerRow {
  model_code: string
  display_name: string
  vendor: string
  listing_count: number
  official_count: number
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  /** 买家样本不足时用平台探测补位 */
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  sample_n_24h: number
  context_length?: number | null
  ref_price_in_micros_per_m: number
  ref_price_out_micros_per_m: number
  /** 模型类型：向量 / 重排模型没有输出价 */
  kind?: string | null
}

/** 报价表一行里对比要用的字段（QuoteRow 的子集） */
export interface CompareQuote {
  short_code: string
  model_param: string
  asset_name: string
  seller_display_name?: string
  /** 「卖家 · 分组」；旧缓存缺省 */
  seller_name?: string
  group_name?: string | null
  source_tag: SourceTag
  price_in_micros_per_m: number
  price_out_micros_per_m: number
  price_cache_read_micros_per_m: number | null
  cache_supported: boolean
  composite_micros_per_m: number
  is_lowest: boolean
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  /** 买家样本不足时用平台探测补位 */
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  sample_n_24h: number
  data_policy?: DataPolicy | null
  /** 「X 折」（后端算好，含附加提示词每次成本）；旧缓存缺省时按 save_vs_ref_ppm 换算 */
  discount_tenths?: number | null
  save_vs_ref_ppm?: number | null
}

export interface CompareCol {
  key: string
  kind: 'model' | 'listing'
  model_code: string
  title: string
  sub: string
  /** 调用时 model 的写法 */
  model_param: string
  price_in: number | null
  price_out: number | null
  composite: number | null
  /** 缓存读取价；挂牌不支持缓存为 null */
  cache_read: number | null
  ref_in: number
  ref_out: number
  /** 官方参考价的出处短写法（utils/legal.ts refPriceBasisShort，页面组装列时填）；缺来源、采集日期或汇率为 null/未填，这时不展示参考价 */
  ref_basis?: string | null
  /** 官方参考价的完整出处（utils/legal.ts refPriceBasis），参考价单元格悬停展示 */
  ref_full?: string | null
  context_length: number | null
  success_ppm: number | null
  ttft_ms: number | null
  sample_n: number
  source: string
  data_policy: string
  /** 价格取自哪个挂牌（模型列：最低价挂牌的短码；没有可用挂牌为 null） */
  price_listing: string | null
  /** 找不到（挂牌已下架、模型没有在售） */
  missing: boolean
  /** 向量 / 重排模型：输出价不适用——price_out 为 null（显示「—（不计费）」，不参与「更优」比较） */
  embed: boolean
  /** 「X 折」（0.1 折）：取价格来源那个挂牌的报价行；没有为 null（页面再按依据判断是否显示） */
  discount: number | null
}

/** 模型的最低价挂牌：is_lowest 优先，否则综合单价最低 */
export function lowestQuote(quotes: readonly CompareQuote[]): CompareQuote | null {
  const lo = quotes.find((q) => q.is_lowest)
  if (lo) return lo
  let best: CompareQuote | null = null
  for (const q of quotes) if (!best || q.composite_micros_per_m < best.composite_micros_per_m) best = q
  return best
}

/** 「声明不留存且不训练：2 / 5 个挂牌」 */
export function policyCoverage(quotes: readonly CompareQuote[]): string {
  if (!quotes.length) return '—'
  const ok = quotes.filter((q) => q.data_policy?.retention === 'none' && q.data_policy?.training === false).length
  return `声明不留存且不训练：${ok} / ${quotes.length} 个挂牌`
}

function sourceText(official: number, total: number): string {
  if (total <= 0) return '—'
  if (official <= 0) return `仅中转（${total} 个挂牌）`
  if (official >= total) return `官方直连（${total} 个挂牌）`
  return `官方直连 ${official} · 中转 ${total - official}`
}

/** 模型列：价格、缓存价取最低价挂牌；成功率、首字延迟取模型级（全部在售挂牌合计） */
/** 向量 / 重排模型（与 model-kind.isEmbedLike 同口径：只有 chat 以外的两种算） */
function embedRow(row: CompareTickerRow | null): boolean {
  return row?.kind === 'embedding' || row?.kind === 'rerank'
}

export function buildModelCol(row: CompareTickerRow | null, quotes: readonly CompareQuote[], key: string, contextLength?: number | null): CompareCol {
  const lo = lowestQuote(quotes)
  return {
    key,
    kind: 'model',
    model_code: row?.model_code ?? key,
    title: row?.display_name || row?.model_code || key,
    sub: row ? `${row.vendor} · 智能路由` : '',
    model_param: row?.model_code ?? key,
    price_in: lo?.price_in_micros_per_m ?? null,
    price_out: embedRow(row) ? null : (lo?.price_out_micros_per_m ?? null),
    composite: lo?.composite_micros_per_m ?? null,
    cache_read: lo && lo.cache_supported ? lo.price_cache_read_micros_per_m : null,
    ref_in: row?.ref_price_in_micros_per_m ?? 0,
    ref_out: row?.ref_price_out_micros_per_m ?? 0,
    context_length: contextLength ?? row?.context_length ?? null,
    success_ppm: row?.success_rate_24h_ppm ?? row?.probe_success_rate_24h_ppm ?? null,
    ttft_ms: row?.ttft_p50_24h_ms ?? row?.probe_ttft_p50_24h_ms ?? null,
    sample_n: row?.sample_n_24h ?? 0,
    source: row ? sourceText(row.official_count, row.listing_count) : '—',
    data_policy: policyCoverage(quotes),
    price_listing: lo?.short_code ?? null,
    missing: !row,
    embed: embedRow(row),
    discount: lo?.discount_tenths ?? null,
  }
}

/** 「卖家名 · 分组名」，与 utils/seller-group.ts 的 sellerGroupLabel 同口径（本文件不引用其他模块，便于 node 单测） */
function sellerGroupText(q: CompareQuote): string {
  const name = q.seller_name || q.seller_display_name || q.asset_name
  const g = q.group_name?.trim()
  return g ? `${name} · ${g}` : name
}

/** 挂牌列：全部取该挂牌自己的数字 */
export function buildListingCol(
  row: CompareTickerRow | null,
  q: CompareQuote | null,
  key: string,
  contextLength?: number | null,
  brief: PolicyBrief = plainBrief,
): CompareCol {
  const { model } = parseItemKey(key)
  return {
    key,
    kind: 'listing',
    model_code: model,
    title: row?.display_name || model,
    sub: q ? `${sellerGroupText(q)} · ${q.short_code}` : '挂牌已不在售',
    model_param: q?.model_param ?? key,
    price_in: q?.price_in_micros_per_m ?? null,
    price_out: embedRow(row) ? null : (q?.price_out_micros_per_m ?? null),
    composite: q?.composite_micros_per_m ?? null,
    cache_read: q && q.cache_supported ? q.price_cache_read_micros_per_m : null,
    ref_in: row?.ref_price_in_micros_per_m ?? 0,
    ref_out: row?.ref_price_out_micros_per_m ?? 0,
    context_length: contextLength ?? row?.context_length ?? null,
    success_ppm: q?.success_rate_24h_ppm ?? q?.probe_success_rate_24h_ppm ?? null,
    ttft_ms: q?.ttft_p50_24h_ms ?? q?.probe_ttft_p50_24h_ms ?? null,
    sample_n: q?.sample_n_24h ?? 0,
    source: q ? (q.source_tag === 'official' ? '官方直连' : '中转') : '—',
    data_policy: q ? brief(q.data_policy) : '—',
    price_listing: q?.short_code ?? null,
    missing: !q,
    embed: embedRow(row),
    discount: q?.discount_tenths ?? null,
  }
}

/* ---------------- 「更优」标记 ---------------- */

export type Better = 'min' | 'max'

/** 一行里最优的列（至少两列有值且不全相等才标；并列都标） */
export function bestKeys(cols: readonly CompareCol[], get: (c: CompareCol) => number | null, better: Better): Set<string> {
  const vals = cols.map((c) => ({ k: c.key, v: get(c) })).filter((x): x is { k: string; v: number } => x.v !== null && x.v !== undefined)
  if (vals.length < 2) return new Set()
  const target = better === 'min' ? Math.min(...vals.map((x) => x.v)) : Math.max(...vals.map((x) => x.v))
  if (vals.every((x) => x.v === target)) return new Set()
  return new Set(vals.filter((x) => x.v === target).map((x) => x.k))
}
