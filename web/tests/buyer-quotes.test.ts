import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { BuyerQuote } from '../src/api/console/buyer-quotes.ts'
import { buyerRates, reuseIssue } from '../src/views/user/Overview/buyerQuotes.ts'

const price = {
  price_in_micros_per_m: 1800000, price_out_micros_per_m: 7200000,
  price_cache_read_micros_per_m: 500000, price_cache_write_micros_per_m: 1800000,
  overhead_bearer: 'seller',
} as const
const row: BuyerQuote = {
  listing_id: 'lst_a', short_code: 'quote1', model_code: 'deepseek-chat', kind: 'chat', model_enabled: true,
  seller_ref: 'sl_a', source_tag: 'relay', pinned: false, reason: null, current: price, previous: price,
  success: 3, failed: 1, limited: 1, disconnected: 0, cost_micros: '999', last_paid: null, request_id: null,
}
const offer = {
  ...price, listing_id: row.listing_id, model_param: 'deepseek-chat@quote1', short_code: row.short_code, seller_ref: row.seller_ref,
  source_tag: 'relay', can_buy: true, mine: false, verify_status: 'verified', quality_tier: 'normal', cache_supported: true,
} as const

test('按项展示变价，区分缓存计费变化、免费和缺少原价', () => {
  const current = { ...price, price_in_micros_per_m: 0, price_out_micros_per_m: 7800000,
    price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null }
  const rates = buyerRates({ ...row, current })
  assert.deepEqual(rates.map(p => p.trend), ['down', 'up', '', ''])
  assert.deepEqual(rates.map(p => p.changed), [true, true, true, true])
  assert.equal(rates[0].now, 0)
  assert.equal(rates[2].now, null)
  assert.equal(buyerRates({ ...row, kind: 'embedding' }).length, 1)
  assert.equal(buyerRates({ ...row, kind: 'rerank' }).length, 1)
  assert.equal(buyerRates({ ...row, current: null, previous: null }).length, 0)
  for (const v of [row, { ...row, previous: null }, { ...row, current: null }]) {
    assert.ok(buyerRates(v).every(p => !p.changed && !p.trend))
  }
})

test('复用前核对同一挂牌、归属、验真、质量和买家资格', () => {
  assert.equal(reuseIssue(row, row, offer), '')
  for (const fresh of [undefined, { ...row, current: null }, { ...row, seller_ref: 'sl_b' },
    { ...row, model_enabled: false }, { ...row, short_code: 'quote2' }, { ...row, listing_id: 'lst_b' },
    { ...row, source_tag: 'official' as const }, { ...row, reason: 'paused' as const }]) {
    assert.ok(reuseIssue(row, fresh, offer))
  }
  for (const q of [undefined, { ...offer, can_buy: false }, { ...offer, mine: true }, { ...offer, seller_ref: undefined },
    { ...offer, quality_tier: 'degraded' as const }, { ...offer, verify_status: 'none' as const },
    { ...offer, model_param: 'other@quote1' }]) assert.ok(reuseIssue(row, row, q))
})

test('任一价格、缓存支持或附加量承担方式改变时均需重新核价', () => {
  for (const current of [{ ...price, price_in_micros_per_m: 1 }, { ...price, price_out_micros_per_m: 2 },
    { ...price, price_cache_read_micros_per_m: 3 }, { ...price, price_cache_write_micros_per_m: 4 },
    { ...price, overhead_bearer: 'buyer' as const }]) {
    assert.match(reuseIssue(row, { ...row, current }, offer), /计费规则/)
    assert.match(reuseIssue({ ...row, current }, row, offer), /计费规则/)
    assert.match(reuseIssue(row, row, { ...offer, ...current }), /计费规则/)
  }
  assert.match(reuseIssue(row, row, { ...offer, cache_supported: false }), /计费规则/)
})
