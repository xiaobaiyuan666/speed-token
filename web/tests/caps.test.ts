// 挂牌能力声明与核实的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  capBadges,
  capStateText,
  capsToForm,
  checkCapsForm,
  declCount,
  emptyCapsForm,
  formatTokenCount,
  formToDecl,
  sameDecl,
  ttftPromiseText,
  type CapsView,
} from '../src/utils/caps.ts'

const view: CapsView = {
  tools: 'supported',
  vision: 'unsupported',
  json_mode: 'declared',
  declared: { tools: true, vision: true, json_mode: true, context_length: 128000, max_output: 8192, ttft_p50_ms: 800 },
  verified_at: '2026-11-18T00:00:00Z',
}

test('状态文案与标签', () => {
  assert.equal(capStateText('supported'), '已核实')
  assert.equal(capStateText(undefined), '未声明')
  const buyer = capBadges(view)
  assert.deepEqual(buyer.map((b) => b.key), ['tools', 'json_mode'])
  const seller = capBadges(view, true)
  assert.equal(seller.length, 3)
  assert.match(seller[1].title, /声明了，但平台实测不通过/)
  assert.deepEqual(capBadges(null), [])
})

test('承诺 vs 实测文案', () => {
  assert.equal(ttftPromiseText({ declared: 800, measured: 650, status: 'met' }, 'traffic'), '承诺 ≤ 800 ms · 实测 650 ms，近 7 天真实请求（达成）')
  assert.match(ttftPromiseText({ declared: 800, measured: 900, status: 'missed' }), /未达成/)
  assert.equal(ttftPromiseText({ declared: null, measured: null, status: 'unknown' }), '未承诺')
  assert.match(ttftPromiseText({ declared: null, measured: 300, status: 'unknown' }, 'probe'), /实测 300 ms，平台验真检测/)
  assert.equal(formatTokenCount(128000), '128K')
  assert.equal(formatTokenCount(1_000_000), '1M')
  assert.equal(formatTokenCount(131072), '128K')
  assert.equal(formatTokenCount(null), '—')
})

test('表单校验与转换', () => {
  const f = capsToForm(view)
  assert.equal(f.context, '128000')
  assert.equal(checkCapsForm(f, { catalogCtx: 128000 }), null)
  assert.match(checkCapsForm({ ...f, context: '200K' }, { catalogCtx: 128000 }) ?? '', /不能超过模型目录/)
  assert.match(checkCapsForm({ ...f, maxOut: '200000' }) ?? '', /不能超过声明的上下文/)
  assert.match(checkCapsForm({ ...f, ttft: 'abc' }) ?? '', /正整数/)
  assert.match(checkCapsForm({ ...f, ttft: '0' }) ?? '', /首字延迟/)
  assert.match(checkCapsForm({ ...emptyCapsForm(), tools: true }, { embed: true }) ?? '', /向量、重排/)
  assert.equal(checkCapsForm({ ...emptyCapsForm(), context: '8K' }, { embed: true }), null)
  const d = formToDecl({ ...emptyCapsForm(), tools: true, context: '64k' })
  assert.deepEqual(d, { tools: true, vision: false, json_mode: false, context_length: 64000, max_output: null, ttft_p50_ms: null })
  assert.ok(sameDecl(formToDecl(f), view.declared))
  assert.ok(!sameDecl(d, view.declared))
  assert.ok(sameDecl(null, formToDecl(emptyCapsForm())))
  assert.equal(declCount(f), 6)
  assert.equal(declCount(emptyCapsForm()), 0)
})
