// 待办展示的纯函数（工作台分组 / 筛选 / 排序，卖家挂牌暂停「怎么办」）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { filterTodos, groupOf, pauseDays, pauseGuide, sortTodos, waitText } from '../src/utils/todo-view.ts'

test('等了多久', () => {
  const now = Date.parse('2026-11-16T10:00:00Z')
  assert.equal(waitText('2026-11-13T08:00:00Z', now), '3天2时')
  assert.equal(waitText('2026-11-16T04:48:00Z', now), '5时12分')
  assert.equal(waitText('2026-11-16T09:52:00Z', now), '8分')
  assert.equal(waitText(null, now), '—')
})

test('分组、筛选、排序', () => {
  assert.equal(groupOf({ overdue: true, due_soon: true }), 'overdue')
  assert.equal(groupOf({ due_soon: true }), 'soon')
  assert.equal(groupOf({}), 'other')
  const list = [
    { type: 'a', count: 1, amount_micros: 62_300_000_000, overdue: true, oldest_at: '2026-11-10T00:00:00Z' },
    { type: 'b', count: 5, oldest_at: '2026-11-12T00:00:00Z' },
    { type: 'c', count: 2, amount_micros: 820_000_000, oldest_at: '2026-11-09T00:00:00Z' },
  ]
  assert.deepEqual(filterTodos(list, { overdueOnly: true }).map((t) => t.type), ['a'])
  assert.deepEqual(filterTodos(list, { minYuan: 1000 }).map((t) => t.type), ['a'])
  assert.deepEqual(filterTodos(list, { type: 'b' }).map((t) => t.type), ['b'])
  assert.deepEqual(sortTodos(list, 'oldest').map((t) => t.type), ['c', 'a', 'b'])
  assert.deepEqual(sortTodos(list, 'amount').map((t) => t.type), ['a', 'c', 'b'])
  assert.deepEqual(sortTodos(list, 'count').map((t) => t.type), ['b', 'c', 'a'])
})

test('挂牌暂停「怎么办」按原因给按钮', () => {
  assert.equal(pauseGuide('upstream_auth').action, 'replace_key')
  assert.equal(pauseGuide('price_cap').label, '降到上限')
  assert.equal(pauseGuide('metering').action, 'explain')
  assert.equal(pauseGuide('po_exclusive').action, 'none')
  const g = pauseGuide('unavailable', '2026-11-16T07:30:00Z')
  assert.equal(g.action, 'retest')
  assert.match(g.text, /系统将于 \d\d:30 自动重测/)
  assert.match(pauseGuide('unavailable').text, /立即重测/)
  // 亏损暂停不引导重新验真，主按钮按建议价改价
  const loss = pauseGuide('upstream_cost')
  assert.equal(loss.action, 'reprice')
  assert.equal(loss.label, '按建议价改价')
  assert.match(loss.text, /上游成本高于净收入.*建议价以上即自动恢复/)
  assert.equal(pauseDays('2026-11-14T10:00:00Z', Date.parse('2026-11-16T09:00:00Z')), 2)
  assert.equal(pauseDays(null), null)
})
