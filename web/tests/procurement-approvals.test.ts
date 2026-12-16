import { test } from 'node:test'
import assert from 'node:assert/strict'
import { canReviewPrice, deductionDecision, orderDecision, paymentDecision, visibleQueues } from '../src/views/admin/Procurement/approvals.ts'

const finance = { role: 'finance', staff: { id: 'me' }, singleAdmin: false } as const
const ops = { ...finance, role: 'ops' } as const
const supervisor = { ...finance, role: 'super' } as const
const single = { ...supervisor, singleAdmin: true }

test('采购审批中心按模式与角色分配队列', () => {
  assert.deepEqual(visibleQueues(ops), [])
  assert.deepEqual(visibleQueues(single), [])
  assert.deepEqual(visibleQueues({ ...supervisor, staff: null }), [])
  assert.deepEqual(visibleQueues(finance).map(q => q.key), ['review', 'sale', 'payment', 'topup'])
  assert.deepEqual(visibleQueues(supervisor).map(q => q.key), ['review', 'approve', 'sale', 'payment', 'topup', 'ded_approve'])
})

test('采购单经办人回避，已复核的升级单须换超管审批', () => {
  const po = { status: 'approving' as const, created_by: 'other', needs_super: true, reviewed_by: null, events: [] }
  assert.equal(orderDecision(ops, po), null)
  assert.equal(orderDecision(finance, po), 'review')
  assert.equal(orderDecision(supervisor, { ...po, created_by: 'me' }), null)
  for (const action of ['created', 'updated', 'submitted']) {
    const event = { action, actor_type: 'staff', actor_id: 'me', created_at: '', from_status: null, to_status: null, note: null }
    assert.equal(orderDecision(finance, { ...po, events: [event] }), null)
    assert.equal(orderDecision(supervisor, { ...po, events: [event], reviewed_by: 'finance' }), null)
  }
  assert.equal(orderDecision(finance, { ...po, reviewed_by: 'finance' }), null)
  assert.equal(orderDecision(supervisor, { ...po, reviewed_by: 'finance' }), 'approve')
  assert.equal(orderDecision(supervisor, { ...po, reviewed_by: 'me' }), null)
  assert.equal(orderDecision(supervisor, { ...po, status: 'supplier_confirming' }), null)
})

test('普通分批付款和已驳回的追加不进审批，关联或超线追加仅超管审批', () => {
  const due = { status: 'pending_review' as const, registered_by: 'other', top_up_pending: false }
  assert.equal(paymentDecision(finance, due), 'payment')
  assert.equal(paymentDecision(supervisor, { ...due, registered_by: 'me' }), null)
  const planned = { status: 'planned' as const, requested_by: 'other', top_up_pending: true }
  assert.equal(paymentDecision(finance, planned), 'topup')
  assert.equal(paymentDecision(finance, { ...planned, top_up_super: true }), null)
  assert.equal(paymentDecision(supervisor, { ...planned, top_up_super: true }), 'topup')
  assert.equal(paymentDecision(supervisor, { ...planned, requested_by: 'me' }), null)
  assert.equal(paymentDecision(supervisor, { ...planned, status: 'canceled' }), null)
  assert.equal(paymentDecision(supervisor, { ...planned, top_up_pending: false }), null)
})

test('售价豁免仅超管复核，扣款升级不能由发起人或上一步复核人审批', () => {
  const sale = { status: 'pending' as const, requested_by: 'other', floor_override: true }
  assert.equal(canReviewPrice(ops, sale), false)
  assert.equal(canReviewPrice(finance, sale), false)
  assert.equal(canReviewPrice(finance, { ...sale, floor_override: false }), true)
  assert.equal(canReviewPrice(supervisor, sale), true)
  assert.equal(canReviewPrice(supervisor, { ...sale, requested_by: 'me' }), false)
  assert.equal(canReviewPrice(supervisor, { ...sale, status: 'approved' }), false)
  const deduction = { status: 'pending_super' as const, created_by: 'other', reviewed_by: 'finance' }
  assert.equal(deductionDecision(finance, deduction), null)
  assert.equal(deductionDecision(supervisor, deduction), 'approve')
  assert.equal(deductionDecision(supervisor, { ...deduction, reviewed_by: 'me' }), null)
  assert.equal(deductionDecision(supervisor, { ...deduction, created_by: 'me' }), null)
  assert.equal(deductionDecision(single, { status: 'pending_review', created_by: 'me' }), 'review')
})
