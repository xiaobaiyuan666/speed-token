import test from 'node:test'
import assert from 'node:assert/strict'
import type { ModelDelivery } from '../src/api/admin/models'
import { attempts, deliveryRows, deliverySummary, issues, rate, rejectionNote, singleSeller } from '../src/views/admin/Models/delivery.ts'

const blocked: ModelDelivery = {
  model_code: 'blocked', display_name: '仅拦截', delivered: 0, limited: 0, service_errors: 0,
  stream_errors: 0, disconnected: 0, other: 0, blocked: 20, affected_buyers: 0, retried: 0,
  recovered: 0, sellers: 0, unknown_seller: 0,
  no_channel: 0, route_mismatch: 0, admission_limit: 0,
}
const single = { ...blocked, model_code: 'vendor/Chat:v2', display_name: '小样本', blocked: 0, delivered: 1, sellers: 1, limited: 1, affected_buyers: 1 }
const mixed = { ...blocked, model_code: 'qwen-max', display_name: '多家', blocked: 1, delivered: 94, sellers: 2,
  limited: 2, service_errors: 1, stream_errors: 1, disconnected: 1, other: 1, retried: 5, recovered: 4, affected_buyers: 2 }
const unknown = { ...single, model_code: 'qwen-test', delivered: 8, unknown_seller: 1, limited: 0, affected_buyers: 0 }
const rows = [single, blocked, mixed, unknown]

test('按最终调用加权，已恢复的重试不重复计算，平台拦截单列，断开及其他失败保留在分母', () => {
  assert.equal(attempts(blocked), 0)
  assert.equal(attempts(mixed), 100)
  assert.equal(issues(mixed), 4)
  const totals = deliverySummary(rows)
  assert.deepEqual(totals, { calls: 110, delivered: 103, issues: 5, limited: 3, blocked: 21, retried: 5, recovered: 4, served: 3, single: 1 })
  assert.equal(rate(totals.delivered, totals.calls), '93.6%')
  assert.equal(rate(totals.recovered, totals.retried), '80.0%')
})

test('平台拦截按原因联查，通道不可用靠前，转发前限流不归到上游或重复累加', () => {
  const rejected = { ...blocked, no_channel: 8, route_mismatch: 3, admission_limit: 2 }
  const sample = [single, mixed, rejected]
  assert.deepEqual(deliveryRows(sample, 'all', ''), [rejected, mixed, single])
  assert.deepEqual(deliveryRows(sample, 'limited', ''), [mixed, single])
  assert.deepEqual(deliveryRows(sample, 'admission_limit', ''), [rejected])
  assert.equal(rejectionNote(rejected), '（含通道不可用 8、路由条件不符 3、转发前限流 2）')
  assert.equal(rejectionNote(blocked), '')
  assert.equal(deliverySummary(sample).blocked, 21)
  assert.equal(attempts(rejected), 0)
})

test('无样本留空，高低极值不抹掉少数失败或成功', () => {
  assert.equal(rate(0, 0), '—')
  assert.equal(rate(0, 8), '0.0%')
  assert.equal(rate(2, 2), '100.0%')
  assert.equal(rate(9999, 10000), '>99.9%')
  assert.equal(rate(1, 10000), '<0.1%')
})

test('缺失归属、从未成功或已有多家成功均不能断定为单家交付', () => {
  assert.deepEqual(rows.map(singleSeller), [true, false, false, false])
  assert.deepEqual(deliveryRows(rows, 'single', ' chat:V2 '), [single])
  assert.deepEqual(deliveryRows(rows, 'unknown_seller', ''), [unknown])
})

test('按结果筛选并在原始模型码和展示名中搜索，排序不改动原始报告', () => {
  assert.deepEqual(deliveryRows(rows, 'all', ''), [mixed, single, unknown, blocked])
  assert.deepEqual(deliveryRows(rows, 'blocked', ''), [blocked, mixed])
  assert.deepEqual(deliveryRows(rows, 'issues', 'QWEN'), [mixed])
  assert.deepEqual(deliveryRows(rows, 'limited', ''), [mixed, single])
  assert.deepEqual(deliveryRows(rows, 'disconnected', '多家'), [mixed])
  assert.deepEqual(deliveryRows(rows, 'stream_errors', 'vendor'), [])
  assert.deepEqual(deliveryRows(rows, 'retried', ''), [mixed])
  assert.deepEqual(rows, [single, blocked, mixed, unknown])
})
