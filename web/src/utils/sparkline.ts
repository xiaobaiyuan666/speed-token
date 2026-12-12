/**
 * 模型列表简洁视图的「7 天最低价走势」小图。
 * 数据：/api/market/ticker 每行 min_price_7d —— 7 个北京时间自然日（旧 → 新）当天的最低综合单价（微元 / 百万 token），没有在售为 null。
 * 小图只表示走势，不标数值；悬停提示写首尾两天的价格与涨跌幅。
 */

export interface SparkPoint {
  x: number
  y: number
  v: number
  i: number
}

export interface Spark {
  /** SVG path（遇到 null 断开重新起笔） */
  d: string
  points: SparkPoint[]
  last: SparkPoint | null
}

/** 把一组值画进 w × h 的框（上下各留 pad）；全部相同时画在中线 */
export function sparkPath(values: readonly (number | null | undefined)[], w = 64, h = 20, pad = 2): Spark {
  const vals = values.map((v) => (typeof v === 'number' && Number.isFinite(v) ? v : null))
  const nums = vals.filter((v): v is number => v !== null)
  if (!nums.length) return { d: '', points: [], last: null }
  const lo = Math.min(...nums)
  const hi = Math.max(...nums)
  const n = vals.length
  const stepX = n > 1 ? (w - 2 * pad) / (n - 1) : 0
  const y = (v: number) => (hi === lo ? h / 2 : pad + ((hi - v) / (hi - lo)) * (h - 2 * pad))
  const points: SparkPoint[] = []
  let d = ''
  let pen = false
  vals.forEach((v, i) => {
    if (v === null) {
      pen = false
      return
    }
    const p = { x: round(pad + i * stepX), y: round(y(v)), v, i }
    points.push(p)
    d += `${pen ? 'L' : 'M'}${p.x} ${p.y} `
    pen = true
  })
  return { d: d.trim(), points, last: points[points.length - 1] ?? null }
}

const round = (v: number) => Math.round(v * 10) / 10

export type TrendDir = 'up' | 'down' | 'flat'

export interface Trend {
  dir: TrendDir
  /** 涨跌幅 ppm（正 = 涨），首尾两天比 */
  changePPM: number
  first: number
  last: number
}

/** 首个有值的一天对最后一个有值的一天；不足两天返回 null；变动不到 1% 算持平 */
export function trendOf(values: readonly (number | null | undefined)[]): Trend | null {
  const nums = values.filter((v): v is number => typeof v === 'number' && Number.isFinite(v))
  if (nums.length < 2) return null
  const first = nums[0]
  const last = nums[nums.length - 1]
  if (first <= 0) return null
  const changePPM = Math.round(((last - first) / first) * 1_000_000)
  const dir: TrendDir = Math.abs(changePPM) < 10_000 ? 'flat' : changePPM > 0 ? 'up' : 'down'
  return { dir, changePPM, first, last }
}

/** 「7 天降 12%」「7 天涨 5%」「7 天持平」；数据不足为空串 */
export function trendText(values: readonly (number | null | undefined)[]): string {
  const t = trendOf(values)
  if (!t) return ''
  if (t.dir === 'flat') return '7 天持平'
  const pct = Math.floor(Math.abs(t.changePPM) / 10_000)
  return `7 天${t.dir === 'up' ? '涨' : '降'} ${pct}%`
}
