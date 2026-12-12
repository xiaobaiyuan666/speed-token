/** 买家自助验证的结果文字 */
import test from 'node:test'
import assert from 'node:assert/strict'
import { checkEvidence, checkHeadline, checkItemText, type EvidenceLog } from '../src/components/tryEvidence.ts'

const log = (o: Partial<EvidenceLog> = {}): EvidenceLog => ({
  seller_name: '甲店',
  listing_short_code: 'abc123',
  self_operated: false,
  source_tag: 'relay',
  route_mode: 'pinned',
  cost_micros: 100,
  ref_cost_micros: 200,
  meter: { meter_state: 'consistent' },
  ...o,
})
const half: Parameters<typeof checkEvidence>[1] = (ref, cost) => (ref > 0 && cost > 0 ? `${Math.round((cost / ref) * 100) / 10} 折` : '')

test('checkHeadline：全对、有错、没调通、中途失败', () => {
  const it = { category: 'arith', ok: true, correct: true, duration_ms: 900 }
  assert.deepEqual(checkHeadline({ planned: 3, called: 3, correct: 3, items: [it, it, it] }), { tone: 'ok', text: '已作答 3 题，全部答对' })
  assert.equal(checkHeadline({ planned: 3, called: 3, correct: 2, items: [] }).text, '已作答 3 题，答对 2 题')
  assert.equal(checkHeadline({ planned: 3, called: 3, correct: 2, items: [] }).tone, 'warn')
  assert.equal(checkHeadline({ planned: 3, called: 0, correct: 0, items: [] }).tone, 'fail')
  const partial = checkHeadline({ planned: 3, called: 1, correct: 1, items: [] })
  assert.equal(partial.tone, 'warn')
  assert.match(partial.text, /计划 3 题/)
})

test('checkItemText：题型名、对错与耗时', () => {
  assert.equal(checkItemText({ category: 'arith', ok: true, correct: true, duration_ms: 850 }), '算术：答对，850 毫秒')
  assert.equal(checkItemText({ category: 'follow', ok: true, correct: false, duration_ms: 1234 }), '按格式作答：回答与标准答案不一致，1.2 秒')
  assert.equal(checkItemText({ category: 'code', ok: false, correct: false, duration_ms: 10 }), '读代码：调用未成功')
})

test('checkEvidence：同一挂牌、计量一致、合计费用与折扣', () => {
  const rows = checkEvidence([log(), log(), log()], half)
  assert.deepEqual(
    rows.map((r) => r.label),
    ['供应挂牌', '计量核对', '合计费用'],
  )
  assert.equal(rows[0].text, '甲店（中转） @abc123，3 次调用均由它供应')
  assert.equal(rows[1].text, '3 次调用的平台计数与上游上报一致')
  assert.equal(rows[2].text, '¥0.0003，约为官方参考价的 5 折')
})

test('checkEvidence：多个挂牌、有改判、缺参考价时不写折扣、没有详情返回空', () => {
  const rows = checkEvidence([log(), log({ seller_name: '乙店', listing_short_code: 'zzz', meter: { meter_state: 'rebilled' }, ref_cost_micros: null })], half)
  assert.equal(rows[0].text, '甲店（中转） @abc123 1 次；乙店（中转） @zzz 1 次')
  assert.equal(rows[1].text, '2 次里 1 次上游上报偏高，已按平台计数计费')
  assert.equal(rows[2].text, '¥0.0002')
  assert.deepEqual(checkEvidence([], half), [])
  // 平台无法判定的（unverifiable）不进计量核对
  assert.equal(checkEvidence([log({ meter: { meter_state: 'unverifiable' } })], half).some((r) => r.label === '计量核对'), false)
})
