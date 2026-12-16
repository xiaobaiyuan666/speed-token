// 测试调用成功后的「本次调用」说明（components/tryEvidence.ts）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { evidenceRows as rowsOf, sourceLabel, tinyMoney } from '../src/components/tryEvidence.ts'
import { discountFromComposite, discountText } from '../src/utils/discount.ts'

const evidenceRows = (log: Parameters<typeof rowsOf>[0]) => rowsOf(log, (ref, cost) => discountText(discountFromComposite(ref, cost)))

const base = {
  seller_name: '示例资产',
  listing_short_code: 'ab12',
  self_operated: false,
  source_tag: 'relay' as const,
  route_mode: 'smart' as const,
  cost_micros: 123,
  ref_cost_micros: 410,
  meter: { meter_state: 'consistent' },
  attempts: [{ attempt: 1, status_code: 200 }],
}
const byLabel = (rows: { label: string; text: string }[]) => Object.fromEntries(rows.map((r) => [r.label, r.text]))

test('来源标签：自营优先，其次官方直连 / 中转', () => {
  assert.equal(sourceLabel({ self_operated: true, source_tag: 'relay' }), '自营')
  assert.equal(sourceLabel({ self_operated: false, source_tag: 'official' }), '官方直连')
  assert.equal(sourceLabel({ self_operated: false, source_tag: 'relay' }), '中转')
  assert.equal(sourceLabel({ self_operated: false, source_tag: null }), '')
})

test('小额费用按 6 位小数显示，去掉末尾的 0', () => {
  assert.equal(tinyMoney(123), '¥0.000123')
  assert.equal(tinyMoney(4800), '¥0.0048')
  assert.equal(tinyMoney(1_000_000), '¥1.00')
  assert.equal(tinyMoney(null), '')
})

test('试调回执不把当前在售数当成本次候选数', () => {
  const r = byLabel(evidenceRows(base))
  assert.equal(r['供应挂牌'], '示例资产（中转） @ab12')
  assert.equal(r['本次费用'], '¥0.000123，约为官方参考价的 3 折')
  assert.equal(r['计量核对'], '平台计数与上游上报一致')
  assert.equal(r['线路切换'], undefined)
})

test('指定报价和实际交付分列，旧记录不补造短码或回退授权', () => {
  assert.equal(byLabel(evidenceRows(base))['请求选择'], '平台选择')
  const pin = { ...base, route_mode: 'pinned' as const }
  assert.match(byLabel(evidenceRows(pin))['请求选择'], /原短码未记录/)
  const alt = byLabel(evidenceRows({ ...pin, requested_listing_short_code: 'abc123', fallback_allowed: true, route_changed: true, fallback_reason: 'pinned_failure' }))
  assert.equal(alt['请求选择'], '指定报价 @abc123 · 允许失败替代')
  assert.equal(alt['供应挂牌'], '示例资产（中转） @ab12')
  assert.match(alt['换用原因'], /指定报价调用失败/)
  const backup = byLabel(evidenceRows({ ...base, model_code: 'backup', requested_model_code: 'original', fallback_reason: 'model_unavailable' }))
  assert.match(backup['请求选择'], /original/)
  assert.match(backup['换用原因'], /转用备用模型/)
})

test('没有参考价或不低于参考价：只写费用，不写折扣；没有可核对的计量结果就不出这一行', () => {
  assert.equal(byLabel(evidenceRows({ ...base, ref_cost_micros: null }))['本次费用'], '¥0.000123')
  assert.equal(byLabel(evidenceRows({ ...base, ref_cost_micros: 100 }))['本次费用'], '¥0.000123')
  assert.equal(byLabel(evidenceRows({ ...base, meter: { meter_state: 'unverifiable' } }))['计量核对'], undefined)
  assert.equal(byLabel(evidenceRows({ ...base, meter: { meter_state: 'rebilled' } }))['计量核对'], '上游上报偏高，已按平台计数计费')
})

test('重试次数不能证明换过报价或卖家', () => {
  const attempts = [{ attempt: 1, status_code: 502 }, { attempt: 2, status_code: 200 }]
  const r = byLabel(evidenceRows({ ...base, attempts }))
  assert.equal(r['请求尝试'], '共尝试 2 次')
  assert.equal(r['换用原因'], undefined)
  const swapped = byLabel(evidenceRows({ ...base, attempts: attempts.map((a, i) => ({ ...a, listing_short_code: 'demo0' + i })) }))
  assert.equal(swapped['请求尝试'], '共尝试 2 次，涉及 2 份报价')
})
