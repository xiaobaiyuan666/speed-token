import { test } from 'node:test'
import assert from 'node:assert/strict'
import { priceRecord } from '../src/views/public/ModelDetail/priceRecord.ts'

const current = {
  current: true, scheduled: false, effective_from: '2026-12-15T08:00:00Z', effective_to: '2026-12-16T08:00:00Z',
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
  price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null,
}
const past = { ...current, current: false, effective_from: '2026-12-01T00:00:00Z', effective_to: current.effective_from }
const next = {
  ...current, current: false, scheduled: true, effective_from: current.effective_to, effective_to: null,
  price_in_micros_per_m: 2_000_000, price_cache_read_micros_per_m: 0, price_cache_write_micros_per_m: 500_000,
}

test('挂牌现价和预告由服务端状态决定，缓存不单独定价与免费读取可以区分', () => {
  const rows = [past, next, current]
  const data = priceRecord(rows)
  assert.deepEqual(rows, [past, next, current])
  assert.equal(data.active, current)
  assert.equal(data.active.price_cache_read_micros_per_m, null)
  assert.equal(data.scheduled[0].price_cache_read_micros_per_m, 0)
  assert.deepEqual(data.past, [past])
  assert.equal(data.expires, Date.parse(next.effective_from))
})

test('现价缺失或不唯一时不猜测，只有预告时仍保留刷新时刻', () => {
  assert.equal(priceRecord([]).expires, null)
  assert.equal(priceRecord([current, current]).active, null)
  assert.equal(priceRecord([past, next]).active, null)
  assert.equal(priceRecord([past, next]).expires, Date.parse(next.effective_from))
  assert.equal(priceRecord([{ ...current, effective_to: null }]).expires, null)
})

test('按时间排列预告，现价更早到期时优先刷新', () => {
  const later = { ...next, effective_from: '2026-12-17T08:00:00Z' }
  assert.deepEqual(priceRecord([later, next]).scheduled, [next, later])
  assert.equal(priceRecord([later, current]).expires, Date.parse(current.effective_to))
})
