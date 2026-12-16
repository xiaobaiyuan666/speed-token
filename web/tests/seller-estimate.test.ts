import { test } from 'node:test'
import assert from 'node:assert/strict'
import { estimate, type Offer } from '../src/views/user/SellEntry/estimate.ts'

const offer: Offer = { key: 'a', name: 'A', input: 2_000_000, output: 10_000_000, fee: 80_000 }

test('按单次无缓存用量试算，未知成本和未知费率不能当作 0', () => {
  assert.deepEqual(estimate(offer, 10000, 1000), { gross: 30000n, fee: 2400n, income: 27600n, cost: null, profit: null })
  assert.equal(estimate({ ...offer, cost: { in: null, out: 0 } }, 10000, 1000)?.profit, null)
  assert.deepEqual(estimate({ ...offer, fee: null, cost: { in: 0, out: 0 } }, 10000, 1000), {
    gross: 30000n, fee: null, income: null, cost: 0n, profit: null,
  })
})

test('上游成本与盈亏按挂牌分别计算，成本超过应结时显示亏损', () => {
  const expensive = { ...offer, cost: { in: 2_000_000, out: 10_000_000 } }
  const cheap = { ...offer, cost: { in: 1_000_000, out: 5_000_000 } }
  assert.equal(estimate(expensive, 10000, 1000)?.profit, -2400n)
  assert.equal(estimate(cheap, 10000, 1000)?.profit, 12600n)
  assert.equal(estimate({ ...cheap, cost: { in: 0, out: 0 } }, 10000, 1000)?.profit, 27600n)
})

test('输入输出合并后四舍五入到微元，再按单笔计服务费，向量模型忽略输出', () => {
  assert.deepEqual(estimate({ ...offer, input: 200000, output: 300000, fee: 500000 }, 1, 1), {
    gross: 1n, fee: 1n, income: 0n, cost: null, profit: null,
  })
  const inputOnly = { ...offer, inputOnly: true, output: null, cost: { in: 1_000_000, out: null } }
  assert.equal(estimate(inputOnly, 1000, 999)?.profit, 840n)
  assert.equal(estimate(inputOnly, 0, 999), null)
})

test('不完整或非法输入不产生金额', () => {
  assert.equal(estimate({ ...offer, input: null }, 100, 0), null)
  for (const n of [-1, 0.2, NaN, Number.MAX_SAFE_INTEGER + 1]) assert.equal(estimate(offer, n, 2), null)
  assert.equal(estimate({ ...offer, input: Number.MAX_SAFE_INTEGER }, 2_000_000_000, 0), null)
})
