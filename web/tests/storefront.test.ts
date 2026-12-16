import assert from 'node:assert/strict'
import test from 'node:test'
import { filterOffers, matchesStore, rateHint, unavailable } from '../src/views/public/Storefront/offers.ts'

const prices = { covered_seconds: 2400, complete: false, up: 0, down: 0, mixed: 0, cache_changes: 0 }
const offer = {
  short_code: 'demo01', model_code: 'studio/Example', kind: 'chat', source_tag: 'relay', verify_status: 'verified',
  mine: false, can_buy: true, overhead_bearer: 'seller', price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
  featured: true, prices,
} as const
const sellerRef = 'sl_a1b2c3d4e5f6'
const price = {
  current: true, scheduled: false, effective_from: '2026-12-15T00:00:00Z', effective_to: null,
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
  price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null,
}
const current = { ...offer, seller_ref: sellerRef, prices: [price] }

test('可用模型、短码或完整模型参数搜索，保留店铺顺序和同模型不同报价', () => {
  const list = [offer, { ...offer, short_code: 'demo02', featured: false }, { ...offer, model_code: 'q', short_code: 'x99181' }]
  assert.deepEqual(filterOffers(list, ' exAMple ', false), list.slice(0, 2))
  assert.deepEqual(filterOffers(list, '@DEmo', true), [offer])
  assert.deepEqual(filterOffers(list, 'studio/example@demo02', false), [list[1]])
  assert.deepEqual(filterOffers(list, 'DEMO02', true), [])
  assert.deepEqual(filterOffers(list, '', true), [list[0], list[2]])
  assert.equal(list.length, 3)
})

test('在售挂牌成功率扣除限流再核样本门槛，零成功与无数据分开', () => {
  const h = { ...prices, from: '2026-11-16', as_of: '2026-12-15T10:00:00Z', covered_listings: 1, changed_listings: 0,
    requests: 51, limited: 1, success_rate_ppm: 0, min_samples: 50 }
  assert.equal(rateHint(h), '')
  assert.equal(rateHint({ ...h, requests: 0, limited: 0 }), '暂无请求')
  assert.equal(rateHint({ ...h, limited: 51 }), '全部限流')
  assert.equal(rateHint({ ...h, limited: 2 }), '样本不足')
  assert.equal(rateHint({ ...h, success_rate_ppm: null }), '样本不足')
})

test('自有挂牌或缺少现价时禁止选用，单独按输入计费的模型不要求输出价', () => {
  assert.equal(unavailable(offer), '')
  assert.equal(unavailable({ ...offer, mine: true }), '本人挂牌')
  assert.equal(unavailable({ ...offer, can_buy: false }), '暂不可用')
  assert.equal(unavailable({ ...offer, price_in_micros_per_m: null }), '暂无现价')
  assert.equal(unavailable({ ...offer, price_out_micros_per_m: null }), '暂无现价')
  for (const kind of ['embedding', 'rerank'] as const) {
    assert.equal(unavailable({ ...offer, kind, price_out_micros_per_m: null }), '')
  }
})

test('核对店铺、挂牌、验真、附加费用与当前价，预告价和缺少唯一现价不能代用', () => {
  assert.ok(matchesStore(sellerRef, offer, current))
  assert.ok(!matchesStore(sellerRef, { ...offer, mine: true }, current))
  assert.ok(!matchesStore(sellerRef, { ...offer, can_buy: false }, current))
  for (const fields of [
    { seller_ref: 'other' }, { seller_ref: undefined }, { short_code: 'etc001' }, { model_code: 'other' },
    { verify_status: 'rechecking' as const }, { overhead_bearer: 'buyer' as const }, { source_tag: 'official' as const },
    { prices: [] }, { prices: [price, price] }, { prices: [{ ...price, scheduled: true }] },
    { prices: [{ ...price, price_in_micros_per_m: 1_700_000 }] }, { prices: [{ ...price, price_out_micros_per_m: 8_200_000 }] },
  ]) assert.ok(!matchesStore(sellerRef, offer, { ...current, ...fields }))
})
