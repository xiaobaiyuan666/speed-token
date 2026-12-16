import { test } from 'node:test'
import assert from 'node:assert/strict'
import { compareBatch } from '../src/views/user/Usage/batch.ts'
import { estimate, type EstimateQuote } from '../src/views/public/ModelDetail/quoteEstimate.ts'
import type { ComparisonHistory } from '../src/api/console/usage-compare.ts'

const sample: ComparisonHistory = {
  calls: 3, cost_micros: '10', estimated: 2, incomplete: 0, from: '2026-12-09', to: '2026-12-15',
  models: ['demo'], model_code: 'demo', kind: 'chat', over_limit: false, limit: 100000,
  groups: [{ input: 1, output: 0, read: 0, write: 0, calls: 2 }, { input: 3, output: 1, read: 1, write: 1, calls: 1 }],
}
const offer: EstimateQuote & { verify_status: 'verified' } = {
  price_in_micros_per_m: 500000, price_out_micros_per_m: 1000000, cache_supported: true,
  price_cache_read_micros_per_m: 0, price_cache_write_micros_per_m: 2000000,
  verify_status: 'verified', available_context_tokens: 99, can_buy: true, mine: false,
}
const signal = new AbortController().signal

test('同量归组前先按次舍入，保留缓存零价，按整批费用排序', async () => {
  const withExtra = { ...offer, overhead_bearer: 'buyer' as const, overhead_in_tokens: 3,
    per_request_overhead_micros: 2, per_request_overhead_max_micros: 5 }
  const result = await compareBatch(sample, [withExtra, offer, { ...offer, cache_supported: false }], 500, estimate, signal)
  assert.deepEqual(result.rows.map(r => [r.total, r.saving, r.extra, r.fallback, r.upper]), [
    [5n, 5n, 0n, true, null], [6n, 4n, 0n, false, null], [12n, -2n, 6n, false, 21n],
  ])
  assert.deepEqual(result.skipped, [])
})

test('任一笔不符合上下文、附加量待测、复验中及本人的报价都不进入整批排名', async () => {
  const result = await compareBatch(sample, [{ ...offer, mine: true }, { ...offer, available_context_tokens: 3 },
    { ...offer, overhead_bearer: 'buyer' }, { ...offer, verify_status: 'rechecking' }, { ...offer, can_buy: false }], 500, estimate, signal)
  assert.equal(result.rows.length, 0)
  assert.equal(result.skipped.length, 5)
  assert.match(result.skipped[1].reason, /上下文/)
})

test('向量用量按每批输入比较，汇总金额使用大整数', async () => {
  const batch = { ...sample, kind: 'embedding' as const, cost_micros: '90071992547409933',
    groups: [{ input: 10, output: 0, read: 0, write: 0, calls: 3 }] }
  const result = await compareBatch(batch, [{ ...offer, available_context_tokens: 1 }], null, estimate, signal)
  assert.equal(result.rows[0].saving, 90071992547409918n)
})

test('超限、数量不符、空模型、金额损坏及取消都不展示差额', async () => {
  for (const bad of [{ over_limit: true }, { calls: 4 }, { calls: 0 }, { kind: '' as const }, { cost_micros: '5.7' }]) {
    await assert.rejects(compareBatch({ ...sample, ...bad }, [offer], null, estimate, signal))
  }
  const ctrl = new AbortController()
  ctrl.abort()
  await assert.rejects(compareBatch(sample, [offer], null, estimate, ctrl.signal), /已取消/)
})
