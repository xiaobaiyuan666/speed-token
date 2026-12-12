// 资产详情页签解析：新值、老值映射、默认值、写回地址栏
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { parseTabQuery, resolveTab, tabQuery } from '../src/views/user/AssetDetail/tabs.ts'

test('默认落挂牌与价格', () => {
  assert.deepEqual(parseTabQuery({}), { tab: 'listings', log: 'reports' })
  assert.deepEqual(parseTabQuery({ tab: 'nope' }), { tab: 'listings', log: 'reports' })
})

test('新值', () => {
  assert.deepEqual(parseTabQuery({ tab: 'settings' }), { tab: 'settings', log: 'reports' })
  assert.deepEqual(parseTabQuery({ tab: 'records', log: 'versions' }), { tab: 'records', log: 'versions' })
  assert.deepEqual(parseTabQuery({ tab: 'records', log: 'bad' }), { tab: 'records', log: 'reports' })
  assert.deepEqual(parseTabQuery({ tab: ['records'], log: ['reviews'] }), { tab: 'records', log: 'reviews' })
})

test('老值 reports / reviews / versions 落到运行记录对应列表', () => {
  for (const k of ['reports', 'reviews', 'versions'] as const) {
    assert.deepEqual(parseTabQuery({ tab: k }), { tab: 'records', log: k })
    assert.deepEqual(parseTabQuery({ tab: k, log: 'reports' }), { tab: 'records', log: k })
  }
})

test('页内跳转：老页签名映射，新页签名保留当前列表', () => {
  assert.deepEqual(resolveTab('reports', 'versions'), { tab: 'records', log: 'reports' })
  assert.deepEqual(resolveTab('settings', 'versions'), { tab: 'settings', log: 'versions' })
  assert.deepEqual(resolveTab('records', 'reviews'), { tab: 'records', log: 'reviews' })
})

test('写回地址栏：保留其他参数，默认页签不写，log 只在运行记录下写', () => {
  assert.deepEqual(tabQuery({ tab: 'listings', log: 'reviews' }, { tab: 'records', log: 'reviews', x: '1' }), { x: '1' })
  assert.deepEqual(tabQuery({ tab: 'settings', log: 'reviews' }, { log: 'reviews' }), { tab: 'settings' })
  assert.deepEqual(tabQuery({ tab: 'records', log: 'versions' }, { tab: 'reports' }), { tab: 'records', log: 'versions' })
})
