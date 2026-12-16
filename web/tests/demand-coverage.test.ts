import assert from 'node:assert/strict'
import test from 'node:test'
import type { DemandMatch, WaitingCoverage } from '../src/api/admin/models'
import { demandRows, openTotals, waitingTotals } from '../src/views/admin/Models/demandMatches.ts'
import { marketLink, reviewLink } from '../src/views/admin/Models/supply.ts'

function item(model_code: string, counts: Partial<WaitingCoverage>): DemandMatch {
  const waiting_coverage = { no_price: 0, ineligible: 0, over_budget: 0, ready: 0, ...counts }
  const waiting = Object.values(waiting_coverage).reduce((sum, n) => sum + n, 0)
  return { model_code, published: waiting + 4, responded: 3, waiting, charged: 1, waiting_coverage }
}

const mixed = item('vendor/Chat:v2', { ineligible: 2, over_budget: 1, ready: 5 })
const priced = item('qwen-max', { over_budget: 4 })
const missing = item('qwen-plus', { no_price: 7 })
const past = item('old', {})
const rows = [mixed, priced, missing, past]

test('按需求统计当前四种报价状态，不能用缺项或重复计数的结果判断缺口', () => {
  assert.deepEqual(waitingTotals(rows), { no_price: 7, ineligible: 2, over_budget: 5, ready: 5 })
  assert.equal(waitingTotals([{ ...mixed, waiting_coverage: undefined }]), undefined)
  assert.equal(waitingTotals([{ ...mixed, waiting: 3 }]), undefined)
  assert.equal(waitingTotals([item('bad', { no_price: -1, ready: 4 })]), undefined)
})

test('待回应按选中缺口排序，模型关键词与分类可叠加，其他视图不沿用此筛选', () => {
  assert.deepEqual(demandRows(rows, 'waiting', '', 'over_budget'), [priced, mixed])
  assert.deepEqual(demandRows(rows, 'waiting', ' QWEN ', 'over_budget'), [priced])
  assert.deepEqual(demandRows(rows, 'waiting', '', 'no_price'), [missing])
  assert.deepEqual(demandRows(rows, 'waiting', '', 'ineligible'), [mixed])
  assert.deepEqual(demandRows(rows, 'waiting', 'QWEN', 'ready'), [])
  assert.deepEqual(demandRows(rows, 'published', '', 'ready'), [mixed, missing, priced, past])
})

test('联查运营挂牌和市场仅传完整模型名与视图', () => {
  assert.deepEqual(reviewLink(mixed, 'listed'), { path: '/admin/reviews', query: { tab: 'listed', model: mixed.model_code } })
  assert.deepEqual(marketLink(mixed), { name: 'model-detail', params: { modelCode: mixed.model_code }, query: { view: 'market' } })
})

test('待重报只看进行中且报价全失效的需求，不和待首次回应混算', () => {
  const a = { ...mixed, quoted: 1, requote: 1, requote_coverage: { no_price: 1, ineligible: 0, over_budget: 0, ready: 0 } }
  const b = { ...priced, quoted: 0, requote: 2, requote_coverage: { no_price: 0, ineligible: 0, over_budget: 1, ready: 1 } }
  const c = { ...past, quoted: 0, requote: 0 }
  const updated = [a, b, c]
  assert.deepEqual(openTotals(updated), { quoted: 1, requote: 3 })
  assert.deepEqual(waitingTotals(updated, 'requote'), { no_price: 1, ineligible: 0, over_budget: 1, ready: 1 })
  assert.deepEqual(demandRows(updated, 'requote', ''), [b, a])
  assert.deepEqual(demandRows(updated, 'requote', '', 'ready'), [b])
  assert.deepEqual(demandRows(updated, 'requote', ' /CHAT:V2 ', 'no_price'), [a])
  assert.deepEqual(demandRows(updated, 'quoted', '', 'ready'), [a])
  assert.deepEqual(demandRows(updated, 'waiting', '', 'ready'), [a])
})

test('旧接口或缺项不显示虚假的全部失效数，校验未成交总数和分类合计', () => {
  const a = { ...mixed, quoted: 1, requote: 1 }
  assert.equal(openTotals(rows), undefined)
  assert.equal(openTotals([a, past]), undefined)
  assert.equal(openTotals([{ ...a, requote: 2 }]), undefined)
  assert.equal(openTotals([{ ...a, quoted: -1 }]), undefined)
  assert.equal(openTotals([{ ...a, quoted: 0.5 }]), undefined)
  assert.equal(waitingTotals([a], 'requote'), undefined)
  assert.equal(waitingTotals([{ ...a, requote_coverage: a.waiting_coverage }], 'requote'), undefined)
  assert.deepEqual(demandRows([a], 'requote', ''), [a])
})
