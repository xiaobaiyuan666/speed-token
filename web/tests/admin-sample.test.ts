// 挂牌列表「最近抽检」列文案。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { deviationPct, sampleMeterText } from '../src/views/admin/Reviews/sample.ts'

test('偏差带符号、保留一位小数', () => {
  assert.equal(deviationPct(12000), '+1.2%')
  assert.equal(deviationPct(-5000), '-0.5%')
  assert.equal(deviationPct(0), '0%')
  assert.equal(deviationPct(40), '<+0.1%')
  assert.equal(deviationPct(-40), '>-0.1%')
  assert.equal(deviationPct(null), '—')
  assert.equal(deviationPct(undefined), '—')
})

test('抽检计量文案', () => {
  assert.equal(sampleMeterText(null), '')
  assert.equal(sampleMeterText({ verdict: 'pass', in_deviation_ppm: null, out_deviation_ppm: null }), '本次未测计量')
  assert.equal(sampleMeterText({ verdict: 'pass', in_deviation_ppm: 12000, out_deviation_ppm: -5000 }), '计量偏差 输入 +1.2% / 输出 -0.5%')
  assert.equal(sampleMeterText({ verdict: 'fail', in_deviation_ppm: 30000, out_deviation_ppm: null }), '计量偏差 输入 +3% / 输出 —')
})
