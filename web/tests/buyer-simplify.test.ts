// 工作台切换显示条件、详情页价格区间来源。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { inSellPath, neverSold, showWorkbenchSwitch } from '../src/stores/workbench.ts'
import { pickShownRange } from '../src/views/public/ModelDetail/priceRange.ts'

test('从没开通过卖出：can_sell=false 且 sell_status=none（不分大小写）', () => {
  assert.equal(neverSold({ can_sell: false, sell_status: 'none' } as any), true)
  assert.equal(neverSold({ can_sell: false, sell_status: 'NONE' } as any), true)
  assert.equal(neverSold({ can_sell: true, sell_status: 'none' } as any), false)
  assert.equal(neverSold({ can_sell: false, sell_status: 'frozen' } as any), false)
  // 没返回 sell_status 时按开通过处理，宁可多显示切换
  assert.equal(neverSold({ can_sell: false } as any), false)
  assert.equal(neverSold(null), false)
})

test('卖家中心路径', () => {
  assert.equal(inSellPath('/sell'), true)
  assert.equal(inSellPath('/sell/new'), true)
  assert.equal(inSellPath('/seller'), false)
  assert.equal(inSellPath('/hall'), false)
})

test('工作台切换：只买用户在买家端隐藏，在卖家中心照旧显示', () => {
  const buyer = { can_sell: false, sell_status: 'none' } as any
  const seller = { can_sell: true, sell_status: 'active' } as any
  assert.equal(showWorkbenchSwitch(buyer, '/hall'), false)
  assert.equal(showWorkbenchSwitch(buyer, '/sell'), true)
  assert.equal(showWorkbenchSwitch(seller, '/hall'), true)
})

test('价格区间：登录且面板已读到用面板的，否则用报价接口的', () => {
  const guest = { in_min: 1 } as any
  const panel = { in_min: 2 } as any
  assert.deepEqual(pickShownRange(false, { loaded: true, range: panel }, guest), { range: guest, personal: false })
  assert.deepEqual(pickShownRange(true, { loaded: false, range: null }, guest), { range: guest, personal: false })
  assert.deepEqual(pickShownRange(true, { loaded: true, range: panel }, guest), { range: panel, personal: true })
  // 按个人设置没有可用挂牌：保持 null，由页面提示「改设置」
  assert.deepEqual(pickShownRange(true, { loaded: true, range: null }, guest), { range: null, personal: true })
})

test('价格卡区间为空：只有本人挂牌先说清楚，其余按原因给去处', async () => {
  const { emptyRangeHint } = await import('../src/views/public/ModelDetail/priceRange.ts')
  assert.deepEqual(emptyRangeHint(true, 'account_official'), { text: '除你自己的挂牌外暂无可用挂牌（不能调用自己的挂牌）', to: null, link: '' })
  assert.equal(emptyRangeHint(false, 'key_official').to, '/buy/keys')
  assert.equal(emptyRangeHint(false, 'account_official').to, '/buy/routing')
  assert.equal(emptyRangeHint(false, 'overhead').to, '/buy/routing?adv=1')
  assert.equal(emptyRangeHint(false, undefined).text, '按当前设置暂无可用挂牌')
})
