// 对公入账批量复核：跨页勾选时合计与金额不一致按全部已选的算。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { selectionMismatch, selectionTotal, syncSelection } from '../src/views/admin/RechargeOrders/offline-selection.ts'

const row = (no: string, amount: number, arrived = amount) => ({ order_no: no, amount_micros: amount, confirm_payload: { amount_micros: arrived } })

test('第 1 页勾 2 笔、翻到第 2 页再勾 1 笔：合计算 3 笔', () => {
  const p1 = [row('a', 100), row('b', 200), row('c', 300)]
  const p2 = [row('d', 400, 390), row('e', 500)]
  let m = syncSelection(new Map(), ['a', 'b'], p1)
  m = syncSelection(m, ['a', 'b', 'd'], p2) // 表格把其他页的勾选也带着
  assert.equal(m.size, 3)
  assert.equal(selectionTotal(m), 100 + 200 + 390)
  assert.deepEqual(selectionMismatch(m), ['d'])
  // 回到第 1 页取消 a：b、d 还在
  m = syncSelection(m, ['b', 'd'], p1)
  assert.deepEqual([...m.keys()], ['b', 'd'])
  assert.equal(selectionTotal(m), 590)
})

test('当前页的行刷新后用最新金额；没有快照又不在当前页的丢掉', () => {
  let m = syncSelection(new Map(), ['a'], [row('a', 100)])
  m = syncSelection(m, ['a'], [row('a', 100, 120)])
  assert.equal(selectionTotal(m), 120)
  assert.deepEqual(selectionMismatch(m), ['a'])
  m = syncSelection(m, ['a', 'zz'], [])
  assert.deepEqual([...m.keys()], ['a'])
})
