import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { QuoteDelivery, QuoteDeliveryReport } from '../src/api/listing-delivery'
import { deliveryOf, indexDelivery, matchQuotes, missingDelivery, offerModel } from '../src/views/public/ModelDetail/quoteEstimate.ts'

const usage = { input: 20_000, output: 5_000, read: 0, write: 0, calls: 1 }
const model = 'vendor/deepseek-chat'
function offer(code: string, rate: number) {
  return {
    listing_id: 'ls_' + code, short_code: code, model_param: model + '@' + code,
    price_in_micros_per_m: rate, price_out_micros_per_m: 7_200_000,
    cache_supported: false, mine: false, can_buy: true,
    success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 200, sample_n_7d: 800,
    probe_success_rate_7d_ppm: 1_000_000, probe_n_7d: 1_500,
  }
}
function item(code: string, successes: number | null, requests = 100): QuoteDelivery {
  return {
    listing_id: 'ls_' + code, short_code: code, requests, delivered: successes,
    limited: successes == null ? null : 0, stream_errors: successes == null ? null : 0,
    delivery_rate_ppm: successes == null ? null : Math.floor(successes * 1_000_000 / requests),
  }
}
function report(...items: QuoteDelivery[]): QuoteDeliveryReport {
  return {
    model_code: model, min_samples: 50, items,
    from: '2026-12-08T16:00:00Z', as_of: '2026-12-16T00:00:00+08:00',
  }
}
const cheap = offer('demo01', 1_600_000)
const fast = { ...offer('demo02', 1_800_000), success_rate_7d_ppm: 980_000, sample_n_7d: 2 }
const busy = { ...item('demo01', 90), limited: 8, stream_errors: 2 }
const stable = item('demo02', 49, 50)
const prior = report(busy, stable)

test('完整交付按独立的最终请求样本排序，同率时保留低总价优先，0% 不当成无样本', () => {
  const offers = [cheap, fast, offer('tie000', 2_000_000), offer('zero00', 10_000)]
  const index = indexDelivery(report(...prior.items, item('tie000', 98), item('zero00', 0)), model)
  const sorted = matchQuotes(offers, usage, 'delivery', null, 50, index)
  assert.deepEqual(sorted.matches.map(r => r.quote.short_code), ['demo02', 'tie000', 'demo01', 'zero00'])
  assert.equal(sorted.matches[0].delivery, stable)
  assert.equal(sorted.matches[2].delivery?.limited, 8)
  assert.equal(sorted.matches[2].delivery?.stream_errors, 2)
  assert.equal(matchQuotes(offers, usage, 'success', null, 50, index).matches.some(r => r.quote === fast), false)
  assert.deepEqual(offers.slice(0, 2), [cheap, fast])
})

test('样本不足、无请求、错配和没有报告均不借用成功率或平台探测', () => {
  const small = item('demo01', null, 49)
  const empty = item('demo02', null, 0)
  const index = indexDelivery(report(small, empty), model)
  const offers = [cheap, fast, offer('other0', 2_000_000)]
  const sorted = matchQuotes(offers, usage, 'delivery', null, 50, index)
  assert.equal(sorted.matches.length, 0)
  assert.equal(sorted.unmeasured, 3)
  assert.equal(sorted.affordable, 3)
  assert.deepEqual(sorted.skipped.map(r => r.reason), [missingDelivery(small), missingDelivery(empty), missingDelivery()])
  assert.equal(new Set(sorted.skipped.map(r => r.reason)).size, 3)
  assert.equal(matchQuotes(offers, usage, 'delivery', null, 50).matches.length, 0)
  assert.equal(matchQuotes(offers, usage, 'cost', null, 50, index).matches.length, 3)
  assert.ok(indexDelivery({ ...report(small), min_samples: 100 }, model))
  assert.equal(indexDelivery({ ...report(stable), min_samples: 51 }, model), undefined)
})

test('短码、模型、挂牌必须逐项对应，拒绝同短码重挂、重复计数和错期报告', () => {
  const index = indexDelivery(prior, model)
  assert.equal(offerModel(cheap), model)
  assert.equal(deliveryOf(cheap, index), busy)
  for (const bad of [{ listing_id: fast.listing_id }, { model_param: 'qwen@demo01' },
    { short_code: fast.short_code }, { model_param: 'demo01' }]) {
    assert.equal(deliveryOf({ ...cheap, ...bad }, index), undefined)
  }
  for (const data of [
    report(busy, { ...busy, short_code: 'demo02' }), report(stable, { ...stable, listing_id: 'ls_dup' }),
    { ...prior, model_code: 'qwen' }, { ...prior, from: 'bad' }, { ...prior, as_of: '2026-12-15T00:00:00+08:00' },
    { ...prior, min_samples: -1 },
  ]) assert.equal(indexDelivery(data, model), undefined)
})

test('拒绝计数矛盾、比例失真、空值混用及无效样本，兼容取整后的 ppm', () => {
  for (const bad of [{ limited: 9 }, { stream_errors: -1 }, { stream_errors: 1.5 }, { requests: 0 },
    { delivered: null }, { delivered: 101 }, { delivery_rate_ppm: 999_999 }, { delivery_rate_ppm: NaN }]) {
    assert.equal(indexDelivery(report({ ...busy, ...bad }), model), undefined)
  }
  assert.ok(indexDelivery(report(item('demo03', 56, 67)), model))
  assert.equal(indexDelivery(report({ ...item('demo03', 56, 67), delivery_rate_ppm: 835821 }), model), undefined)
  assert.equal(indexDelivery(report({ ...item('demo04', 1_999_999, 2_000_000), delivery_rate_ppm: 1_000_000 }), model), undefined)
})

test('交付排序保留预算、超出上下文和自己的报价限制，差额仅参考可信样本', () => {
  const index = indexDelivery(report(item('demo01', null, 2), stable), model)
  const result = matchQuotes([cheap, fast], usage, 'delivery', 68_000n, 50, index)
  assert.deepEqual(result.gap, { total: 72_000n, difference: 4_000n, calls: 0 })
  const offers = [{ ...cheap, mine: true }, { ...fast, available_context_tokens: 21_000 }]
  const rejected = matchQuotes(offers, usage, 'delivery', null, 50, indexDelivery(prior, model))
  assert.equal(rejected.matches.length, 0)
  assert.equal(rejected.unmeasured, 0)
  assert.deepEqual(rejected.skipped.map(r => r.reason), ['自己的挂牌', '超出可用上下文'])
})
