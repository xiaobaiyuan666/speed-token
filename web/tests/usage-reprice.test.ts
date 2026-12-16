import { test } from 'node:test'
import assert from 'node:assert/strict'
import { repriceWorkload } from '../src/views/user/Usage/reprice.ts'
import { estimate, workloadError, type EstimateQuote } from '../src/views/public/ModelDetail/quoteEstimate.ts'

type Detail = Parameters<typeof repriceWorkload>[0]
type Item = Detail['items'][number]
const item = (item: Item['item'], tokens: number, price: number): Item =>
  ({ item, tokens, unit_price_micros_per_m: price, subtotal_micros: 0 })

const base: Detail = {
  success: true, billing_state: 'charged', usage_source: 'upstream', call_type: 'chat',
  input_tokens: 10, cache_read_tokens: 7, cache_write_tokens: 3, output_tokens: 20,
  overhead_bearer: 'seller', overhead_tokens: 50, items: [],
}
const buyer: Detail = {
  ...base, overhead_bearer: 'buyer', overhead_tokens: 5,
  items: [item('input', 10, 2_000_000), item('output', 20, 8_000_000),
    item('cache_read', 7, 1_000_000), item('cache_write', 3, 4_000_000)],
}
const original = { input: 20, output: 20, read: 7, write: 3, calls: 1 }

test('普通输入与缓存读写合成总量，卖家承担的附加量已扣除，旧单无附加量也适用', () => {
  for (const call_type of ['chat', 'messages', 'responses'] as const) {
    assert.deepEqual(repriceWorkload({ ...base, call_type }), original)
  }
  assert.deepEqual(repriceWorkload({ ...base, overhead_tokens: 0, overhead_bearer: null }), original)
  assert.deepEqual(repriceWorkload({ ...base, overhead_tokens: undefined, overhead_bearer: undefined }), original)
  assert.deepEqual(repriceWorkload({ ...base, input_tokens: 0 }), { ...original, input: 10 })
})

test('买家历史附加量按原计费单价从高到低扣减，试算只加当前挂牌的附加费用', () => {
  const copy = structuredClone(buyer)
  const usage = repriceWorkload(buyer)
  assert.ok(usage)
  assert.deepEqual(usage, { input: 15, output: 20, read: 7, write: 0, calls: 1 })
  assert.deepEqual(buyer, copy)
  assert.equal(workloadError(usage), '')
  const quote: EstimateQuote = {
    price_in_micros_per_m: 2_000_000, price_out_micros_per_m: 8_000_000,
    cache_supported: true, price_cache_read_micros_per_m: 1_000_000, price_cache_write_micros_per_m: 4_000_000,
    overhead_bearer: 'buyer', overhead_in_tokens: 2, per_request_overhead_micros: 4, can_buy: true, mine: false,
  }
  assert.equal(estimate(quote, usage).total, 187n)
  assert.equal(estimate({ ...quote, overhead_bearer: 'seller' }, usage).total, 183n)
})

test('历史缓存读价最高时先扣读，同价优先扣写、普通输入、读，允许零价', () => {
  const items = [item('cache_read', 7, 3), item('input', 10, 2), item('cache_write', 3, 0)]
  assert.deepEqual(repriceWorkload({ ...buyer, items }), { ...original, input: 15, read: 2 })
  const equalPrices = items.map(line => ({ ...line, unit_price_micros_per_m: 0 }))
  assert.deepEqual(repriceWorkload({ ...buyer, items: equalPrices }), { ...original, input: 15, write: 0 })
})

test('平台改判后按计费分项还原，保留缩放后的缓存读量', () => {
  // 与服务端 CrossCheckCal 的买家附加量改判样例一致。
  const rebilled: Detail = {
    ...buyer, billing_state: 'charged_platform', usage_source: 'platform',
    input_tokens: 300, cache_read_tokens: 19_700, cache_write_tokens: 2100, output_tokens: 100, overhead_tokens: 22_000,
    items: [item('input', 300, 2_000_000), item('cache_read', 19_700, 500_000), item('cache_write', 2100, 2_000_000)],
  }
  assert.deepEqual(repriceWorkload(rebilled), { input: 100, read: 100, write: 0, output: 100, calls: 1 })
  assert.deepEqual(repriceWorkload({ ...base, billing_state: 'charged_platform', usage_source: 'platform' }), original)
})

test('仅单项有量时可直接扣除买家附加量，向量与重排按整批一次计费', () => {
  const plain = { ...buyer, cache_read_tokens: 0, cache_write_tokens: 0, items: [] }
  assert.deepEqual(repriceWorkload(plain), { input: 5, output: 20, read: 0, write: 0, calls: 1 })
  for (const call_type of ['embeddings', 'rerank'] as const) {
    const batch = { ...plain, call_type, output_tokens: 0 }
    assert.deepEqual(repriceWorkload(batch), { input: 5, output: 0, read: 0, write: 0, calls: 1, batch: true })
    assert.equal(repriceWorkload({ ...batch, output_tokens: 1 }), null)
    assert.equal(repriceWorkload({ ...batch, cache_read_tokens: 1 }), null)
  }
})

test('拒绝未计费、探针、估算、状态与计量来源矛盾的记录', () => {
  const changes: Partial<Detail>[] = [
    { success: false }, { billing_state: 'failed' }, { billing_state: 'blocked' }, { billing_state: 'probe' },
    { billing_state: 'charged_estimated', usage_source: 'estimated' },
    { billing_state: 'charged_estimated', usage_source: 'platform_estimated' },
    { billing_state: 'charged_platform' }, { usage_source: 'platform' },
  ]
  for (const change of changes) assert.equal(repriceWorkload({ ...base, ...change }), null)
})

test('附加量不明或历史价格和用量无法对应时不猜测分摊', () => {
  const changes: Partial<Detail>[] = [
    { overhead_bearer: null }, { overhead_tokens: undefined }, { overhead_tokens: 20 }, { overhead_tokens: 21 },
    { items: [] }, { items: buyer.items.slice(1) }, { items: [...buyer.items, buyer.items[0]] },
    { items: [item('input', 11, 5), ...buyer.items.slice(1)] },
    { items: [item('input', 10, -1), ...buyer.items.slice(1)] },
    { items: [item('input', 10, Number.MAX_SAFE_INTEGER + 1), ...buyer.items.slice(1)] },
  ]
  for (const change of changes) assert.equal(repriceWorkload({ ...buyer, ...change }), null)
})

test('拒绝空输入、负数、小数、非有限值及加总后超出安全整数的用量', () => {
  assert.equal(repriceWorkload({ ...base, input_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0 }), null)
  assert.equal(repriceWorkload({ ...base, input_tokens: Number.MAX_SAFE_INTEGER }), null)
  for (const key of ['input_tokens', 'output_tokens', 'cache_read_tokens', 'cache_write_tokens', 'overhead_tokens']) {
    for (const n of [-1, 1.5, Infinity, NaN, Number.MAX_SAFE_INTEGER + 1]) {
      assert.equal(repriceWorkload({ ...base, [key]: n }), null)
    }
  }
})
