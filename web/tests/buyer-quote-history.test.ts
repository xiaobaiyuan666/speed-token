import assert from 'node:assert/strict'
import { test } from 'node:test'
import type { BuyerQuote, RepeatReport } from '../src/api/console/buyer-quotes.ts'
import { billIssue, chargeAction, comparableOffers, comparisonCall, comparisonKey, issueName, reminderQuote, repeatOffers, repeatChoices, repeatQualityNotice, sameRepeatHistory } from '../src/views/user/Overview/buyerQuotes.ts'
import { deliveredQuote, estimateChange } from '../src/views/user/Usage/quoteReview.ts'
import { repriceWorkload } from '../src/views/user/Usage/reprice.ts'
import { estimate } from '../src/views/public/ModelDetail/quoteEstimate.ts'
import { selectionIssue } from '../src/views/public/ModelDetail/record.ts'

const price = {
  price_in_micros_per_m: 1_500_000, price_out_micros_per_m: 7_500_000,
  price_cache_read_micros_per_m: 400_000, price_cache_write_micros_per_m: 1_500_000,
  overhead_bearer: 'seller',
} as const
const row: BuyerQuote = {
  listing_id: 'lst_a', short_code: 'quote1', model_code: 'deepseek-chat', kind: 'chat', model_enabled: true,
  seller_ref: 'sl_a', source_tag: 'relay', pinned: false, reason: null, current: price, previous: null,
  success: 3, failed: 0, limited: 0, disconnected: 0, cost_micros: '216000',
  last_paid: '2026-12-11T10:00:00+08:00', request_id: 'req_a',
}
type Bill = Parameters<typeof billIssue>[1] & Parameters<typeof repriceWorkload>[0]
const bill: Bill = {
  request_id: 'req_a', request_time: '2026-12-11T02:00:00Z', model_code: row.model_code,
  listing_id: row.listing_id, listing_short_code: row.short_code, call_type: 'chat', cost_micros: 72_000,
  success: true, billing_state: 'charged', usage_source: 'upstream', client_disconnected: false,
  input_tokens: 20_000, output_tokens: 5_000, cache_read_tokens: 0, cache_write_tokens: 0,
  overhead_bearer: 'seller', overhead_tokens: 0, items: [],
}
type Offer = Parameters<typeof comparableOffers>[1][number]
const original: Offer = {
  ...price, listing_id: row.listing_id, model_param: 'deepseek-chat@quote1', short_code: row.short_code,
  seller_ref: row.seller_ref, source_tag: 'relay', can_buy: true, mine: false,
  verify_status: 'verified', quality_tier: 'normal', cache_supported: true,
}
const other: Offer = {
  ...original, listing_id: 'lst_b', short_code: 'quote2', model_param: 'deepseek-chat@quote2',
  seller_ref: 'sl_b', price_in_micros_per_m: 1_600_000, price_out_micros_per_m: 6_600_000,
}

test('核对成交请求、挂牌、时间及实际计量，不用同请求号重试、断流或估算账单', () => {
  assert.equal(billIssue(row, bill), '')
  assert.equal(billIssue(row, { ...bill, billing_state: 'charged_platform', usage_source: 'platform' }), '')
  for (const patch of [{ request_id: 'req_b' }, { listing_id: 'lst_b' }, { listing_short_code: 'quote2' },
    { model_code: 'new' }, { request_time: '2026-12-11T02:00:01Z' }, { request_time: '' }, { success: false },
    { cost_micros: 0 }, { cost_micros: Number.MAX_SAFE_INTEGER + 1 }, { client_disconnected: true },
    { billing_state: 'charged_estimated' }, { usage_source: 'estimated' }, { usage_source: 'platform_estimated' },
    { call_type: 'embeddings' }, { call_type: 'rerank' }] as const) {
    assert.ok(billIssue(row, { ...bill, ...patch }))
  }
  assert.equal(repriceWorkload({ ...bill, overhead_bearer: 'buyer', overhead_tokens: 3, cache_read_tokens: 4 }), null)
})

test('缺失历史单价时按单笔扣费比较，不用近 30 天汇总金额，选用前拦截备选调价', () => {
  const offers = comparableOffers(row, [other, original])
  const current = deliveredQuote(bill, offers)
  const usage = repriceWorkload(bill)
  assert.ok(current && usage)
  assert.deepEqual(estimateChange(bill.cost_micros, estimate(current, usage).unit), { direction: '少', amount: 4_500n })
  const alternative = offers[0]
  assert.equal(estimate(alternative, usage).unit, 65_000n)
  const raised = { ...alternative, price_in_micros_per_m: 2_150_000 }
  const detail = { ...raised, status: 'listed', prices: [{ ...raised, current: true, scheduled: false,
    effective_from: '2026-12-11T03:00:00Z', effective_to: null }] }
  const now = Date.parse('2026-12-11T05:00:00Z')
  assert.match(selectionIssue(alternative, detail, now), /不一致/)
  assert.equal(selectionIssue(raised, detail, now), '')
  assert.deepEqual(estimateChange(bill.cost_micros, estimate(raised, usage).unit), { direction: '多', amount: 4_000n })
})

test('原报价停供时仅比较同模型备选，排除短码复用、异常归属、验真及计价不明的挂牌', () => {
  const paused: BuyerQuote = { ...row, current: null, reason: 'paused' }
  assert.deepEqual(comparableOffers(paused, [original, other]), [other])
  assert.deepEqual(comparableOffers(row, [original, other, { ...other, listing_id: 'lst_c' }]), [original])
  for (const patch of [{ listing_id: row.listing_id }, { model_param: 'new@quote2' }, { seller_ref: '' },
    { mine: true }, { can_buy: false }, { verify_status: 'rechecking' }, { quality_tier: 'degraded' },
    { overhead_bearer: undefined }, { cache_supported: false }, { price_cache_read_micros_per_m: null },
    { price_cache_write_micros_per_m: null }] as const) {
    assert.deepEqual(comparableOffers(row, [{ ...other, ...patch }]), [])
  }
  assert.deepEqual(comparableOffers(row, [{ ...original, seller_ref: other.seller_ref }]), [])
  assert.deepEqual(comparableOffers(row, [{ ...original, listing_id: 'changed' }]), [])
})

test('扣费中断后使用可核对的完整账单，保留最近扣费原回执', () => {
  const last = { request_id: 'req_b', request_time: '2026-12-11T10:10:00+08:00' }
  const complete = { request_id: bill.request_id, request_time: bill.request_time }
  const interrupted: BuyerQuote = {
    ...row, request_id: last.request_id, last_paid: last.request_time, last_key_id: 'key_b',
    last_incomplete: { ...last, outcome: 'stream_errors', cost_micros: '18000' },
    comparison_request: complete,
  }
  assert.deepEqual(comparisonCall(interrupted), complete)
  assert.equal(billIssue(interrupted, bill), '')
  assert.ok(billIssue(interrupted, { ...bill, ...last }))
  assert.ok(billIssue(interrupted, { ...bill, billing_state: 'blocked' }))
  assert.equal(comparisonKey(interrupted, { request_id: 'req_a', api_key_id: 'key_a' }), '')
  assert.equal(comparisonKey(interrupted, { request_id: 'req_b', api_key_id: 'key_other' }), '')
  assert.equal(comparisonKey(interrupted, { request_id: 'req_b', api_key_id: 'key_b' }), 'key_b')
  assert.equal(comparisonKey({ ...interrupted, last_key_id: null }, { request_id: 'req_b', api_key_id: 'key_b' }), '')
  assert.equal(interrupted.last_incomplete?.cost_micros, '18000')
})

test('缺少可比原单时仅支持手动比价，旧接口仍按原扣费核对', () => {
  assert.equal(comparisonCall(row)?.request_id, row.request_id)
  assert.equal(comparisonCall({ ...row, request_id: null }), null)
  for (const comparison_request of [null, { request_id: '', request_time: bill.request_time },
    { request_id: 'req_a', request_time: 'bad' }]) {
    assert.equal(comparisonCall({ ...row, comparison_request }), null)
    assert.ok(billIssue({ ...row, comparison_request }, bill))
  }
  assert.equal(issueName.disconnected, '客户端断开')
  assert.equal(issueName.stream_errors, '流式中断')
})

test('打开比价时复核到账退款，部分退回仍可比较原实测用量，全额退回要求重新选单', () => {
  const refund = { amount_micros: 100, cash_refundable_micros: 100, cash_transferred_micros: 0, gift_micros: 0 }
  assert.equal(billIssue(row, { ...bill, refund }), '')
  assert.match(billIssue(row, { ...bill, refund: { ...refund, amount_micros: bill.cost_micros } }), /全额退回/)
})

test('中断扣费按争议进度、退款和服务端核对时间区分处理方式', () => {
  const charge = {
    request_id: 'req_a', request_time: '2026-12-11T10:00:00Z', outcome: 'stream_errors',
    cost_micros: '72000', returned_micros: '9000', net_micros: '63000',
    dispute_deadline: '2026-12-18T10:00:00Z', dispute_active: false, can_check: true,
  } as const
  const end = Date.parse(charge.dispute_deadline)
  assert.equal(chargeAction(charge, end - 1), '可核对')
  assert.equal(chargeAction(charge, end), '争议期已过')
  assert.equal(chargeAction({ ...charge, can_check: false }, end - 1), '')
  assert.equal(chargeAction({ ...charge, net_micros: '0' }, end), '已全退')
  assert.equal(chargeAction({ ...charge, dispute_id: 'dsp_1' }, end), '争议已结束')
  assert.equal(chargeAction({ ...charge, dispute_id: 'dsp_1', dispute_active: true }, end), '争议处理中')
})

const pinned = { ...row, pinned: true, reason: 'paused' as const, current: null }
const current = { ...original, price_id: 'lp_a' }
const second = { ...other, price_id: 'lp_b' }
const snapshot: RepeatReport = {
  history: {
    from: '2026-11-12', to: '2026-12-11', listing: row.short_code, model_code: row.model_code,
    kind: 'chat', models: [row.model_code], limit: 100000, over_limit: false, calls: 1, estimated: 0,
    incomplete: 0, cost_micros: '72000', groups: [{ input: 20000, read: 0, write: 0, output: 5000, calls: 1 }],
  },
  archived: true, last_paid: { request_id: 'req_a', request_time: '2026-12-11T02:00:00Z' }, call_type: 'chat', stream: true,
  offers: [
    { listing_id: 'lst_a', price_id: 'lp_a', seller_ref: 'sl_a', same_seller: true, overhead_bearer: 'seller', source_tag: 'relay' },
    { listing_id: 'lst_b', price_id: 'lp_b', seller_ref: 'sl_b', same_seller: false, overhead_bearer: 'seller', source_tag: 'relay' },
  ],
}

test('复购只按实时质量档位提示降权或备用，行情缺失或价格缓存滞后时不误报', () => {
  const fresh = { ...snapshot, reference_price_id: 'lp_a', reference_quality_tier: 'normal' as const }
  const fallback = { ...fresh, reference_quality_tier: 'fallback' as const, offers: [] }
  assert.match(repeatQualityNotice(fallback), /备用线路/)
  assert.match(repeatQualityNotice({ ...fallback, reference_quality_tier: 'degraded' }), /降权/)
  assert.equal(repeatQualityNotice({ ...fallback, reference_price_id: undefined }), '')
  assert.equal(repeatQualityNotice({ ...fresh, reference_quality_tier: undefined }), '')
  assert.deepEqual(repeatOffers(pinned, fresh, [{ ...current, price_id: 'lp_old' }]), [])
  assert.equal(repeatQualityNotice(fresh), '')
  assert.equal(sameRepeatHistory(fresh, fallback), false)
})

test('跨期只用于置顶，恢复后核对原挂牌和当前价格版本，拒绝缓存旧价或被转交的原单', () => {
  assert.deepEqual(repeatOffers(row, snapshot, [current, second]), [])
  assert.deepEqual(repeatOffers(pinned, snapshot, [current, second]), [current, second])
  assert.deepEqual(repeatOffers(pinned, { ...snapshot, offers: snapshot.offers.slice(1) }, [current, second]), [second])
  for (const change of [{ price_id: 'lp_other' }, { price_id: undefined }, { seller_ref: 'sl_new' }, { mine: true }])
    assert.deepEqual(repeatOffers(pinned, snapshot, [{ ...current, ...change }]), [])
  assert.deepEqual(repeatOffers(pinned, snapshot, [current, { ...current, short_code: 'x' }]), [])
  assert.deepEqual(repeatOffers(pinned, { ...snapshot, offers: [{ ...snapshot.offers[0], same_seller: false }] }, [current]), [])
})

test('按原报价和不同卖家展示复购选择，不能把同店的两个挂牌当成两个备选卖家', () => {
  const extra = { ...second, listing_id: 'lst_c' }
  const report = { ...snapshot, offers: [...snapshot.offers, { ...snapshot.offers[1], listing_id: 'lst_c' }] }
  const result = repeatChoices(row.listing_id, report, [second, extra, current].map(quote => ({ quote })))
  assert.equal(result.otherSellers, 1)
  assert.deepEqual(result.rows.map(r => r.quote), [current, second, extra])
})

test('复购试算核对上次 Key、流式模式、截止日和逐组用量，扣费相同也要排除事后修正', () => {
  assert.equal(sameRepeatHistory(snapshot, structuredClone(snapshot)), true)
  const h = snapshot.history
  for (const change of [
    { last_key_id: 'new-key' }, { stream: false }, { history: { ...h, to: '2026-12-12' } },
    { history: { ...h, groups: [{ ...h.groups[0], read: 800 }] } },
  ]) assert.equal(sameRepeatHistory(snapshot, { ...snapshot, ...change }), false)
})

test('已保存的复购条件在其他设备更改、清除或价格版本更新后须按新条件重算', () => {
  const saved = { ...snapshot, repeat_version: 'old', reference_price_id: 'lp_a' }
  assert.equal(sameRepeatHistory(saved, { ...saved }), true)
  for (const change of [
    { repeat_version: 'new' }, { repeat_version: undefined },
    { reference_price_id: 'lp_new' }, { reference_price_id: undefined },
  ]) assert.equal(sameRepeatHistory(saved, { ...saved, ...change }), false)
})

test('复购消息按本人已保存的置顶定位，不会自动选择其他报价或要求订阅仍开启', () => {
  const listing = 'lst_00000000025bd'
  const plan: BuyerQuote = { ...pinned, listing_id: listing, repeat_version: 'v2',
    repeat_plan: { days: 7, budget_micros: '1', alerts_enabled: false } }
  assert.equal(reminderQuote([row, plan], listing), plan)
  for (const q of [{ ...plan, pinned: false }, { ...plan, repeat_plan: undefined }, { ...plan, repeat_version: undefined },
    { ...plan, model_enabled: false }, { ...plan, listing_id: 'lst_00000000025be' }])
    assert.equal(reminderQuote([q], listing), undefined)
  assert.equal(reminderQuote([], listing), undefined)
  for (const invalid of ['', 'bad', listing + '?buy=1', 'lst_00000000025i0']) {
    assert.equal(reminderQuote([{ ...plan, listing_id: invalid }], invalid), undefined)
  }
})
