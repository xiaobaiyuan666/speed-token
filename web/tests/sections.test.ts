// 卖家中心分栏与侧栏高亮。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { SELLER_SECTIONS, sectionOf, sellerMenuOf } from '../src/layouts/sections.ts'

test('原来单独占菜单的页面归到所属菜单', () => {
  const cases: [string, string][] = [
    ['/sell/grade', '/sell/quality'],
    ['/sell/analytics', '/sell/quality'],
    ['/sell/quality', '/sell/quality'],
    ['/sell/cases', '/sell/disputes'],
    ['/sell/disputes', '/sell/disputes'],
    ['/sell/supplier', '/sell/profile'],
    // 平台采购移到「收入与结算」
    ['/sell/purchase-orders', '/sell/statements'],
    ['/sell/purchase-orders/po_123', '/sell/statements'],
    ['/sell/po-deductions/x', '/sell/statements'],
    ['/sell/po-statements', '/sell/statements'],
    // 人工复核申请归「争议与申诉」
    ['/sell/auto-reviews', '/sell/disputes'],
    ['/sell/new', '/sell/listings'],
    ['/sell/assets/ast_1', '/sell/listings'],
    ['/sell/assets/ast_1/edit', '/sell/listings'],
    ['/sell/statements', '/sell/statements'],
  ]
  for (const [path, menu] of cases) assert.equal(sellerMenuOf(path), menu, path)
})

test('不属于分栏的照 meta.menu 或地址', () => {
  assert.equal(sellerMenuOf('/sell'), '/sell')
  assert.equal(sellerMenuOf('/messages', '/sell'), '/sell')
  assert.equal(sellerMenuOf('/sell/listingsx'), '/sell/listingsx') // 前缀不能误配
})

test('当前项：采购详情算「平台采购」，供应商页算第一个匹配', () => {
  assert.equal(sectionOf('/sell/po-statements/1')?.tab.title, '平台采购')
  assert.equal(sectionOf('/sell/grade')?.tab.title, '我的等级')
})

test('/sell/grade?tab=appeals 算「争议与申诉 › 质量申诉」，不带参数仍算「我的等级」', () => {
  assert.equal(sellerMenuOf('/sell/grade', undefined, { tab: 'appeals' }), '/sell/disputes')
  assert.equal(sectionOf('/sell/grade', false, { tab: 'appeals' })?.tab.title, '质量申诉')
  assert.equal(sellerMenuOf('/sell/grade', undefined, { tab: 'grade' }), '/sell/quality')
  assert.equal(sectionOf('/sell/grade', false, {})?.tab.title, '我的等级')
  const titles = SELLER_SECTIONS.find((s) => s.menu === '/sell/disputes')!.tabs.map((t) => t.title)
  assert.deepEqual(titles, ['收到的争议', '认定程序', '质量申诉', '人工复核申请'])
})

test('成交明细沿用原查询参数并高亮成交与结算，验真仍在质量与等级', () => {
  const query = { tab: 'logs', from: '2026-12-01', to: '2026-12-15', listing_id: 'lst_1' }
  assert.equal(sellerMenuOf('/sell/quality', undefined, query), '/sell/statements')
  assert.equal(sectionOf('/sell/quality', false, query)?.tab.title, '成交明细')
  assert.equal(sellerMenuOf('/sell/quality', undefined, { tab: 'verify' }), '/sell/quality')
})

test('卖家资料一栏不再有平台采购', () => {
  const profile = SELLER_SECTIONS.find((s) => s.menu === '/sell/profile')!
  assert.ok(!profile.tabs.some((t) => t.title === '平台采购'))
  assert.equal(sectionOf('/sell/po-statements/1', true)?.section.menu, '/sell/statements')
})

test('分栏里没有重复的地址前缀跨菜单（带参数的项除外）', () => {
  const seen = new Map<string, string>()
  for (const s of SELLER_SECTIONS)
    for (const t of s.tabs.filter((x) => !x.query))
      for (const m of t.match ?? [t.path]) {
        const prev = seen.get(m)
        assert.ok(!prev || prev === s.menu, `${m} 同时属于 ${prev} 和 ${s.menu}`)
        seen.set(m, s.menu)
      }
})

test('平台供应商页：按是否供应商选对当前项', () => {
  assert.equal(sectionOf('/sell/supplier', true)?.tab.title, '供应商资料')
  assert.equal(sectionOf('/sell/supplier', false)?.tab.title, '成为平台供应商')
  assert.equal(sectionOf('/sell/supplier')?.tab.title, '成为平台供应商')
})
