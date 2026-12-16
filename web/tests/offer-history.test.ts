import assert from 'node:assert/strict'
import test from 'node:test'
import type { OfferHistory } from '../src/api/market.ts'
import { dayLevel, offerCalendar, priceSummary } from '../src/views/public/ModelDetail/offerHistory.ts'

const prices = { covered_seconds: 2550000, complete: true, up: 0, down: 0, mixed: 0, cache_changes: 0 }

test('按北京日从旧到新，跨年保留缺失日期，零成功、限流和低样本区分', () => {
  const history: OfferHistory = {
    from: '2026-12-16', as_of: '2027-01-13T16:01:00Z', min_samples: 50, prices,
    days: [
      { day: '2027-01-14', requests: 100, limited: 100, success_rate_ppm: null },
      { day: '2026-12-20', requests: 8, limited: 0, success_rate_ppm: null },
      { day: '2026-12-16', requests: 51, limited: 1, success_rate_ppm: 0 },
    ],
  }
  const rows = offerCalendar(history)
  assert.equal(rows.length, 30)
  assert.equal(rows[0].level, 'down')
  assert.equal(rows[1].level, 'none')
  assert.equal(rows[4].level, 'low')
  assert.equal(rows[29].date, '2027-01-14')
  assert.equal(rows[29].level, 'limited')
  assert.ok(offerCalendar({ ...history, days: [] }).every(d => !d.sample))
})

test('成功率沿用报价表的 80% 和 95% 分界，不按四舍五入后的百分比着色', () => {
  const level = (ppm: number) => dayLevel({ day: '2026-12-16', requests: 500, limited: 1, success_rate_ppm: ppm })
  assert.deepEqual([799999, 800000, 949999, 950000].map(level), ['down', 'degraded', 'degraded', 'ok'])
})

test('完整价格记录与短期、断档及无可核对记录文案不同，混合调价与缓存支持变化各计一次', () => {
  assert.match(priceSummary(prices), /未调价/)
  assert.match(priceSummary({ ...prices, complete: false, covered_seconds: 0 }), /暂无可核对/)
  assert.match(priceSummary({ ...prices, complete: false, covered_seconds: 3599 }), /不足 1 小时/)
  assert.match(priceSummary({ ...prices, complete: false, covered_seconds: 91800 }), /1 天 1 小时.*已知时段/)
  const text = priceSummary({ ...prices, up: 2, down: 3, mixed: 4, cache_changes: 1 })
  assert.match(text, /上调 2 次 · 下调 3 次 · 有涨有降 4 次 · 缓存支持变更 1 次/)
})
