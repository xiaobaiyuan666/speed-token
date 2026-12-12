// 接入面板：只用官方直连与指定中转挂牌的冲突提示。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { pinConflict, pinConflictText } from '../src/views/public/ModelDetail/pinConflict.ts'

test('冲突判断：只在指定中转挂牌且任一处开了只用官方直连时冲突', () => {
  const base = { pinned: true, source: 'relay', keyOfficial: false, accountOfficial: false }
  assert.equal(pinConflict(base), null)
  assert.equal(pinConflict({ ...base, keyOfficial: true }), 'key')
  assert.equal(pinConflict({ ...base, accountOfficial: true }), 'account')
  assert.equal(pinConflict({ ...base, keyOfficial: true, accountOfficial: true }), 'both')
  // 官方直连挂牌、智能路由、还没选挂牌都不冲突
  assert.equal(pinConflict({ ...base, source: 'official', keyOfficial: true, accountOfficial: true }), null)
  assert.equal(pinConflict({ ...base, pinned: false, keyOfficial: true }), null)
  assert.equal(pinConflict({ ...base, source: undefined, keyOfficial: true }), null)
})

test('冲突文案：按来源给对的改法', () => {
  assert.match(pinConflictText('key', '默认 Key'), /API Key「默认 Key」.*关闭该 API Key 的「只用官方直连」/)
  assert.match(pinConflictText('key', null), /当前 API Key/)
  assert.match(pinConflictText('account'), /关闭账号设置中的「只用官方直连」/)
  assert.match(pinConflictText('both', 'k1'), /同时关闭两处设置/)
  for (const c of ['key', 'account', 'both'] as const) assert.match(pinConflictText(c), /改用官方直连挂牌/)
  assert.equal(pinConflictText(null), '')
})
