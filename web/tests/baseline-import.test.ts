// 上新向导「登记基线」的基线 JSON 校验。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { checkBaselineJSON } from '../src/views/admin/Models/baseline-import.ts'

const full = {
  type: 'baseline', model_code: 'gpt-4o', version: 'e2e-mock-1a2b3c4d',
  tokenizer_samples: { tk01: { in: 120 }, tk02: { in: 340, out: 0 } },
  answer_profile: { score_min_ppm: 0, id_prefix: 'chatcmpl-' }, perf_range: { tps_max: 100000.0 },
}

test('完整请求体（ensure_baseline 的形状）', () => {
  const c = checkBaselineJSON(JSON.stringify(full), 'gpt-4o')
  assert.deepEqual(c.errors, [])
  assert.equal(c.sampleCount, 2)
  assert.equal(c.version, 'e2e-mock-1a2b3c4d')
  assert.deepEqual(c.body, { ...full, activate: true })
})

test('只有分词样本：版本号另填', () => {
  const s = JSON.stringify({ tk01: { in: 12 }, tk02: { in: 30 } })
  const c = checkBaselineJSON(s, 'deepseek-chat')
  assert.ok(c.errors.includes('请填写基线版本号'))
  assert.equal(c.body, null)
  const ok = checkBaselineJSON(s, 'deepseek-chat', 'ds-2026-11-18', false)
  assert.deepEqual(ok.errors, [])
  assert.equal(ok.body?.model_code, 'deepseek-chat')
  assert.equal(ok.body?.activate, false)
  assert.equal(ok.sampleCount, 2)
  assert.ok(ok.warnings.some((w) => w.includes('只有分词样本')))
})

test('表单版本号优先于 JSON', () => {
  const c = checkBaselineJSON(JSON.stringify(full), 'gpt-4o', 'v2')
  assert.equal(c.body?.version, 'v2')
})

test('错误：非 JSON、模型不一致、样本不合法、版本号非法', () => {
  assert.match(checkBaselineJSON('{oops', 'm').errors[0], /不是合法的 JSON/)
  assert.deepEqual(checkBaselineJSON('', 'm').errors, ['请粘贴或上传基线 JSON'])
  assert.ok(checkBaselineJSON('[1]', 'm').errors[0].includes('顶层必须是对象'))
  assert.ok(checkBaselineJSON(JSON.stringify(full), 'qwen-max').errors.some((e) => e.includes('不一致')))
  const bad = checkBaselineJSON(JSON.stringify({ ...full, tokenizer_samples: { a: { in: 0 }, b: { in: 1.5 }, c: { in: 3, out: -1 }, d: { in: 2 } } }), 'gpt-4o')
  assert.ok(bad.errors.some((e) => e.startsWith('3 条样本格式不正确')))
  assert.ok(checkBaselineJSON(JSON.stringify({ ...full, tokenizer_samples: {} }), 'gpt-4o').errors.some((e) => e.includes('空的')))
  assert.ok(checkBaselineJSON(JSON.stringify({ ...full, version: '-bad' }), 'gpt-4o').errors.some((e) => e.includes('版本号')))
  assert.ok(checkBaselineJSON(JSON.stringify({ ...full, type: 'question_set' }), 'gpt-4o').errors.some((e) => e.includes('type')))
})

test('范围校验与后端一致', () => {
  const e = (patch: object) => checkBaselineJSON(JSON.stringify({ ...full, ...patch }), 'gpt-4o').errors
  assert.ok(e({ answer_profile: { score_min_ppm: 900000, score_max_ppm: 100000 } }).some((x) => x.includes('不能大于')))
  assert.ok(e({ answer_profile: { score_min_ppm: 2000000 } }).some((x) => x.includes('0–100%')))
  assert.ok(e({ meter_coef: { tolerance_in_ppm: -1 } }).some((x) => x.includes('meter_coef')))
  assert.ok(e({ perf_range: { tps_min: 10, tps_max: 5 } }).some((x) => x.includes('tps_min')))
  assert.ok(e({ perf_range: { ttft_ms_min: -1 } }).some((x) => x.includes('非负')))
  assert.ok(e({ collected_at: '昨天' }).some((x) => x.includes('采集时间')))
  assert.deepEqual(e({ collected_at: '2026-11-18T08:00:00Z' }), [])
})

test('未知字段去掉并提示（后端 DisallowUnknownFields）', () => {
  const c = checkBaselineJSON(JSON.stringify({ ...full, notes: 'x', meter_coef: { cjk: 1.2, tolerance_in_ppm: 50000 }, perf_range: { foo: 1, tps_max: 9 } }), 'gpt-4o')
  assert.deepEqual(c.errors, [])
  assert.deepEqual(c.body?.meter_coef, { tolerance_in_ppm: 50000 })
  assert.deepEqual(c.body?.perf_range, { tps_max: 9 })
  assert.equal('notes' in (c.body ?? {}), false)
  assert.equal(c.warnings.length, 3)
})
