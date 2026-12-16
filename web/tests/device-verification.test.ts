import { test } from 'node:test'
import assert from 'node:assert/strict'
import { setVerificationDialog, verificationPurpose, verifyDevice, type VerificationDialog } from '../src/api/deviceVerification.ts'

test('只处理服务端明确要求验证的对应操作', () => {
  for (const path of ['buy/keys', 'hall/quick-buy/key', 'playground/key']) {
    const url = '/api/console/' + path
    assert.equal(verificationPurpose('POST', url, 'verify_key'), 'verify_key')
    assert.equal(verificationPurpose('GET', url, 'verify_key'), undefined)
    assert.equal(verificationPurpose('POST', url, 'disclosure_ack'), undefined)
    assert.equal(verificationPurpose('POST', url, 'verify_email'), undefined)
  }
  assert.equal(verificationPurpose('PATCH', '/api/console/account', 'verify_email'), 'verify_email')
  assert.equal(verificationPurpose('PATCH', '/api/console/account', 'verify_key'), undefined)
  assert.equal(verificationPurpose('POST', '/api/console/account/verification-code', 'verify_key'), undefined)
})

test('输入错误不关闭弹窗，验证成功只提交一次', async () => {
  let dialog: VerificationDialog | null = null
  setVerificationDialog((d) => { dialog = d })
  let count = 0
  const result = verifyDevice('verify_key', async (code) => {
    count++
    if (code !== '000000') throw { body: { next: 'verify_key' }, message: '验证码错误' }
    return 'created'
  })
  const prompt = dialog!
  assert.equal(prompt.purpose, 'verify_key')
  assert.equal(await prompt.submit('111111'), '验证码错误')
  assert.equal(dialog, prompt)
  await Promise.all([prompt.submit('000000'), prompt.submit('000000')])
  assert.equal(await result, 'created')
  assert.equal(count, 2)
  assert.equal(dialog, null)
  setVerificationDialog(null)
})

test('取消及页面离开不再提交，业务错误交原页面处理', async () => {
  let prompt: VerificationDialog | null = null
  setVerificationDialog((d) => { prompt = d })
  const ac = new AbortController()
  const cancelled = verifyDevice('verify_email', async () => assert.fail('不应提交'), ac.signal)
  const previous = prompt!
  ac.abort()
  assert.equal(await cancelled, undefined)
  await previous.submit('000000')
  const failed = verifyDevice('verify_key', async () => { throw new Error('原业务错误') })
  await prompt!.submit('000000')
  await assert.rejects(failed, /原业务错误/)
  assert.equal(prompt, null)
  setVerificationDialog(null)
})
