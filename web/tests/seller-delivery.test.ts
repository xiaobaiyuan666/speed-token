import assert from 'node:assert/strict'
import test from 'node:test'
import type { ListingDelivery, ListingDeliveryReport } from '../src/api/listing-delivery.ts'
import { deliveryPeriod, outcomes, readPeriod, resultKeys, validDelivery } from '../src/views/user/Quality/delivery.ts'

const listing = { model_code: 'model-x', listing_id: 'lst_x', short_code: 'code01' }
const sample: ListingDelivery = {
  ...listing, status: 'listed', requests: 120, delivered: 112, limited: 3, stream_errors: 2,
  disconnected: 1, service_errors: 1, other: 1, delivery_rate_ppm: 933333,
}
const report: ListingDeliveryReport = {
  model_code: listing.model_code, from: '2026-12-31T16:30:01.100042Z', as_of: '2027-01-02T00:30:01.100042+08:00',
  min_samples: 50, items: [sample],
}
const query = { delivery_window: '24h', delivery_from: report.from, delivery_until: report.as_of, delivery_outcome: 'stream_errors' }

test('卖家交付联查保留服务端起止时间、时区和微秒，不混入其他结果', () => {
  assert.equal(resultKeys.length, 6)
  for (const outcome of ['all', ...Object.keys(outcomes)]) {
    assert.deepEqual(deliveryPeriod({ ...query, delivery_outcome: outcome }),
      { window: '24h', from: report.from, to: report.as_of, outcome })
  }
  assert.equal(deliveryPeriod({ ...query, delivery_window: '1h', delivery_from: '2027-01-01T15:30:01.100042Z' })?.window, '1h')
  assert.equal(deliveryPeriod({ ...query, delivery_window: '7d', delivery_from: '2026-12-25T16:30:01.100042Z' })?.window, '7d')
})

test('无效时段、重复参数、未知分类和微秒不匹配不能当作全部调用', () => {
  for (const value of [undefined, null, 'all', '0h', 'toString', ['1h']]) assert.equal(readPeriod(value), undefined)
  for (const patch of [
    { delivery_window: '7d' }, { delivery_from: '2026-12-31' }, { delivery_from: [report.from] },
    { delivery_until: '2027-01-02T00:30:01.100043+08:00' }, { delivery_outcome: 'blocked' },
    { delivery_outcome: ['limited'] }, { delivery_outcome: 'toString' }, { delivery_until: undefined },
  ]) assert.equal(deliveryPeriod({ ...query, ...patch }), null)
})

test('报告必须对应当前模型、挂牌、短码和所选观察窗口，六种结果互斥且总数相符', () => {
  assert.ok(validDelivery(report, listing, '24h'))
  assert.ok(validDelivery({ ...report, min_samples: 0 }, listing, '24h'))
  assert.ok(!validDelivery(report, listing, '1h'))
  for (const patch of [{ model_code: 'm' }, { min_samples: -1 }, { items: [] }, { items: [sample, sample] }]) {
    assert.ok(!validDelivery({ ...report, ...patch }, listing, '24h'))
  }
  for (const patch of [
    { requests: 119 }, { listing_id: 'lst_y' }, { short_code: 'code02' }, { limited: -1, delivered: 116 },
    { stream_errors: 1.5, other: 1.5 }, { disconnected: undefined }, { delivery_rate_ppm: 1000000 },
    { delivery_rate_ppm: null }, { delivery_rate_ppm: NaN },
  ]) assert.ok(!validDelivery({ ...report, items: [{ ...sample, ...patch } as ListingDelivery] }, listing, '24h'))
})

test('样本少仍展示完整交付率，无请求为 null，全部限流为零', () => {
  const empty = { ...sample, requests: 0, delivered: 0, limited: 0, service_errors: 0, disconnected: 0, other: 0, stream_errors: 0, delivery_rate_ppm: null }
  assert.ok(validDelivery({ ...report, items: [empty] }, listing, '24h'))
  assert.ok(!validDelivery({ ...report, items: [{ ...empty, delivery_rate_ppm: 0 }] }, listing, '24h'))
  assert.ok(validDelivery({ ...report, items: [{ ...empty, requests: 2, limited: 2, delivery_rate_ppm: 0 }] }, listing, '24h'))
  assert.ok(validDelivery({ ...report, items: [{ ...empty, requests: 1, delivered: 1, delivery_rate_ppm: 1000000 }] }, listing, '24h'))
})
