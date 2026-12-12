// 卖家报价的归纳三家、条件筛选、每行与众不同之处（views/public/ModelDetail/picks.ts）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { aboveLowestText, distinctText, hasTrait, matchTraits, pickSellers, traitCounts, type PickRow } from '../src/views/public/ModelDetail/picks.ts'

const row = (short_code: string, o: Partial<PickRow> = {}): PickRow => ({
  short_code,
  mine: false,
  can_buy: true,
  source_tag: 'relay',
  seller_kyc_type: 'enterprise',
  overhead_bearer: 'seller',
  quality_tier: 'normal',
  cache_supported: false,
  composite_micros_per_m: 6_000_000,
  is_lowest: false,
  success_rate_7d_ppm: 990_000,
  ttft_p50_7d_ms: 900,
  sample_n_7d: 500,
  ...o,
})
const kinds = (ps: { kind: string; row: PickRow }[]) => Object.fromEntries(ps.map((p) => [p.kind, p.row.short_code]))

test('归纳三家：价格最低用后端的 is_lowest，最稳定看 7 天成功率，响应最快看 7 天首字延迟', () => {
  const items = [
    row('a', { is_lowest: true, composite_micros_per_m: 6_000_000 }),
    row('b', { composite_micros_per_m: 8_400_000, success_rate_7d_ppm: 999_000 }),
    row('c', { composite_micros_per_m: 6_720_000, ttft_p50_7d_ms: 400 }),
  ]
  const ps = pickSellers(items)
  assert.deepEqual(kinds(ps), { lowest: 'a', stable: 'b', fast: 'c' })
  assert.equal(aboveLowestText(ps[0].aboveLowestPpm), '')
  assert.equal(aboveLowestText(ps[1].aboveLowestPpm), '比最低价高 40%')
  assert.equal(aboveLowestText(ps[2].aboveLowestPpm), '比最低价高 12%')
})

test('可调用的挂牌不到 3 家不出归纳卡；本人的、不可调用的不算数', () => {
  assert.deepEqual(pickSellers([row('a'), row('b')]), [])
  assert.deepEqual(pickSellers([row('a'), row('b'), row('c', { mine: true }), row('d', { can_buy: false })]), [])
})

test('样本不足的不参加最稳定、响应最快；买家承担附加量、质量降权的不参加任何一项', () => {
  const items = [
    row('a', { is_lowest: true }),
    row('lucky', { sample_n_7d: 3, success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 100 }),
    row('oh', { overhead_bearer: 'buyer', composite_micros_per_m: 1, success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 50 }),
    row('down', { quality_tier: 'degraded', success_rate_7d_ppm: 1_000_000, ttft_p50_7d_ms: 60 }),
    row('b', { success_rate_7d_ppm: 995_000, ttft_p50_7d_ms: 700 }),
  ]
  assert.deepEqual(kinds(pickSellers(items)), { lowest: 'a', stable: 'b', fast: 'b' })
})

test('成功率或延迟并列时取更便宜的一家；同一家可以同时是几项第一', () => {
  const items = [row('a', { is_lowest: true, composite_micros_per_m: 5_000_000 }), row('b'), row('c')]
  assert.deepEqual(kinds(pickSellers(items)), { lowest: 'a', stable: 'a', fast: 'a' })
  assert.equal(aboveLowestText(0), '与最低价相近')
})

test('条件筛选：多选取交集；声明不留存只认卖家声明 retention = none', () => {
  const c = row('c', { source_tag: 'official', cache_supported: true, data_policy: { retention: 'none' }, seller_grade: { grade: 'preferred' } })
  const k = row('k', { overhead_bearer: 'buyer', seller_kyc_type: 'individual', data_policy: { retention: 'temporary' } })
  assert.equal(matchTraits(c, ['official', 'no_retention', 'clean', 'cache', 'preferred', 'enterprise']), true)
  assert.equal(hasTrait(k, 'clean'), false)
  assert.equal(hasTrait(k, 'no_retention'), false)
  assert.equal(hasTrait(k, 'enterprise'), false)
  assert.equal(matchTraits(k, []), true)
  assert.deepEqual(traitCounts([c, k]), { official: 1, no_retention: 1, clean: 1, cache: 1, tool_stable: 0, preferred: 1, enterprise: 1 })
})

test('每行一句与众不同之处：是第一的写第一，否则样本不足写「样本较少」，都没有不写', () => {
  const items = [row('a', { is_lowest: true }), row('b', { success_rate_7d_ppm: 999_000, ttft_p50_7d_ms: 300 }), row('c'), row('new', { sample_n_7d: 4 })]
  const ps = pickSellers(items)
  assert.equal(distinctText(items[0], ps), '本模型价格最低')
  assert.equal(distinctText(items[1], ps), '近 7 天成功率最高 · 近 7 天首字延迟最低')
  assert.equal(distinctText(items[2], ps), '')
  assert.equal(distinctText(items[3], ps), '近 7 天样本较少')
})

// ---- 供应方式（views/public/ModelDetail/supply.ts）
import { supplyMode, supplyModelName, supplyNote, supplySingle } from '../src/views/public/ModelDetail/supply.ts'

test('供应方式由「选没选定挂牌」和账号级路由排序推出', () => {
  assert.equal(supplyMode(null, null), 'auto')
  assert.equal(supplyMode(null, 'balanced'), 'auto')
  assert.equal(supplyMode(null, 'price'), 'pref')
  assert.equal(supplyMode(null, 'ttft'), 'pref')
  assert.equal(supplyMode('ab12', 'price'), 'pin')
  assert.equal(supplyModelName('gpt-x', null), 'gpt-x')
  assert.equal(supplyModelName('gpt-x', 'ab12'), 'gpt-x@ab12')
})

test('每种供应方式的一句说明：指定时写明失败默认报错；偏好写明对全部模型生效', () => {
  assert.match(supplyNote('auto', 3), /在 3 个可用挂牌中.*失败自动切换/)
  // 只有一个可用挂牌时不写「失败自动切换」
  assert.match(supplyNote('auto', 1), /^当前只有 1 个可用挂牌/)
  assert.ok(!supplyNote('auto', 1).includes('失败自动切换'))
  assert.ok(!supplyNote('pref', 1, '低价优先').includes('失败自动切换'))
  assert.equal(supplyNote('auto', 0), '当前没有可调用的挂牌。')
  assert.equal(supplySingle(1, null), true)
  assert.equal(supplySingle(1, 'ab12'), false)
  assert.equal(supplySingle(2, null), false)
  assert.match(supplyNote('pref', 5, '低价优先'), /按「低价优先」选择.*对全部模型生效/)
  assert.match(supplyNote('pin', 5), /默认直接报错/)
})

// ---- 工具调用稳定筛选、请求级路由后缀
import { SORT_SUFFIXES } from '../src/views/public/ModelDetail/supply.ts'
import { hasTrait as hasTrait108, traitCounts as traitCounts108, TRAITS as TRAITS108 } from '../src/views/public/ModelDetail/picks.ts'

test('「工具调用稳定」是一个筛选条件，只认后端给的 tool_stable', () => {
  const base = { short_code: 'a', mine: false, can_buy: true, source_tag: 'relay', seller_kyc_type: 'individual', quality_tier: 'normal', cache_supported: false, composite_micros_per_m: 1, is_lowest: false, success_rate_7d_ppm: null, ttft_p50_7d_ms: null, sample_n_7d: 0 } as const
  assert.ok(TRAITS108.some((t) => t.key === 'tool_stable' && t.label === '工具调用稳定'))
  assert.equal(hasTrait108({ ...base, tool_stable: true }, 'tool_stable'), true)
  assert.equal(hasTrait108({ ...base }, 'tool_stable'), false)
  assert.equal(traitCounts108([{ ...base, tool_stable: true }, { ...base }]).tool_stable, 1)
})

test('路由后缀与后端一致：:cheap / :fast / :stable', () => {
  assert.deepEqual(SORT_SUFFIXES.map((s) => s.suffix), [':cheap', ':fast', ':stable'])
})
