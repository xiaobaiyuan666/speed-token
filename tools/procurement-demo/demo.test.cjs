'use strict'
const test = require('node:test')
const assert = require('node:assert/strict')
const { start, act, next, settled, usageCost } = require('./flow.js')

const cost = { input: '1.00', output: '4.00' }
const note = { note: '请补充合同材料' }
const extra = { amount: '200', note: '申请扩容' }
const end = { note: '双方协商终止' }
const sale = { input: '2.20', output: '8.80', note: '合同约定报价' }

function run(state, ...steps) {
  for (const [role, action, data] of steps) {
    state = act(state, role, action, data)
    assert.ok(settled(state))
  }
  return state
}

const signed = () => run(start(), ['ops', 'submit', cost], ['a', 'approve'], ['admin', 'approve'], ['seller', 'sign'])
const live = () => run(signed(), ['a', 'register'], ['b', 'approve'])

test('财务和超管均可退回，修改重提后仍需经过两级审批', () => {
  let s = act(start(), 'ops', 'submit', cost)
  assert.throws(() => act(s, 'ops', 'approve'))
  assert.throws(() => act(s, 'seller', 'sign'))
  assert.throws(() => act(s, 'a', 'reject', { note: '  ' }))
  s = run(s, ['a', 'reject', note], ['ops', 'submit', cost], ['b', 'approve'])
  assert.throws(() => act(s, 'b', 'approve'))
  s = run(s, ['admin', 'reject', note], ['ops', 'submit', { ...cost, input: '1.01' }])
  assert.equal(s.stage, 'finance')
  assert.throws(() => act(s, 'admin', 'approve'))
  assert.equal(s.cost.input, 101)
  assert.equal(s.log.filter(item => item.rejected).length, 2)
})

test('登记人不能复核本人付款，驳回后重新登记不复用旧流水', () => {
  let s = act(signed(), 'a', 'register')
  assert.equal(s.balance, 0)
  assert.equal(next(s), 'b')
  assert.throws(() => act(s, 'a', 'approve'), /回避/)
  assert.throws(() => act(s, 'a', 'reject', note), /回避/)
  const ref = s.pending.ref
  s = run(s, ['b', 'reject', note], ['b', 'register'])
  assert.equal(next(s), 'a')
  assert.notEqual(s.pending.ref, ref)
  assert.equal(s.paid, 0)
  s = act(s, 'a', 'approve')
  assert.equal(s.paid, 50000)
  assert.throws(() => act(s, 'a', 'approve'))
})

test('首期 500，追加 200，终止后只退实付 700，每笔仅在复核后生效', () => {
  let s = act(live(), 'ops', 'topup', extra)
  assert.equal(next(s), 'admin')
  assert.throws(() => act(s, 'a', 'approve'))
  s = run(s, ['admin', 'approve'], ['a', 'register'])
  assert.equal(s.balance, 50000)
  s = act(s, 'b', 'approve')
  assert.equal(s.balance, 70000)
  assert.throws(() => act(s, 'ops', 'terminate', end))
  s = run(s, ['admin', 'terminate', end], ['a', 'register'])
  assert.equal(s.pending.amount, 70000)
  assert.equal(s.refunded, 0)
  assert.throws(() => act(s, 'a', 'approve'), /回避/)
  s = run(s, ['b', 'reject', note], ['a', 'register'])
  assert.equal(s.balance, 70000)
  s = act(s, 'b', 'approve')
  assert.equal(s.stage, 'closed')
  assert.equal(s.refunded, 70000)
  assert.equal(s.balance, 0)
  assert.deepEqual(s.log.map(item => item.delta).filter(Boolean), [50000, 20000, -70000])
  assert.throws(() => act(s, 'a', 'register'))
  assert.equal(start().log.length, 0)
  assert.equal(start().paid, 0)
})

test('售价与追加申请被驳回不改变账目，售价不得低于采购价', () => {
  let s = live()
  assert.throws(() => act(s, 'ops', 'price', { ...sale, output: '3.99' }), /采购价/)
  s = run(s, ['ops', 'price', sale], ['admin', 'reject', note], ['ops', 'topup', extra], ['admin', 'reject', note])
  assert.equal(s.sale, null)
  assert.equal(s.balance, 50000)
  s = run(s, ['ops', 'price', sale], ['admin', 'approve'])
  assert.deepEqual(s.sale, { input: 220, output: 880 })
  assert.equal(usageCost(s), 8000)
})

test('按采购单价结算模拟用量，终止退款扣除已消耗成本并精确到分', () => {
  let s = run(live(), ['ops', 'topup', { ...extra, amount: '200.01' }], ['admin', 'approve'],
    ['b', 'register'], ['a', 'approve'], ['ops', 'consume'])
  assert.throws(() => act(s, 'ops', 'consume'))
  assert.equal(s.used, 8000)
  assert.equal(s.balance, 62001)
  s = run(s, ['admin', 'terminate', end], ['b', 'register'], ['a', 'approve'])
  assert.equal(s.refunded, 62001)
  assert.equal(s.balance, 0)
  assert.equal(settled({ ...s, balance: 1 }), false)
  assert.equal(settled({ ...s, log: [] }), false)
})

test('无效金额、越权审批和空白原因均不写入记录', () => {
  const s = live()
  const before = JSON.stringify(s)
  for (const amount of ['0', '-12', '', '7.333', '1e2', '10,000', '10000.00']) {
    assert.throws(() => act(s, 'ops', 'topup', { ...extra, amount }))
  }
  assert.throws(() => act(s, 'ops', 'topup', { ...extra, note: ' ' }))
  assert.throws(() => act(s, 'admin', 'terminate'))
  assert.throws(() => act(s, 'seller', 'consume'))
  assert.equal(settled({ ...s, log: [] }), false)
  assert.equal(JSON.stringify(s), before)
})
