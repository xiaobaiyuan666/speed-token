// 自选合并、7 天最低价走势小图、模型对比、状态页口径。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  MAX_WATCHLIST,
  capWatchlist,
  localMergeable,
  mergeWatchlists,
  parseStoredWatch,
  reconcileWatchlist,
  sameWatchlist,
  toggleWatch,
  toggleWatchCapped,
} from '../src/utils/watchlist.ts'
import { sparkPath, trendOf, trendText } from '../src/utils/sparkline.ts'
import {
  bestKeys,
  buildListingCol,
  buildModelCol,
  lowestQuote,
  parseCompareQuery,
  parseItemKey,
  policyCoverage,
  toggleCompare,
  type CompareQuote,
  type CompareTickerRow,
} from '../src/utils/compare.ts'
import { availText, bannerKey, bannerText, dayTip, incidentAffects, levelOf } from '../src/utils/status-page.ts'

test('自选合并：前者在前，去重去空白', () => {
  assert.deepEqual(mergeWatchlists(['a', 'b'], [' b ', 'c', '', 'a']), ['a', 'b', 'c'])
  assert.deepEqual(parseStoredWatch('["x","x",1,"y"]'), ['x', 'y'])
  assert.deepEqual(parseStoredWatch('坏数据'), [])
  assert.deepEqual(parseStoredWatch(null), [])
  assert.ok(sameWatchlist(['a', 'b'], ['a', 'b']))
  assert.ok(!sameWatchlist(['a', 'b'], ['b', 'a']))
  assert.deepEqual(toggleWatch(['a'], 'b'), ['a', 'b'])
  assert.deepEqual(toggleWatch(['a', 'b'], 'a'), ['b'])
})

test('走势小图：null 断笔，全相同画中线', () => {
  const s = sparkPath([10, 20, null, 15], 64, 20, 2)
  assert.equal(s.points.length, 3)
  assert.match(s.d, /^M2 18 L22 2 M62 10$/)
  assert.equal(s.last?.v, 15)
  const flat = sparkPath([5, 5, 5], 10, 20)
  assert.ok(flat.points.every((p) => p.y === 10))
  assert.equal(sparkPath([null, null]).d, '')
})

test('走势文案：不足两天为空，1% 内持平，跌幅向下取整', () => {
  assert.equal(trendText([null, 100]), '')
  assert.equal(trendText([100, 100.5]), '7 天持平')
  assert.equal(trendText([100, null, 88]), '7 天降 12%')
  assert.equal(trendText([100, 105.9]), '7 天涨 5%')
  assert.equal(trendOf([100, 50])?.dir, 'down')
})

const row: CompareTickerRow = {
  model_code: 'gpt-4o',
  display_name: 'GPT-4o',
  vendor: 'OpenAI',
  listing_count: 3,
  official_count: 1,
  success_rate_24h_ppm: 990_000,
  ttft_p50_24h_ms: 800,
  sample_n_24h: 500,
  context_length: 128_000,
  ref_price_in_micros_per_m: 18_000_000,
  ref_price_out_micros_per_m: 72_000_000,
}
const q = (o: Partial<CompareQuote>): CompareQuote => ({
  short_code: 'AAA',
  model_param: 'gpt-4o@AAA',
  asset_name: '小站',
  source_tag: 'relay',
  price_in_micros_per_m: 15_000_000,
  price_out_micros_per_m: 75_000_000,
  price_cache_read_micros_per_m: 1_500_000,
  cache_supported: true,
  composite_micros_per_m: 30_000_000,
  is_lowest: false,
  success_rate_24h_ppm: null,
  ttft_p50_24h_ms: null,
  sample_n_24h: 0,
  data_policy: null,
  ...o,
})

test('对比地址解析与勾选上限', () => {
  assert.deepEqual(parseCompareQuery('a, b,a,,c,d,e'), ['a', 'b', 'c', 'd'])
  assert.deepEqual(parseItemKey('gpt-4o@AB12'), { model: 'gpt-4o', listing: 'AB12' })
  assert.deepEqual(parseItemKey('gpt-4o'), { model: 'gpt-4o', listing: null })
  const r = toggleCompare(['a', 'b', 'c', 'd'], 'e')
  assert.equal(r.list.length, 4)
  assert.match(r.error, /最多对比 4 个/)
  assert.deepEqual(toggleCompare(['a', 'b'], 'a').list, ['b'])
})

test('模型列取最低价挂牌的价格与缓存价，成功率取模型级', () => {
  const quotes = [
    q({ short_code: 'B', composite_micros_per_m: 40_000_000, data_policy: { retention: 'none', training: false, retention_days: null, region: null, policy_url: null, note: null } }),
    q({ short_code: 'A', is_lowest: true, cache_supported: false }),
    q({ short_code: 'C', source_tag: 'official', composite_micros_per_m: 50_000_000 }),
  ]
  assert.equal(lowestQuote(quotes)?.short_code, 'A')
  const c = buildModelCol(row, quotes, 'gpt-4o')
  assert.equal(c.price_listing, 'A')
  assert.equal(c.cache_read, null, '最低价挂牌不支持缓存')
  assert.equal(c.success_ppm, 990_000)
  assert.equal(c.source, '官方直连 1 · 中转 2')
  assert.equal(c.data_policy, '声明不留存且不训练：1 / 3 个挂牌')
  assert.equal(policyCoverage([]), '—')
  const missing = buildModelCol(null, [], 'nope')
  assert.ok(missing.missing)
})

test('挂牌列用挂牌自己的数字；下架的标 missing', () => {
  const c = buildListingCol(row, q({ short_code: 'C', source_tag: 'official', success_rate_24h_ppm: 999_000 }), 'gpt-4o@C', null, (p) => (p ? 'x' : '未声明'))
  assert.equal(c.source, '官方直连')
  assert.equal(c.success_ppm, 999_000)
  assert.equal(c.cache_read, 1_500_000)
  assert.equal(c.data_policy, '未声明')
  assert.ok(buildListingCol(row, null, 'gpt-4o@X').missing)
})

test('更优标记：至少两列有值且不全相等', () => {
  const a = buildModelCol(row, [q({ is_lowest: true })], 'a')
  const b = buildModelCol({ ...row, ttft_p50_24h_ms: 500 }, [q({ is_lowest: true, price_in_micros_per_m: 1 })], 'b')
  assert.deepEqual([...bestKeys([a, b], (c) => c.ttft_ms, 'min')], ['b'])
  assert.deepEqual([...bestKeys([a, b], (c) => c.success_ppm, 'max')], [])
  assert.deepEqual([...bestKeys([a], (c) => c.price_in, 'min')], [])
})

test('状态页口径', () => {
  assert.equal(levelOf(null), 'unknown')
  assert.equal(levelOf(950_000), 'ok')
  assert.equal(levelOf(949_999), 'degraded')
  assert.equal(levelOf(799_999), 'poor')
  assert.equal(availText(999_999), '99.99%')
  assert.equal(availText(949_999), '94.99%')
  assert.equal(availText(null), '—')
  assert.equal(dayTip({ day: '2026-11-14', availability_ppm: null, sample_n: 0, err_429_n: 0 }), '11-14：没有请求')
  assert.match(dayTip({ day: '2026-11-14', availability_ppm: null, sample_n: 60, err_429_n: 60 }), /全部被限流/)
  assert.equal(
    dayTip({ day: '2026-11-14', availability_ppm: 992_000, sample_n: 1200, err_429_n: 2 }),
    '11-14：1,200 次请求（其中 2 次被限流 429），可用率 99.20%（不含 429）',
  )
  const inc = [
    { id: 'inc_2', title: '超时', impact: 'major' as const, models: ['gpt-4o'], active: true },
    { id: 'inc_1', title: '已恢复', impact: 'minor' as const, models: [], active: false },
  ]
  assert.ok(incidentAffects(inc[1], 'any'))
  assert.ok(!incidentAffects(inc[0], 'qwen'))
  assert.equal(bannerText(inc), '进行中的事故：超时（gpt-4o，大面积失败或变慢）')
  assert.equal(bannerText([inc[1]]), '')
  assert.match(bannerText([inc[0], { ...inc[1], active: true }]), /有 2 起进行中的事故，影响 gpt-4o、全站/)
  assert.equal(bannerKey(inc), 'inc_2')
})

test('自选：上限、归属、合并在途时的切换重放（审查修正）', () => {
  const full = Array.from({ length: MAX_WATCHLIST + 5 }, (_, i) => `m${i}`)
  assert.equal(capWatchlist(full).length, MAX_WATCHLIST)
  assert.equal(toggleWatchCapped(capWatchlist(full), 'new'), null)
  assert.deepEqual(toggleWatchCapped(capWatchlist(full), 'm0')?.length, MAX_WATCHLIST - 1)
  assert.deepEqual(toggleWatchCapped(['a'], 'b'), ['a', 'b'])
  // 本机只显示游客或当前账号的副本。
  assert.ok(localMergeable(null, 'u1'))
  assert.ok(localMergeable('u1', 'u1'))
  assert.ok(!localMergeable('u0', 'u1'))
  // 请求在途时新增 c、取消 a，保留两条待写入的改动。
  const edits = new Map([['c', true], ['a', false]])
  assert.deepEqual(reconcileWatchlist(['a', 'b'], edits, new Map()), { list: ['b', 'c'], remaining: edits })
  assert.deepEqual(reconcileWatchlist(['a', 'b'], new Map(), new Map()), { list: ['a', 'b'], remaining: new Map() })
  // 发送勾选后又取消、重新勾选，最终意图已被该次写入确认。
  const saved = new Map([['a', true]])
  assert.deepEqual(reconcileWatchlist(['a'], saved, saved), { list: ['a'], remaining: new Map() })
})

test('对比：向量 / 重排模型的输出价不适用、不算「更优」（审查修正）', () => {
  const base = { display_name: '', vendor: 'V', listing_count: 1, official_count: 0, success_rate_24h_ppm: null, ttft_p50_24h_ms: null, sample_n_24h: 0, ref_price_in_micros_per_m: 0, ref_price_out_micros_per_m: 0 }
  const q = (code: string, out: number) => ({
    short_code: code, price_in_micros_per_m: 1_000_000, price_out_micros_per_m: out, composite_micros_per_m: 1, cache_supported: false,
    price_cache_read_micros_per_m: 0, success_rate_24h_ppm: null, ttft_p50_24h_ms: null, sample_n_24h: 0, source_tag: 'relay', can_buy: true,
  })
  const chat = buildModelCol({ ...base, model_code: 'c', kind: 'chat' }, [q('A', 2_000_000)] as never, 'c')
  const emb = buildModelCol({ ...base, model_code: 'e', kind: 'embedding' }, [q('B', 0)] as never, 'e')
  assert.equal(emb.embed, true)
  assert.equal(emb.price_out, null)
  assert.equal(chat.embed, false)
  assert.equal(bestKeys([chat, emb], (c) => c.price_out, 'min').size, 0)
})
