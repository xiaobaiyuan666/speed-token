// 系统设置的值怎么给人看。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { showSetting, unitHint } from '../src/utils/settings-format.ts'

const mk = (key: string, value: unknown, description = '') =>
  ({ key, value, default_value: value, description, requires_review: false, read_only: false, updated_by: null, updated_at: '',
    pending_change: null, group: 'other', label: key, automation: false, auto_code: '' }) as never

test('开关显示开 / 关，ppm 显示百分比', () => {
  assert.equal(showSetting(mk('buy_requires_kyc', true)), '开')
  assert.equal(showSetting(mk('individual_settlement_enabled', false)), '关')
  assert.equal(showSetting(mk('buyer_concentration_max_ppm', 50000)), '5%')
  assert.equal(unitHint(mk('buyer_concentration_max_ppm', 50000)), '按百分比填写，最多 4 位小数')
})

test('说明里写了金额的整数显示成元；天数、次数不当金额', () => {
  assert.equal(showSetting(mk('refund_auto_max', 500000000, 'D56 Z16 系统直接退款的单笔上限（500 元，微元）')), '¥500')
  assert.equal(showSetting(mk('offline_batch_review_max', 50000000000, 'D63 T-O9 对公入账批量复核的单笔上限（微元，默认 5 万元）')), '¥50,000')
  assert.equal(showSetting(mk('settle_invoice_timeout_days', 30, '超过多少天未开票自动取消（1 元）')), '30')
  assert.equal(showSetting(mk('refund_count_max', 3, '单笔订单最多退款次数')), '3')
  assert.equal(unitHint(mk('refund_auto_max', 500000000, '单笔上限（500 元，微元）')), '按元填写，最多 2 位小数')
})

// ---- 元 / % 输入与精确换算、说明文字、常用区、原因必填 ----
import {
  cleanDescription,
  commonSettings,
  COMMON_SETTING_KEYS,
  fromInputText,
  microsToYuanText,
  percentTextToPpm,
  ppmToPercentText,
  reasonRequired,
  settingUnit,
  toInputText,
  yuanTextToMicros,
} from '../src/utils/settings-format.ts'

test('微元 ↔ 元：精确换算，不经浮点', () => {
  assert.equal(microsToYuanText(500_000_000), '500')
  assert.equal(microsToYuanText(1_234_567), '1.234567')
  assert.equal(microsToYuanText(10_000), '0.01')
  assert.equal(microsToYuanText(0), '0')
  assert.equal(yuanTextToMicros('500'), 500_000_000)
  assert.equal(yuanTextToMicros('0.29'), 290_000) // 0.29 * 1e6 用浮点是 289999.99…
  assert.equal(yuanTextToMicros('1,000.5'), 1_000_500_000)
  assert.equal(yuanTextToMicros('50000.01'), 50_000_010_000)
  assert.equal(yuanTextToMicros('0.001'), null) // 超过 2 位小数不四舍五入
  assert.equal(yuanTextToMicros('-1'), null)
  assert.equal(yuanTextToMicros('1e3'), null)
  assert.equal(yuanTextToMicros('99999999999'), null) // 超出安全整数
  for (const m of [10_000, 290_000, 123_450_000, 50_000_000_000]) assert.equal(yuanTextToMicros(microsToYuanText(m)), m)
})

test('ppm ↔ %：精确换算，最多 4 位小数', () => {
  assert.equal(ppmToPercentText(50_000), '5')
  assert.equal(ppmToPercentText(12_345), '1.2345')
  assert.equal(ppmToPercentText(1), '0.0001')
  assert.equal(percentTextToPpm('5'), 50_000)
  assert.equal(percentTextToPpm('0.07'), 700) // 0.07 * 1e4 用浮点是 700.0000000000001
  assert.equal(percentTextToPpm('1.2345'), 12_345)
  assert.equal(percentTextToPpm('1.23456'), null)
  for (let p = 0; p <= 1_000_000; p += 7_919) assert.equal(percentTextToPpm(ppmToPercentText(p)), p)
})

test('按单位填写与提交', () => {
  const money = mk('refund_auto_max', 500000000, '系统直接退款的单笔上限（500 元，微元）')
  const ratio = mk('buyer_concentration_max_ppm', 50000)
  const days = mk('refund_window_days', 7, '可退款天数')
  assert.equal(settingUnit(money), 'yuan')
  assert.equal(settingUnit(ratio), 'percent')
  assert.equal(settingUnit(days), 'none')
  assert.equal(settingUnit(mk('buy_requires_kyc', false)), 'none')
  assert.equal(toInputText(money), '500')
  assert.equal(toInputText(ratio), '5')
  assert.deepEqual(fromInputText(money, '600.5'), { value: 600_500_000 })
  assert.deepEqual(fromInputText(ratio, '12.5'), { value: 125_000 })
  assert.ok('error' in fromInputText(ratio, '100.01'))
  assert.ok('error' in fromInputText(money, '1.005'))
  assert.deepEqual(fromInputText(days, '15'), { value: 15 })
  assert.ok('error' in fromInputText(days, '1.5'))
  assert.ok('error' in fromInputText(days, ''))
})

test('修改原因：资金门槛与复核类必填，其余选填', () => {
  assert.equal(reasonRequired(mk('refund_auto_max', 500000000, '单笔上限（500 元，微元）')), true)
  assert.equal(reasonRequired({ ...mk('buy_requires_kyc', false), requires_review: true } as never), true)
  assert.equal(reasonRequired(mk('refund_window_days', 7, '可退款天数')), false)
  assert.equal(reasonRequired(mk('buyer_concentration_max_ppm', 50000)), false)
})

test('说明文字去掉编号、草稿措辞与键名', () => {
  const L: Record<string, string> = { overhead_increase_abs: '附加量变大绝对下限' }
  const c = (d: string) => cleanDescription(d, (k) => L[k])
  assert.equal(c('A22 验真通过后免人工审核的全局开关；默认关闭，待老板确认'), '验真通过后免人工审核的全局开关')
  assert.equal(c('00 D77 / A408 单管理员模式：开着时同一名员工可以自己发起'), '单管理员模式：开着时同一名员工可以自己发起')
  assert.equal(c('D56 Z16 系统直接退款的单笔上限（500 元，微元）'), '系统直接退款的单笔上限（500 元）')
  assert.equal(c('D63 T-O9 对公入账批量复核的单笔上限（微元，默认 5 万元）'), '对公入账批量复核的单笔上限（默认 5 万元）')
  assert.equal(c('A07 随时转单日上限（5,000 元，示例）；待老板确认'), '随时转单日上限（5,000 元）')
  assert.equal(c('观察期上限；默认值，待老板确认。调大前须先调大 SpendLogs、usage_ingest_keys 的保留期'), '观察期上限')
  assert.match(c('A46 绝对差 > overhead_increase_abs 时暂停'), /「附加量变大绝对下限」/)
  assert.equal(c('A23 卖家申请重新验真每 listing 每 24 小时次数'), '卖家申请重新验真每挂牌每 24 小时次数')
  for (const d of ['A35 未实名累计充值上限（1,000 元）；工作假设，待老板确认', 'T-A2 03 8.2 保留期']) {
    const out = c(d)
    assert.doesNotMatch(out, /\b[DAZ]\d|T-[A-Z]|待老板确认|工作假设|[a-z]_[a-z]/)
  }
})

test('常用区约 20 项，按登记顺序，缺的键跳过', () => {
  assert.ok(COMMON_SETTING_KEYS.length >= 18 && COMMON_SETTING_KEYS.length <= 24)
  assert.equal(new Set(COMMON_SETTING_KEYS).size, COMMON_SETTING_KEYS.length)
  const items = [mk('settle_min', 1), mk('recharge_min', 1), mk('nope', 1)]
  assert.deepEqual(commonSettings(items).map((s: { key: string }) => s.key), ['recharge_min', 'settle_min'])
})
