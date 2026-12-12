// 抽屉链接直达 ?id=。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { deepId, queryWithId } from '../src/utils/drawer-id.ts'

test('读直达编号：先 id 后旧 open，可按前缀过滤', () => {
  assert.equal(deepId({ id: 'dsp_1' }), 'dsp_1')
  assert.equal(deepId({ open: 'apl_2' }), 'apl_2')
  assert.equal(deepId({ id: 'dsp_1', open: 'dsp_2' }), 'dsp_1')
  assert.equal(deepId({ id: ['kyc_3', 'x'] }), 'kyc_3')
  assert.equal(deepId({}), '')
  assert.equal(deepId({ id: 'usr_1' }, ['dsp_']), '')
  assert.equal(deepId({ id: 'lst_9' }, ['rev_', 'lst_']), 'lst_9')
})

test('打开写入 id、保留其它参数', () => {
  assert.deepEqual(queryWithId({ tab: 'pending', q: 'a' }, 'kyc_1'), { tab: 'pending', q: 'a', id: 'kyc_1' })
  assert.deepEqual(queryWithId({ tab: 'pending', id: 'kyc_1' }, 'kyc_2'), { tab: 'pending', id: 'kyc_2' })
})

test('关闭去掉 id，连同旧 open', () => {
  assert.deepEqual(queryWithId({ tab: 'x', id: 'kyc_1' }, null), { tab: 'x' })
  assert.deepEqual(queryWithId({ tab: 'x', open: 'apl_1' }, null), { tab: 'x' })
  assert.deepEqual(queryWithId({ open: 'apl_1' }, 'apl_1'), { id: 'apl_1' })
})

test('与现在一致时不改地址栏', () => {
  assert.equal(queryWithId({ tab: 'x', id: 'kyc_1' }, 'kyc_1'), null)
  assert.equal(queryWithId({ tab: 'x' }, null), null)
})

test('不改传入的参数对象', () => {
  const q = { tab: 'x', id: 'kyc_1' }
  queryWithId(q, null)
  assert.deepEqual(q, { tab: 'x', id: 'kyc_1' })
})
