import { test } from 'node:test'
import assert from 'node:assert/strict'
import { comparisonPool, listedOffers, positionTarget, priceVerdict } from '../src/views/user/SellerOverview/price-position.ts'
import { splitEstimate } from '../src/views/user/SellEntry/estimate.ts'
import { estimate, rankedQuotes } from '../src/views/public/ModelDetail/quoteEstimate.ts'

const common = { status: 'listed', asset_name: '青山', model_code: 'chat', short_code: 'a', asset_id: 'ast_1' }
const price = { price_in_micros_per_m: 1800000, price_out_micros_per_m: 7200000 }
const listing = { ...common, id: 'lst_1', price }
const report = [
  { ...common, listing_id: 'lst_1' },
  { ...common, listing_id: 'lst_2', short_code: 'b', asset_id: 'ast_2' },
  { ...common, listing_id: 'lst_3', short_code: 'c', asset_id: undefined },
  { ...common, listing_id: 'lst_4', short_code: 'd', status: 'paused' },
]
const offers = listedOffers([listing], report, false)
const [first, second, supplied] = offers

test('同模型在售报价覆盖概览分页以外的记录，调价跟随所选挂牌，未授权的采购资产没有管理入口', () => {
  assert.deepEqual(offers.map(o => o.id), ['lst_1', 'lst_2', 'lst_3'])
  assert.equal(first.price, price)
  assert.equal(second.price, null)
  assert.deepEqual(positionTarget(second), { path: '/sell/assets/ast_2', query: { listing_id: 'lst_2', action: 'price' } })
  assert.equal(positionTarget(supplied), null)
  const changed = listedOffers([{ ...listing, short_code: 'changed' }], report, false)
  assert.equal(changed[0].price, null)
})

test('报告不可用时仍可从概览挂牌比价，自营账号不回退到供应商资产', () => {
  const page = [listing, { ...listing, status: 'draft' }, { ...listing, status: 'delisted' }, { ...listing, short_code: null }]
  assert.deepEqual(listedOffers(page, undefined, false), [first])
  assert.equal(positionTarget(listedOffers(page, undefined, true)[0]), null)
})

const own = {
  ...price, listing_id: first.id, short_code: first.short, model_param: 'chat@a', mine: true, can_buy: false,
  seller_fold_key: 'my-shop', overhead_bearer: 'seller' as const, overhead_in_tokens: null, per_request_overhead_micros: 0,
  cache_supported: true, price_cache_read_micros_per_m: 500000, price_cache_write_micros_per_m: 1800000,
  available_context_tokens: 128000,
}
const otherOwn = { ...own, listing_id: second.id, short_code: second.short, model_param: 'chat@b' }
const peer = {
  ...own, listing_id: 'lst_5', short_code: 'e', model_param: 'chat@e', seller_fold_key: 'other',
  price_in_micros_per_m: 2000000, price_out_micros_per_m: 5900000, cache_supported: false, mine: false, can_buy: true,
}
test('缺失、短码变化、归属不明时不能套用其他报价', () => {
  for (const row of [otherOwn, { ...own, mine: false }, { ...own, model_param: 'other@a' }, { ...own, short_code: 'changed' }]) {
    assert.equal(comparisonPool(offers, first, [row, peer]), null)
  }
})

test('仅比较同模型其他卖家的可用报价，切换自有挂牌不会互相压价', () => {
  const market = [own, otherOwn, peer,
    { ...peer, listing_id: second.id }, { ...peer, listing_id: 'other', seller_fold_key: 'my-shop' },
    { ...peer, mine: true }, { ...peer, can_buy: false }, { ...peer, model_param: 'unrelated@e' },
  ]
  assert.deepEqual(comparisonPool(offers, first, market), { mine: own, peers: [peer] })
  assert.deepEqual(comparisonPool(offers, second, market), { mine: otherOwn, peers: [peer] })
  assert.deepEqual(comparisonPool(offers, first, [own, otherOwn])?.peers, [])
})

test('同一用量下，缓存读写可改变价差，缺缓存价跟随输入价，超上下文不参与最低价', () => {
  const pool = comparisonPool(offers, first, [own, otherOwn, { ...peer, available_context_tokens: 100 }, peer])!
  const buyer = { ...pool.mine, mine: false, can_buy: true }
  const usage = { input: 20000, output: 5000, read: 0, write: 0, calls: 3 }
  const plain = rankedQuotes(pool.peers, usage)
  assert.equal(plain[0].cost.total, 208500n)
  assert.equal(plain[1].cost.total, null)
  assert.equal(estimate(buyer, usage).total! - plain[0].cost.total!, 7500n)
  const cached = { ...usage, read: 5000, write: 3000 }
  const best = rankedQuotes(pool.peers, cached)[0].cost
  assert.ok(best.total != null && best.fallback)
  assert.equal(estimate(buyer, cached).total! - best.total, -12000n)
  assert.equal(estimate(pool.mine, cached).reason, '自己的挂牌')
})

test('预计应结按单次服务费取整，费率未知或无效时不猜测收入', () => {
  assert.deepEqual(splitEstimate(72000n, 3, 80000), { fee: 17280n, income: 198720n })
  assert.deepEqual(splitEstimate(1n, 3, 500000), { fee: 3n, income: 0n })
  for (const rate of [null, -1, 1000001]) assert.equal(splitEstimate(100n, 3, rate), null)
})

test('仅一家、零价、价差不到 1% 或行情与挂牌暂不同步时，避免误报持平或最低', () => {
  const w = { in: 1, out: 1 }
  const mine = { in: 100, out: 101, shortCode: 'a' }
  assert.equal(priceVerdict(mine, { in: null, out: null, sellerCount: 1 }, w).text, '仅 1 家在售')
  assert.equal(priceVerdict(mine, { in: 0, out: 0 }, w).text, '高于最低价')
  assert.equal(priceVerdict(mine, { in: 100, out: 100 }, w).text, '高出不到 1%')
  assert.equal(priceVerdict(mine, { in: 100, out: 100, listing: 'a' }, w).tone, 'none')
  assert.equal(priceVerdict(mine, { in: 100, out: 120 }, w).tone, 'none')
})
