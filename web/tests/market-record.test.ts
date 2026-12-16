import assert from 'node:assert/strict'
import test from 'node:test'
import { afterSaleText, offerChange, panelIssue, reviewedOffer, selectionIssue } from '../src/views/public/ModelDetail/record.ts'
import { distinctText, pickBasis, pickMetric, pickSellers, type PickRow } from '../src/views/public/ModelDetail/picks.ts'

const expiry = '2026-12-16T10:30:00+08:00'
const oldTime = Date.parse(expiry) - 1
const rates = {
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
  price_cache_read_micros_per_m: null, price_cache_write_micros_per_m: null,
}
const quote = { listing_id: 'lst_1', short_code: 'demo01', model_param: 'a@demo01', can_buy: true, mine: false,
  source_tag: 'relay', seller_ref: 'sl_001', cache_supported: false, ...rates } as const
const version = { ...rates, current: true, scheduled: false, effective_from: '2026-12-01T00:00:00Z', effective_to: expiry }
const detail = { ...quote, prices: [version], status: 'listed' }

test('查履约后选用须保留同一挂牌、短码、模型和可售状态', () => {
  assert.equal(selectionIssue(quote, detail, oldTime), '')
  assert.ok(selectionIssue(undefined, detail, oldTime))
  for (const change of [{ listing_id: 'lst_2' }, { short_code: 'demo02' }, { model_param: 'b@demo01' },
    { source_tag: 'official' }, { seller_ref: 'sl_002' }, { status: 'paused' }, { mine: true },
    { can_buy: false }, { prices: [] }, { prices: [version, version] }]) {
    assert.ok(selectionIssue(quote, { ...detail, ...change }, oldTime))
  }
})

test('点选店铺或响应后仅保留公开挂牌条款，缓存价、来源或附加费变化均需重选', () => {
  const before = reviewedOffer(quote)
  const withHistory = { ...quote, request_id: 'req_123', cost_micros: 123, seller_name: '新名称', sample_n_7d: 505 }
  assert.deepEqual(reviewedOffer(withHistory), before)
  assert.equal(offerChange(before, reviewedOffer(withHistory), String), '')
  assert.equal(offerChange(null, before, String), '')
  for (const change of [{ source_tag: 'official' }, { listing_id: 'lst_2' }, { model_param: 'b@demo01' },
    { price_in_micros_per_m: 22 }, { price_out_micros_per_m: 0 }, { cache_supported: true },
    { price_cache_read_micros_per_m: 0 }, { price_cache_write_micros_per_m: 110 }, { overhead_bearer: 'buyer' },
    { per_request_overhead_micros: 0 }, { per_request_overhead_max_micros: 5000 }] as const) {
    assert.ok(offerChange(before, reviewedOffer({ ...quote, ...change }), String))
  }
  assert.match(offerChange(before, { ...before, input: 100, read: 0 }, String), /输入 1800000 → 100，缓存读 — → 0/)
})

test('接入面板的短码相同也需核对挂牌、来源和实时计费条件', () => {
  const listing = { ...quote, asset_name: '商家', self_operated: false, privacy_notice_code: null, fallback_header: '' }
  assert.equal(panelIssue(quote, listing), '')
  assert.ok(panelIssue(quote, null))
  assert.ok(panelIssue(null, listing))
  for (const change of [{ source_tag: 'official' }, { short_code: 'demo02' }, { listing_id: 'lst_2' },
    { price_in_micros_per_m: 0 }, { price_out_micros_per_m: 700 }, { overhead_bearer: 'buyer' },
    { per_request_overhead_micros: 5000 }, { per_request_overhead_max_micros: 6000 }] as const) {
    assert.ok(panelIssue(quote, { ...listing, ...change }))
  }
})

test('价差、缓存费、附加费和调价到点都会要求重新核对', () => {
  for (const change of [{ price_cache_read_micros_per_m: 0 }, { price_out_micros_per_m: 8_500_000 },
    { per_request_overhead_micros: 10 }, { overhead_bearer: 'buyer' as const }]) {
    assert.match(selectionIssue({ ...quote, ...change }, detail, oldTime), /不一致/)
  }
  assert.match(selectionIssue(quote, detail, Date.parse(expiry)), /调价/)
  assert.match(selectionIssue(quote, { ...detail, prices: [{ ...version, effective_to: null },
    { ...version, current: false, scheduled: true, effective_from: expiry, effective_to: null }] }, Date.parse(expiry)), /调价/)
})

test('售后区分未评定、无结案、样本不足和成立数为零', () => {
  assert.equal(afterSaleText(undefined), '暂无统计')
  assert.equal(afterSaleText({ decided: 0, upheld: null }), '暂无计入的结案')
  assert.equal(afterSaleText({ decided: 2, upheld: null }), '结案 2 笔 · 样本不足')
  assert.equal(afterSaleText({ decided: 8, upheld: 0 }), '结案 8 笔 · 成立 0 笔')
})

const row: PickRow = {
  short_code: 'a', mine: false, can_buy: true, source_tag: 'relay', seller_kyc_type: 'individual',
  quality_tier: 'normal', is_lowest: false, composite_micros_per_m: 20, cache_supported: true,
  sample_n_7d: 600, success_rate_7d_ppm: 990_000, ttft_p50_7d_ms: null,
  probe_n_7d: 120, probe_ttft_n_7d: 17, probe_success_rate_7d_ppm: 1_000_000, probe_ttft_p50_7d_ms: 90,
}

test('真实买家请求数和全部探测数都不能补足流式探测的样本', () => {
  assert.equal(pickMetric(row, 'ttft'), null)
  assert.equal(pickMetric({ ...row, probe_ttft_n_7d: undefined }, 'ttft'), null)
  assert.equal(pickMetric({ ...row, probe_ttft_n_7d: 49 }, 'ttft'), null)
  assert.deepEqual(pickMetric({ ...row, probe_ttft_n_7d: 50 }, 'ttft'), { value: 90, n: 50, probe: true })
  assert.equal(pickMetric({ ...row, probe_n_7d: 2, success_rate_7d_ppm: null }, 'success'), null)
  assert.deepEqual(pickMetric(row, 'success'), { value: 990_000, n: 600, probe: false })
})

test('比价推荐明确区分买家请求和平台探测，取有足够样本的延迟', () => {
  const b = { ...row, short_code: 'b', composite_micros_per_m: 30, sample_n_7d: 4 }
  const c = { ...row, short_code: 'c', ttft_p50_7d_ms: 400, composite_micros_per_m: 24 }
  const picks = pickSellers([row, b, c])
  const stable = picks.find(p => p.kind === 'stable')!
  const fast = picks.find(p => p.kind === 'fast')!
  assert.equal(stable.row.short_code, 'b')
  assert.equal(fast.row.short_code, 'c')
  assert.equal(pickBasis(stable), '平台探测 120 次')
  assert.equal(pickBasis(fast), '买家请求 600 次')
  assert.equal(distinctText(b, picks), '探测成功率最高')
})
