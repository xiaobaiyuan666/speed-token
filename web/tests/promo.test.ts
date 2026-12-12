// 兑换码、邀请奖励的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { couponCsv, formatCouponInput, giftHitText, inviteLink, normalizeCouponCode } from '../src/utils/promo.ts'

test('兑换码规范化与后端同口径', () => {
  assert.equal(normalizeCouponCode('abcd-efgh-jkmn-pqrs'), 'ABCDEFGHJKMNPQRS')
  assert.equal(normalizeCouponCode(' ABCD EFGH\tJKMN-PQRS '), 'ABCDEFGHJKMNPQRS')
  assert.equal(normalizeCouponCode('ABCD-EFGH-JKMN-PQR'), '') // 少一位
  assert.equal(normalizeCouponCode('ABCD-EFGH-JKMN-PQR0'), '') // 0 不在字母表
  assert.equal(normalizeCouponCode('ABCD-EFGH-JKMN-PQRSA'), '')
  assert.equal(normalizeCouponCode(undefined), '')
})

test('输入框格式化', () => {
  assert.equal(formatCouponInput('abcd'), 'ABCD')
  assert.equal(formatCouponInput('abcde'), 'ABCD-E')
  assert.equal(formatCouponInput('ab-cd ef0gh'), 'ABCD-EFGH')
  assert.equal(formatCouponInput('ABCDEFGHJKMNPQRSTUV'), 'ABCD-EFGH-JKMN-PQRS')
})

test('码表 CSV 带 BOM 与转义', () => {
  const s = couponCsv('双十一,"大促"', '5.00', ['ABCD-EFGH-JKMN-PQRS'])
  assert.ok(s.startsWith('﻿兑换码,批次,金额（元）\r\n'))
  assert.ok(s.includes('ABCD-EFGH-JKMN-PQRS,"双十一,""大促""",5.00\r\n'))
})

test('邀请链接', () => {
  assert.equal(inviteLink('https://a.com/', '/register?invite=usr_x'), 'https://a.com/register?invite=usr_x')
  assert.equal(inviteLink('https://a.com', 'register?invite=usr_x'), 'https://a.com/register?invite=usr_x')
})

test('赠金拦截说明', () => {
  assert.equal(giftHitText(null), '—')
  assert.equal(giftHitText({ reason: 'device' }), '同一设备')
  assert.equal(
    giftHitText(
      { reason: 'score', score: 70, evidence: [{ signal: 'ip', weight: 40 }, { signal: 'reg_close', weight: 10, detail: '注册时间相隔 5 分钟' }] },
      (s) => ({ ip: '同一 IP', reg_close: '注册时间接近' })[s] ?? s,
    ),
    '弱信号得分 70：同一 IP +40，注册时间接近 +10（注册时间相隔 5 分钟）',
  )
})
