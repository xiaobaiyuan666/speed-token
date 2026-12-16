import type { ISOTime } from './types'

export type ReturnDays = 7 | 30
export interface ModelReturns {
  model_code: string
  display_name: string
  buyers: number
  returned: number
  same_seller: number
  same_listing: number
  interrupted: number
  recovered: number
}
export interface ReturnReport {
  days: ReturnDays
  from: ISOTime
  to: ISOTime
  as_of: ISOTime
  items: ModelReturns[]
}

// 用 API 给出的半开区间，避免浏览器时区和跨年切换导致起止日期偏移。
export function cohortRange(from: string, to: string, days: 7 | 30) {
  const start = Date.parse(from) + 8 * 3600_000
  const end = Date.parse(to) + 8 * 3600_000
  const day = 86400_000
  if (end - start !== days * day || start % day !== 0) return ''
  return new Date(start).toISOString().slice(0, 10) + ' 至 ' + new Date(end - day).toISOString().slice(0, 10)
}

export function validReturns(report: ReturnReport, days: ReturnDays) {
  if (report?.days !== days || !Array.isArray(report.items) || !cohortRange(report.from, report.to, days)) return false
  const models = new Set<string>()
  return report.items.every(r => {
    if (typeof r?.model_code !== 'string' || !r.model_code || typeof r.display_name !== 'string') return false
    if (models.has(r.model_code)) return false
    models.add(r.model_code)
    const counts = [r.buyers, r.returned, r.same_seller, r.same_listing, r.interrupted, r.recovered]
    return counts.every(n => Number.isSafeInteger(n) && n >= 0) && r.buyers >= r.returned
      && r.returned >= r.same_seller && r.same_seller >= r.same_listing && r.interrupted >= r.recovered
  })
}

// 卖家只统计本店，后续同店成交包含本店其他挂牌。两组买家独立去重。
export function validCohort(report: ReturnReport, days: ReturnDays, model: string) {
  return validReturns(report, days) && report.items.every(r =>
    (!model || r.model_code === model) && r.same_seller === r.returned)
}
