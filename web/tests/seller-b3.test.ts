// 卖家待办新类型的文案、被运营暂停的「联系平台」入口。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { SELLER_TODO_ACTION, sellerTodoText } from '../src/utils/seller-todo-text.ts'
import { pauseGuide } from '../src/utils/todo-view.ts'

test('高于新限价、自动调价需确认的待办文案与按钮', () => {
  assert.equal(sellerTodoText({ type: 'listings_above_cap', count: 2, days_left: 5 }), '2 个挂牌价高于新的限价上限，还剩 5 天，到期仍超出会自动暂停')
  assert.equal(SELLER_TODO_ACTION.listings_above_cap, '降到上限')
  assert.match(sellerTodoText({ type: 'price_rule_attention', count: 1 }), /自动调价待确认/)
})

test('被运营暂停给「联系平台」', () => {
  const g = pauseGuide('operator', null)
  assert.equal(g.action, 'contact')
  assert.equal(g.label, '联系平台')
})
