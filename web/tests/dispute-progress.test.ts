import assert from 'node:assert/strict'
import test from 'node:test'
import { buildTimeline, disputeProgress, timeLeft } from '../src/utils/dispute-timeline.ts'

const clock = Date.parse('2026-12-15T08:00:00Z')
const iso = (after: number) => new Date(clock + after).toISOString()
const base = {
  status: 'arbitrating', buyer_appeal: null, seller_appeal: null, appeal_decided_at: null,
  seller_reply_deadline: null, seller_reply: null,
}
const offer = { ...base, seller_offer: { buyer_deadline: iso(0) } }

test('确认到点后未跑结案任务，不再给表态、撤回或平台裁决提示', () => {
  const at = disputeProgress(offer, 'buyer', clock)
  assert.equal(at.canConfirm, true)
  assert.equal(at.note, '不足 1 分钟')
  for (const side of ['buyer', 'seller', 'admin'] as const) {
    const d = disputeProgress({ ...offer, decision_reminder_at: iso(-1) }, side, clock + 1)
    assert.equal(d.badge, '待自动结案')
    assert.equal(d.canConfirm || d.canWithdraw || d.overdue || d.reminder != null, false)
  }
  const steps = buildTimeline({ ...offer, reason: 'quality', buyer_statement: null, created_at: iso(-100) }, 'buyer', { now: new Date(clock+1) })
  assert.equal(steps.at(-1)?.title, '确认期已过，待自动结案')
})

test('不接受后仍保留已退部分，管理端使用服务端的真实超期提醒时间', () => {
  const d = { ...base, seller_offer: { ...offer.seller_offer, buyer_response: 'contest' }, decision_reminder_at: iso(5) }
  const buyer = disputeProgress(d, 'buyer', clock)
  assert.equal(buyer.canConfirm, false)
  assert.equal(buyer.note, '已退部分保留')
  assert.equal(buyer.reminder, null)
  assert.equal(disputeProgress(d, 'admin', clock).overdue, false)
  assert.equal(disputeProgress(d, 'admin', clock+5).overdue, true)
  assert.equal(disputeProgress({ ...d, status: 'partial_refund', escalated_at: iso(-1) }, 'admin', clock).overdue, false)
})

test('回应期限、冻结和角色都约束卖家操作', () => {
  const d = { ...base, status: 'seller_reply', seller_reply_deadline: iso(0) }
  assert.equal(disputeProgress(d, 'seller', clock).canReply, true)
  assert.equal(disputeProgress(d, 'buyer', clock).canReply, false)
  assert.equal(disputeProgress(d, 'seller', clock, false).canReply, false)
  assert.equal(disputeProgress(d, 'seller', clock+1).canReply, false)
  assert.equal(disputeProgress(d, 'seller', clock+1).badge, '回应期已过')
})

test('同一争议复核和补证重提按各自资格及期限判断，已申请和已复核分开呈现', () => {
  const d = { ...base, status: 'rejected', can_appeal: true, can_resubmit: true, appeal_deadline: iso(10), resubmit_deadline: iso(100) }
  assert.equal(disputeProgress(d,'buyer',clock).note, '可复核 · 可重提')
  assert.equal(disputeProgress(d,'buyer',clock+10).note, '可重提')
  assert.equal(disputeProgress(d,'buyer',clock+100).note, '')
  assert.equal(disputeProgress(d,'seller',clock).canResubmit, false)
  assert.equal(disputeProgress(d,'seller',clock,false).canAppeal, false)
  const applied = { ...d, buyer_appeal: { reason: '核对用量' } }
  assert.equal(disputeProgress(applied,'buyer',clock).canAppeal, false)
  assert.equal(disputeProgress(applied,'seller',clock).canAppeal, true)
  assert.equal(disputeProgress(applied,'admin',clock).pending, true)
  assert.equal(disputeProgress({ ...applied, appeal_decided_at: iso(0) },'buyer',clock).note, '已复核')
})

test('剩余时长对齐同一绝对时间，无有效时间时不推断期限', () => {
  assert.equal(timeLeft('2026-12-16T18:00:00+08:00',clock), '剩余 1 天 2 小时')
  assert.equal(timeLeft(iso(3660000),clock), '剩余 1 小时 1 分钟')
  assert.equal(timeLeft(iso(300000),clock), '剩余 5 分钟')
  for (const t of ['bad',null,undefined,iso(-1)]) assert.equal(timeLeft(t,clock), '')
})
