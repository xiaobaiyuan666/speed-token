import { test } from 'node:test'
import assert from 'node:assert/strict'
import { coolingText, exampleCallType, previewWorkload, receiptInput, recoveryPlan, repeatKeyFor, supplyText } from '../src/components/supplyPreview.ts'

const one = { listings: 1, sellers: 1, backup_listings: 0, other_sellers: 0 }
const log = {
  success: false, model_code: 'm-final', api_key_id: 'key_1', billing_state: 'failed', error_code: 'upstream_error',
  route_mode: 'pinned', stream: false, status_code: 502, requested_model_code: 'm-first',
} as const

test('供应预检区分候选报价和不同卖家，未授权另选时不显示备选', () => {
  const backup = { ...one, backup_listings: 2, other_sellers: 1 }
  assert.match(supplyText(backup, true, true), /2 条备选，含 1 家其他卖家/)
  assert.match(supplyText(backup, true, false), /失败时不切换/)
  assert.match(supplyText({ ...backup, other_sellers: 0 }, true, true), /均为同一卖家/)
  assert.match(supplyText(one, true, true), /暂无可切换报价/)
  assert.match(supplyText({ ...one, listings: 5 }, false, false), /5 条报价 · 1 家卖家/)
  assert.equal(supplyText({ ...one, message: '已停用', error_code: 'invalid_api_key' }, false, false), '已停用')
})

test('接入预检与当前示例接口一致', () => {
  for (const lang of ['codex', 'responses']) assert.equal(exampleCallType('chat', 'openai', lang), 'responses')
  assert.equal(exampleCallType('embedding', 'openai', 'curl'), 'embeddings')
  assert.equal(exampleCallType('rerank', 'openai', 'curl'), 'rerank')
  assert.equal(exampleCallType('chat', 'anthropic', 'python'), 'messages')
  assert.equal(exampleCallType(undefined, 'openai', 'python'), 'chat')
})

test('失败回执保留原始意图，不猜旧记录的指定报价，不自动放宽', () => {
  assert.equal(recoveryPlan(log)?.key, null)
  const plan = recoveryPlan({ ...log, requested_listing_short_code: 'demo01' })
  assert.equal(plan?.name, 'm-first@demo01')
  assert.equal(plan?.smart, false)
  assert.equal(recoveryPlan({ ...log, fallback_allowed: true, route_mode: 'smart' })?.smart, false)
  assert.equal(recoveryPlan({ ...log, fallback_allowed: true, requested_listing_short_code: 'demo01' })?.smart, true)
  assert.equal(recoveryPlan({ ...log, success: true }), null)
  assert.equal(recoveryPlan({ ...log, billing_state: 'blocked' }), null)
  assert.equal(recoveryPlan({ ...log, billing_state: 'blocked', error_code: 'no_available_channel' })?.model, 'm-first')
  assert.equal(recoveryPlan({ ...log, billing_state: 'charged', error_code: 'content_blocked' }), null)
  assert.match(recoveryPlan({ ...log, billing_state: 'charged_estimated' })!.caution, /再次计费/)
  assert.match(recoveryPlan({ ...log, stream: true })!.caution, /已收到/)
  assert.match(recoveryPlan({ ...log, status_code: 429 })!.caution, /Retry-After/)
})

test('只在原模型原报价中提供当前账号仍可用的上次 Key', () => {
  const key = { id: 'key_1', name: 'A' }
  const state = { id: key.id, model: 'm', listing: 'demo01' }
  assert.equal(repeatKeyFor(state, 'm', 'demo01', [{ id: 'key_2' }, key]), key)
  assert.equal(repeatKeyFor(state, 'm', 'demo01', []), undefined)
  assert.equal(repeatKeyFor(state, 'm', 'demo02', [key]), undefined)
  assert.equal(repeatKeyFor(state, 'n', 'demo01', [key]), undefined)
  assert.equal(repeatKeyFor(state, 'm', undefined, [key]), undefined)
  assert.equal(repeatKeyFor(null, 'm', 'demo01', [key]), undefined)
})

const sample = { input: '12000', max: '500', tools: true, vision: true, json: true }

test('预检按接口只提交适用的 token 数和能力，留空不加限制', () => {
  assert.deepEqual(previewWorkload(sample, 'responses').query, { input_tokens: 12000, max_tokens: 500, tools: 1, vision: 1, json: 1 })
  assert.deepEqual(previewWorkload({ ...sample, input: ' ' }, 'messages').query, { max_tokens: 500, tools: 1, vision: 1 })
  for (const type of ['embeddings', 'rerank'] as const) assert.deepEqual(previewWorkload(sample, type), { query: {}, tags: [] })
  assert.deepEqual(previewWorkload({ ...sample, tools: false, max: '' }, 'chat').tags, ['输入 12,000', '图片', 'JSON'])
  for (const max of ['0', '-2', '3.5', '2e3', '2147483648', 'abc']) {
    const q = previewWorkload({ ...sample, max }, 'chat')
    assert.ok(q.error)
    assert.deepEqual(q.query, {})
  }
})

test('指定挂牌明确不支持能力时不显示可选或承诺换线', () => {
  for (const smart of [true, false]) {
    assert.equal(supplyText({ ...one, backup_listings: 2, pin_conflict: true }, true, smart), '指定报价不支持所选能力，请换报价')
  }
})

test('原输入只复用原模型有效的平台计数', () => {
  const meter = { platform_input_tokens: 3000, count_skipped: false }
  const d = { model_code: 'm', requested_model_code: 'm', meter }
  assert.equal(receiptInput(d), 3000)
  assert.equal(receiptInput({ ...d, model_code: 'fallback' }), undefined)
  for (const values of [{ in_uncalibrated: true }, { count_skipped: true }, { platform_input_tokens: null }, { platform_input_tokens: -1 }]) {
    assert.equal(receiptInput({ ...d, meter: { ...meter, ...values } }), undefined)
  }
})

test('供给预检按接口和流式模式展示本次网关的冷却，不暗示卖家停用', () => {
  const stream = { ...sample, stream: true }
  assert.equal(previewWorkload(stream, 'messages').query.stream, 1)
  assert.deepEqual(previewWorkload(stream, 'rerank'), { query: {}, tags: [] })
  assert.equal(coolingText(one, 'chat', true), '')
  assert.match(coolingText({ ...one, cooling: 2 }, 'chat', true), /当前网关 · Chat 流式 · 已暂避 2 条/)
  assert.match(coolingText({ ...one, cooling_kept: 1 }, 'messages'), /Messages 非流式 · 原路由保留 1 条/)
  assert.equal(coolingText({ ...one, error_code: 'blocked', cooling: 3 }, 'chat'), '')
  assert.match(coolingText({ ...one, cooling: 2, cooling_shared: true, cooling_check_seconds: 30, recovering: 1 }, 'chat', true),
    /网关共享 · Chat 流式 · 已暂避 2 条冷却中的报价，其中 1 条正在验证恢复，约 30 秒后可重新检查/)
  const specified = { ...one, pinned_cooling: true, backup_listings: 2 }
  assert.match(coolingText(specified, 'responses', true), /指定报价正在冷却/)
  assert.equal(supplyText(specified, true, false), '仍按指定报价尝试，失败时不切换')
  assert.match(supplyText(specified, true, true), /仍按指定报价尝试，另有 2 条备选/)
})

test('恢复预检区分等待自然验证与已恢复观察，不重复计算指定报价', () => {
  const due = { ...one, cooling_due: 1, pinned_recovery: 'due' as const, cooling_shared: true }
  assert.equal(supplyText(due, true, false), '仍按指定报价尝试，失败时不切换')
  assert.equal(coolingText(due, 'chat', true), '网关共享 · Chat 流式 · 指定报价冷却结束，待下次调用验证。')
  assert.equal(coolingText({ ...one, cooling_mixed: true, cooling_probation: 2, pinned_recovery: 'probation', cooling_due: 1 }, 'responses'),
    '共享与本机状态 · Responses 非流式 · 指定报价已恢复，观察中，1 条冷却结束，待下次调用验证，1 条已恢复，观察中。')
  assert.equal(coolingText({ ...one, cooling_probation: 2 }, 'embeddings'), '当前网关 · 向量 · 2 条已恢复，观察中。')
  assert.equal(coolingText({ ...due, error_code: 'blocked' }, 'chat'), '')
})
