// 争议时间线：按后端事件排、材料按对象键对上文件名与预览、按查看者写「你」、补进行中的一步。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { awaitingBuyer, buildTimeline, eventTitle, formatSize, type DisputeEvent, type TimelineDispute } from '../src/utils/dispute-timeline.ts'

const ev = (kind: string, actor: string, extra: Partial<DisputeEvent> = {}): DisputeEvent => ({
  kind,
  actor,
  status: null,
  note: null,
  files: [],
  at: '2026-11-18T02:00:00Z',
  time_approx: false,
  ...extra,
})

const base = (over: Partial<TimelineDispute> = {}): TimelineDispute => ({
  status: 'arbitrating',
  reason: 'quality',
  buyer_statement: '截断',
  created_at: '2026-11-18T01:00:00Z',
  seller_reply: '上游正常',
  seller_reply_deadline: '2026-11-20T01:00:00Z',
  evidence_refs: [],
  seller_offer: null,
  buyer_appeal: null,
  seller_appeal: null,
  appeal_decided_at: null,
  buyer_materials: [{ id: 'fil_a', key: 'evidence/2026/11/fil_a.pdf', name: '截图.pdf', size: 2048, content_type: 'application/pdf', preview_url: '/api/console/sell/disputes/dsp_1/files/fil_a' }],
  seller_materials: [{ id: 'fil_b', key: 'evidence/2026/11/fil_b.pdf', name: '上游日志.pdf', size: 100, content_type: 'application/pdf', preview_url: '/api/console/sell/disputes/dsp_1/files/fil_b' }],
  events: [
    ev('created', 'buyer', { files: ['evidence/2026/11/fil_a.pdf'], status: 'open' }),
    ev('forwarded', 'system', { note: '回应期限 2026-11-20 09:00', status: 'seller_reply' }),
    ev('seller_replied', 'seller', { note: '上游正常', files: ['evidence/2026/11/fil_b.pdf'], status: 'arbitrating' }),
  ],
  ...over,
})

test('卖家视角：买家材料带文件名与预览，自己的回应写「你」，最后补待裁决', () => {
  const steps = buildTimeline(base(), 'seller', { reasonLabel: { quality: '质量不符' } })
  assert.deepEqual(
    steps.map((s) => s.title),
    ['买家提交争议', '系统初筛：通知卖家回应', '你已回应', '平台裁决'],
  )
  assert.equal(steps[0].files[0].name, '截图.pdf')
  assert.equal(steps[0].files[0].preview_url, '/api/console/sell/disputes/dsp_1/files/fil_a')
  assert.deepEqual(steps[0].lines[0], { k: '原因', v: '质量不符' })
  assert.equal(steps[2].files[0].name, '上游日志.pdf')
  assert.equal(steps[3].state, 'pending')
})

test('找不到的对象键按键名兜底、没有预览地址', () => {
  const x = base({ events: [ev('buyer_supplement', 'buyer', { files: ['evidence/2026/11/fil_zz.png'] })] })
  const s = buildTimeline(x, 'buyer')[0]
  assert.equal(s.title, '你补充了材料')
  assert.equal(s.files[0].name, 'fil_zz.png')
  assert.equal(s.files[0].preview_url, null)
})

test('裁决：证据项写在最后一条裁决类事件上；管理端显示处理人', () => {
  const x = base({
    status: 'partial_refund',
    evidence_refs: ['status_latency'],
    events: [
      ev('created', 'buyer'),
      ev('decided', 'staff', { status: 'rejected', note: '证据不足', actor_id: 'stf_1', actor_name: 'ops_li' }),
      ev('appeal_requested', 'buyer', { note: '不服' }),
      ev('appeal_decided', 'staff', { status: 'partial_refund', note: '改部分退款', actor_id: 'stf_9' }),
    ],
  })
  const admin = buildTimeline(x, 'admin', { refLabel: { status_latency: '状态码与耗时异常' } })
  assert.equal(admin[1].title, '平台裁决：驳回')
  assert.ok(!admin[1].lines.some((l) => l.k === '依据'))
  assert.ok(admin[3].lines.some((l) => l.k === '依据' && l.v === '状态码与耗时异常'))
  // 有用户名显示用户名，没有退回编号
  assert.ok(admin[1].lines.some((l) => l.k === '处理人' && l.v === 'ops_li'))
  assert.ok(admin[3].lines.some((l) => l.k === '处理人' && l.v === 'stf_9'))
  const buyer = buildTimeline(x, 'buyer')
  assert.equal(buyer[2].title, '你申请复核')
  assert.ok(!buyer[3].lines.some((l) => l.k === '处理人'))
  assert.equal(buyer.length, 4, '复核已完成、已结案：不补进行中')
})

test('进行中：待回应 / 等买家表态 / 待复核', () => {
  const wait = buildTimeline(base({ status: 'seller_reply', seller_reply: null, events: [ev('created', 'buyer')] }), 'seller', {
    now: new Date('2026-11-19T00:00:00Z'),
  })
  assert.equal(wait.at(-1)!.title, '等待你回应')
  const passed = buildTimeline(base({ status: 'seller_reply', seller_reply: null, events: [ev('created', 'buyer')] }), 'buyer', {
    now: new Date('2026-11-21T00:00:00Z'),
  })
  assert.equal(passed.at(-1)!.title, '平台裁决')
  const offer = buildTimeline(base({ seller_offer: { buyer_deadline: '2026-11-21T00:00:00Z' } }), 'buyer', {
    now: new Date('2026-11-20T12:00:00Z'),
  })
  assert.equal(offer.at(-1)!.title, '等待你表态')
  const appeal = buildTimeline(base({ status: 'rejected', buyer_appeal: { reason: 'x' } }), 'seller')
  assert.equal(appeal.at(-1)!.title, '平台复核')
})

test('没有事件时兜底一条发起', () => {
  const s = buildTimeline(base({ status: 'open', events: [] }), 'buyer')
  assert.equal(s[0].title, '你提交了争议')
  assert.equal(s[0].files.length, 1)
  assert.equal(s[1].title, '平台初筛')
})

test('标题与大小', () => {
  assert.equal(eventTitle({ kind: 'offer_deemed', actor: 'system', status: 'partial_refund' }, 'seller'), '买家未在期限内表态，视为接受')
  assert.equal(eventTitle({ kind: 'seller_agreed', actor: 'seller', status: null }, 'buyer'), '卖家同意退款')
  assert.equal(formatSize(512), '512 B')
  assert.equal(formatSize(2048), '2.0 KB')
  assert.equal(formatSize(3 * 1024 * 1024), '3.0 MB')
})

test('等待买家确认部分退款与等待平台裁决分开显示', () => {
  const offer = { buyer_deadline: '2026-12-17T09:00:00Z' }
  assert.ok(awaitingBuyer({ status: 'arbitrating', seller_offer: offer }))
  assert.equal(awaitingBuyer({ status: 'arbitrating', seller_offer: { ...offer, buyer_response: 'contest' } }), false)
  assert.equal(awaitingBuyer({ status: 'partial_refund', seller_offer: offer }), false)
  assert.equal(awaitingBuyer({ status: 'arbitrating' }), false)
})
