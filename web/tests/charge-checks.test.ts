import assert from 'node:assert/strict'
import test from 'node:test'
import type { CallLogDetail, ChargeCheck } from '../src/api/console/usage'
import { checkLabels, checkMatches, disputeDraft, responseIssue } from '../src/views/user/Usage/chargeCheck.ts'

const check: ChargeCheck = {
  request_id: 'first', model_code: 'chat', request_time: '2026-12-08T04:12:32.001Z',
  cost_micros: 72000, status_code: 200, disconnected: false, issues: ['token_mismatch_estimate'],
  detail: '计费 20000 / 5000 token，平台字符估算 5000 / 5000', dispute_deadline: '2026-12-15T04:12:33.001Z',
}
const bill = { ...check, billing_state: 'charged', can_dispute: true, client_disconnected: false } as unknown as CallLogDetail

test('核对时区、请求、模型、原扣费与状态，补录或已处理不带入旧说明', () => {
  assert.ok(checkMatches(check, { ...bill, request_time: '2026-12-08T12:12:32.001+08:00' }))
  for (const delta of [
    { request_id: 'second' }, { model_code: 'other' }, { request_time: '2026-12-08T04:12:32.002Z' },
    { cost_micros: 73000 }, { status_code: 503 }, { can_dispute: false },
    { latest_dispute: { id: 'case' } }, { refund: { amount_micros: 1 } },
  ]) {
    const next = { ...bill, ...delta } as CallLogDetail
    assert.equal(checkMatches(check, next), false)
    assert.equal(disputeDraft(next, check), undefined)
  }
})

test('未扣费失败不标记为扣费问题。已扣费的中途断开与其他状态码分开提示', () => {
  assert.equal(responseIssue({ ...bill, billing_state: 'failed', status_code: 500 }), '')
  assert.equal(responseIssue({ ...bill, cost_micros: 0, status_code: 500 }), '')
  assert.equal(responseIssue({ ...bill, billing_state: 'charged_platform', status_code: 502 }), '响应异常')
  const cut = { ...bill, status_code: 499 }
  assert.equal(responseIssue(cut), '中途断开')
  assert.equal(responseIssue({ ...cut, status_code: 200, client_disconnected: true }), '中途断开')
  assert.equal(responseIssue({ ...cut, status_code: 200, error_code: 'upstream_error' }), '响应异常')
  assert.equal(disputeDraft(cut)?.reason, 'abnormal')
  assert.match(disputeDraft(cut)!.statement, /断开/)
})

test('估算与分词器偏差分开表述，预填只带核对事实，普通账单保留手工填写', () => {
  assert.deepEqual(checkLabels(check), ['估算偏差'])
  assert.deepEqual(checkLabels({ ...check, issues: ['status_error', 'token_mismatch'], disconnected: true }), ['中途断开', '分词计数偏差'])
  const draft = disputeDraft(bill, check)!
  assert.equal(draft.reason, 'overcharge')
  assert.match(draft.statement, /字符估算/)
  assert.ok(draft.statement.length >= 20)
  assert.doesNotMatch(draft.statement, /确定|退款/)
  assert.equal(disputeDraft(bill), undefined)
})

test('HTTP 200 的流式异常与客户端断开分开核对，补录成功不再带入旧草稿', () => {
  const row = { ...bill, stream: true, error_code: 'upstream_error' }
  const issue: ChargeCheck = { ...check, issues: ['stream_interrupted'], detail: '流式响应中途结束' }
  assert.equal(responseIssue(row), '流式中断')
  assert.equal(disputeDraft(row, issue)?.reason, 'abnormal')
  assert.equal(disputeDraft(row, { ...issue, issues: [...issue.issues, 'token_mismatch'] })?.reason, 'overcharge')
  assert.equal(disputeDraft({ ...row, error_code: null }, issue), undefined)
  assert.equal(disputeDraft({ ...row, client_disconnected: true }, issue), undefined)
  assert.equal(responseIssue({ ...row, error_code: 'CLIENT_DISCONNECTED' }), '中途断开')
  assert.equal(responseIssue({ ...row, error_code: 'content_blocked' }), '输出检查中止')
  const blocked = { ...bill, status_code: 400, error_code: 'content_blocked' }
  assert.equal(responseIssue(blocked), '输出检查中止')
  assert.equal(disputeDraft(blocked, { ...check, status_code: 400, issues: ['output_blocked'], detail: '输出检查中止了本次交付' })?.reason, 'abnormal')
  assert.equal(responseIssue({ ...row, error_code: 'INTERNAL' }), '流式中断')
  assert.doesNotMatch(disputeDraft({ ...row, error_code: 'INTERNAL' })!.statement, /INTERNAL/)
})
