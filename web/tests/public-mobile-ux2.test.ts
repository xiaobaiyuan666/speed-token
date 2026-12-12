import { test } from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'
import { clearMarkCookie, CSRF_COOKIE, hasSessionMarkIn } from '../src/utils/session-mark.ts'

const read = (p: string) => readFileSync(new URL(`../${p}`, import.meta.url), 'utf8')
const hall = read('src/views/public/Hall.vue')

test('手机下两种视图都用两行紧凑卡片（模型名 + 折扣；输入 / 输出价 + 接入 / 买入）', () => {
  assert.match(hall, /const isMobile = useIsMobile\(\)/)
  const at = hall.indexOf('v-else-if="ticker && isMobile"')
  assert.ok(at > 0 && at < hall.indexOf('key="simple"') && at < hall.indexOf('key="market"'), '手机分支要排在两个表格之前')
  const blk = hall.slice(at, hall.indexOf('<!-- 简洁视图 -->', at))
  assert.match(blk, /class="hall__mcard-top"[\s\S]*r\.model_code[\s\S]*discountText\(rowDiscount\(r\)\)/)
  assert.match(blk, /class="hall__mcard-bottom"[\s\S]*min_price_in_micros_per_m[\s\S]*min_price_out_micros_per_m[\s\S]*>接入<\/a-button>/)
  assert.match(blk, /@click="goModel\(r\)"/)
})

test('市场动态 0 值段不显示；统计卡 0 值或无数据不显示', () => {
  assert.match(hall, /<template v-if="dropsToday > 0">/)
  assert.match(hall, /<template v-if="summary\?\.model_count">/)
  assert.match(hall, /if \(\(s\.volume_24h_tokens \?\? 0\) > 0\) cards\.push/)
  assert.match(hall, /if \(s\.listing_count > 0\) cards\.push/)
  assert.match(hall, /if \(s\.success_rate_24h_ppm != null\) cards\.push/)
  assert.match(hall, /repeat\(var\(--n, 4\), minmax\(0, 1fr\)\)/)
})

test('服务状态页手机下两行卡片，不再有 820px 最小宽度横滑', () => {
  const s = read('src/views/public/Status.vue')
  const m = s.slice(s.indexOf('@media (max-width: 767px)'))
  assert.match(m, /min-width: 0;/)
  assert.match(m, /grid-template-areas: 'main main main side' 'm1 m2 m3 m4'/)
  assert.match(m, /\.status__row--head \{ display: none; \}/)
  assert.match(m, /content: attr\(data-label\)/)
  assert.equal((s.match(/data-label="24 小时可用率"/g) ?? []).length, 2)
})

test('模型说明的 /v1/responses 只留一句并链接文档；快速开始页仍用共用说明', () => {
  const s = read('src/views/public/ModelDetail/ModelInfoTab.vue')
  assert.ok(!s.includes('{{ RESPONSES_NOTE }}') && !s.includes('import { RESPONSES_NOTE }') && !s.includes('X-ST-Protocol-Converted'))
  assert.match(s, /<router-link to="\/docs\/responses"/)
  assert.match(read('src/views/user/Start.vue'), /\{\{ RESPONSES_NOTE \}\}/)
})

test('登录 / 注册页左栏不写多卖家比价、境内外主流模型', () => {
  const s = read('src/layouts/AuthLayout.vue')
  assert.ok(!s.includes('多卖家实时比价') && !s.includes('境内外主流模型'))
  // 定位是交易平台，不写「平台自营」；改写当前能兑现的平台机制
  assert.ok(!s.includes('平台自营，上游'))
  assert.match(s, /挂牌通过平台验真后才上架/)
})

test('index.html 有 description、og 标签、favicon；public 下有 favicon.svg 与 robots.txt', () => {
  const h = read('index.html')
  assert.match(h, /<meta name="description" content="[^"]+"/)
  assert.match(h, /<meta property="og:title"/)
  assert.match(h, /<meta property="og:description"/)
  assert.match(h, /<link rel="icon" type="image\/svg\+xml" href="\/favicon.svg" \/>/)
  assert.ok(existsSync(new URL('../public/favicon.svg', import.meta.url)))
  const r = read('public/robots.txt')
  assert.match(r, /^User-agent: \*$/m)
  for (const p of ['/api/', '/admin', '/buy', '/sell/', '/account']) assert.ok(r.includes(`Disallow: ${p}\n`), p)
  assert.ok(!/Disallow: \/sell\n/.test(r), '不能挡住公开的 /sellers')
})

test('没有登录标记（st_csrf）时不发 /me', () => {
  assert.equal(hasSessionMarkIn(''), false)
  assert.equal(hasSessionMarkIn('st_device=abc; st_csrf='), false)
  assert.equal(hasSessionMarkIn('st_admin_csrf=x'), false)
  assert.equal(hasSessionMarkIn('a=1; st_csrf=tok123; b=2'), true)
  assert.equal(hasSessionMarkIn('st_csrf=tok'), true)
  assert.equal(clearMarkCookie(true), 'st_csrf=; Path=/; Max-Age=0; SameSite=Lax; Secure')
  assert.equal(clearMarkCookie(false), 'st_csrf=; Path=/; Max-Age=0; SameSite=Lax')
  // 与 http.ts、后端 Realm 的 Cookie 名一致
  assert.match(read('src/api/http.ts'), new RegExp(`export const CSRF_COOKIE = '${CSRF_COOKIE}'`))
  assert.match(read('../server/internal/platform/auth/session.go'), new RegExp(`CSRFCookie: "${CSRF_COOKIE}"`))
  const s = read('src/stores/session.ts')
  const load = s.slice(s.indexOf('async function load()'), s.indexOf('function setGuest()'))
  assert.ok(load.indexOf('if (!hasSessionMark())') < load.indexOf('getMe('), '先看标记再发 /me')
  assert.match(load, /e\.status === 401\) dropSessionMark\(\)/)
})
