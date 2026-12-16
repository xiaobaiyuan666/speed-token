import test from 'node:test'
import assert from 'node:assert/strict'
import { caseImpact, disputeImpact } from '../src/views/admin/SellerGrades/dispute-impact.ts'

const count = { key: 'dispute_upheld', sample_n: 2, value: 1, insufficient: false, watch_hit: false, excluded: false }
const rate = { ...count, key: 'dispute_upheld_rate', insufficient: true, value: null }

test('售后样本不足时只保留实际结案和成立笔数，比例不判定', () => {
  assert.deepEqual(disputeImpact([count, rate]), { counted: 2, upheld: 1, rate: null, excluded: null, hits: '' })
  assert.equal(disputeImpact([{ ...count, watch_hit: true }, rate])?.hits, '成立笔数')
  assert.equal(disputeImpact([{ ...count, excluded: true }, rate]), null)
  assert.equal(disputeImpact([]), null)
})

test('实时评级按整案去重后的样本取数，分页总数包含剔除案件', () => {
  const metrics = [{ ...count, sample_n: 3, value: 2 }, { ...rate, sample_n: 3, insufficient: false, value: 666666, watch_hit: true }]
  assert.deepEqual(disputeImpact(metrics, { total: 9 }), { counted: 3, upheld: 2, rate: 666666, excluded: 6, hits: '成立比例' })
  assert.equal(disputeImpact(metrics)?.excluded, null)
})

test('案件结果与是否计入评级分别标明', () => {
  assert.equal(caseImpact({ status: 'rejected' }), '仅计入结案')
  assert.equal(caseImpact({ status: 'full_refund' }), '计入结案与成立')
  assert.equal(caseImpact({ status: 'partial_refund', excluded_by: 'period' }), '申诉剔除 · 调用时段')
  assert.equal(caseImpact({ status: 'full_refund', excluded_by: 'listing' }), '申诉剔除 · 涉及挂牌')
})
