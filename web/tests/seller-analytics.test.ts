// 卖家经营分析页的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  analyticsOffer,
  repeatText,
  bandColor,
  bandPos,
  bars,
  failRatePpm,
  failShares,
  modelOptions,
  parseDays,
  pctOf,
  priceText,
  shareText,
  shareTone,
  shortDay,
} from '../src/views/user/SellerAnalytics/analytics.ts'

test('百分比与份额对比', () => {
  assert.equal(pctOf(null), '—')
  assert.equal(pctOf(50_000), '5.0%')
  assert.equal(pctOf(947_368), '94.7%')
  assert.equal(shareTone({ share_ppm: 50_000, model_share_ppm: 200_000, candidate_n: 1000 }), 'low')
  assert.equal(shareTone({ share_ppm: 150_000, model_share_ppm: 200_000, candidate_n: 1000 }), 'normal')
  assert.equal(shareTone({ share_ppm: 280_000, model_share_ppm: 200_000, candidate_n: 1000 }), 'high')
  assert.equal(shareTone({ share_ppm: null, model_share_ppm: 200_000, candidate_n: 0 }), 'none')
  assert.equal(shareText({ share_ppm: null, model_share_ppm: null, candidate_n: 0 }), '统计期内没有作为候选')
  assert.equal(shareText({ share_ppm: 50_000, model_share_ppm: 200_000, candidate_n: 10 }), '被选中 5.0%，同模型平均 20.0%')
  assert.equal(shareText({ share_ppm: 50_000, model_share_ppm: null, candidate_n: 10 }), '被选中 5.0%')
})

test('价格位置', () => {
  assert.equal(bandColor('cheapest20'), 'green')
  assert.equal(bandColor('top30'), 'red')
  assert.equal(bandColor(null), 'gray')
  assert.equal(bandPos(null), null)
  assert.equal(bandPos(0), 0)
  assert.equal(bandPos(1_000_000), 100)
  assert.equal(bandPos(333_333), 33)
  assert.equal(priceText(null), '未定价')
  assert.equal(priceText({ cheaper: 0, total: 1, same: 0 }), '目前只有你在卖')
  assert.equal(priceText({ cheaper: 4, total: 5, same: 0 }), '5 个在售挂牌中有 4 个比你便宜')
  assert.equal(priceText({ cheaper: 0, total: 4, same: 2 }), '4 个在售挂牌中有 0 个比你便宜，2 个与你同价')
})

test('失败分布合计 100%', () => {
  assert.deepEqual(failShares([]), [])
  const r = failShares([
    { class: 'rate_limited', label: '限速', n: 1 },
    { class: 'timeout', label: '超时', n: 1 },
    { class: 'other', label: '其他', n: 1 },
  ])
  assert.equal(r.reduce((s, x) => s + x.pct, 0), 100)
  assert.deepEqual(r.map((x) => x.pct), [34, 33, 33])
  assert.deepEqual(failShares([{ class: 'x', label: 'x', n: 3 }]).map((x) => x.pct), [100])
  assert.equal(failRatePpm(0, 0), null)
  assert.equal(failRatePpm(1, 3), 250_000)
})

test('柱高、日期、天数', () => {
  const b = bars(
    [
      { day: '2026-11-17', v: 5 },
      { day: '2026-11-18', v: 10 },
      { day: '2026-11-19', v: null },
    ],
    (r) => r.v,
  )
  assert.deepEqual(b.map((x) => x.h), [50, 100, 0])
  assert.equal(b[2].v, null)
  assert.deepEqual(bars([{ day: 'd', v: 0 }], (r) => r.v).map((x) => x.h), [0])
  assert.equal(shortDay('2026-11-18'), '11-18')
  assert.equal(parseDays('30'), 30)
  assert.equal(parseDays(['30']), 30)
  assert.equal(parseDays('14'), 7)
  assert.equal(parseDays(undefined), 7)
})

test('模型筛选选项并上当前值；同为最低价有自己的颜色', () => {
  assert.deepEqual(modelOptions([], 'gpt-4o'), ['gpt-4o'])
  assert.deepEqual(modelOptions(['a', 'b'], 'b'), ['a', 'b'])
  assert.deepEqual(modelOptions(['a', 'b'], 'c'), ['a', 'b', 'c'])
  assert.deepEqual(modelOptions(['a'], ''), ['a'])
  assert.equal(bandColor('tied_lowest'), 'lime')
})

test('复购占比以服务端当前范围的去重扣费买家为分母，零买家和旧接口没有比例', () => {
  assert.equal(repeatText({ paid: 28, repeat: 21 }), '75.0%')
  assert.equal(repeatText({ paid: 3, repeat: 1 }), '33.3%')
  assert.equal(repeatText({ paid: 1, repeat: 0 }), '0.0%')
  assert.equal(repeatText({ paid: 0, repeat: 0 }), '—')
  assert.equal(repeatText({ paid: 1, repeat: 2 }), '—')
  assert.equal(repeatText(), '—')
})

test('挂牌分析只用当前在售详情定位比价和调价，不用总览其他报价兜底', () => {
  const row = { listing_id: 'lst_2', status: 'listed', short_code: 'demo02', asset_name: '云帆高速', asset_id: 'ast_2', model_code: 'deepseek-chat' }
  assert.deepEqual(analyticsOffer(row), { id: 'lst_2', model: 'deepseek-chat', name: '云帆高速', asset: 'ast_2', short: 'demo02', price: null })
  assert.equal(analyticsOffer({ ...row, asset_id: undefined })?.asset, undefined)
  assert.equal(analyticsOffer({ ...row, status: 'paused' }), null)
  assert.equal(analyticsOffer({ ...row, status: 'delisted' }), null)
  assert.equal(analyticsOffer({ ...row, short_code: '' }), null)
  assert.equal(analyticsOffer(), null)
})
