// 「收入流水 › 按日汇总」的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { adjustOf, dailyRowKey, drillQuery, statusParts } from '../src/views/user/Statements/income-daily.ts'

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
  assert.deepEqual(drillQuery({ day: '2026-10-05', listing_id: null }), { tab: 'logs', from: '2026-10-05', to: '2026-10-05' })
  assert.equal(drillQuery({ day: '2026-10-05', listing_id: 'lst_1' }).listing_id, 'lst_1')
})

test('明细里的 available 叫「已过观察期」，不与页首「可用」卡片同名', () => {
  assert.equal(statusParts(st({ available_micros: 5 }))[0].label, '已过观察期')
})
