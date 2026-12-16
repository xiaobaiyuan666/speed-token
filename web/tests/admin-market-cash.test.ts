import { test } from 'node:test'
import assert from 'node:assert/strict'
import { funds, repeatRate, reasonLabel } from '../src/views/admin/Overview/market-cash.ts'

const sample = {
  cash_buyers: 5, repeat_buyers: 2, calls: 12, cash_sellers: 3,
  recharge_micros: 11, transfer_micros: 10, gift_micros: 21,
  recharge_returned_micros: 7, transfer_returned_micros: 9, gift_returned_micros: 13,
}

test('现金合计按原资金来源扣减退回，赠金不进占比', () => {
  const m = funds(sample)
  assert.deepEqual(m.cash, { label: '现金合计', spent: 21, returned: 16, net: 5 })
  assert.equal(m.gift.net, 8)
  assert.equal(m.transferRatio, 0.2)
  assert.equal(funds({ ...sample, recharge_returned_micros: 11, transfer_returned_micros: 10 }).transferRatio, null)
})

test('当天或没有现金买家时不展示复购率，没有复购买家时展示零', () => {
  assert.equal(repeatRate(sample, '2026-01-01', '2026-01-01'), null)
  assert.equal(repeatRate({ ...sample, cash_buyers: 0 }, '2026-01-01', '2026-01-02'), null)
  assert.equal(repeatRate({ ...sample, repeat_buyers: 0 }, '2026-01-01', '2026-01-02'), 0)
  assert.equal(repeatRate(sample, '2026-01-01', '2026-01-02'), 0.4)
})

test('关联线索和已确认关联分开说明，未知原因请核对', () => {
  assert.notEqual(reasonLabel('pending'), reasonLabel('related'))
  assert.equal(reasonLabel('new'), '待核对')
})
