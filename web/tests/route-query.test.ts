// 待办直达地址栏参数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { pickQuery, queryStr } from '../src/utils/route-query.ts'

test('只认可选值，其余落到默认页签', () => {
  const tabs = ['requests', 'statements', 'payouts'] as const
  assert.equal(pickQuery('payouts', tabs, 'requests'), 'payouts')
  assert.equal(pickQuery('income-transfers', tabs, 'requests'), 'requests')
  assert.equal(pickQuery(undefined, tabs, 'requests'), 'requests')
  assert.equal(pickQuery(['statements', 'x'], tabs, 'requests'), 'statements')
})

test('地址栏参数取字符串', () => {
  assert.equal(queryStr('a'), 'a')
  assert.equal(queryStr(['b']), 'b')
  assert.equal(queryStr(null), '')
  assert.equal(queryStr(1), '')
})
