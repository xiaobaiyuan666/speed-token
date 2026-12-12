// 短信没开通时的提示与后端同文；充值弹窗按 online_channels 处理「在线支付暂未开通」。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { ERROR_MESSAGES } from '../src/api/errors.ts'
import { CONSOLE_ERRORS } from '../src/views/public/Docs/errorTable.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('sms_unavailable：前端提示与后端 auth.SMSUnavailableMessage 逐字一致，文档表登记为 503', () => {
  const m = read('server/internal/platform/auth/codes.go').match(/SMSUnavailableMessage = "([^"]+)"/)
  assert.ok(m, 'codes.go 解析失败')
  assert.equal(ERROR_MESSAGES.sms_unavailable, m[1])
  assert.equal(CONSOLE_ERRORS.find((e) => e.code === 'sms_unavailable')?.status, 503)
})

test('注册、登录、找回密码页按短信可用性提示并禁用「获取验证码」', () => {
  for (const f of ['Register.vue', 'Login.vue', 'ForgotPassword.vue']) {
    const src = read(`web/src/views/public/${f}`)
    assert.match(src, /!sms\.available\.value/, `${f} 没有按短信可用性处理`)
    assert.match(src, /:disabled="sms\.left\.value > 0 \|\| !sms\.available\.value"/, `${f} 的获取验证码按钮没有禁用`)
  }
  assert.match(read('web/src/views/public/Login/helpers.ts'), /getSmsStatus\(\)/)
  assert.match(read('web/src/api/auth.ts'), /'\/auth\/sms-status'/)
  assert.match(read('server/internal/account/module.go'), /"GET \/api\/auth\/sms-status"/)
})

test('充值弹窗：按 online_channels 置灰在线渠道，全没开通时给「在线支付暂未开通」并改选对公转账', () => {
  const src = read('web/src/views/user/Wallet/RechargeModal.vue')
  assert.match(src, /online_channels/)
  assert.match(src, /title="在线支付暂未开通"/)
  assert.match(src, /:disabled="!channelOn\('wechat'\)"/)
  assert.match(src, /:disabled="!channelOn\('alipay'\)"/)
  assert.match(src, /channelOn\(channel\.value\) &&/)
  assert.match(read('server/internal/payment/limits.go'), /json:"online_channels"/)
})
