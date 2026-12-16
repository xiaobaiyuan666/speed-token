import assert from 'node:assert/strict'
import test from 'node:test'
import type { WatchOutcome } from '../src/api/admin/models'
import { initialWindow, outcomeModels, outcomeRate, outcomeTotals } from '../src/views/admin/Models/outcomes.ts'

const total: WatchOutcome = { observing: false, kind: 'all', model_code: '', messages: 6, recipients: 3, buyers: 2 }
const supply: WatchOutcome = { ...total, kind: 'watch_supply', messages: 3, recipients: 3, buyers: 2 }
const drop: WatchOutcome = { ...supply, kind: 'watch_price_drop', buyers: 1 }
const model: WatchOutcome = { ...drop, model_code: 'vendor/chat:v2' }
const recent: WatchOutcome = { ...total, observing: true, recipients: 4, buyers: 3 }
const rows = [total, supply, drop, model, recent]

test('提醒人数按组独立去重，同一个账号收到两类提醒时不能累加', () => {
  const [all, restored, reduced] = outcomeTotals(rows, false)
  assert.equal(all.rate, 2 / 3)
  assert.equal(all.messages, 6)
  assert.equal(all.recipients, 3)
  assert.equal(restored.rate, 2 / 3)
  assert.equal(reduced.rate, 1 / 3)
  assert.equal(outcomeRate({ ...model, buyers: 0 }), 0)
})

test('没有完整样本或正在观察时不显示转化率，只有新消息时优先显示观察进度', () => {
  assert.equal(initialWindow([recent]), 'observing')
  assert.equal(initialWindow(rows), 'complete')
  assert.equal(initialWindow([]), 'complete')
  assert.equal(outcomeRate(recent), null)
  assert.equal(outcomeRate({ ...model, recipients: 0, buyers: 0 }), null)
  const [all, restored] = outcomeTotals(rows, true)
  assert.equal(all.buyers, 3)
  assert.equal(all.rate, null)
  assert.equal(restored.rate, null)
})

test('联查前按提醒类型、观察进度和完整模型名筛选，忽略汇总行', () => {
  assert.deepEqual(outcomeModels(rows, false, 'watch_price_drop', ' CHAT:V2 '), [model])
  assert.deepEqual(outcomeModels(rows, true, 'watch_price_drop', ''), [])
  assert.deepEqual(outcomeModels(rows, false, 'watch_supply', ''), [])
  assert.deepEqual(outcomeModels(rows, false, 'all', ''), [])
})
