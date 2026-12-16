import { test } from 'node:test'
import assert from 'node:assert/strict'
import { resumeSellEntry, sellEntry } from '../src/stores/workbench.ts'

test('卖出意图跨登录、开通和审核回访，未指定接入方式时保留双入口', () => {
  const model = 'company/model-1'
  const guide = sellEntry(false, model)
  assert.deepEqual(guide, { path: '/sell', query: { entry: 'single', model } })
  assert.deepEqual(resumeSellEntry(guide.query), sellEntry(true, model))
  assert.deepEqual(sellEntry(true, model), { path: '/sell/new', query: { model } })
  for (const opened of [false, true]) {
    const choice = sellEntry(opened)
    assert.deepEqual(choice, { path: '/sell', query: { entry: 'choose' } })
    assert.equal(resumeSellEntry(choice.query), null)
  }
})

test('恢复分组导入和单接口时只识别已知路径和单值模型', () => {
  assert.deepEqual(resumeSellEntry({ entry: 'platform', model: 'other' }), { path: '/sell/platforms/import' })
  assert.deepEqual(resumeSellEntry({ entry: 'single', model: ['a', 'b'] }), { path: '/sell/new' })
  assert.equal(resumeSellEntry({ entry: '/unrelated' }), null)
  assert.equal(resumeSellEntry({ model: 'a' }), null)
})
