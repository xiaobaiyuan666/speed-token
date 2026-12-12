// 可信报告与卖家等级的展示口径。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  APPEAL_PERIOD_DEFAULT,
  APPEAL_STATUS,
  PERIOD_CRITERIA,
  appealStageIndex,
  criterionView,
  deviationText,
  fillParams,
  gradeLabel,
  metricText,
  ppmPct,
  successPct,
  unitValue,
} from '../src/utils/trust.ts'
import { readFileSync } from 'node:fs'

test('样本不足不出数字', () => {
  assert.equal(metricText({ value: null, sample_n: 3, unit: 'ppm', insufficient: true, baseline: null, flagged: false }), '样本不足')
  assert.equal(metricText({ value: 990_000, sample_n: 300, unit: 'ppm', insufficient: false, baseline: null, flagged: false }), '99.0%')
})

test('比例向下取整，不显示成 100%', () => {
  assert.equal(ppmPct(999_960), '99.9%')
  assert.equal(ppmPct(1_000_000), '100.0%')
  assert.equal(ppmPct(null), '—')
})

test('成功率统一口径：一位小数向下取整，与可信报告同一个函数', () => {
  assert.equal(successPct(999_960), '99.9%')
  assert.equal(successPct(999_999), '99.9%')
  assert.equal(successPct(1_000_000), '100.0%')
  assert.equal(successPct(949_999), '94.9%')
  assert.equal(successPct(0), '0.0%')
  assert.equal(successPct(null), '—')
  assert.equal(successPct(undefined), '—')
  assert.equal(successPct(987_650), ppmPct(987_650))
})

test('管理端与卖家经营分析的成功率都走 successPct，不再四舍五入', () => {
  const read = (p: string) => readFileSync(new URL(`../src/${p}`, import.meta.url), 'utf8')
  for (const f of [
    'views/admin/Reviews.vue',
    'views/admin/Overview.vue',
    'views/admin/UpstreamPlatforms.vue',
    'views/admin/TrustAppeals/AppealDrawer.vue',
    'views/admin/Reviews/PausedReviewTab.vue',
    'views/admin/Disputes/DisputeDrawer.vue',
    'views/user/SellerAnalytics.vue',
  ]) {
    const s = read(f)
    assert.ok(s.includes('successPct('), f)
    assert.ok(!/(ppmPct|pctOf)\([^)]*success_rate/.test(s), `${f} 仍有成功率走四舍五入`)
  }
})

test('单位换算', () => {
  assert.equal(unitValue(850, 'ms'), '850 毫秒')
  assert.equal(unitValue(1600, 'ms'), '1.60 秒')
  assert.equal(unitValue(42_500, 'tps_milli'), '42.5 token/s')
  assert.equal(unitValue(1200, 'rpm'), '1,200 次/分')
})

test('方法说明参数代入，只替换存在的键', () => {
  const t = fillParams('慢超过 ttft_slower_ppm 且多出 ttft_slower_abs_ms，other_key 不动', { ttft_slower_ppm: 500_000, ttft_slower_abs_ms: 500 })
  assert.equal(t, '慢超过 50.0% 且多出 500 毫秒，other_key 不动')
})

test('偏差行：阈值类规则叫「标出线」', () => {
  const s = deviationText({ group: 'stability', metric: 'success_rate', rule: 'success_rate_low', baseline: 950_000, observed: 912_300, unit: 'ppm' })
  assert.equal(s, '成功率：标出线 95.0%，实测 91.2%')
  const b = deviationText({ group: 'stability', metric: 'ttft_p95', rule: 'ttft_p95_slower', baseline: 800, observed: 1600, unit: 'ms' })
  assert.equal(b, '首字延迟 P95：参照值 800 毫秒，实测 1.60 秒')
})

test('距离阈值：余量、命中、已达到、还差', () => {
  const base = { key: 'success_rate', sample_n: 500, unit: 'ppm' as const, insufficient: false, excluded: false, better: 'higher' as const, watch_threshold: 900_000, preferred_threshold: 990_000 }
  const ok = criterionView({ ...base, value: 982_000, watch_hit: false, preferred_met: false, watch_margin: 82_000, preferred_gap: 8_000 })
  assert.equal(ok.watchState, 'safe')
  assert.equal(ok.watchText, '离观察线还有 8.2 个百分点')
  assert.equal(ok.preferredText, '距优选线还差 0.8 个百分点')
  const hit = criterionView({ ...base, value: 880_000, watch_hit: true, preferred_met: false, watch_margin: -20_000, preferred_gap: 110_000 })
  assert.equal(hit.watchState, 'hit')
  assert.match(hit.watchText, /已命中观察线（低于 90.0%）/)
  const met = criterionView({ ...base, value: 995_000, watch_hit: false, preferred_met: true, watch_margin: 95_000, preferred_gap: -5_000 })
  assert.equal(met.preferredState, 'met')
  const ins = criterionView({ ...base, value: null, insufficient: true, watch_hit: false, preferred_met: false, watch_margin: null, preferred_gap: null })
  assert.equal(ins.watchState, 'none')
  assert.match(ins.watchText, /样本不足/)
})

test('等级名不出现「信用」，缺省为正常', () => {
  for (const g of ['preferred', 'normal', 'watch', 'suspended', undefined]) assert.doesNotMatch(gradeLabel(g), /信用/)
  assert.equal(gradeLabel(undefined), '正常')
})

test('申诉：七个状态都有中文名，进度条三步，剔除指标与对象对应', () => {
  for (const st of ['open', 'processing', 'reviewing', 'corrected', 'maintained', 'rejected', 'withdrawn']) assert.ok(APPEAL_STATUS[st]?.label, st)
  assert.equal(appealStageIndex('submitted'), 0)
  assert.equal(appealStageIndex('concluded'), 2)
  assert.equal(appealStageIndex('reviewing'), 1) // 历史记录中的复核中按已受理显示
  assert.equal(appealStageIndex('bogus'), 0)
  for (const keys of Object.values(APPEAL_PERIOD_DEFAULT)) for (const k of keys) assert.ok((PERIOD_CRITERIA as readonly string[]).includes(k), k)
  assert.equal(APPEAL_PERIOD_DEFAULT.capacity, undefined)
})
