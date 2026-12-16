import assert from 'node:assert/strict'
import test from 'node:test'
import type { DemandMatch } from '../src/api/admin/models'
import { demandRows, demandTotals } from '../src/views/admin/Models/demandMatches.ts'

const fresh: DemandMatch = { model_code: 'vendor/Chat:v2', published: 5, waiting: 2, responded: 2, charged: 1 }
const closed: DemandMatch = { model_code: 'qwen-max', published: 8, waiting: 0, responded: 0, charged: 0 }
const pending: DemandMatch = { model_code: 'qwen-plus', published: 3, waiting: 3, responded: 0, charged: 0 }
const answered: DemandMatch = { model_code: 'gpt-4o', published: 4, waiting: 1, responded: 3, charged: 0 }
const rows = [fresh, closed, pending, answered]

test('按需求汇总已发布、仍待首次回应、已获回应和回应后成交，成交不能再加到已回应', () => {
  const sum = demandTotals(rows)
  assert.deepEqual(sum, { published: 20, waiting: 6, responded: 5, charged: 1 })
  assert.equal(sum.published - sum.waiting - sum.responded, 9)
  assert.deepEqual(demandTotals([]), { published: 0, waiting: 0, responded: 0, charged: 0 })
})

test('筛选后优先列出对应数量最多的模型，并保留包含斜线或冒号的完整模型名', () => {
  assert.deepEqual(demandRows(rows, 'published', ''), [closed, fresh, answered, pending])
  assert.deepEqual(demandRows(rows, 'waiting', ''), [pending, fresh, answered])
  assert.deepEqual(demandRows(rows, 'responded', ''), [answered, fresh])
  assert.deepEqual(demandRows(rows, 'charged', ' /chat:V2 '), [fresh])
  assert.deepEqual(demandRows(rows, 'waiting', 'QWEN'), [pending])
  assert.deepEqual(demandRows(rows, 'charged', 'qwen'), [])
  assert.deepEqual(rows, [fresh, closed, pending, answered])
})
