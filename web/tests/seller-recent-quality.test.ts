import assert from 'node:assert/strict'
import test from 'node:test'
import type { QualityItem, RecentQuality } from '../src/api/console/sell-reports.ts'
import { analyticsWindow, daySampleHint, hourWindow, inScope, ongoingLabel, readScope, recentLabel, recentPriority, recentWindows } from '../src/views/user/Quality/links.ts'

const item = (count?: number) => ({
  listing_id: 'lst_7', status: 'listed', quality_tier: 'normal',
  metrics: count == null ? [] : [{ sample_n: count, window: '24h' }],
}) as QualityItem

test('无请求、未生成指标和少样本分开展示，已暂停不计入在售筛选', () => {
  for (const [count, label, thin, idle] of [
    [undefined, '指标待更新', true, false], [0, '无请求', false, true],
    [49, '样本不足', true, false], [50, '', false, false],
  ] as const) {
    assert.equal(daySampleHint(item(count), 50), label)
    assert.equal(inScope(item(count), 'thin', 50), thin)
    assert.equal(inScope(item(count), 'idle', 50), idle)
    assert.equal(inScope({ ...item(count), status: 'paused' }, 'idle', 50), false)
  }
  const limited = item(80)
  limited.metrics[0].rate_429_ppm = 1_000_000
  assert.equal(daySampleHint(limited, 50), '全部限流')
})

test('近期波动独立于路由档位，保留待确认和好转，不误报旧版响应', () => {
  for (const [status, label] of [
    ['attention', '成功率偏低 · 重复限流 · 首字变慢'], ['watch', '待确认恢复'],
    ['improved', '近期好转'], ['quiet', ''],
  ] as const) {
    const recent = { status, issues: ['failure', 'throttle', 'latency'] } as RecentQuality
    const it = { ...item(80), recent }
    assert.equal(recentLabel(recent), label)
    assert.equal(inScope(it, 'changes', 50), !!label)
    assert.equal(inScope(it, 'limited', 50), false)
  }
  assert.equal(inScope(item(80), 'changes', 50), false)
  assert.equal(readScope('changes'), 'changes')
  assert.equal(readScope('idle'), 'idle')
  assert.equal(readScope('toString'), 'all')
  assert.equal(readScope(['changes']), 'all')
})

test('查明细与报告的两个整小时相邻，24h 基准不重叠，跨年保留偏移和完整精度', () => {
  const end = '2027-01-01T08:05:00.000012+08:00'
  const w = recentWindows(end)
  assert.deepEqual(w?.current, { from: '2026-12-31T23:05:00.000012Z', to: end })
  assert.deepEqual(w?.previous, { from: '2026-12-31T22:05:00.000012Z', to: w?.current.from })
  assert.deepEqual(w?.baseline, { from: '2026-12-30T22:05:00.000012Z', to: w?.previous.from })
  assert.deepEqual(hourWindow(w?.current.from), w?.previous)
  assert.equal(hourWindow('2027-01-01'), null)
  assert.equal(recentWindows(''), null)
})

test('经营分析失败明细严格复用含首尾日期的 7、30 天筛选', () => {
  assert.deepEqual(analyticsWindow('7', '2026-12-27', '2027-01-02'), { from: '2026-12-27', to: '2027-01-02' })
  assert.deepEqual(analyticsWindow('30', '2028-02-01', '2028-03-01'), { from: '2028-02-01', to: '2028-03-01' })
  assert.equal(analyticsWindow('30', '2026-01-01', '2026-01-07'), null)
  assert.equal(analyticsWindow('7', '2026-01-01', '2026-01-07T00:00:00Z'), null)
  assert.equal(analyticsWindow('7', undefined, '2026-01-07'), null)
})

test('优先查看仍在恶化的持续异常，恢复后不再展示旧标记', () => {
  const recent = { status: 'attention', ongoing: [
    { issue: 'failure', trend: 'worse' },
    { issue: 'throttle', trend: 'easing' },
    { issue: 'latency', trend: 'worse' },
  ] } as RecentQuality
  assert.equal(recentLabel(recent), '持续异常 · 成功率下降 · 限流缓解 · 首字更慢')
  assert.equal(recentPriority(recent), 0)
  assert.equal(recentPriority({ ...recent, ongoing: [recent.ongoing![1]] }), 1)
  assert.equal(recentPriority({ ...recent, ongoing: [] }), 2)
  for (const [status, priority] of [['watch', 3], ['improved', 4], ['quiet', 5]] as const) {
    const next = { ...recent, status }
    assert.equal(ongoingLabel(next), '')
    assert.equal(recentPriority(next), priority)
  }
})
