import { test } from 'node:test'
import assert from 'node:assert/strict'
import { sampleEffect } from '../src/views/admin/sampleReview.ts'

const row = {
  listing_id: 'lst_test', model_code: 'demo', short_code: 'example',
  requests: 10, success: 8, short_count: 3, reciprocal: 2, both: 1,
  volume: 90, reciprocal_tokens: 40,
}

test('同一条短回答与互买重合时只排除一次，成交量仅排除互买', () => {
  assert.deepEqual(sampleEffect(row), { removed: 4, before: '80.00%', after: '66.67%', volume: 50 })
})

test('试算后剩余零样本时不给成功率', () => {
  assert.equal(sampleEffect({ ...row, requests: 4, success: 4 }).after, '—')
})
