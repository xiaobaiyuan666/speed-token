// 钱包「余额偏低」模型列表的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { lowBalanceSummary, shortfallMicros } from '../src/utils/low-balance.ts'

const m = (code: string, th: number, av: number, name = '') => ({ model_code: code, display_name: name, threshold_micros: th, available_micros: av })

test('汇总文案', () => {
  assert.equal(lowBalanceSummary([]), '')
  assert.equal(lowBalanceSummary(undefined), '')
  assert.equal(lowBalanceSummary([m('a', 2, 1, 'A 模型')]), 'A 模型')
  assert.equal(lowBalanceSummary([m('a', 2, 1), m('b', 2, 1)]), 'a、b')
  assert.equal(lowBalanceSummary([m('a', 2, 1), m('b', 2, 1), m('c', 2, 1)]), 'a、b 等 3 个模型')
})

test('还差多少', () => {
  assert.equal(shortfallMicros(m('a', 120_000_000, 35_000_000)), 85_000_000)
  assert.equal(shortfallMicros(m('a', 1, 5)), 0)
})
