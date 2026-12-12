// 「X 折」口径与实时价格页。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  compositeOf,
  discountFromComposite,
  discountFromSavePpm,
  discountTenths,
  discountText,
  rowDiscount,
} from '../src/utils/discount.ts'
import { accessTarget, fillHourly, statLabels } from '../src/views/public/Pricing/pricing.ts'

test('综合单价与后端同口径（3:1 加权，四舍五入）', () => {
  assert.equal(compositeOf(18_000_000, 72_000_000), 31_500_000)
  assert.equal(compositeOf(1, 2), 1) // (3 + 2) ÷ 4 = 1.25 → 四舍五入 1
  assert.equal(compositeOf(1, 3, { in: 1, out: 1 }), 2)
  assert.equal(compositeOf(1, 1, { in: 0, out: 0 }), 0)
})

test('折扣：向上取整到 0.1 折，不低于官方价、没有参考价不显示', () => {
  assert.equal(discountFromComposite(100, 32), 32)
  assert.equal(discountFromComposite(10_000, 3201), 33) // 3.201 → 3.3 折，不夸大优惠
  assert.equal(discountFromComposite(1000, 995), null) // 9.95 → 10 折，不显示
  assert.equal(discountFromComposite(100, 100), null)
  assert.equal(discountFromComposite(100, 120), null)
  assert.equal(discountFromComposite(100, 0), 1) // 最低 0.1 折
  assert.equal(discountFromComposite(0, 10), null)
  assert.equal(discountFromComposite(100, Number.NaN), null)
  // 与后端用例一致：15 / 75 对比 18 / 72 → 30 ÷ 31.5 = 9.52 → 9.6 折
  assert.equal(discountTenths(18_000_000, 72_000_000, 15_000_000, 75_000_000), 96)
  assert.equal(discountTenths(0, 72_000_000, 1, 1), null)
  assert.equal(discountTenths(2_000_000, 8_000_000, 600_000, 2_400_000), 30)
  assert.equal(discountTenths(2_000_000, 8_000_000, null, 2_400_000), null)
})

test('旧缓存回退：save_vs_ref_ppm 换算成折扣（只会偏高）', () => {
  assert.equal(discountFromSavePpm(680_000), 32) // 省 68% → 3.2 折
  assert.equal(discountFromSavePpm(476_190), 53) // 省 47.619% → 5.2381 → 5.3 折
  assert.equal(discountFromSavePpm(null), null)
  assert.equal(discountFromSavePpm(0), null)
  assert.equal(rowDiscount({ discount_tenths: 41, save_vs_ref_ppm: 999_999 }), 41) // 后端字段优先
  assert.equal(rowDiscount({ discount_tenths: null, save_vs_ref_ppm: 680_000 }), null) // 后端明确为 null 不回退
  assert.equal(rowDiscount({ save_vs_ref_ppm: 680_000 }), 32)
  assert.equal(rowDiscount({ discount_tenths: 100 }), null)
  assert.equal(rowDiscount(null), null)
})

test('折扣文字：「3.2 折」「3 折」，不合法为空串', () => {
  assert.equal(discountText(32), '3.2 折')
  assert.equal(discountText(30), '3 折')
  assert.equal(discountText(1), '0.1 折')
  assert.equal(discountText(99), '9.9 折')
  assert.equal(discountText(100), '')
  assert.equal(discountText(0), '')
  assert.equal(discountText(null), '')
  assert.equal(discountText(undefined), '')
})

test('走势补齐空小时：接口只给有数据的小时', () => {
  const from = '2026-11-22T00:00:00Z'
  const to = '2026-11-22T03:00:00Z'
  const s = fillHourly(
    [
      { hour: '2026-11-22T01:00:00Z', min_composite: 32, ref_composite: 100, discount_tenths: 32 },
      { hour: '2026-11-22T03:00:00Z', min_composite: 120, ref_composite: 100, discount_tenths: null },
    ],
    from,
    to,
  )
  assert.equal(s.length, 4)
  assert.deepEqual(
    s.map((x) => [x.value, x.has]),
    [
      [null, false],
      [3.2, true],
      [null, false],
      [null, true], // 有记录但不低于官方价
    ],
  )
  assert.deepEqual(fillHourly([], to, from), [])
  assert.equal(fillHourly([], '2026-11-15T00:00:00Z', '2026-11-22T00:00:00Z').length, 169)
})

test('快速接入：登录进模型详情打开接入面板，游客先注册再回来', () => {
  assert.deepEqual(accessTarget(true, 'deepseek-chat'), { path: '/hall/deepseek-chat', query: { buy: '1' } })
  assert.deepEqual(accessTarget(false, 'a/b'), { path: '/register', query: { redirect: '/hall/a%2Fb?buy=1' } })
  assert.deepEqual(statLabels('48h'), { current: '当前折扣', avg: '48 小时平均', min: '48 小时最低' })
  assert.equal(statLabels('7d').min, '7 天最低')
})

test('页面不再显示「省 N%」，统一「X 折」；顶栏有「实时价格」', () => {
  for (const f of ['../src/views/public/Hall.vue', '../src/views/public/ModelDetail.vue', '../src/views/public/ModelDetail/QuotesTable.vue', '../src/views/public/Compare.vue']) {
    const src = readFileSync(new URL(f, import.meta.url), 'utf8')
    assert.ok(!/saveVsRefText|省 \$\{/.test(src), `${f} 仍有「省 N%」`)
    assert.ok(src.includes('discountText'), `${f} 没有用 discountText`)
  }
  const hall = readFileSync(new URL('../src/views/public/Hall.vue', import.meta.url), 'utf8')
  const market = hall.slice(hall.indexOf('key="market"'))
  assert.ok(market.includes('<span>缓存价</span>') && market.includes('<span>输出速度</span>'), '市场视图缺缓存价 / 输出速度列')
  for (const f of ['../src/layouts/ConsoleTopbar.vue', '../src/layouts/AuthLayout.vue', '../src/layouts/UserLayout.vue']) {
    assert.ok(readFileSync(new URL(f, import.meta.url), 'utf8').includes('>实时价格</router-link>'), `${f} 缺「实时价格」`)
  }
  const page = readFileSync(new URL('../src/views/public/Pricing.vue', import.meta.url), 'utf8')
  // 挂牌不叫「渠道」
  assert.ok(page.includes('价格随挂牌报价实时变化，按调用时命中挂牌的价格计费。') && !page.includes('渠道'))
  // 按钮统一叫「接入」
  assert.ok(page.includes('>接入</a-button>') && !page.includes('快速接入</a-button>') && page.includes('折扣走势'))
})
