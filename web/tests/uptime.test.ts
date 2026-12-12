import { test } from 'node:test'
import assert from 'node:assert/strict'
import { floorPct, uptimeTipText } from '../src/utils/uptime.ts'

test('成功率向下取一位小数，不跨档', () => {
  assert.equal(floorPct(949_999), '94.9')
  assert.equal(floorPct(950_000), '95.0')
  assert.equal(floorPct(1_000_000), '100.0')
  assert.equal(floorPct(799_999), '79.9')
})

test('全是 429 的小时不写「没有请求」', () => {
  const t = uptimeTipText({ sample_n: 120, err_429_n: 120, success_rate_ppm: null, level: 'limited' }, '11-14 10:00')
  assert.match(t, /120 次请求（其中 120 次被限流 429）/)
  assert.match(t, /全部被限流/)
  assert.doesNotMatch(t, /没有请求/)
})

test('真没有请求', () => {
  assert.equal(uptimeTipText({ sample_n: 0, err_429_n: 0, success_rate_ppm: null, level: 'none' }, 'X'), 'X 起 1 小时：没有请求')
})

test('部分 429：请求数含 429，成功率注明不含 429', () => {
  const t = uptimeTipText({ sample_n: 60, err_429_n: 2, success_rate_ppm: 982_758, level: 'ok' }, 'X')
  assert.equal(t, 'X 起 1 小时：60 次请求（其中 2 次被限流 429），成功率 98.2%（不含 429）')
})

test('没有 429', () => {
  assert.equal(uptimeTipText({ sample_n: 1200, err_429_n: 0, success_rate_ppm: 949_999, level: 'degraded' }, 'X'),
    'X 起 1 小时：1,200 次请求，成功率 94.9%')
})
