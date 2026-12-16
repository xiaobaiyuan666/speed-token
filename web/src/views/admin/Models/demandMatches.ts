import type { DemandMatch, WaitingCoverage } from '../../../api/admin/models'

export const demandMetrics = {
  published: '全部发布',
  waiting: '待首次回应',
  responded: '已获回应',
  charged: '回应后成交',
} as const

export const openMetrics = { quoted: '报价仍有效', requote: '报价全部失效' } as const
export type DemandMetric = keyof typeof demandMetrics | keyof typeof openMetrics

export const coverageLabels = {
  no_price: '无在售价',
  ineligible: '资格不符',
  over_budget: '超预算',
  ready: '可回应',
} as const satisfies Record<keyof WaitingCoverage, string>
export type CoverageScope = 'all' | keyof WaitingCoverage

// 只划分进行中且未成交的历史回应。缺项时不显示零缺口。
export function openTotals(items: DemandMatch[]) {
  const sum = { quoted: 0, requote: 0 }
  for (const { quoted, requote, responded, charged } of items) {
    if (quoted == null || requote == null || !Number.isSafeInteger(quoted) || !Number.isSafeInteger(requote)
      || quoted < 0 || requote < 0 || quoted + requote > responded - charged) return
    sum.quoted += quoted
    sum.requote += requote
  }
  return sum
}

export function coverageFor(row: DemandMatch, scope: DemandMetric) {
  if (scope === 'waiting') return row.waiting_coverage
  if (scope === 'requote') return row.requote_coverage
}

export function waitingTotals(items: DemandMatch[], scope: 'waiting' | 'requote' = 'waiting') {
  const sum: WaitingCoverage = { no_price: 0, ineligible: 0, over_budget: 0, ready: 0 }
  const keys = Object.keys(coverageLabels) as (keyof WaitingCoverage)[]
  for (const row of items) {
    if (row[scope] === 0) continue
    const counts = coverageFor(row, scope)
    if (!counts) return
    let n = 0
    for (const key of keys) {
      if (!Number.isSafeInteger(counts[key]) || counts[key] < 0) return
      n += counts[key]
      sum[key] += counts[key]
    }
    if (n !== row[scope]) return
  }
  return sum
}

// 每份需求只对应一个模型。同一份需求即使有多个卖家回应，后端也只计一次。
export function demandTotals(items: DemandMatch[]) {
  const sum = { published: 0, waiting: 0, responded: 0, charged: 0 }
  for (const row of items) {
    sum.published += row.published
    sum.waiting += row.waiting
    sum.responded += row.responded
    sum.charged += row.charged
  }
  return sum
}

export function demandRows(items: DemandMatch[], scope: DemandMetric, search: string, coverage: CoverageScope = 'all') {
  const term = search.trim().toLowerCase()
  const count = (row: DemandMatch) => (scope === 'waiting' || scope === 'requote') && coverage !== 'all'
    ? coverageFor(row, scope)?.[coverage] ?? 0 : row[scope] ?? 0
  return items.filter(row => count(row) > 0 && row.model_code.toLowerCase().includes(term))
    .sort((a, b) => count(b) - count(a) || b.waiting - a.waiting || a.model_code.localeCompare(b.model_code))
}
