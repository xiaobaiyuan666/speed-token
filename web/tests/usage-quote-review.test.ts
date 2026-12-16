import { test } from 'node:test'
import assert from 'node:assert/strict'
import { compareRates, deliveredQuote, estimateChange } from '../src/views/user/Usage/quoteReview.ts'
import { estimate, quoteRates } from '../src/views/public/ModelDetail/quoteEstimate.ts'

const quote = {
  listing_id: 'lst_1', short_code: 'demo01', mine: false, can_buy: true,
  price_in_micros_per_m: 2_000_000, price_out_micros_per_m: 6_000_000,
  price_cache_read_micros_per_m: 400_000, price_cache_write_micros_per_m: null, cache_supported: true,
}
const detail = { listing_id: 'lst_1', listing_short_code: 'demo01' }
const line = (item: 'input' | 'output' | 'cache_read' | 'cache_write', price: number, tokens = 1) =>
  ({ item, tokens, unit_price_micros_per_m: price, subtotal_micros: 0 })

test('同量试算使用原扣费作基准，差额精确到微元', () => {
  assert.deepEqual(estimateChange(72000, 70000n), { direction: '少', amount: 2000n })
  assert.deepEqual(estimateChange(72000, 72001n), { direction: '多', amount: 1n })
  assert.deepEqual(estimateChange(72000, 72000n), { direction: '持平', amount: 0n })
  assert.equal(estimateChange(72000, null), null)
  assert.equal(estimateChange(Number.MAX_SAFE_INTEGER + 1, 1n), null)
})

test('再次使用按实际交付的挂牌 ID 与短码双重匹配，不接受重名或短码复用', () => {
  const cheaper = { ...quote, listing_id: 'lst_2', short_code: 'demo02' }
  assert.equal(deliveredQuote(detail, [cheaper, quote]), quote)
  assert.equal(deliveredQuote(detail, [cheaper]), null)
  assert.equal(deliveredQuote(detail, [{ ...quote, listing_id: 'lst_3' }]), null)
  assert.equal(deliveredQuote(detail, [quote, { ...quote, listing_id: 'lst_3' }]), null)
  assert.equal(deliveredQuote({ ...detail, listing_id: null }, [quote]), null)
  assert.equal(deliveredQuote(detail, []), null)
})

test('逐项核对涨跌，缓存缺少独立单价时与试算使用同一回落价', () => {
  const rates = quoteRates(quote)
  const rows = compareRates([line('input', 1_800_000), line('output', 7_200_000), line('cache_read', 400_000), line('cache_write', 0)], rates)
  assert.deepEqual(rows.map(row => row.direction), ['上调', '下调', '持平', '上调'])
  assert.equal(rows[3].now, quote.price_in_micros_per_m)
  assert.equal(quoteRates({ ...quote, cache_supported: false }).cache_read, quote.price_in_micros_per_m)
  assert.equal(estimate(quote, { input: 20000, output: 5000, read: 0, write: 0, calls: 1 }).unit, 70000n)
})

test('缺价、重复分项或零用量时不推断涨跌', () => {
  assert.deepEqual(compareRates([line('cache_read', 0, 0), line('input', 5), line('input', 4), line('output', -1)], quoteRates(quote)), [])
})
