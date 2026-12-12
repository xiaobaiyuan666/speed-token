// 模型类型（/v1/embeddings、/v1/rerank）的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  embedExampleKey,
  embedPriceOut,
  isEmbedLike,
  kindBillingNote,
  kindEndpoints,
  kindLabel,
  kindTagColor,
  normKind,
} from '../src/utils/model-kind.ts'

test('类型名与缺省', () => {
  assert.equal(kindLabel('embedding'), '向量')
  assert.equal(kindLabel('rerank'), '重排')
  assert.equal(kindLabel('chat'), '对话')
  assert.equal(kindLabel(undefined), '对话')
  assert.equal(normKind('vision'), 'chat')
  assert.equal(isEmbedLike('rerank'), true)
  assert.equal(isEmbedLike(null), false)
  assert.equal(kindTagColor('chat'), '')
  assert.notEqual(kindTagColor('embedding'), kindTagColor('rerank'))
})

test('接口与计费说明', () => {
  assert.deepEqual(kindEndpoints('embedding'), ['/v1/embeddings'])
  assert.deepEqual(kindEndpoints('rerank'), ['/v1/rerank'])
  assert.ok(kindEndpoints(undefined).includes('/v1/chat/completions'))
  assert.match(kindBillingNote('embedding'), /输入/)
  assert.equal(kindBillingNote('chat'), '')
})

test('示例键与挂牌输出价', () => {
  assert.equal(embedExampleKey('embedding', 'curl'), 'curl_embeddings')
  assert.equal(embedExampleKey('rerank', 'python'), 'python_rerank')
  assert.equal(embedExampleKey('chat', 'curl'), null)
  assert.equal(embedPriceOut('embedding', 8_000_000), 0)
  assert.equal(embedPriceOut('chat', 8_000_000), 8_000_000)
})

test('只看输入价的校验', async () => {
  const { checkInputOnlyPrice } = await import('../src/utils/model-kind.ts')
  const hint = { cap: { price_in_micros_per_m: 1_000_000 }, floor: { price_in_micros_per_m: 200_000 }, market_min_composite_micros_per_m: 300_000, composite_weights: { in: 3, out: 1 } }
  assert.equal(checkInputOnlyPrice(hint, null).error, '请填写输入价（最多 4 位小数）')
  assert.equal(checkInputOnlyPrice(hint, 0).error, '价格不能为 0')
  assert.match(checkInputOnlyPrice(hint, 1_000_100).error ?? '', /1\.00/)
  assert.deepEqual(checkInputOnlyPrice(hint, 500_000), {})
  assert.equal(checkInputOnlyPrice(hint, 100_000).warn !== undefined, true)
  assert.equal(checkInputOnlyPrice(hint, 300_000).lowest, true) // 综合 225,000 < 300,000
  assert.deepEqual(checkInputOnlyPrice(null, 1), {})
})
