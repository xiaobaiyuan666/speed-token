import { test } from 'node:test'
import assert from 'node:assert/strict'
import { estimateUsage, limitReason, type Offer } from '../src/views/user/SellEntry/estimate.ts'
import { readMarketTrial, saveMarketTrial } from '../src/views/user/SellEntry/trial.ts'
import { resumeSellEntry, sellEntry } from '../src/stores/workbench.ts'
import { estimate as buyerEstimate, type EstimateQuote } from '../src/views/public/ModelDetail/quoteEstimate.ts'

const model = 'company/model-1'
const usage = { input: 20_000, output: 5_000, read: 0, write: 0, calls: 3 }
const offer: Offer = { key: 'k', name: model, model, input: 1_800_000, output: 7_200_000, fee: 80_000 }

test('市场上架仅透传模型与试算引用，允许登录后恢复单接口和分组入口', () => {
  const withExtra = { ...usage, cost: 999, request_id: 'never-send', maxOutput: 80_000 }
  const trial = saveMarketTrial(model, '', withExtra)
  assert.ok(trial)
  const query = { model, trial }
  const guide = sellEntry(false, model, trial)
  assert.deepEqual(guide, { path: '/sell', query: { ...query, entry: 'single' } })
  assert.deepEqual(resumeSellEntry(guide.query), { path: '/sell/new', query })
  assert.deepEqual(resumeSellEntry({ ...query, entry: 'platform' }), { path: '/sell/platforms/import', query })
  assert.deepEqual(readMarketTrial(query, 'first')?.usage, { ...usage, batch: false })
  assert.equal(readMarketTrial(query, 'second'), null)
  assert.equal(readMarketTrial({ model }, 'first'), null)
  assert.equal(readMarketTrial({ model: 'other', trial }, 'first'), null)
  assert.equal(readMarketTrial({ model, trial: [trial] }, 'first'), null)
  assert.equal(readMarketTrial({ model, trial: 'stale' }, 'first'), null)
})

test('非法试算不转交，不对无效挂牌给出收益', () => {
  for (const bad of [{ input: 0 }, { calls: 0 }, { output: -1 }, { write: 1.2 }, { read: 21_000 }]) {
    assert.equal(saveMarketTrial(model, '', { ...usage, ...bad }), undefined)
    assert.equal(estimateUsage(offer, { ...usage, ...bad }), null)
  }
  assert.equal(estimateUsage({ ...offer, invalidPrice: true }, usage), null)
  assert.equal(estimateUsage({ ...offer, maxOutput: 4000 }, usage), null)
  assert.equal(estimateUsage({ ...offer, context: 22000 }, usage), null)
  assert.equal(limitReason({ ...usage, batch: true, output: 0 }, 1000), '')
})

test('多次调用先分账再合计，避免小额调用的服务费累计偏差', () => {
  assert.deepEqual(estimateUsage(offer, usage), { gross: 216000n, fee: 17280n, income: 198720n, cost: null, profit: null })
  const small = { ...offer, input: 500000, output: 100000, fee: 500000 }
  assert.deepEqual(estimateUsage(small, { ...usage, input: 1, output: 1, calls: 1000 }), {
    gross: 1000n, fee: 1000n, income: 0n, cost: null, profit: null,
  })
})

test('缓存读写包含在输入总量中，卖家标价和买家试算同价，上游缺少缓存成本不显示利润', () => {
  const workload = { ...usage, read: 5000, write: 3000 }
  const quote: EstimateQuote = {
    mine: false, can_buy: true, price_in_micros_per_m: 1800000, price_out_micros_per_m: 7200000,
    price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null, cache_supported: false,
  }
  for (const [cacheRead, cacheWrite] of [[null, null], [0, 2400000], [180000, 0], [180000, 2400000]]) {
    const priced = { ...offer, cacheRead, cacheWrite, cost: { in: 1000000, out: 5000000 } }
    const buyer = buyerEstimate({ ...quote, price_cache_read_micros_per_m: cacheRead, price_cache_write_micros_per_m: cacheWrite, cache_supported: cacheRead != null }, workload)
    assert.equal(estimateUsage(priced, workload)?.gross, buyer.total)
    assert.equal(estimateUsage(priced, workload)?.profit, null)
    assert.equal(estimateUsage({ ...priced, cost: { ...priced.cost, cache_read: 0, cache_write: 1000000 } }, workload)?.cost, 120000n)
  }
})
