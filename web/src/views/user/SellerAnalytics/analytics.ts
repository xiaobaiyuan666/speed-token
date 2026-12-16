/**
 * 卖家经营分析页的纯函数。不依赖别的模块，便于 node --test 直接测（web/tests/seller-analytics.test.ts）。
 */

export interface ShareLike {
  share_ppm: number | null
  model_share_ppm: number | null
  candidate_n: number
}

/** ppm → 「12.3%」；null →「—」 */
export function pctOf(ppm: number | null | undefined, digits = 1): string {
  if (ppm === null || ppm === undefined || Number.isNaN(ppm)) return '—'
  return `${(ppm / 10000).toFixed(digits)}%`
}

/** 份额与同模型平均的对比：low 低于平均的 60%，high 不低于平均的 1.4 倍，其余 normal；没有数据 none（low 与后端经营提示同一阈值） */
export type ShareTone = 'none' | 'low' | 'normal' | 'high'

export function shareTone(r: ShareLike): ShareTone {
  if (r.share_ppm === null || r.model_share_ppm === null || r.model_share_ppm <= 0 || r.candidate_n <= 0) return 'none'
  if (r.share_ppm * 10 < r.model_share_ppm * 6) return 'low'
  if (r.share_ppm * 10 >= r.model_share_ppm * 14) return 'high'
  return 'normal'
}

/** 份额一句话：「被选中 5.0%，同模型平均 20.0%」 */
export function shareText(r: ShareLike): string {
  if (r.candidate_n <= 0) return '统计期内没有作为候选'
  const avg = r.model_share_ppm === null ? '' : `，同模型平均 ${pctOf(r.model_share_ppm)}`
  return `被选中 ${pctOf(r.share_ppm)}${avg}`
}

export type PriceBandLike = 'only' | 'few' | 'tied_lowest' | 'cheapest20' | 'lower' | 'upper' | 'top30'

/** 价格档的颜色（Arco tag color） */
export function bandColor(b: PriceBandLike | null | undefined): string {
  switch (b) {
    case 'cheapest20':
      return 'green'
    case 'tied_lowest': // 与别家同为最低价
      return 'lime'
    case 'lower':
      return 'cyan'
    case 'upper':
      return 'orange'
    case 'top30':
      return 'red'
    default:
      return 'gray'
  }
}

/**
 * 价格位置条：0（最便宜）～ 100（最贵）的百分比位置；只有自己时 null。
 * 后端 pos_ppm =（比你便宜的其他挂牌数 + 同价数 ÷ 2）÷ 其他挂牌数（同价算一半）。
 */
export function bandPos(posPpm: number | null | undefined): number | null {
  if (posPpm === null || posPpm === undefined) return null
  return Math.max(0, Math.min(100, Math.round(posPpm / 10000)))
}

/** 价格位置一句话：「5 个在售挂牌中有 4 个比你便宜」 */
export function priceText(p: { cheaper: number; total: number; same: number } | null | undefined): string {
  if (!p) return '未定价'
  if (p.total <= 1) return '目前只有你在卖'
  const same = p.same > 0 ? `，${p.same} 个与你同价` : ''
  return `${p.total} 个在售挂牌中有 ${p.cheaper} 个比你便宜${same}`
}

export interface FailLike {
  class: string
  label: string
  n: number
}

/** 失败分布：每类占失败总数的百分比（整数，合计按最大余数法凑到 100） */
export function failShares(fs: readonly FailLike[]): { class: string; label: string; n: number; pct: number }[] {
  const total = fs.reduce((s, f) => s + f.n, 0)
  if (total <= 0) return []
  const raw = fs.map((f) => (f.n * 100) / total)
  const floor = raw.map(Math.floor)
  let left = 100 - floor.reduce((s, v) => s + v, 0)
  const order = raw.map((v, i) => ({ i, r: v - Math.floor(v) })).sort((a, b) => b.r - a.r || a.i - b.i)
  for (const o of order) {
    if (left <= 0) break
    floor[o.i]++
    left--
  }
  return fs.map((f, i) => ({ class: f.class, label: f.label, n: f.n, pct: floor[i] }))
}

/** 失败占比（失败 ÷（失败 + 成交）），没有请求时 null */
export function failRatePpm(failN: number, chargedN: number): number | null {
  const den = failN + chargedN
  if (den <= 0) return null
  return Math.floor((failN * 1_000_000) / den)
}

export interface BarPoint {
  day: string
  /** 0～100 的高度百分比 */
  h: number
  v: number | null
}

/** 把一列值换成柱高（最大值 = 100；null 高度 0）；全 0 时都是 0 */
export function bars<T extends { day: string }>(rows: readonly T[], pick: (r: T) => number | null): BarPoint[] {
  const vals = rows.map(pick)
  const max = Math.max(0, ...vals.map((v) => (typeof v === 'number' && Number.isFinite(v) ? v : 0)))
  return rows.map((r, i) => {
    const v = vals[i]
    const ok = typeof v === 'number' && Number.isFinite(v)
    return { day: r.day, v: ok ? v : null, h: ok && max > 0 ? Math.round((Math.max(0, v) / max) * 100) : 0 }
  })
}

/** 日期轴标签：「11-18」 */
export const shortDay = (d: string) => (d.length >= 10 ? d.slice(5, 10) : d)

/** 天数选项（后端 1～30，页面只给 7、30） */
export const DAY_OPTIONS = [7, 30] as const

/** 路由 query 的 days 解析：只认 7、30，其余回到 7 */
export function parseDays(v: unknown): 7 | 30 {
  return String(Array.isArray(v) ? v[0] : v) === '30' ? 30 : 7
}

/**
 * 模型筛选的选项：全部模型列表（未筛选时取得）并上当前选中的模型，去重、保持顺序（
 * 带 ?model= 直接打开时也能看到并切换其他模型，当前值不会只剩一个原始字符串）。
 */
export function modelOptions(all: readonly string[], current: string | null | undefined): string[] {
  const out: string[] = []
  for (const m of [...all, current ?? '']) if (m && !out.includes(m)) out.push(m)
  return out
}

/** 分母为零时没有复购比例。拒绝把旧版接口缺失的统计当成零。 */
export function repeatText(counts?: { paid: number; repeat: number }) {
  if (!counts?.paid || counts.repeat < 0 || counts.repeat > counts.paid) return '—'
  return pctOf(Math.round(counts.repeat * 1_000_000 / counts.paid))
}

interface AnalyticsOffer {
  listing_id: string
  asset_id?: string
  status: string
  model_code: string
  asset_name: string
  short_code: string
}

/** 详情只让当前在售挂牌进入比价。使用接口返回的资产 ID，地址栏仅定位挂牌。 */
export function analyticsOffer(row?: AnalyticsOffer) {
  if (!row || row.status !== 'listed' || !row.short_code) return null
  return {
    id: row.listing_id, short: row.short_code, model: row.model_code,
    name: row.asset_name, asset: row.asset_id, price: null,
  }
}
