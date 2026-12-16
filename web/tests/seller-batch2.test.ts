// 收入页页签与老地址映射、卖家价格位置结论。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { initialTab, parseTab } from '../src/views/user/Statements/tabs.ts'
import { priceVerdict } from '../src/views/user/SellerOverview/price-position.ts'

test('老页签参数落到结算与转入记录并选好方式', () => {
  assert.deepEqual(parseTab('requests'), { tab: 'payouts', kind: 'requests' })
  assert.deepEqual(parseTab('transfers'), { tab: 'payouts', kind: 'transfers' })
  assert.deepEqual(parseTab('statements'), { tab: 'statements' })
  assert.equal(parseTab('nope'), null)
})

test('没写 tab 时按带的参数落页签', () => {
  assert.deepEqual(initialTab({}), { tab: 'flow', kind: 'transfers' })
  assert.deepEqual(initialTab({ statement: 'st_1' }), { tab: 'statements', kind: 'transfers' })
  assert.deepEqual(initialTab({ invoice: 'sr_1' }), { tab: 'payouts', kind: 'requests' })
  assert.deepEqual(initialTab({ tab: 'transfers', invoice: 'sr_1' }), { tab: 'payouts', kind: 'transfers' })
})

test('同一卖家的多条报价不展示竞争排名', () => {
  const market = { in: 10, out: 40, listing: 'k1', sellerCount: 1 }
  assert.deepEqual(priceVerdict({ in: 10, out: 40, shortCode: 'k1' }, market, { in: 1, out: 1 }), { text: '仅 1 家在售', tone: 'none' })
})

test('价格位置结论', () => {
  const w = { in: 0.3, out: 0.7 }
  assert.equal(priceVerdict({ in: 10, out: 40, shortCode: 'k1' }, { in: 10, out: 40, listing: 'k1' }, w).text, '最低价 ✓')
  assert.equal(priceVerdict({ in: 10, out: 40, shortCode: 'k2' }, { in: 10, out: 40, listing: 'k1' }, w).text, '和最低价持平')
  assert.equal(priceVerdict({ in: 12, out: 48 }, { in: 10, out: 40, listing: 'k1' }, w).text, '比最低贵 20%')
  assert.equal(priceVerdict({ in: 12, out: 48 }, { in: null, out: null }, w).tone, 'none')
  assert.equal(priceVerdict({ in: 12, out: 48 }, null, w).text, '—')
})
