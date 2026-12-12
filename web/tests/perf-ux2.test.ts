import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { ARCO_TAG_OWNER } from '../src/plugins/arco-registry.ts'

const srcDir = fileURLToPath(new URL('../src/', import.meta.url))
const src = (p: string) => readFileSync(join(srcDir, p), 'utf8')

function vueFiles(dir: string, out: string[] = []): string[] {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name)
    if (statSync(p).isDirectory()) vueFiles(p, out)
    else if (p.endsWith('.vue')) out.push(p)
  }
  return out
}

const pascal = (s: string) => s.split('-').map((x) => x[0].toUpperCase() + x.slice(1)).join('')

/** 每个 .vue 的模板部分与脚本部分 */
function parts(file: string) {
  const text = readFileSync(file, 'utf8')
  const scripts = (text.match(/<script[\s\S]*?<\/script>/g) ?? []).join('\n')
  const template = text.replace(/<script[\s\S]*?<\/script>/g, '').replace(/<style[\s\S]*?<\/style>/g, '')
  return { scripts, template }
}

test('main.ts 不再全量注册组件库与全部图标', () => {
  const main = src('main.ts')
  assert.ok(!/import ArcoVue\b/.test(main), '不应全量引入 ArcoVue')
  assert.ok(!main.includes("'@arco-design/web-vue/es/icon'"), '不应全量引入图标库')
  assert.ok(main.includes('installArco(app)'))
})

test('模板里用到的 <a-xxx> 都已按需注册', () => {
  const plugin = src('plugins/arco.ts')
  const missing: string[] = []
  for (const f of vueFiles(srcDir)) {
    for (const m of parts(f).template.matchAll(/<a-([a-z-]+)/g)) {
      const owner = ARCO_TAG_OWNER[m[1]]
      if (!owner || !new RegExp(`\\b${owner}\\b`).test(plugin)) missing.push(`${f.replace(srcDir, '')}: a-${m[1]}`)
    }
  }
  assert.deepEqual([...new Set(missing)], [])
})

test('模板里用到的图标（<icon-xxx> 或未在本文件导入的 <IconXxx>）都已注册', () => {
  const plugin = src('plugins/arco.ts')
  const missing: string[] = []
  for (const f of vueFiles(srcDir)) {
    const { scripts, template } = parts(f)
    const names = new Set<string>()
    for (const m of template.matchAll(/<icon-([a-z0-9-]+)/g)) names.add('Icon' + pascal(m[1]))
    for (const m of template.matchAll(/<(Icon[A-Z][A-Za-z0-9]*)/g)) if (!new RegExp(`\\b${m[1]}\\b`).test(scripts)) names.add(m[1])
    for (const n of names) if (!new RegExp(`\\b${n}\\b`).test(plugin)) missing.push(`${f.replace(srcDir, '')}: ${n}`)
  }
  assert.deepEqual(missing, [])
})

test('三个布局懒加载，游客首屏不带管理端框架；二维码库不进首屏 vendor 包', () => {
  const routes = src('router/routes.ts')
  for (const l of ['AuthLayout', 'UserLayout', 'AdminLayout']) {
    assert.ok(!new RegExp(`import ${l} from`).test(routes), `${l} 不应静态引入`)
    assert.ok(routes.includes(`const ${l} = () => import('@/layouts/${l}.vue')`))
  }
  const vite = readFileSync(fileURLToPath(new URL('../vite.config.ts', import.meta.url)), 'utf8')
  assert.ok(!vite.includes("return 'vendor'"), '不应把全部第三方库并进一个首屏包')
  assert.ok(src('views/user/Wallet/RechargeModal.vue').includes("await import('qrcode')"))
})

test('工作台：总览不带待办、7 天数据只取一次且延后、上线准备不强制刷新', () => {
  const s = src('views/admin/Workbench.vue')
  const calls = [...s.matchAll(/getAdminOverview\(\{[^)]*\)/g)].map((m) => m[0])
  assert.ok(calls.length >= 1)
  for (const c of calls) assert.ok(c.includes("todos: '0'"), c)
  // 进页只发一次近 7 天（带 with_today=1 附带今天的卡片），「今天」不再单独请求
  const onMount = s.slice(s.indexOf('onMounted(() => {'), s.indexOf('const setupBar'))
  assert.equal([...onMount.matchAll(/load(Week|Month|Board)\(/g)].length, 1)
  assert.ok(onMount.includes('void loadWeek()'))
  assert.ok(calls.some((c) => c.includes("range: '7d'") && c.includes("with_today: '1'")))
  assert.ok(!calls.some((c) => c.includes("range: 'today'") || c.includes('range: range.value')))
  assert.ok(!s.includes('setup.load(true)'))
})

test('引擎页（运行监控 › 运行与对账）的「刷新」带 fresh=1，进页不带', () => {
  const api = src('api/admin/overview.ts')
  assert.ok(api.includes("fresh: '1'"))
  const e = src('views/admin/Overview/EngineTab.vue')
  assert.ok(e.includes('@click="refresh(true)"'))
  assert.ok(e.includes('getEngineStatus({ silent: true }, fresh)'))
  assert.ok(e.includes('onMounted(() => refresh())'))
})

test('用量明细：进页只取项目列表，其余下拉第一次展开（或地址已带该筛选）时再取', () => {
  const s = src('views/user/Usage.vue')
  const load = s.slice(s.indexOf('function loadOptions()'), s.indexOf('/* ---------------- 列设置'))
  assert.ok(!load.includes('getUsage('), '进页不应再发 30 天聚合')
  assert.ok(!load.includes('loadModelOptions('))
  assert.ok(load.includes("if (filters.listing) void ensureOptions('listing')"))
  for (const k of ['model', 'listing', 'key', 'tag']) assert.ok(s.includes(`@popup-visible-change="onPopup('${k}')($event)"`), k)
})

test('构建时预压缩 .gz，生产 Nginx 静态文件开 gzip_static', () => {
  const vite = readFileSync(fileURLToPath(new URL('../vite.config.ts', import.meta.url)), 'utf8')
  assert.ok(vite.includes('precompress()'))
  assert.ok(vite.includes("writeFileSync(f + '.gz', gz)"))
  const tpl = readFileSync(fileURLToPath(new URL('../../deploy/prod/nginx/templates/speedtoken.conf.template', import.meta.url)), 'utf8')
  // 主站与管理端两个 server 各 3 处：/assets/、/index.html、SPA 回落
  assert.equal(tpl.match(/gzip_static on;/g)?.length, 6)
})

test('钱包、收入与结算、卖家概览的余额统一读会话（与顶栏同一个请求）', () => {
  for (const f of ['views/user/Wallet.vue', 'views/user/Statements.vue', 'views/user/SellerOverview.vue']) {
    const s = src(f)
    assert.ok(!/\bgetWallet\(/.test(s), `${f} 不应再单独请求余额`)
    assert.ok(s.includes('session.fetchWallet()'), f)
  }
  const store = src('stores/session.ts')
  assert.ok(store.includes('function fetchWallet(): Promise<Wallet>'))
  assert.ok(/if \(!walletPending\)/.test(store), '并发调用共用一个请求')
})

test('合并页签切换保留筛选与翻页：公告与协议用 v-show（首次打开才挂载），卖家等级与申诉用 KeepAlive', () => {
  const c = src('views/admin/Content.vue')
  assert.match(c, /v-if="seen\.content" v-show="tab === 'content'"/)
  assert.match(c, /<StatusIncidents v-if="seen\.incidents" v-show="tab === 'incidents'" embedded \/>/)
  assert.ok(c.includes('watchEffect(() => (seen[tab.value] = true))'))
  const st = src('views/admin/SellerTrust.vue')
  assert.match(st, /<KeepAlive>\s*<SellerGrades v-if="tab === 'grades'" embedded \/>\s*<TrustAppeals v-else embedded \/>\s*<\/KeepAlive>/)
  // 外层切页签清掉 ?status=，切回申诉时写回
  const ta = src('views/admin/TrustAppeals.vue')
  assert.ok(ta.includes('onActivated(') && ta.includes('onDeactivated(() => (away = true))'))
})

test('列表页签数字一次取齐：充值、结算、风控、争议、上架审核不再为计数另发 page_size=1 的列表请求', () => {
  for (const f of ['views/admin/RechargeOrders.vue', 'views/admin/Settlements/RequestsTab.vue', 'views/admin/Risk.vue', 'views/admin/Disputes.vue', 'views/admin/Reviews.vue']) {
    const s = src(f)
    const load = s.slice(s.indexOf('async function loadCounts()'))
    const body = load.slice(0, load.indexOf('\n}\n'))
    assert.ok(body.includes('await listCounts({'), f)
    assert.ok(!body.includes('page_size: 1'), `${f} 仍按页取计数`)
    assert.equal((body.match(/await /g) ?? []).length, 1, `${f} 计数只发一次请求`)
  }
  const api = src('api/admin/list-counts.ts')
  assert.ok(api.includes("http.get<{ counts: (number | null)[] }>('/admin/list-counts'"))
  assert.ok(api.includes('LIST_COUNTS_MAX = 12'))
})
