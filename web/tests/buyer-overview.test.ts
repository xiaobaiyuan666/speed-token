import { test } from 'node:test'
import assert from 'node:assert/strict'
import type { TickerRow } from '../src/api/market.ts'
import { pickOverviewQuotes } from '../src/views/user/Overview/quotes.ts'

function quote(model_code: string, overrides: Partial<TickerRow> = {}): TickerRow {
  return {
    model_code,
    kind: 'chat',
    listing_count: 1,
    min_price_listing: 'offer',
    min_price_in_micros_per_m: 1_000_000,
    min_price_out_micros_per_m: 2_000_000,
    ...overrides,
  } as TickerRow
}

test('首次接入按市场顺序显示最多四个在售模型，有使用历史时不补市场行情', () => {
  const rows = ['b', 'a', 'd', 'c', 'e'].map(code => quote(code))
  assert.deepEqual(pickOverviewQuotes(rows, [], true), rows.slice(0, 4))
  assert.deepEqual(pickOverviewQuotes(rows, [], false), [])
})

test('自选或常用的顺序优先，行情缺失时不拿其他模型顶替', () => {
  const rows = [quote('a'), quote('b'), quote('c')]
  assert.deepEqual(pickOverviewQuotes(rows, ['c', 'a'], true), [rows[2], rows[0]])
  assert.deepEqual(pickOverviewQuotes(rows, ['b'], false), [rows[1]])
  assert.deepEqual(pickOverviewQuotes(rows, ['missing'], true), [])
})

test('没有可用报价时隐藏首次接入列表，向量和重排模型只要求输入报价', () => {
  const invalid = [
    quote('inactive', { listing_count: 0 }),
    quote('unverified', { min_price_listing: null }),
    quote('no-in', { min_price_in_micros_per_m: null }),
    quote('no-out', { min_price_out_micros_per_m: null }),
    quote('legacy-chat', { kind: undefined, min_price_out_micros_per_m: null }),
  ]
  const inputOnly = [
    quote('embed', { kind: 'embedding', min_price_out_micros_per_m: null }),
    quote('rerank', { kind: 'rerank', min_price_out_micros_per_m: null }),
  ]
  assert.deepEqual(pickOverviewQuotes(invalid, [], true), [])
  assert.deepEqual(pickOverviewQuotes([...invalid, ...inputOnly], [], true), inputOnly)
})
