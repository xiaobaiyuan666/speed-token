// 个人实名支付宝刷脸：表单、弹窗、实名页入口、单独同意文案。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { SENSITIVE_CONSENT } from '../src/utils/legal.ts'

const src = (p: string) => readFileSync(join(import.meta.dirname, '..', 'src', p), 'utf8')

test('提交后刷脸中 → 打开刷脸弹窗；电脑二维码、手机跳转、每 3 秒查结果、可取消', () => {
  const form = src('views/user/Account/KycFormDrawer.vue')
  assert.ok(form.includes("rec.face?.state === 'pending'") && form.includes('<FaceVerifyModal'))
  const m = src('views/user/Account/FaceVerifyModal.vue')
  assert.ok(m.includes("import('qrcode')") && m.includes('去支付宝刷脸') && m.includes('setInterval(() => void poll(), 3000)'))
  assert.ok(m.includes('cancelKycFace') && m.includes('实名认证已通过'))
  assert.ok(src('views/user/Account/KycTab.vue').includes('继续刷脸'))
})

test('实名单独同意换版并写明向支付宝提供姓名与身份证号、不接收人脸图像', () => {
  const k = SENSITIVE_CONSENT.kyc
  assert.equal(k.version, 'spi-kyc-20261128')
  const row = k.rows.find((r) => r.label === '向第三方提供')
  assert.ok(row && row.value.includes('支付宝') && row.value.includes('不接收、不保存人脸图像'))
  const go = readFileSync(join(import.meta.dirname, '..', '..', 'server', 'internal', 'platform', 'signing', 'consent.go'), 'utf8')
  assert.ok(go.includes('"spi-kyc-20261128"'), '前后端同意版本须一致')
})
