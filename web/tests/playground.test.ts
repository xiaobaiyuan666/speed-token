// Playground 的纯函数。
import { parseSupplyModel, platform, supplyChoice, supplyModelName, trialAccess } from '../src/views/public/ModelDetail/supply.ts'
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  applyCharge,
  bestColumns,
  blockedText,
  costText,
  createSSEParser,
  msText,
  newRef,
  paramsBody,
  paramsError,
  pendingChargeIds,
  playgroundAllowed,
  roundStats,
  summarize,
  toRequestMessages,
  turnCost,
  type SSEEvent,
  type TurnItem,
  type TurnStats,
} from '../src/utils/playground.ts'

test('SSE 增量解析：任意切开、CRLF、多行 data、注释', () => {
  const got: SSEEvent[] = []
  const p = createSSEParser((e) => got.push(e))
  const text = 'event: start\r\ndata: {"a":1}\r\n\r\n: ping\n\nevent: delta\ndata: {"c":"你"}\n\ndata: x\ndata: y\n\nevent: done\ndata: {}'
  for (let i = 0; i < text.length; i += 3) p.push(text.slice(i, i + 3))
  p.end()
  assert.deepEqual(got, [
    { event: 'start', data: '{"a":1}' },
    { event: 'delta', data: '{"c":"你"}' },
    { event: 'message', data: 'x\ny' },
    { event: 'done', data: '{}' },
  ])
})

test('历史转请求：失败、生成中、空回复不带，最后一条是 user', () => {
  const items: TurnItem[] = [
    { role: 'user', content: '一' },
    { role: 'assistant', content: '', error: '余额不足' },
    { role: 'user', content: '二' },
    { role: 'assistant', content: '好的' },
    { role: 'user', content: '三' },
    { role: 'assistant', content: '', pending: true },
  ]
  assert.deepEqual(toRequestMessages(items), [
    { role: 'user', content: '一' },
    { role: 'user', content: '二' },
    { role: 'assistant', content: '好的' },
    { role: 'user', content: '三' },
  ])
  assert.deepEqual(toRequestMessages([{ role: 'user', content: 'a' }, { role: 'assistant', content: 'b' }]), [{ role: 'user', content: 'a' }])
})

test('模型参数与类型', () => {
  assert.deepEqual(parseSupplyModel(' gpt-x@ab12cd '), { model: 'gpt-x', choice: { kind: 'pin', listing: 'ab12cd' } })
  assert.deepEqual(parseSupplyModel('gpt-x@notashort'), { model: 'gpt-x@notashort', choice: platform() })
  assert.equal(supplyModelName('m', supplyChoice({ listing: 'ab12cd' })), 'm@ab12cd')
  assert.equal(supplyModelName('m', platform()), 'm')
  assert.equal(playgroundAllowed('embedding'), false)
  assert.equal(playgroundAllowed('rerank'), false)
  assert.equal(playgroundAllowed(undefined), true)
  assert.equal(playgroundAllowed('chat'), true)
})

test('参数校验与请求体', () => {
  assert.equal(paramsError({ temperature: 0.7, top_p: 1, max_tokens: 512 }), '')
  assert.equal(paramsError({ temperature: null, top_p: null, max_tokens: null }), '')
  assert.match(paramsError({ temperature: 2.1, top_p: null, max_tokens: null }), /temperature/)
  assert.match(paramsError({ temperature: null, top_p: 0, max_tokens: null }), /top_p/)
  assert.match(paramsError({ temperature: null, top_p: null, max_tokens: 1.5 }), /max_tokens/)
  assert.match(paramsError({ temperature: null, top_p: null, max_tokens: 40000 }), /max_tokens/)
  assert.deepEqual(paramsBody({ temperature: 0, top_p: null, max_tokens: 64 }), { temperature: 0, max_tokens: 64 })
  assert.equal(newRef(2, 0, 36 ** 3), 'pg-1000-2-1')
})

test('展示：耗时、费用', () => {
  assert.equal(msText(850), '850 毫秒')
  assert.equal(msText(1234), '1.2 秒')
  assert.equal(msText(null), '—')
  assert.equal(costText(6000), '¥0.006')
  assert.equal(costText(1_500_000), '¥1.50')
  assert.equal(costText(1), '¥0.000001')
  assert.equal(costText(0), '¥0.00')
  assert.equal(costText(null), '—')
  assert.deepEqual(turnCost({ estMicros: 10, actualMicros: 12 }), { micros: 12, actual: true })
  assert.deepEqual(turnCost({ estMicros: 10 }), { micros: 10, actual: false })
  assert.deepEqual(turnCost(undefined), { micros: null, actual: false })
})

test('合计、最快最便宜、待查实收', () => {
  const col: TurnItem[] = [
    { role: 'user', content: 'a' },
    { role: 'assistant', content: 'x', stats: { requestId: 'req_1', ttftMs: 100, usage: { prompt_tokens: 10, completion_tokens: 5, cached_tokens: 0 }, estMicros: 30, actualMicros: 40 } },
    { role: 'user', content: 'b' },
    { role: 'assistant', content: 'y', stats: { requestId: 'req_2', ttftMs: 300, usage: { prompt_tokens: 20, completion_tokens: 5, cached_tokens: 0 }, estMicros: 50 } },
  ]
  const s = summarize(col)
  assert.equal(s.turns, 2)
  assert.equal(s.promptTokens, 30)
  assert.equal(s.costMicros, 90)
  assert.equal(s.allActual, false)
  assert.equal(s.avgTtftMs, 200)
  assert.deepEqual(pendingChargeIds([col, [{ role: 'assistant', content: '', stats: { requestId: 'req_3', unbilled: true } }]]), ['req_2'])
  assert.deepEqual(bestColumns([{ ttftMs: 500, estMicros: 10 }, { ttftMs: 200, estMicros: 30 }, undefined]), { fastest: 1, cheapest: 0 })
  assert.deepEqual(bestColumns([{ ttftMs: 500 }]), { fastest: -1, cheapest: -1 })
  assert.match(blockedText('disabled'), /停用/)
  assert.equal(blockedText(''), '')
})

test('快速开始不把 Playground 专用 Key 当接入 Key', async () => {
  const { pickKey } = await import('../src/views/user/Start/helpers.ts')
  const k = (id: string, via: string, at: string) => ({ id, status: 'enabled', expired: false, created_via: via, created_at: at }) as never
  assert.equal(pickKey([k('pg', 'playground', '2026-11-20')]), null)
  assert.equal(pickKey([k('pg', 'playground', '2026-11-20'), k('m', 'manual', '2026-11-01')])?.id, 'm')
})

test('未计费的轮次费用记 0（实收），合计不再「含预估」；不参与最便宜', () => {
  assert.deepEqual(turnCost({ estMicros: 10, unbilled: true }), { micros: 0, actual: true })
  const col: TurnItem[] = [
    { role: 'user', content: 'a' },
    { role: 'assistant', content: 'x', stats: { requestId: 'r1', estMicros: 100, actualMicros: 120 } },
    { role: 'user', content: 'b' },
    { role: 'assistant', content: 'y', stats: { requestId: 'r2', estMicros: 50, unbilled: true } },
  ]
  const s = summarize(col)
  assert.equal(s.costMicros, 120)
  assert.equal(s.allActual, true)
  assert.deepEqual(bestColumns([{ ttftMs: 100, estMicros: 50, unbilled: true }, { ttftMs: 300, estMicros: 80 }]), { fastest: 0, cheapest: 1 })
})

test('未计费只在结果已定或最后一次查询时才标', () => {
  const s: TurnStats = { requestId: 'r', estMicros: 10 }
  applyCharge(s, { billed: false, buyer_cost_micros: 0, paid_by_gift_micros: 0, settled: false }, false)
  assert.equal(s.unbilled, undefined)
  // 后续尝试入账后变成已计费
  applyCharge(s, { billed: true, buyer_cost_micros: 12, paid_by_gift_micros: 2, settled: true }, false)
  assert.equal(s.actualMicros, 12)
  assert.equal(s.giftMicros, 2)
  assert.equal(s.unbilled, false)
  const a: TurnStats = { requestId: 'a' }
  applyCharge(a, { billed: false, buyer_cost_micros: 0, paid_by_gift_micros: 0, settled: true }, false)
  assert.equal(a.unbilled, true)
  const b: TurnStats = { requestId: 'b' }
  applyCharge(b, { billed: false, buyer_cost_micros: 0, paid_by_gift_micros: 0 }, true)
  assert.equal(b.unbilled, true)
})

test('对比只看本轮，出错、没发出去、新加的栏不参与', () => {
  const ok = (turn: number, ttft: number): TurnItem => ({ role: 'assistant', content: 'x', turn, stats: { ttftMs: ttft, estMicros: 10 } })
  const cols: TurnItem[][] = [
    [{ role: 'user', content: 'q' }, ok(1, 500), { role: 'user', content: 'q2' }, ok(2, 400)],
    [{ role: 'user', content: 'q' }, ok(1, 100), { role: 'user', content: 'q2' }, { role: 'assistant', content: '', turn: 2, error: '503' }],
    [{ role: 'user', content: 'q2' }, ok(2, 300)],
    [],
  ]
  const r = roundStats(cols, 2)
  assert.equal(r[0]?.ttftMs, 400)
  assert.equal(r[1], undefined)
  assert.equal(r[2]?.ttftMs, 300)
  assert.equal(r[3], undefined)
  assert.deepEqual(bestColumns(r), { fastest: 2, cheapest: 0 })
  // 上一轮的数据不拿来比
  assert.equal(roundStats([[ok(1, 100)]], 2)[0], undefined)
})


test('体验结果保留本轮策略，只有点按此报价接入才指定实际卖家', () => {
  const automatic = trialAccess('vendor/model:cheap')
  assert.deepEqual(automatic.params, { modelCode: 'vendor/model' })
  assert.equal(automatic.query.buy, '1')
  assert.deepEqual(supplyChoice(automatic.query), platform(':cheap'))
  const listing = trialAccess('vendor/model:cheap', 'abc123')
  assert.equal(listing.params.modelCode, 'vendor/model')
  assert.equal(listing.query.priority, undefined)
  assert.equal(listing.query.listing, 'abc123')
  assert.equal(trialAccess('gpt-x@abc123', 'abc123').params.modelCode, 'gpt-x')
  assert.equal(trialAccess('backup:fast', 'def456').params.modelCode, 'backup')
  assert.equal(supplyChoice(trialAccess('gpt-x', 'invalid').query).kind, 'pick')
})
