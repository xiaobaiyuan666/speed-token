import { test } from 'node:test'
import assert from 'node:assert/strict'
import { payoutBasis, payoutChannel, payoutEvent, payoutNext, payoutSummary, type PayoutEvidence } from '../src/utils/payout-evidence.ts'

const account: PayoutEvidence = {
  id: 'pay_test', account_no_tail: '5555', changed_at: '2026-12-15', status: 'verified',
  verified_at: '2026-12-15', verify_method: 'kyc_name_match', channel_source: 'fake',
  channel_outcome: 'unavailable', channel_note: '核验渠道超时', cooldown_until: '2026-12-18', in_cooldown: true,
}

test('核验方式与渠道回执分别展示，超时回退仅表示实名资料相符', () => {
  assert.equal(payoutSummary(account), '实名资料匹配')
  assert.match(payoutNext(account), /未取得银行归属确认/)
  assert.equal(payoutChannel('unconfigured', 'unavailable'), '银行账户核验渠道未接入')
  assert.match(payoutChannel('fake', 'unavailable', true), /模拟渠道.*超时/)
  assert.match(payoutBasis('channel', 'fake'), /模拟/)
  assert.match(payoutBasis('channel', 'provider'), /外部/)
  assert.match(payoutBasis('channel', null), /未记录/)
  assert.match(payoutSummary({ ...account, verify_method: 'voucher' }), /财务核验.*回单/)
  assert.match(payoutSummary({ ...account, verify_method: 'phone' }), /财务核验.*电话/)
  assert.match(payoutSummary({ ...account, verify_method: 'first_payment' }), /财务核验.*首笔打款/)
})

test('变更资料、户名不匹配或退票时，下一步按处理人区分', () => {
  const pending = { ...account, status: 'pending', verify_method: null }
  assert.match(payoutSummary(pending), /超时/)
  assert.match(payoutSummary({ ...pending, channel_outcome: null }), /暂无渠道回执/)
  assert.match(payoutNext(pending), /等待财务/)
  assert.match(payoutNext({ ...pending, name_matches: false }, true), /实名主体不一致/)
  assert.match(payoutNext({ ...pending, channel_outcome: 'mismatched' }, true), /户名与账号/)
  assert.match(payoutNext({ ...pending, channel_outcome: 'bounced' }, true), /退票原因/)
  assert.match(payoutNext({ ...pending, status: 'failed' }), /修改后重提/)
})

test('历史能区分资料变更、人工处理、模拟和外部渠道', () => {
  const item = { event: 'verified', method: 'kyc_name_match', occurred_at: '2026-12-15', channel_source: 'fake', channel_outcome: 'unavailable', timed_out: true, reason: '' }
  assert.match(payoutEvent(item).detail, /实名资料匹配.*模拟渠道.*超时/)
  assert.match(payoutEvent({ ...item, event: 'changed', channel_outcome: '', reason: 'number_missing' }).detail, /未重新填写账号/)
  assert.match(payoutEvent({ ...item, event: 'review', reason: 'repeated_failures' }).detail, /多次付款失败/)
  assert.match(payoutEvent({ ...item, method: 'phone', channel_outcome: '' }).detail, /电话核实/)
})
