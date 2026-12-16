import { test } from 'node:test'
import assert from 'node:assert/strict'
import { meterLines, payoutLabel, splitLines, summarizeTrace, traceStatus } from '../src/views/user/Statements/income-trace.ts'
import type { TraceEntry, TraceStatement } from '../src/api/console/sell-statements.ts'

const statement: TraceStatement = {
  id: 'stm_1', statement_no: 'ST202611001', period: '2026-11', status: 'paid', paid_via: 'transfer',
  payable_amount_micros: 60_000, transferred_amount_micros: 0,
}
const original: TraceEntry = {
  id: 'ent_1', type: 'deal', status: 'released', hold_flags: [], posted: true,
  gross_amount_micros: 72_000, platform_fee_micros: 5_760, seller_income_micros: 66_240, refunded_micros: 0,
  reversal_reason: null, created_at: '2026-11-19T00:00:00+08:00', settle_at: '2026-11-19T00:00:00+08:00',
  released_at: '2026-11-27T00:10:00+08:00', release_at: '2026-11-27T00:00:00+08:00', split: null, statement,
}
const reversal: TraceEntry = {
  ...original, id: 'ent_2', type: 'reversal', reversal_reason: 'dispute', statement: null,
  gross_amount_micros: -18_000, platform_fee_micros: -1_440, seller_income_micros: -16_560, refunded_micros: 18_000,
  split: { from_pending_micros: 12_000, from_payable_micros: 0, from_deposit_micros: 4_000, to_debt_micros: 560 },
}

test('跨期冲正跟原成交对账，服务费、实际退款与卖家应结分别计算', () => {
  assert.deepEqual(summarizeTrace([original, reversal]), {
    original, income: 49_680, fee: 4_320, refunded: 18_000, statements: [statement],
  })
  assert.equal(traceStatus(reversal), '已扣回')
  assert.deepEqual(splitLines(reversal.split), [
    { label: '扣待结算', amount: 12_000 }, { label: '扣保证金', amount: 4_000 }, { label: '记为欠款', amount: 560 },
  ])
  assert.deepEqual(splitLines(null), [])
  assert.equal(summarizeTrace([]), null)
})

test('仅卖家侧扣回不能算作买家退款，整单去向去重且保留不同账期', () => {
  const dec = { ...statement, id: 'stm_2', period: '2026-12', paid_via: 'settlement' as const }
  const summary = summarizeTrace([
    original, { ...reversal, statement }, { ...reversal, id: 'ent_3', refunded_micros: 0, statement: dec },
  ])
  assert.equal(summary?.income, 33_120)
  assert.equal(summary?.refunded, 18_000)
  assert.deepEqual(summary?.statements, [statement, dec])
  assert.equal(payoutLabel(statement), '整单转入余额')
  assert.equal(payoutLabel(dec), '整单银行打款')
  assert.equal(payoutLabel({ ...dec, status: 'locked' }), '整单应结')
  assert.equal(payoutLabel({ ...dec, paid_via: null }), '整单已结清')
})

test('多重暂挂逐项解除，已过观察期与已结清分开显示', () => {
  const held = { ...original, hold_flags: ['dispute', 'mismatch'] }
  assert.equal(traceStatus(held), '暂停结算')
  assert.equal(traceStatus({ ...held, hold_flags: ['mismatch'] }), '暂停结算')
  assert.equal(traceStatus({ ...held, status: 'reversed' }), '已全额冲正')
  assert.equal(traceStatus(original), '已结清')
  const released = { ...original, statement: null }
  assert.equal(traceStatus(released), '已过观察期')
  assert.equal(traceStatus({ ...released, released_at: null }), '观察期中')
  assert.equal(traceStatus({ ...released, posted: false }), '待入账')
})

test('历史计量保留零价和缺失价的差异，忽略没有发生的用量', () => {
  assert.deepEqual(meterLines({
    in_tokens: 20000, out_tokens: 5000, cache_read_tokens: 20, cache_write_tokens: 0,
    price_in: 1800000, price_out: null, price_cache_read: 0, price_cache_write: null,
  }), [
    { label: '输入', count: 20000, price: 1800000 }, { label: '输出', count: 5000, price: null },
    { label: '缓存读取', count: 20, price: 0 },
  ])
})
