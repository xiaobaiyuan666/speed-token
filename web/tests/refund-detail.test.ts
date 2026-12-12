// 退款详情与支付时间筛选小工具。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { eventTone, frequentRefund, paidRangeQuery, waitWindowLabel } from '../src/views/admin/RechargeOrders/refund-detail.ts'

test('近 30 天退款：超过阈值才标橙，等于不标；后端没给阈值按 3', () => {
  assert.equal(frequentRefund(3, 3), false)
  assert.equal(frequentRefund(4, 3), true)
  assert.equal(frequentRefund(2, 1), true)
  assert.equal(frequentRefund(4, undefined), true)
  assert.equal(frequentRefund(3, null), false)
  assert.equal(frequentRefund(undefined, 0), false)
  assert.equal(frequentRefund(1, 0), true)
})

test('等待期区间说明', () => {
  assert.match(waitWindowLabel('reviewing', '2026-11-18T01:00:00Z'), /重算/)
  assert.equal(waitWindowLabel('canceled', null), '申请 → 取消')
  // 驳回的写驳回，不写取消
  assert.equal(waitWindowLabel('rejected', null), '申请 → 驳回')
  assert.equal(waitWindowLabel('rejected', '2026-11-18T01:00:00Z'), '申请 → 重算可退金额')
  assert.match(waitWindowLabel('settling', null), /现在/)
})

test('时间线颜色：失败、驳回红，到账绿，不认识的灰', () => {
  assert.equal(eventTone('channel_failed'), 'red')
  assert.equal(eventTone('done'), 'green')
  assert.equal(eventTone('whatever'), 'gray')
})

test('支付时间区间：结束日次日零点为开区间；不完整不带', () => {
  const q = paidRangeQuery(['2026-11-01', '2026-11-02'])
  assert.ok(q.paid_from && q.paid_to)
  assert.equal(new Date(q.paid_to!).getTime() - new Date(q.paid_from!).getTime(), 2 * 86400_000)
  assert.equal(new Date(q.paid_from!).getDate(), 1)
  assert.deepEqual(paidRangeQuery(['2026-11-01']), {})
  assert.deepEqual(paidRangeQuery([]), {})
  assert.deepEqual(paidRangeQuery(['bad', '2026-11-02']), {})
})
