import test from 'node:test'
import assert from 'node:assert/strict'
import { movePick, pickDraft } from '../src/views/user/SellerStore/picks.ts'

const listing = {
  model_code: 'deepseek-chat', short_code: 'east01', kind: 'chat' as const,
  price_in_micros_per_m: 1_800_000, price_out_micros_per_m: 7_200_000, eligible: true,
}
const store = {
  seller_ref: 'sl_abcdef123456', frozen: false, visible: true, short_codes: ['east02', 'east01'],
  items: [listing, { ...listing, short_code: 'east02' }, { ...listing, short_code: 'north1', model_code: 'Qwen' },
    { ...listing, short_code: 'west01', eligible: false }, { ...listing, short_code: 'west02' }],
}

test('店铺维护按卖家的顺序展示，移动不改动原始顺序，越界无效', () => {
  const original = store.short_codes
  assert.equal(movePick(original, 0, -1), original)
  assert.equal(movePick(original, 1, 1), original)
  assert.equal(pickDraft(store, original).changed, false)
  const reversed = movePick(original, 1, -1)
  assert.deepEqual(original, ['east02', 'east01'])
  const draft = pickDraft(store, reversed)
  assert.deepEqual(draft.picks.map(p => p.row?.short_code), ['east01', 'east02'])
  assert.equal(draft.canSave, true)
  assert.equal(pickDraft(store, movePick(reversed, 0, 1)).canSave, false)
})

test('可推荐挂牌排除已选与无效条目，可搜模型和短码', () => {
  const find = (keyword: string) => pickDraft(store, store.short_codes, keyword).matches.map(row => row.short_code)
  assert.deepEqual(find(''), ['north1', 'west02'])
  assert.deepEqual(find(' QWEN '), ['north1'])
  assert.deepEqual(find('@West'), ['west02'])
  assert.deepEqual(find('east'), [])
})

test('失效记录可清理，禁止重复、超量、未找到或冻结卖家提交', () => {
  const invalid = { ...store, short_codes: ['west01'] }
  assert.equal(pickDraft(invalid, invalid.short_codes).invalid, true)
  assert.equal(pickDraft(invalid, []).canSave, true)
  assert.equal(pickDraft({ ...invalid, frozen: true }, []).canSave, false)
  for (const codes of [['east01', 'east01'], ['north1', 'west01'], ['absent'], [...store.short_codes, 'north1', 'west02']]) {
    assert.equal(pickDraft(store, codes).canSave, false)
  }
  assert.equal(pickDraft(store, [...store.short_codes, 'north1']).canSave, true)
})
