import { test } from 'node:test'
import assert from 'node:assert/strict'
import { notificationChanges, notificationSnapshot, showSMS } from '../src/views/user/Account/notificationPreferences.ts'

test('未开通短信模板时隐藏该列，表单没有默认变更', () => {
  const items = [{ event: 'balance_alert', email: true, sms: false }]
  const saved = notificationSnapshot(items)
  assert.equal(showSMS(items, saved), false)
  assert.deepEqual(notificationChanges(items, saved), [])
})

test('用户分别选择邮件和短信时只提交变动渠道，隐藏事件不变', () => {
  const items = [
    { event: 'balance_alert', email: false, sms: false, sms_available: true },
    { event: 'key_quota_low', email: true, sms: true, sms_available: true },
    { event: 'statement_ready', email: true, sms: true, sms_available: true },
  ]
  const saved = notificationSnapshot(items)
  assert.equal(showSMS(items, saved), true)
  items[0].sms = true
  items[1].email = false
  assert.deepEqual(notificationChanges(items.slice(0, 2), saved), [
    { event: 'balance_alert', sms: true },
    { event: 'key_quota_low', email: false },
  ])
})

test('模板停用后仍可退订，保存成功前保留短信开关', () => {
  const row = {event: 'balance_alert', email: true, sms: true, sms_available: false}
  const saved = notificationSnapshot([row])
  assert.equal(showSMS([row], saved), true)
  row.sms = false
  assert.equal(showSMS([row], saved), true)
  assert.deepEqual(notificationChanges([row], saved), [{ event: 'balance_alert', sms: false }])
  assert.equal(showSMS([row], notificationSnapshot([row])), false)
})
