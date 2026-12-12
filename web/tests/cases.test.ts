// 认定程序的展示与校验口径。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  CASE_KIND_LABEL,
  CASE_STATUS,
  SELLER_CASE_STATUS,
  caseStep,
  cleanSample,
  deadlineText,
  emptySample,
  listingCaseBanner,
  narrowError,
  periodError,
  periodFromPause,
  sampleError,
  sellerNextStep,
} from '../src/utils/cases.ts'

const now = new Date(2026, 10, 17, 10, 0, 0) // 本地时区 11-17 10:00

test('状态与类别文案齐全', () => {
  for (const s of ['draft', 'disclosed', 'appealed', 'concluded', 'closed', 'cancelled'] as const) {
    assert.ok(CASE_STATUS[s].label)
    assert.ok(SELLER_CASE_STATUS[s].label)
  }
  assert.equal(CASE_KIND_LABEL.adulteration, '掺假')
  // 卖家端在结案前看不到「待复核」这类内部步骤
  assert.equal(SELLER_CASE_STATUS.concluded.label, '平台处理中')
})

test('申诉截止提示', () => {
  assert.equal(deadlineText(null, now), '')
  assert.equal(deadlineText(new Date(2026, 10, 24, 18, 0).toISOString(), now), '申诉截止 11月24日 18:00（还剩 7 天）')
  assert.equal(deadlineText(new Date(2026, 10, 17, 15, 30).toISOString(), now), '申诉截止 11月17日 15:30（还剩 5 小时）')
  assert.equal(deadlineText(new Date(2026, 10, 17, 10, 20).toISOString(), now), '申诉截止 11月17日 10:20（不到 1 小时）')
  assert.equal(deadlineText(new Date(2026, 10, 16, 9, 5).toISOString(), now), '申诉已截止（11月16日 09:05）')
})

test('挂牌顶部提示带申诉截止日', () => {
  const base = { listing: { model_code: 'gpt-4o', short_code: 'A1B2' }, appeal_deadline: new Date(2026, 10, 24, 18).toISOString() }
  assert.match(listingCaseBanner({ ...base, status: 'disclosed', appeal_open: true }), /该挂牌 gpt-4o（A1B2） 有进行中的认定程序，申诉截止 11月24日/)
  assert.match(listingCaseBanner({ ...base, status: 'disclosed', appeal_open: false }), /申诉已截止/)
  assert.match(listingCaseBanner({ ...base, status: 'concluded', appeal_open: false }), /平台处理中/)
})

test('流程步骤与卖家下一步', () => {
  assert.equal(caseStep('draft'), 1)
  assert.equal(caseStep('disclosed'), 3)
  assert.equal(caseStep('appealed', true), 4)
  assert.equal(caseStep('closed'), 6)
  assert.equal(sellerNextStep({ status: 'disclosed', appeal_open: true, appealed: false, request_retest: false, retest_done: false }), '查看证据包，截止前可申诉')
  assert.equal(sellerNextStep({ status: 'appealed', appeal_open: true, appealed: true, request_retest: true, retest_done: false }), '已申诉，等平台复测')
  assert.equal(sellerNextStep({ status: 'appealed', appeal_open: false, appealed: true, request_retest: false, retest_done: false }), '已申诉，等平台出结论')
})

test('证据样本校验与整理', () => {
  const s = emptySample()
  assert.equal(sampleError(s, 0), '第 1 条样本的请求摘要没填')
  Object.assign(s, { request_summary: '问：你是谁', response_summary: '我是 GPT-3.5', baseline: '我是 GPT-4o', diff: '自报型号不符' })
  assert.equal(sampleError(s, 0), '')
  assert.match(sampleError({ ...s, diff: 'x'.repeat(4001) }, 2), /第 3 条样本的差异说明超过 4000 字/)
  const c = cleanSample({ ...s, request_id: '  ', request_summary: '  问  ' })
  assert.equal(c.request_id, undefined)
  assert.equal(c.at, undefined)
  assert.equal(c.request_summary, '问')
})

test('冲正时段只能收窄', () => {
  const f = '2026-11-01T00:00:00Z'
  const t = '2026-11-10T00:00:00Z'
  assert.equal(narrowError(f, t, null, null), '')
  assert.equal(narrowError(f, t, '2026-11-03T00:00:00Z', '2026-11-05T00:00:00Z'), '')
  assert.match(narrowError(f, t, '2026-10-31T00:00:00Z', null), /不能放大/)
  assert.match(narrowError(f, t, null, '2026-11-11T00:00:00Z'), /不能放大/)
  assert.match(narrowError(f, t, '2026-11-05T00:00:00Z', '2026-11-04T00:00:00Z'), /早于结束/)
})

test('立案时段与从暂停带出的默认时段', () => {
  assert.equal(periodError(null, null, now), '请选涉事时段')
  assert.match(periodError(new Date(2026, 10, 10).toISOString(), new Date(2026, 10, 18).toISOString(), now), /不能晚于现在/)
  assert.match(periodError(new Date(2026, 0, 1).toISOString(), new Date(2026, 10, 1).toISOString(), now), /最长 183 天/)
  assert.equal(periodError(new Date(2026, 10, 1).toISOString(), new Date(2026, 10, 10).toISOString(), now), '')
  const p = periodFromPause(new Date(2026, 10, 15, 8).toISOString(), 7, now)
  assert.equal(p.to, new Date(2026, 10, 15, 8).toISOString())
  assert.equal(new Date(p.to).getTime() - new Date(p.from).getTime(), 7 * 86_400_000)
  // 暂停时间晚于现在（时钟偏差）时不超过现在
  assert.equal(periodFromPause(new Date(2026, 10, 18).toISOString(), 7, now).to, now.toISOString())
})
