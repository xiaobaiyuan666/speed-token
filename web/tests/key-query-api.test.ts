// Key 自查接口说明的纯函数。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { beijingDay, keyQueryItems, v1Base } from '../src/utils/keyQueryApi.ts'

test('接入地址规范化到 /v1', () => {
  assert.equal(v1Base('https://api.x.com/v1'), 'https://api.x.com/v1')
  assert.equal(v1Base('https://api.x.com/v1/'), 'https://api.x.com/v1')
  assert.equal(v1Base('https://api.x.com'), 'https://api.x.com/v1')
  assert.equal(v1Base(''), 'https://api.example.com/v1')
})

test('北京时间自然日', () => {
  // UTC 11-17 17:00 = 北京时间 11-18 01:00
  const now = new Date('2026-11-17T17:00:00Z')
  assert.equal(beijingDay(now), '2026-11-18')
  assert.equal(beijingDay(now, -6), '2026-11-12')
})

test('三个接口的示例：路径、日期范围、不拼明文 Key', () => {
  const items = keyQueryItems('https://api.x.com/v1', new Date('2026-11-17T17:00:00Z'))
  assert.deepEqual(items.map((i) => i.path), ['/v1/credits', '/v1/usage', '/v1/generation'])
  assert.equal(items[0].curl, 'curl https://api.x.com/v1/credits -H "Authorization: Bearer $SPEEDTOKEN_API_KEY"')
  assert.match(items[1].curl, /usage\?start=2026-11-12&end=2026-11-18/)
  assert.match(items[2].curl, /generation\?id=/)
  for (const i of items) assert.doesNotMatch(i.curl, /sk-st-/)
})
