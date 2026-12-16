import type { DeliveryReport, ModelDelivery } from '../../../api/admin/models'
import type { DeliveryCharges, ListingDelivery, ListingDeliveryReport, RetryOrigin, RetryOriginReport } from '../../../api/listing-delivery'

export const chargeScopes = {
  incomplete: '扣费未完整交付',
  retained: '仍有扣费',
  partial_refund: '部分退回',
  full_refund: '全额退回',
  pending_dispute: '争议处理中',
} as const
export type ChargeScope = keyof typeof chargeScopes
export function isChargeScope(scope: string): scope is ChargeScope {
  return Object.hasOwn(chargeScopes, scope)
}

const fields = ['incomplete', 'full_refund', 'partial_refund', 'pending_dispute', 'blocked'] as const
export function chargeCount(c: DeliveryCharges | undefined, scope: ChargeScope) {
  return !c ? 0 : scope === 'retained' ? c.incomplete - c.full_refund : c[scope]
}
export function chargeTotals(rows: Array<{ charge_review?: DeliveryCharges }>) {
  const total: DeliveryCharges = { incomplete: 0, partial_refund: 0, full_refund: 0, pending_dispute: 0, blocked: 0 }
  for (const { charge_review: c } of rows) {
    if (c) for (const k of fields) total[k] += c[k]
  }
  return total
}

function validReview(c: DeliveryCharges | undefined, interrupted: number) {
  return c === undefined || (!!c && fields.every(k => Number.isSafeInteger(c[k]) && c[k] >= 0)
    && c.full_refund + c.partial_refund <= c.incomplete && c.pending_dispute <= c.incomplete
    && c.blocked <= c.incomplete && c.incomplete - c.blocked <= interrupted)
}

export const deliveryScopes = {
  all: '全部模型',
  issues: '交付异常',
  ...chargeScopes,
  limited: '最终限流',
  service_errors: '服务异常',
  stream_errors: '流式中断',
  disconnected: '客户端断开',
  blocked: '平台拦截',
  no_channel: '通道不可用',
  route_mismatch: '路由条件不符',
  admission_limit: '转发前限流',
  other: '其他失败',
  retried: '发生重试',
  single: '单家交付',
  unknown_seller: '交付卖家不明',
} as const
export type DeliveryScope = keyof typeof deliveryScopes

const outcomes = ['delivered', 'limited', 'service_errors', 'stream_errors', 'disconnected', 'other'] as const
type Counts = Pick<ModelDelivery, typeof outcomes[number]>

export function issues(row: Counts) {
  return row.limited + row.service_errors + row.stream_errors
}

export function attempts(row: Counts) {
  return row.delivered + issues(row) + row.disconnected + row.other
}

// 网关计量可带微秒。Date.parse 会丢弃毫秒之后的精度，同时要兼容同一时刻的不同时区表示。
function sameInstant(a: string, b: string) {
  const fraction = (s: string) => /\.(\d+)/.exec(s)?.[1].replace(/0+$/, '') ?? ''
  return Date.parse(a) === Date.parse(b) && fraction(a) === fraction(b)
}

function matchesParent(report: ListingDeliveryReport | RetryOriginReport, parent: DeliveryReport, model: ModelDelivery) {
  if (report?.model_code !== model.model_code || !Array.isArray(report.items)
    || !sameInstant(report.from, parent.from) || !sameInstant(report.as_of, parent.as_of)
    || !Number.isSafeInteger(report.min_samples) || report.min_samples < 0) return false
  const seen = new Set<string | null>()
  for (const row of report.items) {
    if (!row || seen.has(row.listing_id)
      || (row.listing_id !== null && (typeof row.listing_id !== 'string' || !row.listing_id.startsWith('lst_')))
      || (row.short_code !== null && typeof row.short_code !== 'string')
      || (row.status !== null && typeof row.status !== 'string')) return false
    seen.add(row.listing_id)
  }
  return true
}

// 模型和挂牌分两次查询。同一时间窗仍可能有迟到入账，按六项分别核对，不能只比总量。
export function listingBreakdown(report: ListingDeliveryReport, parent: DeliveryReport, model: ModelDelivery) {
  if (!matchesParent(report, parent, model)) return null
  const counts = { delivered: 0, limited: 0, service_errors: 0, stream_errors: 0, disconnected: 0, other: 0 }
  let unassigned = 0
  for (const row of report.items) {
    if (!outcomes.every(k => Number.isSafeInteger(row[k]) && row[k] >= 0)
      || !Number.isSafeInteger(row.requests) || row.requests < 0 || attempts(row) !== row.requests
      || (row.charge_review === undefined) !== (model.charge_review === undefined)
      || !validReview(row.charge_review, row.requests - row.delivered)
      || (!row.requests && !row.charge_review?.blocked)) return null
    if (!row.listing_id) unassigned = row.requests + (row.charge_review?.blocked ?? 0)
    for (const key of outcomes) counts[key] += row[key]
  }
  const charges = chargeTotals(report.items)
  const parentCharges = model.charge_review
  if (!validReview(parentCharges, attempts(model) - model.delivered) || (parentCharges?.blocked ?? 0) > model.blocked) return null
  const changed = outcomes.some(k => counts[k] !== model[k]) || fields.some(k => charges[k] !== (parentCharges?.[k] ?? 0))
  return { ...counts, requests: attempts(counts), unassigned, charges, changed }
}

export const listingScopes = {
  all: '全部结果',
  ...chargeScopes,
  issues: '交付异常',
  limited: '限流',
  service_errors: '服务异常',
  stream_errors: '流式中断',
  disconnected: '客户端断开',
  other: '其他失败',
  unassigned: '未归属挂牌',
} as const
export type ListingScope = keyof typeof listingScopes

export function listingScope(scope: DeliveryScope): ListingScope {
  return scope in listingScopes ? scope as ListingScope : 'all'
}

export function listingRows(items: ListingDelivery[], scope: ListingScope, search: string) {
  const term = search.trim().toLowerCase().replace(/^@/, '')
  const weight = (r: ListingDelivery) => scope === 'all' || scope === 'issues' ? issues(r)
    : isChargeScope(scope) ? chargeCount(r.charge_review, scope)
    : scope === 'unassigned' ? (r.listing_id ? 0 : r.requests + (r.charge_review?.blocked ?? 0)) : r[scope]
  return items.filter(r => (scope === 'all' || weight(r) > 0)
    && (!term || r.short_code?.toLowerCase().includes(term) || r.listing_id?.includes(term)))
    .sort((a, b) => weight(b) - weight(a) || b.requests - a.requests
      || (a.short_code || '').localeCompare(b.short_code || ''))
}

export const retryScopes = {
  all: '全部重试',
  unresolved: '仍未交付',
  limited: '首轮限流',
  service_errors: '首轮服务异常',
  other: '首轮其他失败',
  same_listing: '原挂牌恢复',
  switched_listing: '切换挂牌恢复',
  unknown_destination: '无法比对挂牌',
  unassigned: '首轮未归属',
} as const
export type RetryScope = keyof typeof retryScopes
export const firstFailures = ['limited', 'service_errors', 'other'] as const
export const destinations = ['same_listing', 'switched_listing', 'unknown_destination'] as const
const retryCounts = ['retried', 'recovered', ...firstFailures, ...destinations] as const

// 按最终模型核对总数，首轮可能来自其他模型。原因只看首次失败，去向只统计恢复的请求。
export function retryBreakdown(report: RetryOriginReport, parent: DeliveryReport, model: ModelDelivery) {
  if (!matchesParent(report, parent, model)) return null
  let retried = 0, recovered = 0, unassigned = 0
  for (const row of report.items) {
    if (!retryCounts.every(k => Number.isSafeInteger(row[k]) && row[k] >= 0)
      || !row.retried || row.recovered > row.retried
      || row.limited + row.service_errors + row.other !== row.retried
      || row.same_listing + row.switched_listing + row.unknown_destination !== row.recovered
      || (row.same_listing > 0 && row.model_code !== model.model_code)) return null
    if (!row.listing_id) {
      if (row.model_code !== null || row.short_code !== null || row.status !== null
        || row.unknown_destination !== row.recovered) return null
      unassigned = row.retried
    } else if (typeof row.model_code !== 'string' || !row.model_code.trim()) return null
    retried += row.retried
    recovered += row.recovered
  }
  if (!Number.isSafeInteger(retried)) return null
  return { retried, recovered, unassigned, changed: retried !== model.retried || recovered !== model.recovered }
}

export function retryRows(items: RetryOrigin[], scope: RetryScope, search: string) {
  const term = search.trim().toLowerCase().replace(/^@/, '')
  const weight = (r: RetryOrigin) => scope === 'all' ? r.retried
    : scope === 'unresolved' ? r.retried - r.recovered
    : scope === 'unassigned' ? (r.listing_id ? 0 : r.retried) : r[scope]
  return items.filter(r => weight(r) > 0
    && (!term || [r.model_code, r.short_code, r.listing_id].some(value => value?.toLowerCase().includes(term))))
    .sort((a, b) => weight(b) - weight(a) || b.retried - a.retried || a.recovered - b.recovered
      || (a.short_code || '').localeCompare(b.short_code || ''))
}

export function listingLink(model: string, row: ListingDelivery | RetryOrigin) {
  if (!row.listing_id) return null
  const tab = row.status === 'paused' ? 'paused' : row.status === 'delisted' || row.status === 'rejected' ? 'closed'
    : row.status === 'pending_review' || row.status === 'verifying' ? 'pending' : 'listed'
  return { path: '/admin/reviews', query: { model, tab, id: row.listing_id } }
}

export function rejectionNote(row: ModelDelivery) {
  const keys = ['no_channel', 'route_mismatch', 'admission_limit'] as const
  const parts = keys.filter(k => row[k]).map(k => deliveryScopes[k] + ' ' + row[k].toLocaleString('en-US'))
  return parts.length ? '（含' + parts.join('、') + '）' : ''
}

// 只要有成功记录缺失卖家归属，就无法确认交付是否全部集中在一家。
export function singleSeller(row: ModelDelivery) {
  return row.delivered > 0 && row.sellers === 1 && row.unknown_seller === 0
}

export function rate(part: number, total: number) {
  if (!total) return '—'
  const pct = (100 * part / total).toFixed(1)
  if (part < total && pct === '100.0') return '>99.9%'
  if (part > 0 && pct === '0.0') return '<0.1%'
  return pct + '%'
}

export function deliverySummary(rows: ModelDelivery[]) {
  const total = { calls: 0, delivered: 0, issues: 0, limited: 0, blocked: 0, retried: 0, recovered: 0, single: 0, served: 0 }
  for (const row of rows) {
    total.calls += attempts(row)
    total.delivered += row.delivered
    total.issues += issues(row)
    total.limited += row.limited
    total.blocked += row.blocked
    total.retried += row.retried
    total.recovered += row.recovered
    if (singleSeller(row)) total.single++
    if (row.delivered) total.served++
  }
  return total
}

// 按所选结果的次数找问题。同等条件下，优先看影响买家更多的模型。
export function deliveryRows(rows: ModelDelivery[], scope: DeliveryScope, query: string) {
  const term = query.trim().toLowerCase()
  function weight(row: ModelDelivery): number {
    if (isChargeScope(scope)) return chargeCount(row.charge_review, scope)
    switch (scope) {
      case 'all': return issues(row) + row.no_channel + row.route_mismatch
      case 'issues': return issues(row)
      case 'single': return singleSeller(row) ? row.delivered : 0
      default: return row[scope]
    }
  }
  return rows.filter(row => (scope === 'all' || weight(row) > 0)
    && (!term || row.model_code.toLowerCase().includes(term) || row.display_name.toLowerCase().includes(term)))
    .sort((a, b) => weight(b) - weight(a) || b.affected_buyers - a.affected_buyers
      || attempts(b) - attempts(a) || a.model_code.localeCompare(b.model_code))
}
