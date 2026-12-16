import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { BuyerDemand, DemandOffer } from '../src/api/console/buy-demands.ts'
import {
  comparableAlternatives, comparableOffers, demandInput, inactiveText, matchesUsage, offerIssue, offerSummary, sameAlternative,
} from '../src/views/public/Hall/demands.ts'
import { matchQuotes } from '../src/views/public/ModelDetail/quoteEstimate.ts'
import { repriceWorkload } from '../src/views/user/Usage/reprice.ts'

test('需求单价按微元精确换算，拒绝截位、科学计数和超出上限的价格', () => {
  assert.deepEqual(demandInput('chat/x:v2', 'chat', '1.000001', '0.000001'), {
    model_code: 'chat/x:v2', max_in_micros_per_m: 1_000_001, max_out_micros_per_m: 1,
  })
  assert.equal(demandInput('chat', 'chat', '.2', '1000000.000000')?.max_out_micros_per_m, 1_000_000_000_000)
  for (const raw of ['0', '-1', '0.0000001', '1,000', '1e6', '1000000.000001', '', '.', '12.3.4', '¥20']) {
    assert.equal(demandInput('chat', 'chat', raw, '1'), null)
    assert.equal(demandInput('chat', 'chat', '1', raw), null)
  }
})

test('向量和重排只发布输入价，切换模型时不带旧输出价', () => {
  for (const kind of ['embedding', 'rerank'] as const) {
    assert.deepEqual(demandInput('vec', kind, ' .5 ', '12.9'), {
      model_code: 'vec', max_in_micros_per_m: 500_000, max_out_micros_per_m: 0,
    })
    assert.equal(demandInput('vec', kind, '0', ''), null)
  }
})

const offer: DemandOffer = {
  id: 'dof_1', short_code: 'demo01', seller_name: '示例卖家', price_in_micros_per_m: 1_800_000,
  price_out_micros_per_m: 7_200_000, active: true, created_at: '2026-12-14T00:00:00Z',
}
const demand: BuyerDemand = {
  id: 'dmd_1', model_code: 'chat', max_in_micros_per_m: 1_800_000, max_out_micros_per_m: 7_200_000,
  kind: 'chat', state: 'open', created_at: '2026-12-13T00:00:00Z', expires_at: '2026-12-20T00:00:00Z', offers: [offer],
}
const quote = { ...offer, can_buy: true, mine: false, verify_status: 'verified', overhead_bearer: 'seller' } as const

test('响应更新、变价、失效、超预算或需求结束后不能拿旧响应选用', () => {
  assert.equal(offerIssue(demand, offer, [quote]), '')
  for (const state of ['closed', 'expired'] as const) assert.ok(offerIssue({ ...demand, state }, offer, [quote]))
  assert.ok(offerIssue({ ...demand, offers: [] }, offer, [quote]))
  assert.ok(offerIssue({ ...demand, max_out_micros_per_m: 7_199_999 }, offer, [quote]))
  for (const change of [{ id: 'dof_2' }, { short_code: 'demo02' }, { active: false }, { price_in_micros_per_m: 1_700_000 }]) {
    assert.ok(offerIssue({ ...demand, offers: [{ ...offer, ...change }] }, offer, [quote]))
  }
})

test('必须在该模型行情核对短码、单价、可买状态、验真和附加量承担方', () => {
  assert.ok(offerIssue(demand, offer, []))
  for (const change of [
    { short_code: 'demo02' }, { price_out_micros_per_m: 7_199_999 }, { can_buy: false },
    { mine: true }, { verify_status: 'none' }, { overhead_bearer: 'buyer' },
  ] as const) assert.ok(offerIssue(demand, offer, [{ ...quote, ...change }]))
})

const market = { ...quote, model_param: 'chat@demo01', seller_ref: 'seller1',
  sample_n_7d: 60, success_rate_7d_ppm: 990_000, ttft_p50_7d_ms: 120,
  cache_supported: true, price_cache_read_micros_per_m: 100_000, price_cache_write_micros_per_m: null,
}
const first = { ...offer, seller_ref: 'seller1' }

test('进行中区分等待、全部失效和仍可比较，关闭后仅保留响应记录', () => {
  const changed = { ...first, active: false, inactive_reason: 'price_changed' } as const
  const stopped = { ...changed, inactive_reason: 'paused' } as const
  assert.equal(offerSummary({ ...demand, offers: [] }), '等待卖家响应')
  assert.equal(offerSummary({ ...demand, offers: [changed, stopped] }), '2 家报价均已失效')
  assert.equal(offerSummary({ ...demand, offers: [first, changed] }), '1 / 2 家报价有效')
  assert.equal(offerSummary({ ...demand, state: 'closed', offers: [changed] }), '1 家响应')
  assert.equal(inactiveText(changed), '原价已失效')
  assert.equal(inactiveText(stopped), '挂牌已停售')
  assert.equal(inactiveText({ ...first, active: false }), '供给暂不可用')
})

test('在售替代可用原挂牌新价格，复核模型、预算、卖家、缓存费用和版本，排除有效响应', () => {
  const alt = { ...market, price_in_micros_per_m: 1_500_000, effective_from: '2026-12-15T10:00:00Z' }
  const current = { ...demand, offers: [{ ...first, active: false }], alternatives: { items: [alt], truncated: false } }
  assert.deepEqual(comparableAlternatives(current, [alt]), [alt])
  assert.deepEqual(comparableAlternatives(current, [alt, alt]), [])
  assert.deepEqual(comparableAlternatives({ ...current, offers: [first] }, [alt]), [])
  assert.deepEqual(comparableAlternatives({ ...current, state: 'closed' }, [alt]), [])
  assert.deepEqual(comparableAlternatives({ ...current, max_in_micros_per_m: alt.price_in_micros_per_m - 1 }, [alt]), [])
  assert.deepEqual(comparableAlternatives({ ...current, max_out_micros_per_m: alt.price_out_micros_per_m - 1 }, [alt]), [])
  assert.equal(sameAlternative(alt, alt), true)
  assert.equal(sameAlternative(alt, undefined), false)
  assert.equal(sameAlternative(alt, { ...alt, effective_from: '2026-12-16T10:00:00Z' }), false)
  for (const change of [{ seller_ref: 'other' }, { price_in_micros_per_m: 1 }, { price_cache_read_micros_per_m: 1 }, { price_cache_write_micros_per_m: 1 }]) {
    assert.equal(sameAlternative(alt, { ...alt, ...change }), false)
    assert.deepEqual(comparableAlternatives(current, [{ ...alt, ...change }]), [])
  }
  for (const change of [{ model_param: 'other@demo01' }, { cache_supported: false }, { mine: true },
    { can_buy: false }, { verify_status: 'none' }, { overhead_bearer: 'buyer' }] as const) {
    assert.deepEqual(comparableAlternatives(current, [{ ...alt, ...change }]), [])
  }
})

test('需求比价只保留身份、模型、响应版本和单价匹配的可买报价', () => {
  const d = { ...demand, offers: [first] }
  assert.deepEqual(comparableOffers(d, [market, { ...market, short_code: 'other1' }]), [market])
  assert.deepEqual(comparableOffers(d, [market, market]), [])
  assert.ok(offerIssue(d, { ...first, seller_ref: 'seller2' }, [market]))
  assert.ok(offerIssue(d, { ...first, active: false }, [market]))
  for (const change of [{ seller_ref: 'seller2' }, { price_in_micros_per_m: 1 }, { model_param: 'other@demo01' },
    { mine: true }, { can_buy: false }, { verify_status: 'none' }, { overhead_bearer: 'buyer' }] as const) {
    assert.deepEqual(comparableOffers(d, [{ ...market, ...change }]), [])
  }
  for (const state of ['closed', 'expired'] as const) assert.deepEqual(comparableOffers({ ...d, state }, [market]), [])
})

const bill = {
  model_code: 'chat', success: true, billing_state: 'charged', usage_source: 'upstream', call_type: 'chat',
  overhead_bearer: 'seller', overhead_tokens: 55, input_tokens: 100, output_tokens: 15, cache_read_tokens: 900,
  cache_write_tokens: 0, items: [],
} as const

test('账单限定同模型同计费方式，排除失败、估算和用量来源不符的记录', () => {
  assert.ok(matchesUsage(demand, bill))
  assert.ok(matchesUsage(demand, { ...bill, call_type: 'responses', usage_source: 'platform', billing_state: 'charged_platform' }))
  for (const fields of [{ call_type: 'embeddings' }, { model_code: 'chat2' }, { billing_state: 'charged_estimated' },
    { success: false }, { billing_state: 'charged_platform' }, { usage_source: 'platform' }] as const) {
    assert.equal(matchesUsage(demand, { ...bill, ...fields }), false)
  }
  assert.ok(matchesUsage({ ...demand, kind: 'rerank' }, { ...bill, call_type: 'rerank' }))
  assert.ok(!matchesUsage({ ...demand, kind: 'rerank' }, { ...bill, call_type: 'embeddings' }))
})

test('带入含缓存的实扣用量比较实际总价、样本充分的成功率和首字延迟', () => {
  const other = { ...market, short_code: 'demo02', model_param: 'chat@demo02', seller_ref: 'seller2',
    price_in_micros_per_m: 1_000_000, price_cache_read_micros_per_m: 1_000_000, success_rate_7d_ppm: 999_000, ttft_p50_7d_ms: 230 }
  const third = { ...other, short_code: 'demo03', model_param: 'chat@demo03', seller_ref: 'seller3',
    sample_n_7d: 1, success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 10 }
  const offers = [first, { ...other, id: 'dof_2' }, { ...third, id: 'dof_3' }]
  const rows = comparableOffers({ ...demand, offers }, [third, other, market])
  const usage = repriceWorkload(bill)!
  const totals = matchQuotes(rows, { ...usage, calls: 3 }, 'cost', null, 50)
  assert.deepEqual(totals.matches.map(m => m.cost.total), [1_134n, 3_324n, 3_324n])
  assert.equal(totals.matches[0].quote.short_code, 'demo01')
  const success = matchQuotes(rows, usage, 'success', null, 50)
  assert.equal(success.matches[0].quote.short_code, 'demo02')
  assert.equal(success.unmeasured, 1)
  assert.equal(matchQuotes(rows, usage, 'latency', null, 50).matches[0].quote.short_code, 'demo01')
  assert.equal(matchQuotes(rows, usage, 'cost', 377n, 50).gap?.difference, 1n)
})
