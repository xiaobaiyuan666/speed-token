import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { MarketCatalogRow, TickerRow } from '../src/api/market.ts'
import { catalogMatches } from '../src/views/public/Hall/catalog.ts'
import { watchEntries } from '../src/views/user/Overview/quotes.ts'

const qwen: MarketCatalogRow = { model_code: 'qwen', vendor: '阿里云', display_name: '通义千问', origin: 'domestic' }
const plus = { ...qwen, model_code: 'qwen-plus', display_name: '通义千问 Plus' }
const catalog = [plus, qwen]
const filter = { q: '', vendor: '', origin: '', watch: false, official: false, quality: '' }
const watch = { ...filter, watch: true }

test('无搜索时不混入目录，按名称、编码或厂商搜索，完整编码优先', () => {
  assert.deepEqual(catalogMatches(catalog, [], ['qwen'], filter, null), [])
  const find = (q: string) => catalogMatches(catalog, [], [], { ...filter, q }, null).map(r => r.code)
  assert.deepEqual(find('  '), [])
  assert.deepEqual(find('千问 pLUs'), ['qwen-plus'])
  assert.deepEqual(find('  QWeN  '), ['qwen', 'qwen-plus'])
  assert.deepEqual(find('阿里云'), ['qwen-plus', 'qwen'])
})

test('自选保留保存顺序和已停用代码，停用项不提供详情，恢复在售后去重', () => {
  const saved = ['qwen', 'disabled', 'qwen-plus']
  const matches = catalogMatches(catalog, [], saved, watch, null)
  assert.deepEqual(matches.map(r => r.code), saved)
  assert.equal(matches[1].model, undefined)
  assert.deepEqual(catalogMatches(catalog, [plus], saved, watch, null), matches.slice(0, 2))
  assert.deepEqual(catalogMatches(catalog, [plus], [], { ...filter, q: 'qwen' }, null), matches.slice(0, 1))
  assert.deepEqual(catalogMatches([], [], saved, { ...watch, q: 'PLUS' }, null), [{ code: 'qwen-plus', model: undefined }])
})

test('自选和搜索都遵守厂商、产地、官方直连、价格及质量筛选，不给无行情模型推算价格', () => {
  for (const f of [watch, { ...filter, q: 'qwen' }]) {
    const saved = ['qwen', 'disabled']
    for (const extra of [{ vendor: 'OpenAI' }, { origin: 'overseas' }, { official: true }, { quality: 'success_99' }]) {
      assert.deepEqual(catalogMatches(catalog, [], saved, { ...f, ...extra }, null), [])
    }
    assert.deepEqual(catalogMatches(catalog, [], saved, f, 0), [])
    assert.deepEqual(catalogMatches(catalog, [], saved, f, 1_000_000), [])
  }
  assert.deepEqual(catalogMatches(catalog, [], ['qwen', 'disabled'], { ...watch, origin: 'domestic' }, null),
    [{ code: 'qwen', model: qwen }])
})

test('买家总览保留暂缺行情的自选，报价恢复后更新原位', () => {
  const quote = { ...qwen, listing_count: 1 } as TickerRow
  const codes = ['qwen-plus', 'qwen']
  assert.deepEqual(watchEntries([quote], codes), [{ code: 'qwen-plus', quote: undefined }, { code: 'qwen', quote }])
  const back = { ...plus, listing_count: 2 } as TickerRow
  assert.deepEqual(watchEntries([quote, back], codes), [{ code: 'qwen-plus', quote: back }, { code: 'qwen', quote }])
})
