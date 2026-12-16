// 「收入流水 › 按日汇总」的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { adjustOf, callQuery, dailyRowKey, drillQuery, statusParts } from '../src/views/user/Statements/income-daily.ts'

const st = (o: Partial<Record<string, number>> = {}) => ({
  holding_micros: 0,
  available_micros: 0,
  on_hold_micros: 0,
  in_statement_micros: 0,
  settled_micros: 0,
  reversed_micros: 0,
  ...o,
})

test('状态构成只列非零项，按固定顺序', () => {
  assert.deepEqual(statusParts(null), [])
  assert.deepEqual(statusParts(st()), [])
  const parts = statusParts(st({ settled_micros: 5, holding_micros: 3, on_hold_micros: 2 }))
  assert.deepEqual(
    parts.map((p) => [p.key, p.label, p.micros]),
    [
      ['holding', '观察期中', 3],
      ['on_hold', '暂停结算', 2],
      ['settled', '已结清', 5],
    ],
  )
})

test('全额冲正相加不足 1 分时不列', () => {
  assert.deepEqual(statusParts(st({ reversed_micros: 3 })), [])
  assert.equal(statusParts(st({ reversed_micros: -20_000 }))[0].label, '已冲正')
})

test('行键、调整、下钻', () => {
  assert.equal(dailyRowKey({ day: '2026-10-05', listing_id: null, model_code: null }), '2026-10-05|-|-')
  assert.equal(dailyRowKey({ day: '2026-10-05', listing_id: 'lst_1', model_code: 'gpt' }), '2026-10-05|lst_1|gpt')
  assert.equal(adjustOf({ reversal_micros: -3, adjustment_micros: 1 }), -2)
  assert.deepEqual(drillQuery({ day: '2026-10-05', listing_id: null, model_code: null }), { day: '2026-10-05' })
  const row = { day: '2026-10-05', listing_id: 'lst_1', model_code: 'gpt' }
  assert.deepEqual(drillQuery(row), row)
})

test('概览与按挂牌的成交下钻沿用报表日期，月初不跨月，月中不漏月初', () => {
  for (const to of ['2026-12-02', '2026-12-15', '2026-12-31']) {
    const range = { from: '2026-12-01', to }
    assert.deepEqual(callQuery(range), { tab: 'logs', ...range })
  }
  assert.deepEqual(callQuery({ from: '2026-11-01', to: '2026-12-15' }, 'lst_a'), {
    tab: 'logs', from: '2026-11-15', to: '2026-12-15', listing_id: 'lst_a',
  })
})

test('明细里的 available 叫「已过观察期」，不与页首「可用」卡片同名', () => {
  assert.equal(statusParts(st({ available_micros: 5 }))[0].label, '已过观察期')
})
