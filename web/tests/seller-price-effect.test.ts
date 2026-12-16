import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { PriceEffect } from '../src/api/console/sell-analytics.ts'
import { changedRates, comparisonRows, durationText, repeatChange } from '../src/views/user/SellerAnalytics/changes.ts'

function sample(): PriceEffect {
  const before = {
    in_micros: 2_000_000, out_micros: 5_000_000, cache_supported: false,
    cache_read_micros: 500_000, cache_write_micros: 2_000_000, calls: 6,
    gross_micros: 200, income_micros: 175, buyers: { paid: 3, repeat: 1 },
    excluded: 0, crosses_day: true,
  }
  return {
    start: '2026-01-01T12:00:00+08:00',
    effective_at: '2026-01-02T16:00:00Z',
    end: '2026-01-04T12:00:00+08:00',
    before,
    after: {
      ...before, in_micros: 1_800_000, cache_read_micros: 100_000, calls: 9,
      gross_micros: 180, income_micros: 160, buyers: { paid: 4, repeat: 2 },
    },
  }
}

test('只对比变化的计价项，未启用的缓存价不能当作原价', () => {
  const pair = sample()
  assert.deepEqual(changedRates(pair), [{ label: '输入', before: 2_000_000, after: 1_800_000 }])
  pair.after.cache_supported = true
  assert.deepEqual(changedRates(pair).slice(1), [
    { label: '缓存读', before: null, after: 100_000 },
    { label: '缓存写', before: null, after: 2_000_000 },
  ])
})

test('调价观察时长按同一时区计算，显示账面差额和复购率的百分点变化', () => {
  const pair = sample()
  assert.equal(durationText(pair), '1 天 12 小时')
  assert.deepEqual(comparisonRows(pair).map(r => r.delta), [3, -20, -15, 1, 1])
  assert.equal(repeatChange(pair), '+16.7 个百分点')
  pair.start = '2026-01-02T15:59:30Z'
  pair.before.crosses_day = false
  assert.equal(durationText(pair), '不足 1 分钟')
  assert.equal(comparisonRows(pair).at(-1)?.before, null)
  assert.equal(comparisonRows(pair).at(-1)?.delta, null)
  assert.equal(repeatChange(pair), '—')
})

test('无成交与缺失计费版本分开显示，部分缺失时保留可核对数据、隐藏增减', () => {
  const pair = sample()
  pair.before.excluded = 1
  assert.ok(comparisonRows(pair).every(r => r.delta == null && r.before != null))
  assert.equal(repeatChange(pair), '—')
  Object.assign(pair.before, { calls: 0, gross_micros: 0, income_micros: 0, buyers: { paid: 0, repeat: 0 } })
  assert.ok(comparisonRows(pair).every(r => r.before == null))
  pair.before.excluded = 0
  assert.ok(comparisonRows(pair).every(r => r.before === 0 && r.delta == null))
  assert.equal(repeatChange(pair), '—')
})
