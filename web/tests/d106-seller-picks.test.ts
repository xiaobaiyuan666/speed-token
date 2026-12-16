// 卖家报价的归纳三家、条件筛选、每行与众不同之处（views/public/ModelDetail/picks.ts）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { filterAlternatives, aboveLowestText, distinctText, hasTrait, matchTraits, pickSellers, traitCounts, type PickRow } from '../src/views/public/ModelDetail/picks.ts'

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
  assert.deepEqual(traitCounts([c, k]), { self: 0, official: 1, no_retention: 1, clean: 1, cache: 1, tool_stable: 0, preferred: 1, enterprise: 1 })
})

test('每行一句与众不同之处：是第一的写第一，否则样本不足写「样本较少」，都没有不写', () => {
  const items = [row('a', { is_lowest: true }), row('b', { success_rate_7d_ppm: 999_000, ttft_p50_7d_ms: 300 }), row('c'), row('new', { sample_n_7d: 4 })]
  const ps = pickSellers(items)
  assert.equal(distinctText(items[0], ps), '参评报价中综合单价最低')
  assert.equal(distinctText(items[1], ps), '近 7 天成功率最高 · 近 7 天首字延迟最低')
  assert.equal(distinctText(items[2], ps), '')
  assert.equal(distinctText(items[3], ps), '近 7 天样本较少')
})

// ---- 供应方式（views/public/ModelDetail/supply.ts）
import { platform, quoteIssue, supplyChoice, supplyModelName, supplyQuery, withPriority } from '../src/views/public/ModelDetail/supply.ts'

test('自己选报价：等待买家明确选用，缺失、本人、失效报价均不允许自动改选', () => {
  const items = [
    { short_code: 'abc123', mine: false, can_buy: true },
    { short_code: 'own123', mine: true, can_buy: true },
    { short_code: 'old123', mine: false, can_buy: false },
  ]
  const pick = supplyChoice({ pick: '1' })
  assert.equal(supplyModelName('x', pick), '')
  assert.match(quoteIssue(pick, items), /选用/)
  assert.match(quoteIssue(pick, []), /暂无在售/)
  assert.match(quoteIssue(pick, [items[1]]), /自测/)
  assert.match(quoteIssue(pick, items.slice(1)), /没有可选/)
  for (const listing of ['own123', 'old123', 'gone12', 'broken!', ['abc123', 'own123'], null]) {
    const selected = supplyChoice({ listing })
    assert.notEqual(selected.kind, 'platform')
    assert.ok(quoteIssue(selected, items))
  }
  assert.equal(quoteIssue(supplyChoice({ listing: 'abc123' }), items), '')
  assert.equal(quoteIssue(platform(), items), '')
})

test('登录和实名回跳保留选择，改选后移除旧策略或短码', () => {
  const chosen = supplyChoice({ listing: 'abc123', priority: ':cheap' })
  assert.equal(supplyModelName('gpt-x', chosen), 'gpt-x@abc123')
  const query = { priority: ':cheap', ...supplyQuery(chosen) }
  assert.equal(query.priority, undefined)
  assert.deepEqual(supplyChoice(query), chosen)
  for (const priority of ['', ':fast', ':cheap', ':stable']) {
    const selection = platform(priority)
    const changed = { ...query, ...supplyQuery(selection) }
    assert.deepEqual(supplyChoice(changed), selection)
    assert.equal(supplyModelName('gpt-x', selection), 'gpt-x' + priority)
    assert.equal(changed.listing, undefined)
  }
  assert.deepEqual(supplyChoice({ priority: ':other' }), platform())
})

test('请求排序仅替换示例中的完整模型名，不碰地址、其它字段和密钥占位符', () => {
  for (const snippet of ['"model": "test"', 'model="test"', "model: 'test'", 'model = "test"', '--model test']) {
    const raw = 'https://test/v1 ' + snippet + ' key="test"'
    assert.equal(withPriority(raw, 'test', ':cheap'), 'https://test/v1 ' + snippet.replace('test', 'test:cheap') + ' key="test"')
    assert.equal(withPriority(raw, 'test', ''), raw)
  }
  assert.equal(withPriority('model = "test@abc123"', 'test', ':fast'), 'model = "test@abc123"')
  assert.equal(withPriority('model="org/test-1.2"', 'org/test-1.2', ':stable'), 'model="org/test-1.2:stable"')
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

test('自营与直连独立，条件计数和最少变更建议只统计买家可用的报价', () => {
  const a = row('a', { self_operated: true })
  const b = row('b', { source_tag: 'official' })
  const both = { ...a, source_tag: 'official' as const }
  const items = [a, b, row('c', { self_operated: true }), { ...both, mine: true }, { ...both, can_buy: false }]
  assert.equal(traitCounts(items).self, 2)
  assert.equal(traitCounts(items).official, 1)
  const active = ['self', 'official', 'clean'] as const
  assert.deepEqual(filterAlternatives(items, [...active], true), [
    { labels: ['官方直连'], count: 2, keep: ['self', 'clean'], hideDegraded: true },
    { labels: ['平台自营'], count: 1, keep: ['official', 'clean'], hideDegraded: true },
  ])
  assert.deepEqual(filterAlternatives([...items, both], [...active], true), [])
  assert.deepEqual(filterAlternatives([{ ...both, quality_tier: 'degraded' }], [...active], true),
    [{ labels: ['隐藏降权'], count: 1, keep: active, hideDegraded: false }])
})

test('无报价、只有自己的报价或都不可用时，平台选择也无法继续接入', () => {
  assert.match(quoteIssue(platform(), []), /暂无在售/)
  assert.match(quoteIssue(platform(':fast'), [row('mine', { mine: true })]), /自测/)
  assert.match(quoteIssue(platform(), [row('off', { can_buy: false })]), /没有可选/)
  assert.equal(quoteIssue(platform(), [row('ok')]), '')
})
