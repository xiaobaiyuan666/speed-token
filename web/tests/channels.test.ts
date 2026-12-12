// 渠道与站点。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { buildSave, channelSource, channelStatus, initialForm, missingRequired } from '../src/utils/channels.ts'
import { mergeSite } from '../src/utils/beian.ts'
import type { Channel } from '../src/api/admin/channels.ts'

const sms = (): Channel => ({
  code: 'sms', title: '短信（阿里云）', group: 'sms', settings_key: 'channel_sms', hint: '', has_enabled: true, testable: true,
  fields: [
    { name: 'sign_name', label: '短信签名', secret: false, required: true },
    { name: 'access_key_secret', label: 'AccessKey Secret', secret: true, required: true },
    { name: 'private_key', label: '私钥', secret: true, pem: true },
  ],
  enabled: false, values: { sign_name: '速通' }, secrets: { access_key_secret: { set: true, updated_at: '2026-11-21T00:00:00Z' }, private_key: { set: false, updated_at: null } },
  source: 'none', error: '', updated_at: null, updated_by: null,
})

test('密钥输入框初值为空；只带填了的密钥；清除只对已设置的生效', () => {
  const ch = sms()
  const f = initialForm(ch)
  assert.equal(f.secrets.access_key_secret, '')
  assert.equal(f.values.sign_name, '速通')
  let body = buildSave(ch, f)
  assert.deepEqual(body.secrets, {})
  assert.deepEqual(body.clear_secrets, [])
  assert.equal(body.enabled, false)
  f.secrets.access_key_secret = '  new-secret  '
  f.clear.access_key_secret = true // 填了新值就不清除
  f.clear.private_key = true // 没设置过的清除不发
  body = buildSave(ch, f, ' 接短信 ')
  assert.deepEqual(body.secrets, { access_key_secret: 'new-secret' })
  assert.deepEqual(body.clear_secrets, [])
  assert.equal(body.reason, '接短信')
  f.secrets.access_key_secret = ''
  body = buildSave(ch, f)
  assert.deepEqual(body.clear_secrets, ['access_key_secret'])
})

test('PEM 原样提交（保留换行），普通密钥去空白', () => {
  const ch = sms()
  const f = initialForm(ch)
  f.secrets.private_key = '-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n'
  assert.equal(buildSave(ch, f).secrets?.private_key, f.secrets.private_key)
})

test('打开时检查必填：已设置的密钥算有，勾了清除算没有；关着不检查', () => {
  const ch = sms()
  const f = initialForm(ch)
  assert.deepEqual(missingRequired(ch, f), [])
  f.enabled = true
  assert.deepEqual(missingRequired(ch, f), [])
  f.clear.access_key_secret = true
  assert.deepEqual(missingRequired(ch, f), ['AccessKey Secret'])
  f.values.sign_name = ' '
  assert.deepEqual(missingRequired(ch, f), ['短信签名', 'AccessKey Secret'])
})

test('状态文案用正式术语', () => {
  assert.equal(channelStatus({ code: 'sms', enabled: true, source: 'db', error: '', has_enabled: true }).text, '后台配置生效中')
  assert.equal(channelStatus({ code: 'sms', enabled: true, source: 'none', error: 'x', has_enabled: true }).text, '已打开但不可用')
  assert.equal(channelStatus({ code: 'sms', enabled: false, source: 'env', error: '', has_enabled: true }).text, '使用服务器环境变量')
  assert.equal(channelStatus({ code: 'sms', enabled: false, source: 'none', error: '', has_enabled: true }).text, '未接入')
  assert.equal(channelStatus({ code: 'site', enabled: true, source: 'db', error: '', has_enabled: false }).text, '已保存即生效')
})

test('页脚站点信息：后台填了优先，没填回落到构建参数', () => {
  const s = mergeSite({ icp_no: ' 苏ICP备1号 ', vats_no: '', rules_url: '/rules' }, { icp_no: '旧号', vats_no: '苏B2-1', psb_no: '' })
  assert.equal(s.icp_no, '苏ICP备1号')
  assert.equal(s.vats_no, '苏B2-1')
  assert.equal(s.rules_url, '/rules')
  assert.equal(s.psb_no, '')
  assert.deepEqual(mergeSite(null, { license_url: 'https://x' }).license_url, 'https://x')
})

test('邮件发送方式：SMTP 时隐藏并不检查 AccessKey，API 时不要 SMTP 密码；隐藏的密钥不提交', async () => {
  const { fieldActive, optionText } = await import('../src/utils/channels.ts')
  const email = (): Channel => ({
    code: 'email', title: '邮件推送（阿里云）', group: 'email', settings_key: 'channel_email', hint: '', has_enabled: true, testable: true, credential_field: 'credential_id',
    fields: [
      { name: 'mode', label: '发送方式', secret: false, options: ['', 'smtp'] },
      { name: 'account_name', label: '发信地址', secret: false, required: true },
      { name: 'credential_id', label: 'AccessKey', secret: false, when: 'mode!=smtp', credential: 'aliyun' },
      { name: 'access_key_id', label: 'AccessKey ID', secret: false, required: true, when: 'mode!=smtp&credential_id=' },
      { name: 'access_key_secret', label: 'AccessKey Secret', secret: true, required: true, when: 'mode!=smtp&credential_id=' },
      { name: 'smtp_password', label: 'SMTP 密码', secret: true, required: true, when: 'mode=smtp' },
    ],
    enabled: false, values: { mode: '', account_name: 'n@mail.example.com', credential_id: 'akc_1' },
    secrets: { access_key_secret: { set: false, updated_at: null }, smtp_password: { set: false, updated_at: null } },
    source: 'none', error: '', updated_at: null, updated_by: null,
  })
  const ch = email()
  const f = initialForm(ch)
  f.enabled = true
  assert.equal(fieldActive(ch.fields[5], f.values), false)
  assert.deepEqual(missingRequired(ch, f), []) // API 方式选了访问凭证：不用单独填 AccessKey
  f.values.credential_id = ''
  assert.deepEqual(missingRequired(ch, f), ['AccessKey ID', 'AccessKey Secret']) // 改成单独填写
  f.values.mode = 'smtp'
  assert.equal(fieldActive(ch.fields[4], f.values), false)
  assert.deepEqual(missingRequired(ch, f), ['SMTP 密码'])
  f.secrets.smtp_password = 'pw'
  f.secrets.access_key_secret = 'typed-before-switch'
  const body = buildSave(ch, f)
  assert.deepEqual(body.secrets, { smtp_password: 'pw' })
  assert.equal(optionText('mode', ''), 'API 接口（AccessKey）')
  assert.equal(optionText('alert_kind', 'wecom'), '企业微信')
})

test('当前生效来源：正式名称 + 说明小字', () => {
  const base = { enabled: true, has_enabled: true }
  assert.deepEqual(channelSource({ ...base, source: 'db', source_label: '后台配置', env_configured: false }), { label: '后台配置', note: '' })
  assert.match(channelSource({ ...base, source: 'db', source_label: '后台配置', env_configured: true }).note, /关闭后台配置或配置不可用时会改用它/)
  assert.deepEqual(channelSource({ ...base, source: 'env', source_label: '环境变量', env_configured: true }), { label: '环境变量', note: '后台配置不可用，当前改用服务器环境变量' })
  assert.equal(channelSource({ ...base, enabled: false, source: 'env', env_configured: true }).note, '后台未启用，当前使用服务器环境变量')
  // 旧接口没有 source_label：按 source 推出
  assert.equal(channelSource({ ...base, enabled: false, source: 'none' }).label, '未配置')
  assert.equal(channelSource({ ...base, source: 'env' }).label, '环境变量')
  // 站点信息（没有启用开关）：恒为后台配置，不提示回落
  assert.deepEqual(channelSource({ enabled: true, has_enabled: false, source: 'db', source_label: '后台配置', env_configured: true }), { label: '后台配置', note: '' })
})
