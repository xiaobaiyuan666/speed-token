import test from 'node:test'
import assert from 'node:assert/strict'
import { canRespond, demandPage, demandQuery, eligibleCandidates, offerStatus } from '../src/views/user/SellerOverview/demands.ts'

const now = '2026-12-15T08:00:00Z'
const chat = {
  id: 'dmd_01', ready: true, kind: 'chat', model_code: 'fir', created_at: '2026-12-11T08:00:00Z',
  expires_at: '2026-12-18T08:00:00Z', max_in_micros_per_m: 1_800_001, max_out_micros_per_m: 7_200_000,
} as const
const listing = {
  short_code: 'south1', asset_name: '南区', price_id: 'price_01',
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000,
}
const offer = { ...listing, id: 'offer_01', seller_name: '云帆', created_at: now, active: true }

test('卖家只回应仍有效、本人未报价或上一次报价已失效的求购', () => {
  assert.equal(canRespond(chat, false, now), true)
  assert.equal(canRespond({ ...chat, offer }, false, now), false)
  assert.equal(canRespond({ ...chat, offer: { ...offer, active: false } }, false, now), true)
  assert.equal(canRespond(chat, true, now), false)
  assert.equal(canRespond(chat, false, '2026-12-18T16:00:00+08:00'), false)
  assert.equal(canRespond(chat, false, 'invalid'), false)
})

test('对话输入和输出上限分开检查，拒绝价格越限、缺版本和缺短码的候选', () => {
  const rows = [
    listing,
    { ...listing, price_in_micros_per_m: 1_800_002, price_out_micros_per_m: 1 },
    { ...listing, price_in_micros_per_m: 1, price_out_micros_per_m: 7_200_001 },
    { ...listing, price_id: '' },
    { ...listing, short_code: '' },
    { ...listing, price_in_micros_per_m: -1 },
  ]
  assert.deepEqual(eligibleCandidates(chat, rows), [listing])
})

test('向量和重排按输入上限检查，无需填写输出价', () => {
  for (const kind of ['embedding', 'rerank'] as const) {
    const d = { ...chat, kind, max_out_micros_per_m: 0 }
    assert.deepEqual(eligibleCandidates(d, [listing, { ...listing, price_in_micros_per_m: 2_000_000 }]), [listing])
  }
})

test('刷新求购保留当前页，需求过期后回到最后一页', () => {
  assert.equal(demandPage(2, 30, 8), 2)
  assert.equal(demandPage(3, 16, 8), 2)
  assert.equal(demandPage(2, 0, 8), 1)
})

test('我已回应与模型关键词可以组合并跨页筛选，取消后清掉 mine 参数', () => {
  assert.deepEqual(demandQuery(2, 8, ' vendor/Fir ', true), { page: 2, page_size: 8, model: 'vendor/Fir', mine: 1 })
  assert.equal(demandQuery(1, 8, '', false).mine, undefined)
})

test('可回应筛选交给服务端，与模型和已回应叠加可找出需要重报的需求', () => {
  assert.deepEqual(demandQuery(1, 8, ' X ', false, true), { page: 1, page_size: 8, model: 'X', mine: undefined, ready: 1 })
  assert.equal(demandQuery(2, 8, '', true, true).mine, 1)
  assert.equal(demandQuery(1, 8, '', false).ready, undefined)
})

test('失效筛选包括没有替代挂牌的本人报价，可以叠加可回应', () => {
  assert.deepEqual(demandQuery(2, 8, ' X ', false, false, true), { page: 2, page_size: 8, model: 'X', mine: 1, stale: 1 })
  assert.deepEqual(demandQuery(1, 8, '', false, true, true), { page: 1, page_size: 8, model: '', mine: 1, stale: 1, ready: 1 })
})

test('区分失效原因，求购结束不再引导重报，未升级的接口仍显示失效', () => {
  const stale = { ...offer, active: false }
  assert.equal(offerStatus(offer), '已回应')
  assert.equal(offerStatus(stale), '报价失效')
  assert.equal(offerStatus({ ...stale, inactive_reason: 'paused' }), '挂牌已停售')
  assert.equal(offerStatus({ ...stale, inactive_reason: 'price_changed' }), '原价已失效')
  assert.equal(offerStatus({ ...stale, inactive_reason: 'unavailable' }), '挂牌暂不可用')
  assert.equal(canRespond({ ...chat, offer: { ...stale, inactive_reason: 'ended' } }, false, now), false)
})
