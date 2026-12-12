import { test } from 'node:test'
import assert from 'node:assert/strict'
import { successShown, ttftShown, successFromProbe, ttftFromProbe, probeHint } from '../src/utils/quality.ts'

test('买家口径有数时用买家口径，不标探测', () => {
  const r = { success_rate_24h_ppm: 981000, ttft_p50_24h_ms: 900, probe_success_rate_24h_ppm: 999000, probe_ttft_p50_24h_ms: 2000, probe_n_24h: 400 }
  assert.equal(successShown(r), 981000)
  assert.equal(ttftShown(r), 900)
  assert.equal(successFromProbe(r), false)
  assert.equal(ttftFromProbe(r), false)
})

test('买家样本不足时用验真探测补位并标明', () => {
  const r = { success_rate_24h_ppm: null, ttft_p50_24h_ms: null, probe_success_rate_24h_ppm: 997668, probe_ttft_p50_24h_ms: 2159, probe_n_24h: 429 }
  assert.equal(successShown(r), 997668)
  assert.equal(ttftShown(r), 2159)
  assert.equal(successFromProbe(r), true)
  assert.equal(ttftFromProbe(r), true)
  assert.match(probeHint(r), /429 次探测/)
})

test('两个口径都没有时为空；旧后端不带 probe 字段也不报错', () => {
  const r = { success_rate_24h_ppm: null, ttft_p50_24h_ms: null }
  assert.equal(successShown(r), null)
  assert.equal(ttftShown(r), null)
  assert.equal(successFromProbe(r), false)
  assert.equal(successShown(undefined), null)
})
