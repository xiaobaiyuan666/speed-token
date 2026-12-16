import { test } from 'node:test'
import assert from 'node:assert/strict'
import { streamReview } from '../src/components/streamReview.ts'
import { deliveryPeriod } from '../src/views/user/Quality/delivery.ts'

const first = { from: '2026-12-15T15:00:00Z', until: '2026-12-15T17:00:00Z', previous_streams: 50, previous_interruptions: 11,
  recent_streams: 60, recent_interruptions: 16, listing_id: 'lst_demo', threshold_ppm: 800000, min_samples: 50 }
const next = { ...first, from: first.until, until: '2026-12-15T19:00:00Z', phase: 'persistent', escalated_at: '2026-12-15T19:02:00Z' }

test('断流复查保留原始证据，两个小时均可按原时间核对', () => {
  const r = streamReview({ ...first, recheck: next }, first.listing_id)!
  assert.equal(r.limit, 200000)
  assert.equal(r.manual, true)
  assert.equal(r.rows.length, 2)
  for (const row of r.rows) for (const hour of row.hours) {
    assert.ok(deliveryPeriod({ delivery_window: '1h', delivery_from: hour.from, delivery_until: hour.until, delivery_outcome: 'stream_errors' }))
  }
  assert.equal(streamReview({ ...first, recheck: { ...next, phase: 'recovered', previous_interruptions: 0, recent_interruptions: 0 } }, first.listing_id)?.manual, true)
})

test('错挂牌、复用初次时段和错误计数不产生链接', () => {
  assert.equal(streamReview(first, 'lst_other'), null)
  assert.equal(streamReview({ ...first, recheck: { ...first, phase: 'persistent' } }, first.listing_id), null)
  assert.equal(streamReview({ ...first, previous_interruptions: 51 }, first.listing_id), null)
  assert.equal(streamReview({ ...first, recheck: { ...next, phase: 'insufficient', recent_interruptions: 0, recent_streams: 0 } }, first.listing_id)?.label, '复查样本不足')
})
