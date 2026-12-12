// 帮助页《计费细则》与代码口径的回归。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { BILLING_CASES } from '../src/views/public/Help/billing-rules.ts'

test('「整条只记录、不改判」只写给没有公开分词器的模型', () => {
  const whole = BILLING_CASES.filter((c) => /不改判/.test(c.how) && !/输出侧照常核对/.test(c.how))
  assert.equal(whole.length, 1, whole.map((c) => c.case).join(' / '))
  assert.match(whole[0].case, /没有公开分词器/)
  assert.doesNotMatch(whole[0].case, /工具调用|512KB/)
})

test('工具调用 / 超大输入：只有输入侧只记录，输出侧照常核对并可能改判', () => {
  const c = BILLING_CASES.find((x) => /工具调用/.test(x.case))
  assert.ok(c)
  assert.match(c.case, /512KB/)
  assert.match(c.how, /输出侧照常核对/)
  assert.match(c.status, /按平台计数/)
})

test('429 不计入成功率', () => {
  for (const c of BILLING_CASES.filter((x) => /成功率/.test(x.how))) {
    assert.doesNotMatch(c.how, /^不扣费。失败计入/, c.case)
    if (/429/.test(c.case) || /4xx/.test(c.case)) assert.match(c.how, /429（被限流）不计入成功率/, c.case)
  }
})

test('内容安全三种情况：输入命中不计、输出命中按实际用量计、检查服务不可用不计', () => {
  const cs = BILLING_CASES.filter((x) => /内容安全/.test(x.case))
  assert.equal(cs.length, 3)
  const [inHit, outHit, unavail] = cs
  assert.equal(inHit.input, 'no')
  assert.equal(inHit.status, '内容安全拦截')
  assert.equal(outHit.input, 'yes')
  assert.equal(outHit.output, 'yes')
  assert.match(outHit.how, /卖家照常结算/)
  assert.equal(outHit.status, '内容安全拦截')
  assert.equal(unavail.output, 'no')
  assert.equal(unavail.status, '未计费·拦截')
})
