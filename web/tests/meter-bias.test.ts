// 「计量偏差均值」显示。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { formatMeterBias, meterBiasWarn } from '../src/views/user/Quality/labels.ts'

test('样本不足与近零', () => {
  assert.equal(formatMeterBias(null), '样本不足')
  assert.equal(formatMeterBias(undefined), '样本不足')
  assert.equal(formatMeterBias(0), '≈ 0')
  assert.equal(formatMeterBias(-499), '≈ 0')
})

test('带符号百分比', () => {
  assert.equal(formatMeterBias(75_000), '+7.50%')
  assert.equal(formatMeterBias(-12_345), '−1.23%')
  assert.equal(formatMeterBias(160_000), '+16.0%')
})

test('超参考值标黄', () => {
  assert.equal(meterBiasWarn(null), false)
  assert.equal(meterBiasWarn(50_000), false)
  assert.equal(meterBiasWarn(-50_001), true)
})
