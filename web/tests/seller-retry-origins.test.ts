import assert from 'node:assert/strict'
import test from 'node:test'
import type { ListingDeliveryReport, SellerRetryOrigin, SellerRetryReport } from '../src/api/listing-delivery.ts'
import { retryAdvice, retryOrigin } from '../src/views/user/Quality/delivery.ts'

const span = {
  model_code: 'demo', from: '2026-12-15T07:30:01.123456789+08:00', as_of: '2026-12-16T07:30:01.123456789+08:00',
  min_samples: 50,
}
const listing = { listing_id: 'lst_a', short_code: 'demo01' }
const parent: ListingDeliveryReport = {
  ...span,
  items: [{
    ...listing, status: 'listed', requests: 0, delivered: 0, limited: 0, service_errors: 0, stream_errors: 0,
    disconnected: 0, other: 0, delivery_rate_ppm: null,
  }],
}
const row: SellerRetryOrigin = {
  ...listing, model_code: span.model_code, retried: 12, recovered: 9, limited: 7, service_errors: 4, other: 1,
}
const report: SellerRetryReport = { ...span, items: [row] }

test('卖家可以查到全部换走的首轮异常，不以归到本挂牌的最终请求数限制重试数', () => {
  assert.deepEqual(retryOrigin(report, parent), row)
  for (const recovered of [0, 12]) {
    assert.equal(retryOrigin({ ...report, items: [{ ...row, recovered }] }, parent)?.recovered, recovered)
  }
  const empty = { ...row, retried: 0, limited: 0, service_errors: 0, other: 0, recovered: 0 }
  assert.deepEqual(retryOrigin({ ...report, items: [empty] }, parent), empty)
  assert.equal(retryAdvice(empty), '')
})

test('重试来源必须与挂牌、模型和完整原始时段相符，拒绝其他挂牌或混合响应', () => {
  for (const patch of [
    { model_code: 'other' }, { from: '2026-12-15T07:30:01.123456788+08:00' },
    { as_of: '2026-12-16T07:30:01.123+08:00' }, { items: [] }, { items: [row, row] },
  ]) assert.equal(retryOrigin({ ...report, ...patch }, parent), undefined)
  for (const patch of [{ model_code: 'x' }, { short_code: 'demo02' }, { listing_id: 'lst_b' }]) {
    assert.equal(retryOrigin({ ...report, items: [{ ...row, ...patch }] }, parent), undefined)
  }
  assert.equal(retryOrigin(report, { ...parent, items: [] }), undefined)
})

test('首轮原因必须覆盖全部重试，恢复数不能超过重试数', () => {
  for (const patch of [
    { retried: 11 }, { recovered: 13 }, { recovered: -1 }, { recovered: NaN },
    { service_errors: -1, other: 6 }, { limited: 7.5, other: 0.5 }, { other: undefined },
    { retried: 2 ** 53, limited: 2 ** 53, service_errors: 0, other: 0 },
  ]) assert.equal(retryOrigin({ ...report, items: [{ ...row, ...patch } as SellerRetryOrigin] }, parent), undefined)
})

test('根据主要异常指向容量、超时或模型配置，限流和服务异常并列时两者都提示', () => {
  assert.match(retryAdvice(row), /限额/)
  assert.match(retryAdvice({ ...row, limited: 4, service_errors: 7 }), /超时/)
  assert.match(retryAdvice({ ...row, limited: 1, other: 7 }), /权限/)
  assert.match(retryAdvice({ ...row, limited: 6, service_errors: 6, other: 0 }), /限额.*耗时/)
})
