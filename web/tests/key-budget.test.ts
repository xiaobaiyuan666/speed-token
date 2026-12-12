// Key 周期额度、RPM / TPM、预警阈值。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  beijingShort, budgetPatch, budgetPayload, microsToYuanInput, percentsToPPM, periodBelowUsed, periodSuffix, thresholdOptions, periodLabel, ppmToPercents, rateText, resetText, thresholdText, usageProgress,
  validateBudget, yuanToMicros,
} from '../src/utils/keyBudget.ts'

test('金额：元 → 微元', () => {
  assert.equal(yuanToMicros('12.5'), 12_500_000n)
  assert.equal(yuanToMicros('1,000'), 1_000_000_000n)
  assert.equal(yuanToMicros('0.01'), 10_000n)
  assert.equal(yuanToMicros('1.234'), null)
  assert.equal(yuanToMicros('abc'), null)
})

test('阈值：百分比与 ppm 互转、去重排序', () => {
  assert.deepEqual(percentsToPPM([100, 80, 80]), [800_000, 1_000_000])
  assert.deepEqual(ppmToPercents([500_000, 1_000_000]), [50, 100])
  assert.equal(thresholdText([800_000, 1_000_000]), '80%、100%')
  assert.equal(thresholdText([]), '不预警')
  assert.equal(periodLabel('week'), '每周')
  assert.equal(periodLabel(undefined), '不设')
})

test('校验', () => {
  const base = { period: 'none' as const, limitYuan: '', rpm: null, tpm: null, thresholds: [80, 100] }
  assert.deepEqual(validateBudget(base), {})
  assert.match(validateBudget({ ...base, period: 'day' }).periodLimit, /请填写/)
  assert.match(validateBudget({ ...base, period: 'day', limitYuan: '0' }).periodLimit, /大于 0/)
  assert.match(validateBudget({ ...base, period: 'day', limitYuan: '1.234' }).periodLimit, /2 位小数/)
  assert.deepEqual(validateBudget({ ...base, period: 'month', limitYuan: '100' }), {})
  assert.ok(validateBudget({ ...base, rpm: 0 }).rpm)
  assert.ok(validateBudget({ ...base, rpm: 1.5 }).rpm)
  assert.ok(validateBudget({ ...base, tpm: 200_000_000 }).tpm)
  assert.ok(validateBudget({ ...base, thresholds: [10, 20, 30, 40, 50, 60] }).thresholds)
  assert.ok(validateBudget({ ...base, thresholds: [120] }).thresholds)
})

test('请求体与 PATCH 差量', () => {
  const f = { period: 'day' as const, limitYuan: '50', rpm: 60, tpm: null, thresholds: [100, 80] }
  assert.deepEqual(budgetPayload(f), { quota_period: 'day', period_limit_micros: 50_000_000, rpm_limit: 60, tpm_limit: null, alert_thresholds_ppm: [800_000, 1_000_000] })
  const cur = { quota_period: 'day' as const, period_limit_micros: 50_000_000, rpm_limit: 60, tpm_limit: null, alert_thresholds_ppm: [1_000_000, 800_000] }
  assert.deepEqual(budgetPatch(f, cur), {})
  assert.deepEqual(budgetPatch({ ...f, period: 'none' }, cur), { quota_period: 'none', period_limit_micros: null })
  assert.deepEqual(budgetPatch({ ...f, rpm: null, thresholds: [90] }, cur), { rpm_limit: null, alert_thresholds_ppm: [900_000] })
  assert.deepEqual(budgetPatch(f, {}), { quota_period: 'day', period_limit_micros: 50_000_000, rpm_limit: 60, alert_thresholds_ppm: [800_000, 1_000_000] })
})

test('进度：最低阈值变黄、用满变红、超出封顶', () => {
  assert.equal(usageProgress(0, null), null)
  assert.equal(usageProgress(5, 0), null)
  assert.deepEqual(usageProgress(5_000_000, 10_000_000, [800_000, 1_000_000]), { percent: 50, ratio: 0.5, status: 'normal' })
  assert.equal(usageProgress(8_000_000, 10_000_000, [800_000])?.status, 'warning')
  assert.equal(usageProgress(6_000_000, 10_000_000, [500_000, 1_000_000])?.status, 'warning')
  const over = usageProgress(15_000_000, 10_000_000)
  assert.equal(over?.status, 'danger')
  assert.equal(over?.percent, 100)
  assert.equal(over?.ratio, 1.5)
})

test('重置时间按北京时间显示', () => {
  const reset = '2026-11-18T16:00:00Z' // 北京时间 11-19 00:00
  assert.equal(beijingShort(reset), '11-19 00:00')
  assert.equal(resetText(reset, new Date('2026-11-18T13:00:00Z')), '11-19 00:00 重置（约 3 小时后）')
  assert.equal(resetText(reset, new Date('2026-11-18T15:50:00Z')), '11-19 00:00 重置（约 10 分钟后）')
  assert.match(resetText(reset, new Date('2026-11-10T16:00:00Z')), /约 8 天后/)
  assert.match(resetText(reset, new Date('2026-11-19T00:00:00Z')), /即将/)
})

test('限速摘要', () => {
  assert.equal(rateText(null, null), '')
  assert.equal(rateText(60, 100_000), '60 RPM · 10 万 TPM')
  assert.equal(rateText(null, 12_345), '12,345 TPM')
})

test('周期额度：后缀随周期、编辑时原值（多位小数）不被悄悄改写', () => {
  assert.equal(periodSuffix('day'), '元 / 天')
  assert.equal(periodSuffix('week'), '元 / 周')
  assert.equal(periodSuffix('month'), '元 / 月')
  assert.equal(microsToYuanInput(1_234_567), '1.23')
  assert.equal(microsToYuanInput(1_235_000), '1.24')
  assert.equal(microsToYuanInput(50_000_000), '50.00')
  assert.equal(microsToYuanInput(null), '')
  const cur = { quota_period: 'day' as const, period_limit_micros: 1_234_567, rpm_limit: null, tpm_limit: null, alert_thresholds_ppm: [800_000, 1_000_000] }
  const f = { period: 'day' as const, limitYuan: microsToYuanInput(1_234_567), rpm: null, tpm: null, thresholds: [80, 100] }
  assert.deepEqual(budgetPatch(f, cur), {})
  assert.deepEqual(budgetPatch({ ...f, limitYuan: '2' }, cur), { period_limit_micros: 2_000_000 })
  // 只改周期、额度框没动：不带额度
  assert.deepEqual(budgetPatch({ ...f, period: 'week' }, cur), { quota_period: 'week' })
})

test('周期额度：新额度不高于本周期已用时提示（同一周期才比）', () => {
  const k = { quota_period: 'day', period_usage: { used_micros: 30_000_000 } }
  assert.equal(periodBelowUsed({ period: 'day', limitYuan: '20' }, k), true)
  assert.equal(periodBelowUsed({ period: 'day', limitYuan: '30' }, k), true)
  assert.equal(periodBelowUsed({ period: 'day', limitYuan: '30.01' }, k), false)
  assert.equal(periodBelowUsed({ period: 'week', limitYuan: '20' }, k), false)
  assert.equal(periodBelowUsed({ period: 'day', limitYuan: '20' }, null), false)
})

test('RPM 不能高于平台默认（没改动的存量值不拦）', () => {
  const base = { period: 'none' as const, limitYuan: '', rpm: 5000, tpm: null, thresholds: [80, 100] }
  assert.match(validateBudget(base, { platformRpm: 600 }).rpm, /600/)
  assert.equal(validateBudget({ ...base, rpm: 600 }, { platformRpm: 600 }).rpm, undefined)
  assert.equal(validateBudget(base, { platformRpm: 600, currentRpm: 5000 }).rpm, undefined)
  assert.equal(validateBudget(base, { platformRpm: 0 }).rpm, undefined)
  assert.equal(validateBudget(base).rpm, undefined)
})

test('阈值选项：并入 Key 现有的非候选值', () => {
  const opts = thresholdOptions([85, 80])
  assert.ok(opts.some((o) => o.value === 85 && o.label === '85%'))
  assert.equal(opts.filter((o) => o.value === 80).length, 1)
  assert.deepEqual(opts.map((o) => o.value), [...opts.map((o) => o.value)].sort((a, b) => a - b))
  assert.equal(thresholdOptions().length, 7)
})
