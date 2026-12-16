import { test } from 'node:test'
import assert from 'node:assert/strict'
import { focusOpportunity, opportunityTarget } from '../src/views/user/SellerOverview/opportunities.ts'

const offer = { model_code: 'fir', asset_id: 'a1', asset_name: '杉', sellers: 0, charged: false, watched: true, action: 'add' } as const

test('市场机会分别进入新增、修改、恢复、复验，冻结时不给操作入口', () => {
  assert.deepEqual(opportunityTarget(offer, false), {
    path: '/sell/assets/a1/edit',
    query: { step: '2', source: 'opportunity', model: 'fir', listing_id: undefined },
  })
  const draft = { ...offer, listing_id: 'l1', action: 'draft' } as const
  assert.equal(opportunityTarget(draft, false)?.query.listing_id, 'l1')
  assert.equal(opportunityTarget({ ...draft, action: 'resume' }, false)?.path, '/sell/assets/a1')
  assert.equal(opportunityTarget({ ...draft, action: 'reverify' }, false)?.query.action, 'quality')
  assert.equal(opportunityTarget({ ...offer, action: 'relist' }, false), null)
  assert.equal(opportunityTarget({ ...draft, action: 'add' }, false), null)
  assert.equal(opportunityTarget(offer, true), null)
  assert.equal(opportunityTarget(draft, true), null)
})

test('新增模型只勾选检测结果，已有草稿必须精确匹配模型和挂牌', () => {
  const rows = [
    { model_code: 'oak', upstream_model: 'oak-up', listingId: 'l1', checked: true },
    { model_code: 'fir', upstream_model: 'fir-up', checked: false },
    { model_code: 'fir', upstream_model: 'fir-up2', checked: false },
    { model_code: 'ash', upstream_model: 'ash-up', listingId: 'l2', checked: true, locked: true },
  ]
  const checked = () => rows.filter(r => r.checked).map(r => r.upstream_model)
  assert.equal(focusOpportunity(rows, 'fir'), true)
  assert.deepEqual(checked(), ['fir-up'])
  assert.equal(rows[0].upstream_model, 'fir-up')
  assert.equal(focusOpportunity(rows, 'oak', 'l1'), true)
  assert.deepEqual(checked(), ['oak-up'])
  for (const [code, id] of [['oak'], ['oak', 'l2'], ['ash', 'l2'], ['fir', 'l1'], ['pine']]) {
    assert.equal(focusOpportunity(rows, code, id), false)
    assert.deepEqual(checked(), [])
    assert.equal(rows.length, 4)
  }
})
