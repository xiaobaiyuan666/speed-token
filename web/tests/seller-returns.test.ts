import { test } from 'node:test'
import assert from 'node:assert/strict'
import { cohortRange, validCohort, type ModelReturns, type ReturnReport } from '../src/api/market-returns.ts'
import { qualityTargets } from '../src/views/user/SellerAnalytics/returns.ts'
import { repeatText } from '../src/views/user/SellerAnalytics/analytics.ts'
import { qualityLink } from '../src/views/user/Quality/links.ts'

const row: ModelReturns = {
  model_code: 'model-a', display_name: 'Model A', buyers: 10, returned: 8, same_seller: 8,
  same_listing: 5, interrupted: 3, recovered: 1,
}
const report: ReturnReport = {
  days: 7, from: '2025-12-28T00:00:00+08:00', to: '2026-01-04T00:00:00+08:00',
  as_of: '2026-01-11T03:03:00Z', items: [row],
}

test('回访基准期按北京时间显示，跨年、闰年和 UTC 表示均排除截止日', () => {
  assert.equal(cohortRange(report.from, report.to, 7), '2025-12-28 至 2026-01-03')
  assert.equal(cohortRange('2024-01-30T16:00:00Z', '2024-02-29T16:00:00Z', 30), '2024-01-31 至 2024-02-29')
  assert.equal(cohortRange('2024-01-31T00:00:00Z', '2024-03-01T00:00:00Z', 30), '')
  assert.equal(cohortRange(report.from, report.to, 30), '')
  assert.equal(cohortRange('', report.to, 7), '')
})

test('卖家回访只接受当前周期、当前模型的数据，允许空结果和全部模型分行展示', () => {
  assert.ok(validCohort(report, 7, 'model-a'))
  assert.ok(!validCohort(report, 7, 'model-b'))
  assert.ok(!validCohort(report, 30, 'model-a'))
  assert.ok(validCohort({ ...report, items: [] }, 7, 'model-a'))
  const mixed = { ...report, items: [row, { ...row, model_code: 'model-b' }] }
  assert.ok(validCohort(mixed, 7, ''))
  assert.ok(!validCohort(mixed, 7, 'model-a'))
})

test('两组买家独立去重，没有基准期成交时仍能记录未完整交付后的成交', () => {
  const failedOnly = { ...row, buyers: 0, returned: 0, same_seller: 0, same_listing: 0 }
  assert.ok(validCohort({ ...report, items: [failedOnly] }, 7, ''))
  assert.equal(repeatText({ paid: failedOnly.buyers, repeat: failedOnly.returned }), '—')
  assert.equal(repeatText({ paid: failedOnly.interrupted, repeat: failedOnly.recovered }), '33.3%')
  assert.ok(validCohort({ ...report, items: [{ ...row, interrupted: 0, recovered: 0 }] }, 7, ''))
})

test('同挂牌回访属于本卖家回访，拒绝人数矛盾、非整数和负数', () => {
  for (const bad of [
    { buyers: 7 }, { same_seller: 6 }, { same_listing: 9 }, { interrupted: 0 },
    { recovered: -1 }, { buyers: 20.5 }, { model_code: '' },
  ]) assert.ok(!validCohort({ ...report, items: [{ ...row, ...bad }] }, 7, ''))
})

test('质量入口仅指向对应模型的在售或暂停挂牌，多个挂牌时保留用户选择', () => {
  const listing = { listing_id: '1', short_code: 'a', status: 'listed', model_code: 'model-a' }
  const paused = { ...listing, listing_id: '2', short_code: 'b', status: 'paused' }
  const targets = qualityTargets([
    listing, paused, { ...listing, model_code: 'model-b' }, { ...listing, status: 'delisted' },
    { ...listing, listing_id: '' }, { ...listing, short_code: '' },
  ], 'model-a')
  assert.deepEqual(targets, [listing, paused])
  assert.equal(qualityLink(targets[1].listing_id).query.listing_id, '2')
  assert.deepEqual(qualityTargets([listing], 'unknown'), [])
})
