// 卖家回应争议后的提示要和实际一致：转人工时没有退款。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { replySuccessText } from '../src/views/user/Disputes/reply-message.ts'

test('同意退款但转人工：说明由平台裁决，不说已退回', () => {
  const t = replySuccessText('agree_full', { status: 'arbitrating', seller_offer: { manual_reason: '买卖双方同一关联组或疑似关联' } })
  assert.equal(t, '已记录你的意见，由平台裁决')
  assert.equal(replySuccessText('agree_partial', { status: 'arbitrating', seller_offer: { manual_reason: '开关已关闭' } }), '已记录你的意见，由平台裁决')
})

test('其余情况照旧', () => {
  assert.equal(replySuccessText('contest', { status: 'arbitrating' }), '已提交回应，等待平台裁决')
  assert.equal(replySuccessText('agree_full', { status: 'full_refund', seller_offer: {} }), '已同意全额退款，争议结案')
  assert.equal(replySuccessText('agree_partial', { status: 'arbitrating', seller_offer: { manual_reason: null } }), '已提交，退款已先退回')
})
