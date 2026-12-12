// 补单弹窗按钮口径的回归。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { repairActions } from '../src/views/admin/RechargeOrders/repair-actions.ts'

const base = { querying: false, channelPaid: true, consistent: true, returnStatus: null, offline: false }

test('查单一致（超限、金额不符、关单后到账）：原路退回可以点，也能补单', () => {
  const a = repairActions(base)
  assert.equal(a.returnEnabled, true)
  assert.equal(a.creditEnabled, true)
})

test('查单失败或渠道说没付：不能由系统原路退回，也不能补单', () => {
  const a = repairActions({ ...base, channelPaid: false, consistent: false })
  assert.equal(a.returnEnabled, false)
  assert.equal(a.creditEnabled, false)
})

test('退回中：不能重复退回，不能补单', () => {
  const a = repairActions({ ...base, returnStatus: 'processing' })
  assert.equal(a.returnEnabled, false)
  assert.equal(a.creditEnabled, false)
  assert.equal(a.manualEnabled, false)
})

test('退回失败：可以重试退回或登记，不能补单', () => {
  const a = repairActions({ ...base, returnStatus: 'failed' })
  assert.equal(a.returnEnabled, true)
  assert.equal(a.creditEnabled, false)
  assert.equal(a.manualEnabled, true)
})

test('对公转账：不能由系统原路退回', () => {
  assert.equal(repairActions({ ...base, offline: true }).returnEnabled, false)
})
