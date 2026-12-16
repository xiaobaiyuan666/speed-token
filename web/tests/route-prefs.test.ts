import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  addSellerRef,
  advancedSummary,
  cacheSavedMicros,
  capInputToMicros,
  capText,
  checkFallbackModels,
  emptyPrefs,
  fallbackChainText,
  microsToCapInput,
  prefSource,
  prefsPatch,
  prefsSummary,
  sortLabel,
  routeMode,
  ratioToDiscount,
  discountToRatio,
  discountText,
  discountsToCaps,
  vendorCapsSummary,
  vendorRows,
  prefsSet,
  ROUTE_MODES,
  ADVANCED_SORTS,
} from '../src/utils/routePrefs.ts'

test('单价上限输入：元 → 微元、空串不限、非法', () => {
  assert.equal(capInputToMicros(''), 0)
  assert.equal(capInputToMicros('2'), 2_000_000)
  assert.equal(capInputToMicros('0.5'), 500_000)
  assert.equal(capInputToMicros('1.2345'), 1_234_500)
  assert.equal(capInputToMicros('1,000'), 1_000_000_000)
  assert.equal(capInputToMicros('1.23456'), null)
  assert.equal(capInputToMicros('-1'), null)
  assert.equal(capInputToMicros('abc'), null)
  assert.equal(microsToCapInput(1_234_500), '1.2345')
  assert.equal(microsToCapInput(2_000_000), '2')
  assert.equal(microsToCapInput(0), '')
  assert.equal(microsToCapInput(null), '')
  assert.equal(capText(2_000_000, 0), '输入 ≤ ¥2')
  assert.equal(capText(0, 8_500_000), '输出 ≤ ¥8.5')
  assert.equal(capText(null, null), '')
})

test('偏好摘要与排序文案', () => {
  assert.equal(prefsSummary(emptyPrefs()), '')
  assert.equal(prefsSummary({ ...emptyPrefs(), sort: 'balanced' }), '')
  const p = { ...emptyPrefs(), exclude_sellers: [{ ref: 'aaaaaa', display_name: 'A' }], sort: 'price' as const, no_retention: true, max_price_in_micros_per_m: 1_000_000 }
  assert.equal(prefsSummary(p), '排除 1 个卖家 · 单价上限 输入 ≤ ¥1 · 低价优先 · 只用不留存')
  assert.equal(sortLabel(null), '智能均衡')
  assert.equal(sortLabel('stable'), '稳定优先')
  assert.equal(sortLabel('ttft'), '首 Token 延迟优先')
})

test('Key 级每项来源：Key 设了 / 沿用账号级 / 默认', () => {
  const key = { ...emptyPrefs(), sort: 'price' as const, no_training: false }
  const acct = { ...emptyPrefs(), sort: 'ttft' as const, no_retention: true }
  assert.equal(prefSource(key, acct, 'sort'), 'key')
  assert.equal(prefSource(key, acct, 'no_training'), 'key') // false 也算设了
  assert.equal(prefSource(key, acct, 'no_retention'), 'account')
  assert.equal(prefSource(key, acct, 'exclude_sellers'), 'default')
})

test('部分更新请求体只带改了的项，null 表示清除', () => {
  const base = { ...emptyPrefs(), sort: 'price' as const, exclude_sellers: [{ ref: 'aaaaaa', display_name: 'A' }] }
  assert.equal(prefsPatch(base, structuredClone(base)), null)
  const next = { ...structuredClone(base), sort: null, no_training: true }
  assert.deepEqual(prefsPatch(base, next), { sort: null, no_training: true })
  const more = { ...structuredClone(base), exclude_sellers: [{ ref: 'aaaaaa', display_name: 'A' }, { ref: 'bbbbbb', display_name: 'B' }] }
  assert.deepEqual(prefsPatch(base, more), { exclude_sellers: ['aaaaaa', 'bbbbbb'] })
  const caps = { ...structuredClone(base), model_caps: [{ model_code: 'm', in_micros_per_m: 1, out_micros_per_m: 0 }] }
  assert.deepEqual(prefsPatch(base, caps), { model_caps: [{ model_code: 'm', in_micros_per_m: 1, out_micros_per_m: 0 }] })
})

test('排除卖家：去重与上限', () => {
  let r = addSellerRef(null, { ref: 'aaaaaa', display_name: 'A' })
  assert.equal(r.list.length, 1)
  r = addSellerRef(r.list, { ref: 'aaaaaa', display_name: 'A' })
  assert.equal(r.list.length, 1)
  const many = Array.from({ length: 50 }, (_, i) => ({ ref: `r${i}`, display_name: '' }))
  assert.match(addSellerRef(many, { ref: 'x', display_name: '' }).error, /最多 50/)
})

test('跨模型回退链预检与展示', () => {
  assert.equal(checkFallbackModels('a', ['b', 'c']), '')
  assert.match(checkFallbackModels('a', ['b', 'c', 'd']), /最多/)
  assert.match(checkFallbackModels('a', ['a']), /自己/)
  assert.match(checkFallbackModels('a', ['b', 'b']), /重复/)
  assert.equal(fallbackChainText('a', ['b', 'c']), 'a → b → c')
  assert.equal(fallbackChainText('a', undefined), 'a')
})

test('缓存节省：缓存读 token × (输入价 − 缓存读价)', () => {
  const items = [
    { item: 'input', tokens: 1000, unit_price_micros_per_m: 2_000_000 },
    { item: 'output', tokens: 10, unit_price_micros_per_m: 8_000_000 },
    { item: 'cache_read', tokens: 500_000, unit_price_micros_per_m: 200_000 },
  ]
  assert.equal(cacheSavedMicros(items), 900_000) // 0.5M × 1.8 元
  assert.equal(cacheSavedMicros(items.slice(0, 2)), 0)
  assert.equal(cacheSavedMicros([{ item: 'input', tokens: 1, unit_price_micros_per_m: 1 }, { item: 'cache_read', tokens: 9, unit_price_micros_per_m: 5 }]), 0)
  assert.equal(cacheSavedMicros(null), 0)
  assert.equal(cacheSavedMicros([{ item: 'input', tokens: 0, unit_price_micros_per_m: 3 }, { item: 'cache_read', tokens: 1, unit_price_micros_per_m: 1 }]), 0)
})

test('路由方式卡片：三张卡片与高级排序', () => {
  assert.deepEqual(ROUTE_MODES.map((m) => m.value), ['balanced', 'price', 'stable'])
  assert.deepEqual(ADVANCED_SORTS.map((m) => m.value), ['ttft', 'throughput'])
  assert.equal(routeMode(null), 'balanced')
  assert.equal(routeMode('stable'), 'stable')
  assert.equal(routeMode('ttft'), null) // 高级设置中的排序：不高亮卡片
  assert.equal(routeMode('throughput'), null)
})

test('折扣上限：比例与折数换算、摘要、厂商行', () => {
  assert.equal(ratioToDiscount(500_000), 5)
  assert.equal(ratioToDiscount(650_000), 6.5)
  assert.equal(ratioToDiscount(null), 10)
  assert.equal(ratioToDiscount(1_000_000), 10)
  assert.equal(discountToRatio(5), 500_000)
  assert.equal(discountToRatio(6.3), 650_000) // 按 0.5 折取整
  assert.equal(discountToRatio(0), 100_000) // 不低于 1 折
  assert.equal(discountToRatio(12), 1_000_000)
  assert.equal(discountText(300_000), '最高 3 折')
  assert.equal(discountText(undefined), '不限')
  assert.deepEqual(discountsToCaps({ DeepSeek: 5, 智谱: 10, 阿里云: 2.5 }), { DeepSeek: 500_000, 阿里云: 250_000 })
  assert.equal(vendorCapsSummary({ 智谱: 300_000, DeepSeek: 500_000 }), 'DeepSeek 最高 5 折 · 智谱 最高 3 折')
  assert.equal(vendorCapsSummary({}), '')
  assert.equal(vendorCapsSummary(null), '')
  const rows = vendorRows([{ vendor: 'DeepSeek', models: 2, ref_models: 2 }], { DeepSeek: 500_000, 旧厂商: 300_000 })
  assert.deepEqual(rows.map((r) => r.vendor), ['DeepSeek', '旧厂商'])
  assert.equal(rows[1].models, 0)
  const p = { ...emptyPrefs(), vendor_caps: { DeepSeek: 500_000 } }
  assert.equal(prefsSummary(p), '折扣上限 DeepSeek 最高 5 折')
})

test('部分更新带折扣上限；Key 级是否单独设置', () => {
  const base = { ...emptyPrefs(), vendor_caps: { a: 500_000, b: 300_000 } }
  assert.equal(prefsPatch(base, { ...emptyPrefs(), vendor_caps: { b: 300_000, a: 500_000 } }), null) // 顺序不同不算改动
  assert.deepEqual(prefsPatch(base, { ...emptyPrefs(), vendor_caps: {} }), { vendor_caps: {} })
  assert.deepEqual(prefsPatch(base, emptyPrefs()), { vendor_caps: null })
  assert.equal(prefsSet(emptyPrefs()), false)
  assert.equal(prefsSet({ ...emptyPrefs(), no_training: false }), true)
  assert.equal(prefsSet(null), false)
})

test('卖家放行名单区分未设、启用但为空、单独设置和恢复继承', () => {
  const base = emptyPrefs()
  const closed = { ...base, allow_sellers: [] }
  const account = { ...base, allow_sellers: [{ ref: 'aaaaaa', display_name: 'A' }] }
  assert.equal(prefsPatch(base, emptyPrefs()), null)
  assert.equal(prefSource(base, account, 'allow_sellers'), 'account')
  assert.equal(prefSource(closed, account, 'allow_sellers'), 'key')
  assert.deepEqual(prefsPatch(base, closed), { allow_sellers: [] })
  assert.deepEqual(prefsPatch(closed, account), { allow_sellers: ['aaaaaa'] })
  assert.deepEqual(prefsPatch(account, base), { allow_sellers: null })
  assert.equal(prefsSummary(account), '只选 1 个卖家')
  assert.equal(advancedSummary({ prefs: closed }), '放行名单为空')
  assert.equal(prefsPatch(account, structuredClone(account)), null)
})
