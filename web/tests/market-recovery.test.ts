import test from 'node:test'
import assert from 'node:assert/strict'
import type { RecoveryLine } from '../src/api/admin/models'
import { rate } from '../src/views/admin/Models/delivery.ts'
import { recoveryLink, recoveryRows, recoveryTotals } from '../src/views/admin/Models/recovery.ts'

const base: RecoveryLine = { listing_id: 'lst_01', model_code: 'Vendor/Chat', short_code: 'demo01', call_type: 'chat', stream: true, stage: 'trial' }
const rows: RecoveryLine[] = [base, { ...base, stage: 'due', stream: false }, { ...base, listing_id: 'lst_02', short_code: 'demo02', call_type: 'messages', stage: 'probation' }]

test('恢复验证只统计已得到明确结论的请求，排除释放和未完成的名额', () => {
  const v = recoveryTotals({ trial: 8, trial_released: 2, trial_success: 4, trial_failed: 1, recovered: 3, limited: 4, open: 5, relapse: 1, reopen: 2 })
  assert.deepEqual(v, { started: 9, limited: 4, success: 4, completed: 5, released: 2, relapse: 1 })
  assert.equal(rate(v.success, v.completed), '80.0%')
  const idle = recoveryTotals({ trial_released: 2 })
  assert.equal(rate(idle.success, idle.completed), '—')
})

test('同挂牌不同调用方式分别保留，支持按恢复阶段和完整报价名查找', () => {
  assert.deepEqual(recoveryRows(rows, 'all', '  vendor/chat@demo01 '), rows.slice(0, 2))
  assert.deepEqual(recoveryRows(rows, 'due', 'DEMO01'), [rows[1]])
  assert.deepEqual(recoveryRows(rows, 'probation', 'messages'), [rows[2]])
  assert.deepEqual(recoveryRows(rows, 'cooling', ''), [])
  assert.deepEqual(recoveryLink(rows[2]), { path: '/admin/reviews', query: { model: 'Vendor/Chat', id: 'lst_02', tab: 'listed' } })
})
