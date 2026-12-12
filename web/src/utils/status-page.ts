/**
 * 全站状态页 /status 与模型列表事故横幅的展示口径（纯函数，tests/status-page.test.ts）。
 * 档位与后端 market/status.go 一致：≥ 95% 正常、80%～95% 降级、< 80% 异常、样本不足 unknown（降权档）。
 * 可用率 = 成功率（不含 429）；样本不足时后端给 null。
 */

export type StatusLevel = 'ok' | 'degraded' | 'poor' | 'unknown'
export type IncidentImpact = 'minor' | 'major' | 'outage'

export const LEVEL_TEXT: Record<StatusLevel, string> = { ok: '正常', degraded: '降级', poor: '异常', unknown: '样本不足' }
export const LEVEL_COLOR: Record<StatusLevel, 'green' | 'orange' | 'red' | 'gray'> = { ok: 'green', degraded: 'orange', poor: 'red', unknown: 'gray' }
/** 全站一句话 */
export const OVERALL_TEXT: Record<StatusLevel, string> = {
  ok: '全部服务正常',
  degraded: '部分服务降级',
  poor: '部分服务异常',
  unknown: '数据不足',
}

export const IMPACT_TEXT: Record<IncidentImpact, string> = { minor: '部分受影响', major: '大面积失败或变慢', outage: '完全不可用' }
export const IMPACT_COLOR: Record<IncidentImpact, 'orange' | 'red'> = { minor: 'orange', major: 'red', outage: 'red' }
export const IMPACT_OPTIONS = (Object.keys(IMPACT_TEXT) as IncidentImpact[]).map((v) => ({ value: v, label: IMPACT_TEXT[v] }))

/** 和后端同一套定档（前端只在缺省时兜底用） */
export function levelOf(ppm: number | null | undefined): StatusLevel {
  if (ppm === null || ppm === undefined) return 'unknown'
  if (ppm >= 950_000) return 'ok'
  if (ppm >= 800_000) return 'degraded'
  return 'poor'
}

/** 可用率 ppm → 「99.21%」（向下取两位，不跨档）；null →「—」 */
export function availText(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined) return '—'
  return `${(Math.floor(ppm / 100) / 100).toFixed(2)}%`
}

export interface DaySlot {
  day: string
  availability_ppm: number | null
  sample_n: number
  err_429_n: number
  probe_n?: number
  source?: 'probe'
}

/** 每日色条悬停：「11-14：1,200 次请求，可用率 99.20%（不含 429）」 */
export function dayTip(d: DaySlot): string {
  const day = d.day.slice(5)
  // 当天可用率来自平台探测（买家请求不足样本下限）
  if (d.source === 'probe' && d.availability_ppm !== null)
    return `${day}：平台探测 ${(d.probe_n ?? 0).toLocaleString('en-US')} 次，可用率 ${availText(d.availability_ppm)}` + (d.sample_n ? `；买家请求 ${d.sample_n.toLocaleString('en-US')} 次` : '')
  if (!d.sample_n) return `${day}：没有请求`
  const n = d.sample_n.toLocaleString('en-US')
  if (d.availability_ppm === null) {
    return d.err_429_n >= d.sample_n ? `${day}：${n} 次请求，全部被限流（429）` : `${day}：${n} 次请求，样本不足`
  }
  const lim = d.err_429_n ? `（其中 ${d.err_429_n.toLocaleString('en-US')} 次被限流 429）` : ''
  return `${day}：${n} 次请求${lim}，可用率 ${availText(d.availability_ppm)}（不含 429）`
}

export interface IncidentLite {
  id: string
  title: string
  impact: IncidentImpact
  models: string[]
  active: boolean
}

/** 事故是否影响这个模型（models 为空 = 全站） */
export function incidentAffects(x: IncidentLite, model: string): boolean {
  return x.models.length === 0 || x.models.includes(model)
}

/** 模型列表横幅文案：只取进行中的；一条写标题，多条写条数 */
export function bannerText(items: readonly IncidentLite[]): string {
  const act = items.filter((x) => x.active)
  if (!act.length) return ''
  if (act.length === 1) {
    const x = act[0]
    const scope = x.models.length ? x.models.join('、') : '全站'
    return `进行中的事故：${x.title}（${scope}，${IMPACT_TEXT[x.impact] ?? x.impact}）`
  }
  return `有 ${act.length} 起进行中的事故，影响 ${[...new Set(act.flatMap((x) => (x.models.length ? x.models : ['全站'])))].join('、')}`
}

/** 横幅关闭状态按「进行中事故 ID 集合」记：有新事故时重新出现 */
export function bannerKey(items: readonly IncidentLite[]): string {
  return items
    .filter((x) => x.active)
    .map((x) => x.id)
    .sort()
    .join(',')
}
