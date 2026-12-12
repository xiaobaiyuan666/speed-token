// 余额不足时自动转入卖出收入的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { autoResultText, autoSummary, effectiveDailyMax, validateAutoForm, yuan } from '../src/utils/auto-transfer.ts'

const f = (th: number, am: number, dm: number) => ({ threshold_micros: th, amount_micros: am, daily_max_micros: dm })

test('金额文案', () => {
  assert.equal(yuan(10_000_000), '¥10.00')
  assert.equal(yuan(1_234_567_890), '¥1,234.57')
  assert.equal(yuan(0), '¥0.00')
})

test('表单校验与后端同口径', () => {
  assert.equal(validateAutoForm(f(10_000_000, 50_000_000, 500_000_000), 1_000_000), '')
  assert.match(validateAutoForm(f(0, 50_000_000, 500_000_000), 1_000_000), /触发阈值/)
  assert.match(validateAutoForm(f(10_000_001, 50_000_000, 500_000_000), 1_000_000), /1 分/)
  assert.match(validateAutoForm(f(10_000_000, 500_000, 500_000_000), 1_000_000), /单笔下限 ¥1\.00/)
  assert.equal(validateAutoForm(f(10_000_000, 50_000_000, 40_000_000), 1_000_000), '每天上限不能低于每次转入金额')
  assert.match(validateAutoForm(f(2_000_000_000_000, 50_000_000, 500_000_000), 1_000_000), /过大/)
})

test('每天上限与平台单日上限取小', () => {
  assert.equal(effectiveDailyMax(500_000_000, 5_000_000_000), 500_000_000)
  assert.equal(effectiveDailyMax(8_000_000_000, 5_000_000_000), 5_000_000_000)
  assert.equal(effectiveDailyMax(500_000_000, 0), 500_000_000)
  assert.equal(autoSummary(f(10_000_000, 50_000_000, 500_000_000), 5_000_000_000), '充值余额低于 ¥10.00 时，每次最多转入 ¥50.00，每天最多 ¥500.00')
  assert.match(autoSummary(f(10_000_000, 50_000_000, 8_000_000_000), 5_000_000_000), /每天最多 ¥5,000\.00（受平台单日转入上限/)
})

test('最近一次结果', () => {
  assert.equal(autoResultText(null), null)
  assert.deepEqual(autoResultText('done', null, 'IT123'), { label: '已转入', color: 'green', text: '转入单号 IT123' })
  assert.equal(autoResultText('skipped', '已达今天的自动转入上限')?.text, '已达今天的自动转入上限')
  assert.equal(autoResultText('blocked', '有待抵扣的欠款，暂不能转入')?.color, 'red')
  assert.equal(autoResultText('review')?.text, '复核结果会通过站内信通知你')
})
