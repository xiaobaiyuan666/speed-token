// 测试调用成功后的「本次调用」说明（components/tryEvidence.ts）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { evidenceRows as rowsOf, sourceLabel, tinyMoney } from '../src/components/tryEvidence.ts'
import { discountFromComposite, discountText } from '../src/utils/discount.ts'

const evidenceRows = (log: Parameters<typeof rowsOf>[0], n?: number | null) => rowsOf(log, n, (ref, cost) => discountText(discountFromComposite(ref, cost)))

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

test('多个在售挂牌：写明智能路由从几个里选出，费用带对比官方参考价的折扣，计量一致', () => {
  const r = byLabel(evidenceRows(base, 3))
  assert.equal(r['供应挂牌'], '示例资产（中转） @ab12，智能路由从 3 个在售挂牌中选出')
  assert.equal(r['本次费用'], '¥0.000123，约为官方参考价的 3 折')
  assert.equal(r['计量核对'], '平台计数与上游上报一致')
  assert.equal(r['线路切换'], undefined)
})

test('只有一个挂牌、指定挂牌：不写「从 N 个中选出」', () => {
  assert.match(byLabel(evidenceRows(base, 1))['供应挂牌'], /，智能路由选择$/)
  assert.match(byLabel(evidenceRows({ ...base, route_mode: 'pinned' }, 3))['供应挂牌'], /，按你的指定$/)
})

test('没有参考价或不低于参考价：只写费用，不写折扣；没有可核对的计量结果就不出这一行', () => {
  assert.equal(byLabel(evidenceRows({ ...base, ref_cost_micros: null }, 2))['本次费用'], '¥0.000123')
  assert.equal(byLabel(evidenceRows({ ...base, ref_cost_micros: 100 }, 2))['本次费用'], '¥0.000123')
  assert.equal(byLabel(evidenceRows({ ...base, meter: { meter_state: 'unverifiable' } }, 2))['计量核对'], undefined)
  assert.equal(byLabel(evidenceRows({ ...base, meter: { meter_state: 'rebilled' } }, 2))['计量核对'], '上游上报偏高，已按平台计数计费')
})

test('发生过线路切换：写明前几个未成功、已自动切换', () => {
  const r = byLabel(evidenceRows({ ...base, attempts: [{ attempt: 1, status_code: 502 }, { attempt: 2, status_code: 200 }] }, 2))
  assert.equal(r['线路切换'], '前 1 个挂牌未成功，已自动切换，本次仍调用成功')
})
