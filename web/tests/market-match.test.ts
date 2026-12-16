import { test } from 'node:test'
import assert from 'node:assert/strict'
import { matchQuotes } from '../src/views/public/ModelDetail/quoteEstimate.ts'
import { PICK_MIN_SAMPLES } from '../src/views/public/ModelDetail/picks.ts'

const usage = { input: 20_000, output: 5_000, read: 0, write: 0, calls: 3 }
const ordinary = {
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
  cache_supported: false, mine: false, can_buy: true,
  success_rate_7d_ppm: 996_100, ttft_p50_7d_ms: 460, sample_n_7d: PICK_MIN_SAMPLES,
}
const newSeller = {
  ...ordinary, price_in_micros_per_m: 1_600_000, price_out_micros_per_m: 6_800_000,
  sample_n_7d: PICK_MIN_SAMPLES - 1, success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 110,
  probe_n_7d: 80, probe_success_rate_7d_ppm: 1_000_000, probe_ttft_p50_7d_ms: 100,
}
const stable = {
  ...ordinary, price_in_micros_per_m: 2_200_000, price_out_micros_per_m: 8_200_000,
  success_rate_7d_ppm: 999_100, ttft_p50_7d_ms: 920,
}
const offers = [stable, newSeller, ordinary]

test('预算包含刚好等于总价的报价，实测排序不混入探测、缺项和小样本', () => {
  const fit = matchQuotes(offers, usage, 'cost', 198_000n, PICK_MIN_SAMPLES)
  assert.deepEqual(fit.matches.map(r => r.quote), [newSeller])
  assert.equal(fit.matches[0].measured, false)
  assert.equal(fit.gap, null)
  const noLatency = { ...ordinary, ttft_p50_7d_ms: null }
  const tied = { ...stable, success_rate_7d_ppm: ordinary.success_rate_7d_ppm }
  const bySuccess = matchQuotes([tied, ...offers], usage, 'success', null, PICK_MIN_SAMPLES)
  assert.deepEqual(bySuccess.matches.map(r => r.quote), [stable, ordinary, tied])
  const byLatency = matchQuotes([noLatency, ...offers], usage, 'latency', 255_000n, PICK_MIN_SAMPLES)
  assert.deepEqual(byLatency.matches.map(r => r.quote), [ordinary, stable])
  assert.equal(byLatency.unmeasured, 2)
  assert.equal(byLatency.affordable, 4)
})

test('差额和可负担次数只用符合所选指标且可调用的最低总价，保留原始报价顺序', () => {
  const unavailable = [
    { ...newSeller, mine: true }, { ...ordinary, can_buy: false },
    { ...ordinary, available_context_tokens: 20_000 },
  ]
  const filtered = matchQuotes([...unavailable, ...offers], usage, 'success', 200_000n, PICK_MIN_SAMPLES)
  assert.deepEqual(filtered.gap, { total: 216_000n, difference: 16_000n, calls: 2 })
  assert.equal(filtered.matches.length, 0)
  assert.equal(filtered.affordable, 1)
  assert.equal(filtered.skipped.length, 6)
  assert.equal(matchQuotes(unavailable, usage, 'cost', 0n, PICK_MIN_SAMPLES).gap, null)
  assert.deepEqual(offers, [stable, newSeller, ordinary])
})

test('零元预算、极大调用次数和附加费上限均按微元计算', () => {
  const free = { ...ordinary, price_in_micros_per_m: 0, price_out_micros_per_m: 0 }
  const zero = matchQuotes([free, ordinary], usage, 'cost', 0n, PICK_MIN_SAMPLES)
  assert.equal(zero.matches[0].cost.total, 0n)
  assert.equal(zero.gap, null)
  const paid = { ...ordinary, overhead_bearer: 'buyer' as const, overhead_in_tokens: 4,
    per_request_overhead_micros: 7, per_request_overhead_max_micros: 12 }
  const many = { ...usage, calls: 1_000_000_000_000 }
  const total = 72_007_000_000_000_000n
  const result = matchQuotes([paid], many, 'cost', total, PICK_MIN_SAMPLES)
  assert.equal(result.matches[0].cost.total, total)
  assert.equal(result.matches[0].upper, 72_012_000_000_000_000n)
  assert.equal(matchQuotes([paid], many, 'cost', total - 1n, PICK_MIN_SAMPLES).gap?.calls, many.calls - 1)
  assert.equal(matchQuotes([paid], usage, 'cost', 1n, PICK_MIN_SAMPLES).gap?.calls, 0)
})
