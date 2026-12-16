// 用量明细列设置默认值与老设置迁移、路由偏好「高级」折叠。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { COL_KEY, OLD_COL_KEY, readHiddenCols } from '../src/views/user/Usage/columns.ts'
import { advancedSummary, shouldOpenAdvanced } from '../src/utils/routePrefs.ts'

const store = (m: Record<string, string>) => (k: string) => (k in m ? m[k] : null)

test('用量明细列设置：新用户默认收起挂牌短码，卖家列照常显示', () => {
  const h = readHiddenCols(store({}))
  assert.deepEqual(h, ['listing'])
  assert.equal(h.includes('seller'), false)
})

test('老用户第一次进来：保留原来隐藏的列，再按新默认收起挂牌短码', () => {
  assert.deepEqual(readHiddenCols(store({ [OLD_COL_KEY]: '["cache","key"]' })).sort(), ['cache', 'key', 'listing'])
  // 旧值坏了按默认
  assert.deepEqual(readHiddenCols(store({ [OLD_COL_KEY]: 'not json' })), ['listing'])
})

test('新存储键有值时完全按它（用户自己打开过挂牌短码的就显示）', () => {
  assert.deepEqual(readHiddenCols(store({ [COL_KEY]: '[]', [OLD_COL_KEY]: '["cache"]' })), [])
  assert.deepEqual(readHiddenCols(store({ [COL_KEY]: '["billing", 3]' })), ['billing'])
})

test('读本地存储抛错（隐私模式等）按默认', () => {
  assert.deepEqual(
    readHiddenCols(() => {
      throw new Error('denied')
    }),
    ['listing'],
  )
})

test('路由配置「高级设置」：默认收起（?adv=1 展开），收起时一行摘要列出非默认项', () => {
  assert.equal(shouldOpenAdvanced({ self_only: false, allow_overhead: false }, undefined), false)
  assert.equal(shouldOpenAdvanced(null, undefined), false)
  assert.equal(shouldOpenAdvanced({ self_only: true }, undefined), false)
  assert.equal(shouldOpenAdvanced(null, '1'), true)
  assert.equal(shouldOpenAdvanced(null, ['1']), true)
  assert.equal(advancedSummary({}), '')
  assert.equal(advancedSummary({ self_only: true, allow_overhead: true }), '只用自营 · 允许附加提示词')
  const prefs = {
    allow_sellers: null,
    exclude_sellers: [{ ref: 'aaaaaa', display_name: 'A' }],
    max_price_in_micros_per_m: 2_000_000,
    max_price_out_micros_per_m: null,
    model_caps: null,
    sort: 'ttft' as const,
    no_retention: true,
    no_training: null,
    vendor_caps: { DeepSeek: 500_000 },
  }
  assert.equal(
    advancedSummary({ route_source: 'official_only', prefs }),
    '只用官方直连 · 排除 1 个卖家 · 单价上限 输入 ≤ ¥2 · 排序：首 Token 延迟优先 · 只用不留存',
  )
  // 路由方式卡片与折扣上限不算高级项
  assert.equal(advancedSummary({ prefs: { ...prefs, exclude_sellers: null, max_price_in_micros_per_m: null, sort: 'stable', no_retention: null } }), '')
})
