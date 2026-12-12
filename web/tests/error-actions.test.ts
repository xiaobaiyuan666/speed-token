// 错误提示的去处理入口与 409 自动重载口径。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { errorAction, isStaleConflict } from '../src/api/errors.ts'

test('常见错误码给去处理入口；推理错误体的 help 优先', () => {
  assert.equal(errorAction({ code: 'kyc_required', serverMessage: '', body: undefined })?.to, '/account?tab=kyc')
  assert.equal(errorAction({ code: 'insufficient_balance', serverMessage: '', body: undefined })?.label, '充值')
  assert.equal(errorAction({ code: 'insufficient_balance', serverMessage: '', body: { code: 'insufficient_balance', help: '/wallet?x=1' } })?.to, '/wallet?x=1')
  assert.equal(errorAction({ code: 'conflict', serverMessage: '收款账户未通过验证', body: undefined })?.label, '添加收款账户')
  assert.equal(errorAction({ code: 'conflict', serverMessage: '该申请已审核', body: undefined }), undefined)
  assert.equal(errorAction({ code: 'internal_error', serverMessage: '', body: undefined }), undefined)
})

test('409 只有过期状态才自动重载，业务规则拦截不重载', () => {
  assert.equal(isStaleConflict({ status: 409, code: 'conflict', serverMessage: '该申请已审核' }), true)
  assert.equal(isStaleConflict({ status: 409, code: 'conflict', serverMessage: '该挂牌不在审核中' }), true)
  assert.equal(isStaleConflict({ status: 409, code: 'conflict', serverMessage: 'state changed' }), true)
  assert.equal(isStaleConflict({ status: 409, code: 'conflict', serverMessage: '该主体已在其他账号完成实名' }), false)
  assert.equal(isStaleConflict({ status: 409, code: 'idempotency_conflict', serverMessage: '' }), false)
  assert.equal(isStaleConflict({ status: 400, code: 'invalid_request', serverMessage: '' }), false)
})
