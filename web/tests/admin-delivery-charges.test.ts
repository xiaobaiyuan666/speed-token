import test from 'node:test'
import assert from 'node:assert/strict'
import type { DeliveryReport, ModelDelivery } from '../src/api/admin/models'
import type { DeliveryCharges, ListingDelivery, ListingDeliveryReport } from '../src/api/listing-delivery'
import {
  chargeCount, chargeTotals, deliveryRows, isChargeScope, listingBreakdown, listingRows, listingScope,
} from '../src/views/admin/Models/delivery.ts'

const charges: DeliveryCharges = { incomplete: 5, full_refund: 1, partial_refund: 2, pending_dispute: 2, blocked: 1 }
const row: ModelDelivery = {
  model_code: 'm1', display_name: '模型一', delivered: 97, limited: 0, service_errors: 1, stream_errors: 2,
  disconnected: 1, other: 0, blocked: 12, affected_buyers: 2, retried: 11, recovered: 10, sellers: 2,
  unknown_seller: 0, no_channel: 4, route_mismatch: 1, admission_limit: 3, charge_review: charges,
}
const report: DeliveryReport = { from: '2026-12-15T00:00:00Z', as_of: '2026-12-16T00:00:00Z', items: [row] }
const a: ListingDelivery = {
  listing_id: 'lst_ab', short_code: 'route1', status: 'listed',
  requests: 101, delivered: 97, limited: 0, service_errors: 1, stream_errors: 2,
  disconnected: 1, other: 0, delivery_rate_ppm: 960396,
  charge_review: { ...charges, incomplete: 4, full_refund: 0, blocked: 0 },
}
const b: ListingDelivery = {
  listing_id: null, short_code: null, status: null,
  requests: 0, delivered: 0, limited: 0, service_errors: 0, stream_errors: 0,
  disconnected: 0, other: 0, delivery_rate_ppm: null,
  charge_review: { incomplete: 1, full_refund: 1, partial_refund: 0, pending_dispute: 0, blocked: 1 },
}
const listings: ListingDeliveryReport = { ...report, model_code: row.model_code, min_samples: 50, items: [b, a] }

test('争议和退款允许重叠，仍有扣费包括部分退款，不含全退', () => {
  assert.deepEqual(chargeTotals(listings.items), charges)
  assert.equal(chargeCount(charges, 'retained'), 4)
  assert.equal(chargeCount(charges, 'pending_dispute'), 2)
  assert.equal(chargeCount(undefined, 'incomplete'), 0)
  assert.equal(isChargeScope('toString'), false)
  assert.equal(listingScope('retained'), 'retained')
  assert.deepEqual(listingRows(listings.items, 'incomplete', ''), [a, b])
  assert.deepEqual(listingRows(listings.items, 'retained', ''), [a])
  assert.deepEqual(listingRows(listings.items, 'full_refund', ''), [b])
  assert.deepEqual(listingRows(listings.items, 'partial_refund', 'Route1'), [a])
  assert.deepEqual(listingRows(listings.items, 'pending_dispute', 'lst_x'), [])
  assert.deepEqual(listings.items, [b, a])
})

test('按扣费筛选模型按笔数排序，重试次数、未扣费失败不参与', () => {
  const noCharge = { ...row, model_code: 'm2', retried: 999, charge_review: undefined }
  const second = { ...row, model_code: 'm3', charge_review: b.charge_review }
  const rows = [second, noCharge, row]
  assert.deepEqual(deliveryRows(rows, 'incomplete', ''), [row, second])
  assert.deepEqual(deliveryRows(rows, 'retained', ''), [row])
  assert.deepEqual(deliveryRows(rows, 'full_refund', 'M3'), [second])
  assert.deepEqual(deliveryRows(rows, 'partial_refund', ''), [row])
})

test('仅有平台拦截扣费的行不增加交付率分母，退款或争议进度变化也提醒刷新', () => {
  const total = listingBreakdown(listings, report, row)!
  assert.equal(total.changed, false)
  assert.equal(total.requests, 101)
  assert.equal(total.unassigned, 1)
  assert.deepEqual(listingRows(listings.items, 'unassigned', ''), [b])
  assert.deepEqual(total.charges, charges)
  for (const delta of [{ full_refund: 0 }, { partial_refund: 1 }, { pending_dispute: 1 }]) {
    const changed = { ...row, charge_review: { ...charges, ...delta } }
    assert.equal(listingBreakdown(listings, report, changed)?.changed, true)
  }
})

test('拒绝超过未交付数、退款重复累计、缺失字段、负数或非整数', () => {
  for (const delta of [{ incomplete: 6 }, { pending_dispute: 8 }, { partial_refund: 3, full_refund: 2 },
    { partial_refund: -1 }, { pending_dispute: NaN }, { blocked: undefined }, { incomplete: 3.5 }]) {
    const invalid = { ...a, charge_review: { ...a.charge_review!, ...delta } as DeliveryCharges }
    assert.equal(listingBreakdown({ ...listings, items: [b, invalid] }, report, row), null)
  }
  assert.equal(listingBreakdown({ ...listings, items: [b, { ...a, charge_review: undefined }] }, report, row), null)
  assert.equal(listingBreakdown(listings, report, { ...row, blocked: 0 }), null)
})
