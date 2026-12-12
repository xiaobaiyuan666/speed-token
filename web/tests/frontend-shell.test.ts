import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { CHUNK_RELOAD_KEY, CHUNK_RELOAD_WINDOW_MS, isChunkLoadError, shouldAutoReload } from '../src/utils/chunk-reload.ts'

const src = (p: string) => readFileSync(new URL(`../src/${p}`, import.meta.url), 'utf8')

function memStore() {
  const m = new Map<string, string>()
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v), m }
}

test('识别各浏览器的懒加载失败报错', () => {
  assert.ok(isChunkLoadError(new TypeError('Failed to fetch dynamically imported module: https://x/assets/Foo-abc.js')))
  assert.ok(isChunkLoadError(new TypeError('Importing a module script failed.')))
  assert.ok(isChunkLoadError(new TypeError('error loading dynamically imported module: https://x/assets/a.js')))
  assert.ok(isChunkLoadError(new Error('Unable to preload CSS for /assets/Foo-abc.css')))
  assert.ok(isChunkLoadError('Failed to fetch dynamically imported module'))
  assert.equal(isChunkLoadError(new Error('网络错误')), false)
  assert.equal(isChunkLoadError(null), false)
  assert.equal(isChunkLoadError({ message: 42 }), false)
})

test('同一地址 30 秒内只自动重载一次，防死循环', () => {
  const s = memStore()
  const t0 = 1_000_000
  assert.equal(shouldAutoReload('/sell/listings', t0, s), true)
  assert.ok(s.m.get(CHUNK_RELOAD_KEY))
  // 重载后还是失败：不再重载（改提示「系统已更新，点此刷新」）
  assert.equal(shouldAutoReload('/sell/listings', t0 + 5_000, s), false)
  // 换了地址照常重载
  assert.equal(shouldAutoReload('/buy/keys', t0 + 6_000, s), true)
  // 过了窗口期也可以再重载
  assert.equal(shouldAutoReload('/buy/keys', t0 + 6_000 + CHUNK_RELOAD_WINDOW_MS, s), true)
})

test('存储不可用或内容损坏时按允许重载处理', () => {
  assert.equal(shouldAutoReload('/hall', 1, null), true)
  const broken = { getItem: () => '{oops', setItem: () => { throw new Error('quota') } }
  assert.equal(shouldAutoReload('/hall', 1, broken), true)
})

test('路由与入口都接上了重载处理', () => {
  const r = src('router/index.ts')
  assert.match(r, /router\.onError\(/)
  assert.match(r, /系统已更新，/)
  assert.match(r, /点此刷新/)
  assert.match(src('main.ts'), /vite:preloadError/)
})

test('顶部进度条与菜单先高亮', () => {
  assert.match(src('App.vue'), /<NavProgress \/>/)
  assert.match(src('components/NavProgress.vue'), /SHOW_DELAY = 150/)
  for (const f of ['layouts/AdminLayout.vue', 'layouts/UserLayout.vue']) {
    const s = src(f)
    assert.match(s, /:selected-keys="\[shownMenu\]"/, f)
    assert.doesNotMatch(s, /:selected-keys="\[activeMenu\]"/, f)
  }
})

test('管理端待办切页节流、后台标签页暂停轮询', () => {
  const s = src('layouts/AdminLayout.vue')
  assert.match(s, /now - lastLoad < 10_000/)
  assert.match(s, /!document\.hidden && loadTodos\(true\)/)
  assert.match(s, /visibilitychange/)
})

test('余额不阻塞进页；等会话时预下载页面代码', () => {
  const s = src('stores/session.ts')
  assert.doesNotMatch(s, /await refreshWallet\(\)/)
  assert.match(s, /void refreshWallet\(\)/)
  assert.match(src('router/index.ts'), /prefetchComponents\(to\)/)
})

test('托管会话常驻身份提示，托管账号页说明会退出主站登录', () => {
  const u = src('layouts/UserLayout.vue')
  assert.match(u, /managed_by_platform/)
  assert.match(u, /当前以 SpeedToken 自营身份操作/)
  assert.match(u, /返回管理端/)
  assert.match(src('views/admin/ManagedAccounts.vue'), /进入后会退出你在主站的登录/)
})

test('守卫重定向回当前页（NAVIGATION_DUPLICATED）时进度条收起', async () => {
  const { createRouter, createMemoryHistory } = await import('vue-router')
  const { pendingPath, startNav, endNav } = await import('../src/router/nav-progress.ts')
  const C = { render: () => null }
  const router = createRouter({
    history: createMemoryHistory(),
    routes: ['/admin/workbench', '/admin/secret', '/admin/mid', '/hall'].map((path) => ({ path, component: C })),
  })
  router.beforeEach((to) => {
    startNav(to.path, to.redirectedFrom?.path)
    if (to.path === '/admin/secret') return { path: '/admin/workbench' }
    if (to.path === '/admin/mid') return { path: '/admin/secret' }
    return true
  })
  router.afterEach((to) => endNav(to.path, to.redirectedFrom?.path))
  await router.push('/admin/workbench')
  assert.equal(pendingPath.value, null)
  // 直接重定向回当前页
  await router.push('/admin/secret')
  assert.equal(router.currentRoute.value.path, '/admin/workbench')
  assert.equal(pendingPath.value, null)
  // 两跳重定向后落回当前页
  await router.push('/admin/mid')
  assert.equal(pendingPath.value, null)
  // 被新导航取代的旧导航收尾不清掉新导航
  startNav('/hall')
  endNav('/admin/secret', '/admin/mid')
  assert.equal(pendingPath.value, '/hall')
  await router.push('/hall')
  assert.equal(pendingPath.value, null)
  assert.match(src('router/index.ts'), /startNav\(to\.path, to\.redirectedFrom\?\.path\)/)
  assert.match(src('router/index.ts'), /endNav\(to\.path, to\.redirectedFrom\?\.path\)/)
})
