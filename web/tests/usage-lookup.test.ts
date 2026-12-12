// 用量明细按请求 ID 搜不到时的提示：说清是哪一项筛选挡住，不一律写「不在当前时间范围里」。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { lookupMismatch, lookupMismatchText, type LookupFilters } from '../src/views/user/Usage/lookup-mismatch.ts'

const base: LookupFilters = { from: '2026-11-16', to: '2026-11-16', key: '', listing: '', model: '', status: '', billing: '' }
const failed = { day: '2026-11-16', api_key_id: 'k1', listing_id: 'l1', model_code: 'gpt-4o', success: false, billing_state: 'failed' }

test('时间在范围内、被「状态=成功」挡住：指出状态，不说时间', () => {
  const m = lookupMismatch(failed, { ...base, status: 'success' })
  assert.deepEqual(m, ['状态（该请求为「失败」）'])
  assert.doesNotMatch(lookupMismatchText(failed, { ...base, status: 'success' }), /时间/)
})

test('时间范围外才写时间范围；Key、模型、卖家、计费状态逐项比', () => {
  assert.deepEqual(lookupMismatch(failed, { ...base, from: '2026-11-15', to: '2026-11-15' }), ['时间范围'])
  assert.deepEqual(lookupMismatch(failed, { ...base, key: 'k2', model: 'qwen-max', listing: 'l2', billing: 'charged' }), ['API Key', '模型', '卖家', '计费状态'])
  assert.deepEqual(lookupMismatch(failed, { ...base, key: 'k1', model: 'gpt-4o', listing: 'l1', billing: 'failed' }), [])
})

test('「失败」包含被拦截；「被拦截」不含普通失败', () => {
  const blocked = { ...failed, billing_state: 'blocked' }
  assert.deepEqual(lookupMismatch(blocked, { ...base, status: 'failed' }), [])
  assert.deepEqual(lookupMismatch(failed, { ...base, status: 'blocked' }), ['状态（该请求为「失败」）'])
})

test('找不出是哪一项时写「不符合当前筛选条件」', () => {
  assert.match(lookupMismatchText(failed, base), /不符合当前筛选条件/)
})

test('平台 ID 模式下搜到的是追踪号：提示切换搜索模式，不怪筛选（审查修正）', async () => {
  const { clientIdHintText } = await import('../src/views/user/Usage/lookup-mismatch.ts')
  const t = clientIdHintText(failed, base)
  assert.match(t, /自定义请求 ID/)
  assert.doesNotMatch(t, /过滤掉|清空筛选/)
  assert.match(clientIdHintText(failed, { ...base, model: 'other' }), /模型/)
})
