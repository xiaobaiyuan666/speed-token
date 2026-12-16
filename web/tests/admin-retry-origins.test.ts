import test from 'node:test'
import assert from 'node:assert/strict'
import type { DeliveryReport, ModelDelivery } from '../src/api/admin/models'
import type { RetryOrigin, RetryOriginReport } from '../src/api/listing-delivery'
import { listingLink, rate, retryBreakdown, retryRows } from '../src/views/admin/Models/delivery.ts'

const model: ModelDelivery = {
  model_code: 'deepseek-chat', display_name: 'DeepSeek Chat', retried: 35, recovered: 26,
  delivered: 80, limited: 8, service_errors: 1, stream_errors: 1, disconnected: 0, other: 0,
  blocked: 0, affected_buyers: 2, sellers: 2, unknown_seller: 0,
  no_channel: 0, route_mismatch: 0, admission_limit: 0,
}
const parent: DeliveryReport = { from: '2026-12-29T16:00:00Z', as_of: '2026-12-30T16:00:00Z', items: [model] }
const first: RetryOrigin = {
  model_code: model.model_code, listing_id: 'lst_abc', short_code: 'route1', status: 'listed',
  retried: 20, limited: 14, service_errors: 5, other: 1, recovered: 18,
  same_listing: 8, switched_listing: 9, unknown_destination: 1,
}
const fallback: RetryOrigin = {
  model_code: 'qwen-max', listing_id: 'lst_DEF', short_code: 'route2', status: 'paused',
  retried: 12, limited: 0, service_errors: 12, other: 0, recovered: 6,
  same_listing: 0, switched_listing: 6, unknown_destination: 0,
}
const unknown: RetryOrigin = {
  model_code: null, listing_id: null, short_code: null, status: null,
  retried: 3, limited: 0, service_errors: 0, other: 3, recovered: 2,
  same_listing: 0, switched_listing: 0, unknown_destination: 2,
}
const report: RetryOriginReport = {
  from: '2026-12-30T00:00:00+08:00', as_of: '2026-12-31T00:00:00+08:00',
  model_code: model.model_code, min_samples: 50, items: [unknown, fallback, first],
}

test('重试按最终模型和原时间窗核对，首轮可来自其他模型，未归属只计一次', () => {
  const result = retryBreakdown(report, parent, model)!
  assert.deepEqual(result, { retried: 35, recovered: 26, unassigned: 3, changed: false })
  assert.equal(rate(result.recovered, result.retried), '74.3%')
  assert.equal(retryBreakdown(report, parent, { ...model, recovered: 25 })?.changed, true)
  assert.equal(retryBreakdown(report, parent, { ...model, retried: 36 })?.changed, true)
  assert.equal(retryBreakdown({ ...report, items: [] }, parent, model)?.changed, true)
  assert.deepEqual(listingLink(fallback.model_code!, fallback)?.query, {
    model: 'qwen-max', tab: 'paused', id: fallback.listing_id,
  })
  assert.equal(listingLink(model.model_code, unknown), null)
})

test('重试记录拒绝时间、模型、计数、来源或去向错误的数据', () => {
  for (const patch of [
    { from: 'bad' }, { as_of: report.from }, { model_code: fallback.model_code }, { min_samples: -1 },
    { as_of: '2026-12-31T00:00:00.000001+08:00' },
    { items: [unknown, unknown] }, { items: [first, first] }, { items: [null] }, { items: null },
    { items: [{ ...unknown, model_code: 'other' }] }, { items: [{ ...unknown, short_code: 'abc' }] },
    { items: [{ ...unknown, switched_listing: 2, unknown_destination: 0 }] },
    { items: [{ ...fallback, same_listing: 6, switched_listing: 0 }] },
    ...[{ retried: 0 }, { model_code: '' }, { model_code: null }, { listing_id: 'bad' }, { recovered: -1 },
      { recovered: 22, same_listing: 12 }, { switched_listing: 0 }, { unknown_destination: null },
      { limited: 12 }, { service_errors: NaN }, { other: 1.5 }, { limited: Number.MAX_SAFE_INTEGER + 1 },
    ].map(fields => ({ items: [{ ...first, ...fields }] })),
  ]) assert.equal(retryBreakdown({ ...report, ...patch } as RetryOriginReport, parent, model), null)
})

test('重试来源可按仍未交付、首轮原因、恢复去向与未归属筛选，搜索首轮模型或挂牌', () => {
  const rows = report.items
  assert.deepEqual(retryRows(rows, 'all', ''), [first, fallback, unknown])
  assert.deepEqual(retryRows(rows, 'unresolved', ''), [fallback, first, unknown])
  assert.deepEqual(retryRows(rows, 'service_errors', ''), [fallback, first])
  assert.deepEqual(retryRows(rows, 'other', ''), [unknown, first])
  assert.deepEqual(retryRows(rows, 'same_listing', ''), [first])
  assert.deepEqual(retryRows(rows, 'switched_listing', ''), [first, fallback])
  assert.deepEqual(retryRows(rows, 'unknown_destination', ''), [unknown, first])
  assert.deepEqual(retryRows(rows, 'unassigned', ''), [unknown])
  assert.deepEqual(retryRows(rows, 'all', ' QwEn '), [fallback])
  assert.deepEqual(retryRows(rows, 'all', 'lst_def'), [fallback])
  assert.deepEqual(retryRows(rows, 'limited', ' @ROUTE1 '), [first])
  assert.deepEqual(retryRows(rows, 'limited', 'route2'), [])
  assert.deepEqual(retryRows([{ ...first, recovered: 20 }], 'unresolved', ''), [])
  assert.deepEqual(rows, [unknown, fallback, first])
})
