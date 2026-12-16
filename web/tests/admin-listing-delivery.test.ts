import test from 'node:test'
import assert from 'node:assert/strict'
import type { DeliveryReport, ModelDelivery } from '../src/api/admin/models'
import type { ListingDelivery, ListingDeliveryReport } from '../src/api/listing-delivery'
import {
  issues, listingBreakdown, listingLink, listingRows, listingScope, rate,
} from '../src/views/admin/Models/delivery.ts'

const row: ModelDelivery = {
  model_code: 'vendor/m:v2', display_name: '示例模型', delivered: 93, limited: 3, service_errors: 1,
  stream_errors: 1, disconnected: 1, other: 1, blocked: 8, affected_buyers: 2, retried: 2, recovered: 2,
  sellers: 2, unknown_seller: 0, no_channel: 4, route_mismatch: 1, admission_limit: 3,
}
const parent: DeliveryReport = { from: '2026-12-30T16:00:00Z', as_of: '2026-12-31T16:00:00Z', items: [row] }
const a: ListingDelivery = {
  listing_id: 'lst_abc', short_code: 'route1', status: 'listed',
  requests: 96, delivered: 92, limited: 3, service_errors: 0, stream_errors: 0,
  disconnected: 1, other: 0, delivery_rate_ppm: 958333,
}
const b = { ...a, listing_id: 'lst_def', short_code: 'route2', status: 'paused',
  requests: 2, delivered: 1, limited: 0, stream_errors: 1, disconnected: 0, delivery_rate_ppm: 500000 }
const unknown: ListingDelivery = { ...b, listing_id: null, short_code: null, status: null,
  delivered: 0, service_errors: 1, stream_errors: 0, other: 1, delivery_rate_ppm: 0 }
const report: ListingDeliveryReport = {
  from: '2026-12-31T00:00:00+08:00', as_of: '2027-01-01T00:00:00+08:00',
  model_code: row.model_code, min_samples: 50, items: [b, unknown, a],
}

test('同一模型同一时段逐类核对，包括未归属和客户端断开，排除平台拦截', () => {
  const totals = listingBreakdown(report, parent, row)!
  assert.ok(totals)
  assert.equal(totals.changed, false)
  assert.equal(totals.requests, 100)
  assert.equal(totals.unassigned, 2)
  assert.equal(issues(totals), 5)
  assert.equal(rate(totals.delivered, totals.requests), '93.0%')
  assert.equal(rate(unknown.delivered, unknown.requests), '0.0%')
  assert.equal(rate(0, 0), '—')
  assert.equal(listingBreakdown(report, parent, { ...row, delivered: 92, limited: 4 })?.changed, true)
  assert.equal(listingBreakdown({ ...report, items: [] }, parent, row)?.changed, true)
})

test('拒绝模型或时段错配、重复挂牌和缺失或异常计数', () => {
  for (const patch of [
    { model_code: 'other' }, { from: '2026-12-31' }, { as_of: 'invalid' }, { min_samples: -1 },
    { items: [a, a] }, { items: [unknown, unknown] },
    ...[{ limited: 4 }, { delivered: -1 }, { disconnected: null }, { other: 1.1 }, { service_errors: NaN },
      { requests: 0 }, { short_code: 12 }, { listing_id: 'rev_bad' }].map(x => ({ items: [{ ...a, ...x }] })),
  ]) assert.equal(listingBreakdown({ ...report, ...patch } as ListingDeliveryReport, parent, row), null)
})

test('模型筛选只继承可逐条归属的结果，按异常量排序并支持挂牌短码和编号', () => {
  for (const key of ['blocked', 'single', 'no_channel', 'retried', 'unknown_seller'] as const) assert.equal(listingScope(key), 'all')
  assert.equal(listingScope('stream_errors'), 'stream_errors')
  assert.deepEqual(listingRows(report.items, 'issues', '').map(r => r.listing_id), [a.listing_id, null, b.listing_id])
  assert.deepEqual(listingRows(report.items, 'all', ' @Route2 '), [b])
  assert.deepEqual(listingRows(report.items, 'limited', 'lst_abc'), [a])
  assert.deepEqual(listingRows(report.items, 'limited', 'route2'), [])
  assert.deepEqual(listingRows(report.items, 'unassigned', ''), [unknown])
  assert.deepEqual(report.items, [b, unknown, a])
})

test('在售、暂停和历史挂牌可按编号直达，未归属行不拼凑挂牌链接', () => {
  assert.deepEqual(listingLink(row.model_code, b), {
    path: '/admin/reviews', query: { model: row.model_code, tab: 'paused', id: b.listing_id },
  })
  assert.equal(listingLink(row.model_code, a)?.query.tab, 'listed')
  assert.equal(listingLink(row.model_code, { ...a, status: 'delisted' })?.query.tab, 'closed')
  assert.equal(listingLink(row.model_code, unknown), null)
})
