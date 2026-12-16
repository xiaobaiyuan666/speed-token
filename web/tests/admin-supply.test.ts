import test from 'node:test'
import assert from 'node:assert/strict'
import { filterSupply, hasSignal, marketLink, reviewLink, supplyOrder, supplyScope, supplySummary } from '../src/views/admin/Models/supply.ts'

const blank = { model_code: 'no-signal', display_name: '空供给', sellers: 0, quotes: 0, verified_sellers: 0, verified_quotes: 0, rechecking: 0, unpriced: 1, paused: 2, pending: 1, watchers: 0, buyers: 0 }
const watched = { ...blank, model_code: 'popular', watchers: 99 }
const charged = { ...blank, model_code: 'old', buyers: 1 }
const single = { ...blank, model_code: 'single', display_name: '单一来源', sellers: 1, quotes: 8, verified_sellers: 1, verified_quotes: 8, watchers: 1000 }
const multi = { ...blank, model_code: 'various', sellers: 3, quotes: 3, verified_sellers: 3, verified_quotes: 3, buyers: 200 }
const rows = [blank, watched, charged, single, multi]

test('供给按卖家数判断，暂停、待审和待生效价格不额外增加卖家数', () => {
  assert.equal(supplyScope(blank), 'none')
  assert.equal(supplyScope(single), 'single')
  assert.equal(supplyScope(multi), 'multiple')
})

test('无报价且有扣费或关注的模型排在前面，关注与买家各自排序', () => {
  assert.deepEqual(rows.slice().sort(supplyOrder), [charged, watched, single, multi, blank])
  assert.equal(hasSignal(blank), false)
  assert.equal(hasSignal(watched), true)
  assert.deepEqual(filterSupply(rows, 'none', true, ''), [watched, charged])
  assert.deepEqual(filterSupply(rows, 'none', false, ''), [blank, watched, charged])
  assert.deepEqual(filterSupply(rows, 'single', true, ' 单一 '), [single])
  assert.deepEqual(filterSupply(rows, 'all', false, 'VAR'), [multi])
  assert.deepEqual(filterSupply(rows, 'multiple', false, 'single'), [])
})

test('联查保留准确的模型和管理状态，市场链接不为管理员选定报价', () => {
  const model = { ...blank, model_code: 'vendor/model.a' }
  assert.deepEqual(marketLink(model), { name: 'model-detail', params: { modelCode: 'vendor/model.a' }, query: { view: 'market' } })
  for (const tab of ['listed', 'pending', 'paused'] as const) {
    assert.deepEqual(reviewLink(model, tab), { path: '/admin/reviews', query: { tab, model: 'vendor/model.a' } })
  }
})

test('覆盖率按全部启用模型计算，复验中的在售报价可联查，但不增加已验真卖家数', () => {
  const rechecking = { ...multi, verified_sellers: 0, verified_quotes: 0, rechecking: 3 }
  const mixed = { ...multi, verified_sellers: 1, verified_quotes: 1, rechecking: 1 }
  const sample = [blank, rechecking, mixed, multi]
  assert.deepEqual(supplySummary([]), { gaps: 0, multiple: 0, coverage: '—' })
  assert.deepEqual(supplySummary(sample), { gaps: 1, multiple: 1, coverage: '25.0%' })
  assert.deepEqual(filterSupply(sample, 'none', true, ''), [rechecking])
  assert.deepEqual(filterSupply(sample, 'single', false, ''), [mixed])
  assert.deepEqual(filterSupply(sample, 'review', false, ''), [rechecking, mixed])
  assert.deepEqual(filterSupply(sample, 'multiple', false, ''), [multi])
  assert.deepEqual([mixed, multi, blank, rechecking].sort(supplyOrder), [rechecking, mixed, multi, blank])
})
