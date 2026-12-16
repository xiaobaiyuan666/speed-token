/**
 * 平台探测贯通（买家样本不足时用平台探测并标明）、可信报告五项概览。
 */
import test from 'node:test'
import assert from 'node:assert/strict'
import { hasAnySample, hasProbePoint, shownQuality } from '../src/utils/quality.ts'
import { uptimeTipText } from '../src/utils/uptime.ts'
import { dayTip } from '../src/utils/status-page.ts'
import { enoughSamples, pickSellers, pickSuccess, pickTtft, type PickRow } from '../src/views/public/ModelDetail/picks.ts'
import { trustOverview, type OverviewInput } from '../src/utils/trust-overview.ts'

test('报价行：买家口径有数用买家口径，没有才用平台探测', () => {
  const r = {
    success_rate_24h_ppm: null, ttft_p50_24h_ms: 900, probe_success_rate_24h_ppm: 995_000, probe_ttft_p50_24h_ms: 2100, probe_n_24h: 429,
    success_rate_7d_ppm: 980_000, ttft_p50_7d_ms: null, probe_success_rate_7d_ppm: 990_000, probe_ttft_p50_7d_ms: 2000, probe_n_7d: 2990,
  }
  assert.deepEqual(shownQuality(r, 'success', '24h'), { value: 995_000, probe: true })
  assert.deepEqual(shownQuality(r, 'ttft', '24h'), { value: 900, probe: false })
  assert.deepEqual(shownQuality(r, 'success', '7d'), { value: 980_000, probe: false })
  assert.deepEqual(shownQuality(r, 'ttft', '7d'), { value: 2000, probe: true })
  assert.deepEqual(shownQuality({ success_rate_24h_ppm: null, ttft_p50_24h_ms: null }, 'success', '24h'), { value: null, probe: false })
  assert.deepEqual(shownQuality(null, 'ttft', '7d'), { value: null, probe: false })
})

test('曲线：只有探测的点也算有数据，并要注明', () => {
  assert.equal(hasAnySample([{ sample_n: 0 }, { sample_n: 0, probe_n: 12 }]), true)
  assert.equal(hasAnySample([{ sample_n: 0 }, { sample_n: 0, probe_n: 0 }]), false)
  assert.equal(hasProbePoint([{ source: undefined }, { source: 'probe' }]), true)
  assert.equal(hasProbePoint([{}]), false)
})

test('色条与状态页每日格：来自探测的写明「平台探测」', () => {
  const t = uptimeTipText({ sample_n: 0, err_429_n: 0, success_rate_ppm: 1_000_000, level: 'ok', probe_n: 18, source: 'probe' }, '12-07 10:00')
  assert.match(t, /平台探测 18 次，成功率 100\.0%/)
  assert.doesNotMatch(t, /没有请求/)
  const t2 = uptimeTipText({ sample_n: 2, err_429_n: 0, success_rate_ppm: 944_000, level: 'degraded', probe_n: 18, source: 'probe' }, '12-07 10:00')
  assert.match(t2, /买家请求 2 次/)
  assert.match(uptimeTipText({ sample_n: 0, err_429_n: 0, success_rate_ppm: null, level: 'none', probe_n: 1 }, '12-07 10:00'), /没有请求/)
  const d = dayTip({ day: '2026-12-06', availability_ppm: 997_600, sample_n: 0, err_429_n: 0, probe_n: 429, source: 'probe' })
  assert.match(d, /12-06：平台探测 429 次，可用率/)
})

const row = (o: Partial<PickRow>): PickRow => ({
  short_code: 'a', mine: false, can_buy: true, source_tag: 'relay', seller_kyc_type: 'enterprise', quality_tier: 'normal', cache_supported: true,
  composite_micros_per_m: 100, is_lowest: false, success_rate_7d_ppm: null, ttft_p50_7d_ms: null, sample_n_7d: 0, ...o,
})

test('卖家归纳：买家样本不足时按平台探测评选', () => {
  const a = row({ short_code: 'a', is_lowest: true, probe_n_7d: 2990, probe_ttft_n_7d: 300, probe_success_rate_7d_ppm: 990_000, probe_ttft_p50_7d_ms: 2200 })
  const b = row({ short_code: 'b', composite_micros_per_m: 120, probe_n_7d: 2980, probe_success_rate_7d_ppm: 999_000, probe_ttft_p50_7d_ms: 2500 })
  // c 买家样本够：用买家口径（即使探测更好看）
  const c = row({ short_code: 'c', composite_micros_per_m: 130, sample_n_7d: 80, success_rate_7d_ppm: 970_000, ttft_p50_7d_ms: 800, probe_n_7d: 3000, probe_success_rate_7d_ppm: 1_000_000, probe_ttft_p50_7d_ms: 3000 })
  // d 两边都不够：不参加
  const d = row({ short_code: 'd', composite_micros_per_m: 90, sample_n_7d: 3, success_rate_7d_ppm: 1_000_000, probe_n_7d: 10 })
  assert.equal(enoughSamples(a), true)
  assert.equal(enoughSamples(d), false)
  assert.equal(pickSuccess(c), 970_000)
  assert.equal(pickTtft(c), 800)
  assert.equal(pickSuccess(a), 990_000)
  const picks = pickSellers([a, b, c, d])
  assert.equal(picks.find((p) => p.kind === 'stable')?.row.short_code, 'b')
  assert.equal(picks.find((p) => p.kind === 'fast')?.row.short_code, 'c')
})

const M = (value: number | null) => ({ value, insufficient: value === null })
const base = (): OverviewInput => ({
  authenticity: { verify_status: 'verified', fingerprint_exempt: false, identity_pass: M(1_000_000), last_full_verify_at: '2026-12-06T00:00:00Z' },
  metering: { consistency_7d: M(null), consistency_30d: M(null), last_probe: { status: 'pass' }, baseline: null },
  stability: { success_rate: M(null), probe: { success_rate: M(995_600) } },
  capacity: { verdict: 'insufficient' },
  deviations: [],
  caps: { capabilities: { tools: 'supported', vision: 'supported', json_mode: 'none', verified_at: '2026-12-06T00:00:00Z' }, promise: { context_length: 200000, max_output: null, ttft_p50_ms: { declared: null, status: 'unknown' } } },
})

test('可信报告概览：冷启动时靠验真与平台探测给出结论', () => {
  const o = trustOverview(base())
  assert.deepEqual(o.map((x) => x.key), ['identity', 'metering', 'stability', 'caps', 'promise'])
  assert.deepEqual(o.map((x) => x.state), ['ok', 'ok', 'ok', 'ok', 'pending'])
  assert.equal(o[0].text, '身份检测通过率 100.0%')
  assert.equal(o[1].text, '计量检测通过')
  assert.equal(o[2].text, '平台探测成功率 99.5%')
  assert.equal(o[3].text, '实测支持：工具调用、图片输入')
})

test('可信报告概览：有偏差只来自已有结论', () => {
  const r = base()
  r.deviations = [{ group: 'stability' }, { group: 'stability' }, { group: 'metering' }]
  r.caps!.capabilities.tools = 'unsupported'
  r.caps!.promise.ttft_p50_ms = { declared: 1500, status: 'missed' }
  const o = trustOverview(r)
  assert.deepEqual(o.map((x) => x.state), ['ok', 'flag', 'flag', 'flag', 'flag'])
  assert.equal(o[2].text, '2 项偏差')
  assert.equal(o[3].text, '实测不支持：工具调用')
  assert.equal(o[4].text, '首字延迟未达承诺')
  const none = base()
  none.authenticity.verify_status = 'none'
  none.metering.last_probe = null
  none.stability.probe = undefined
  none.caps = null
  assert.deepEqual(trustOverview(none).map((x) => x.state), ['pending', 'pending', 'pending', 'pending', 'pending'])
})

// 能力抽测分题型文字
test('capCategoryText：按题型写答对 / 作答，没作答的题型不出', async () => {
  const { capCategoryText } = await import('../src/utils/trust.ts')
  assert.equal(
    capCategoryText([
      { category: 'arith', asked: 5, correct: 5 },
      { category: 'logic', asked: 0, correct: 0 },
      { category: 'follow', asked: 4, correct: 3 },
    ]),
    '算术 5/5 · 按格式作答 3/4',
  )
  assert.equal(capCategoryText(null), '')
})
