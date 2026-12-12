// 用量明细的买家追踪号与用量标签。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { UNTAGGED, hasTagged, idQuery, tagLabel, tagOptions, tagQuery } from '../src/views/user/Usage/tags.ts'

test('标签筛选值 → 接口参数', () => {
  assert.deepEqual(tagQuery(''), {})
  assert.deepEqual(tagQuery(undefined), {})
  assert.deepEqual(tagQuery('  团队A '), { tag: '团队A' })
  assert.deepEqual(tagQuery('   '), {})
  assert.deepEqual(tagQuery(UNTAGGED), { untagged: true })
})

test('请求 ID 搜索：平台请求 ID 前缀、追踪号精确，参数名不同', () => {
  assert.deepEqual(idQuery('platform', ' req_abc '), { request_id: 'req_abc' })
  assert.deepEqual(idQuery('client', 'my-trace-1'), { client_request_id: 'my-trace-1' })
  assert.deepEqual(idQuery('client', '  '), {})
})

test('按标签聚合的行名与是否展示', () => {
  assert.equal(tagLabel({ tag: '' }), '未打标签')
  assert.equal(tagLabel({ tag: 'team-b' }), 'team-b')
  assert.equal(tagLabel({ other: true }, 12), '其他 12 个标签')
  assert.equal(hasTagged([{ tag: '', req_n: 5 }]), false)
  assert.equal(hasTagged([{ tag: '', req_n: 5 }, { tag: 'a', req_n: 1 }]), true)
  assert.equal(hasTagged([{ tag: 'a', req_n: 0 }]), false)
})

test('标签下拉：去掉未打标签与 other 行、去重，末尾加「未打标签」', () => {
  const o = tagOptions([{ tag: 'a' }, { tag: '' }, { other: true }, { tag: 'a' }, { tag: 'b' }])
  assert.deepEqual(o.map((x) => x.value), ['a', 'b', UNTAGGED])
  assert.equal(o[2].label, '未打标签')
})
