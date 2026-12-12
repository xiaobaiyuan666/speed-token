// 勾选多个卖家的请求一次发起争议时按卖家分组。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { groupBySeller, MAX_PER_DISPUTE } from '../src/views/user/Disputes/group.ts'

test('按 seller_id 分组，合计金额，保留顺序', () => {
  const g = groupBySeller([
    { request_id: 'r1', seller_id: 'usr_a', seller_name: '云栈', cost_micros: 100 },
    { request_id: 'r2', seller_id: 'usr_b', seller_name: '远航', cost_micros: 50 },
    { request_id: 'r3', seller_id: 'usr_a', seller_name: '云栈', cost_micros: 20 },
  ])
  assert.deepEqual(
    g.map((x) => [x.seller, x.targets.map((t) => t.request_id), x.total]),
    [
      ['云栈', ['r1', 'r3'], 120],
      ['远航', ['r2'], 50],
    ],
  )
})

test('同名不同 ID 分开；没有 ID 时按名字', () => {
  const g = groupBySeller([
    { request_id: 'r1', seller_id: 'usr_a', seller_name: '同名' },
    { request_id: 'r2', seller_id: 'usr_b', seller_name: '同名' },
    { request_id: 'r3', seller_name: '旧接口' },
    { request_id: 'r4', seller_name: '旧接口' },
  ])
  assert.equal(g.length, 3)
  assert.equal(g[2].targets.length, 2)
})

test('同一卖家超过 50 笔拆开', () => {
  const ts = Array.from({ length: MAX_PER_DISPUTE + 3 }, (_, i) => ({ request_id: `r${i}`, seller_id: 'usr_a', seller_name: 'A', cost_micros: 1 }))
  const g = groupBySeller(ts)
  assert.deepEqual(
    g.map((x) => x.targets.length),
    [MAX_PER_DISPUTE, 3],
  )
  assert.equal(g[1].total, 3)
})
