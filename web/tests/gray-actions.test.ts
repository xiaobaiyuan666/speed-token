// 上架审核灰区按钮口径的回归。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { grayActions } from '../src/views/admin/Reviews/gray-actions.ts'

test('灰区是唯一阻碍：可以放行灰区并上架', () => {
  const a = grayActions({ grayPending: true, grayDecidable: true, canApprove: false, reasons: [] })
  assert.equal(a.approveEnabled, true)
  assert.equal(a.decideGrayOnApprove, true)
})

test('灰区但卖家卖出能力无效：按钮置灰，不走灰区放行', () => {
  const a = grayActions({ grayPending: true, grayDecidable: false, canApprove: false, reasons: [] })
  assert.equal(a.approveEnabled, false)
  assert.equal(a.decideGrayOnApprove, false)
})

test('驳回只有选了模型一致性不符才登记灰区不予放行', () => {
  assert.equal(grayActions({ grayPending: true, grayDecidable: true, reasons: ['price'] }).decideGrayOnReject, false)
  assert.equal(grayActions({ grayPending: true, grayDecidable: true, reasons: ['price', 'model_identity'] }).decideGrayOnReject, true)
  assert.equal(grayActions({ grayPending: false, reasons: ['model_identity'] }).decideGrayOnReject, false)
})

test('不是灰区：照 can_approve', () => {
  assert.equal(grayActions({ grayPending: false, canApprove: true, reasons: [] }).approveEnabled, true)
  assert.equal(grayActions({ grayPending: false, canApprove: false, reasons: [] }).approveEnabled, false)
})
