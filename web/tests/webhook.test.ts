// 买家 Webhook 地址预检、状态文案、验签示例（示例代码真的能验过后端格式的签名）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import crypto from 'node:crypto'
import { checkWebhookURL, deliveryStatusLabel, eventsSummary, isPrivateIP, verifySample } from '../src/utils/webhook.ts'

test('地址：生产只收 https 公网', () => {
  assert.equal(checkWebhookURL('https://hooks.example.com/st'), '')
  assert.equal(checkWebhookURL('https://example.com:8443/a?b=1'), '')
  for (const u of ['', 'http://example.com', 'ftp://x.com', 'https://u:p@example.com', 'https://10.1.2.3/x', 'https://127.0.0.1/',
    'https://169.254.169.254/latest', 'https://[::1]/', 'https://localhost/x', 'https://a.internal/', 'https://192.168.0.2/',
    'https://intranet/x', 'https://example.com/#a', 'not a url']) {
    assert.notEqual(checkWebhookURL(u), '', u)
  }
})

test('地址：开发环境放行 http 与本机', () => {
  assert.equal(checkWebhookURL('http://127.0.0.1:18099/hook', true), '')
  assert.equal(checkWebhookURL('http://localhost:3000/x', true), '')
  assert.notEqual(checkWebhookURL('http://10.0.0.1/x', true), '')
})

test('私网识别', () => {
  for (const h of ['10.0.0.1', '172.16.5.4', '172.31.255.255', '100.64.0.1', '198.18.0.1', 'fd00::1', 'fe80::1', '::ffff:10.0.0.1']) assert.ok(isPrivateIP(h), h)
  for (const h of ['8.8.8.8', '172.32.0.1', '203.0.114.5', '2001:4860::8888']) assert.ok(!isPrivateIP(h), h)
})

test('文案', () => {
  assert.equal(deliveryStatusLabel('sent'), '成功')
  assert.equal(deliveryStatusLabel('failed'), '失败')
  const cat = [{ code: 'a', label: '甲' }, { code: 'b', label: '乙' }]
  assert.equal(eventsSummary([], cat), '全部事件')
  assert.equal(eventsSummary(['b'], cat), '乙')
  assert.equal(eventsSummary(['a', 'b'], cat), '全部事件')
})

test('验签示例能验过后端格式的签名', () => {
  const secret = 'whsec_test'
  const body = '{"id":"whd_1","event":"balance.low"}'
  const t = Math.floor(Date.now() / 1000)
  const v1 = crypto.createHmac('sha256', secret).update(`${t}.${body}`).digest('hex')
  const fn = new Function('require', verifySample() + '\nreturn verify')(() => crypto) as (b: string, h: string, s: string) => boolean
  assert.equal(fn(body, `t=${t},v1=${v1}`, secret), true)
  assert.equal(fn(body, `t=${t}, v1=${v1}`, secret), true)
  assert.equal(fn(body + ' ', `t=${t},v1=${v1}`, secret), false)
  assert.equal(fn(body, `t=${t - 600},v1=${v1}`, secret), false)
  assert.equal(fn(body, `t=${t},v1=00`, secret), false)
})
