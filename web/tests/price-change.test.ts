// 涨价预告文字口径。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { changePct, priceDiffText, priceDiffs, unitYuan, untilText } from '../src/utils/price-change.ts'

const base = { price_in_micros_per_m: 1_000_000, price_out_micros_per_m: 4_000_000, price_cache_read_micros_per_m: 100_000, price_cache_write_micros_per_m: 1_250_000 }

test('单价 2～4 位小数', () => {
  assert.equal(unitYuan(1_000_000), '1.00')
  assert.equal(unitYuan(1_234_000), '1.234')
  assert.equal(unitYuan(1_234_500), '1.2345')
})

test('涨跌幅', () => {
  assert.equal(changePct(1_000_000, 1_200_000), '+20.0%')
  assert.equal(changePct(1_000_000, 900_000), '-10.0%')
  assert.equal(changePct(0, 1), null)
})

test('只列有变化的项；缓存价两边都有才比', () => {
  const next = { ...base, price_in_micros_per_m: 1_200_000, price_cache_read_micros_per_m: 150_000 }
  const d = priceDiffs(base, next)
  assert.deepEqual(d.map((x) => x.label), ['输入', '缓存读'])
  assert.equal(d[0].up, true)
  assert.equal(priceDiffText(base, next), '输入 ¥1.00 → ¥1.20（+20.0%）；缓存读 ¥0.10 → ¥0.15（+50.0%）')
  const noCache = { ...next, price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null }
  assert.deepEqual(priceDiffs(base, noCache).map((x) => x.label), ['输入'])
  assert.equal(priceDiffText(base, base), '价格调整')
})

test('距生效时间', () => {
  const now = Date.parse('2026-11-18T00:00:00Z')
  assert.equal(untilText('2026-11-21T00:00:00Z', now), '3 天后生效')
  assert.equal(untilText('2026-11-20T05:00:00Z', now), '2 天 5 小时后生效')
  assert.equal(untilText('2026-11-18T01:30:00Z', now), '1 小时 30 分钟后生效')
  assert.equal(untilText('2026-11-18T00:00:20Z', now), '1 分钟后生效')
  assert.equal(untilText('2026-11-17T00:00:00Z', now), '即将生效')
})
