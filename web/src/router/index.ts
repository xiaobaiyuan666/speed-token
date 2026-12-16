/**
 * 路由守卫：
 * - access=user：未登录跳 /login?redirect=来源页（登录成功跳回来源页）。
 * - access=admin：未登录跳 /admin/login；角色不在白名单时提示并回运营总览。
 * - access=guest 且在用户框架下（交易大厅、模型详情）：静默探测登录态，决定用游客框架还是控制台框架。
 * - 已登录用户访问 /login、/register 时直接进交易大厅（买家端）。
 * - meta.sellGate（卖家中心除 /sell、/sell/profile 外）：未开通卖出且未冻结时跳回 /sell 的开通引导。
 * - 进入带 meta.workspace 的页面后记下「上次所在工作台」和该工作台的上次所在页（stores/workbench.ts）。
 * - 首次进入（还在等 /me 或管理端会话）时，同时预下载目标页代码，不再串行等。
 * - 切换进度写进 router/nav-progress.ts，页面顶部 2px 进度条读它。
 * - 部署后旧页面代码文件已删、懒加载失败时整页重载到目标地址一次，30 秒内同一地址不重复，改为提示刷新（utils/chunk-reload.ts）。
 */
import { h } from 'vue'
import { createRouter, createWebHistory, type RouteLocationNormalized } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { isChunkLoadError, sessionStore, shouldAutoReload } from '@/utils/chunk-reload'
import { endNav, startNav } from './nav-progress'
import { routes } from './routes'
import { useSessionStore } from '@/stores/session'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useWorkbenchStore } from '@/stores/workbench'

export const router = createRouter({
  history: createWebHistory(),
  routes,
  scrollBehavior: (to, from) => to.name === 'model-detail' && to.path === from.path ? false : { top: 0 },
})

const GUEST_ONLY = new Set(['login', 'register'])

/** 懒加载的路由组件（() => import(...)）；与 vue-router 判断「已是组件」的条件相反 */
function isLazy(c: unknown): c is () => unknown {
  return typeof c === 'function' && !('displayName' in c) && !('props' in c) && !('__vccOpts' in c)
}

/** 预下载目标页代码：与等待会话并行；失败忽略，真正进入时由路由自己报错（再走 onError 的重载逻辑） */
function prefetchComponents(to: RouteLocationNormalized) {
  for (const rec of to.matched) {
    for (const c of Object.values(rec.components ?? {})) {
      if (!isLazy(c)) continue
      try {
        const p = c()
        if (p instanceof Promise) p.catch(() => {})
      } catch {
        /* 忽略 */
      }
    }
  }
}

router.beforeEach(async (to) => {
  startNav(to.path, to.redirectedFrom?.path)
  const access = to.meta.access ?? 'guest'

  if (access === 'admin') {
    const admin = useAdminSessionStore()
    if (admin.status === 'unknown' || admin.status === 'loading') prefetchComponents(to)
    await admin.ensureLoaded()
    if (!admin.loggedIn) return { path: '/admin/login', query: { redirect: to.fullPath } }
    if (!admin.hasRole(to.meta.roles)) {
      Message.warning('当前角色没有该菜单的权限')
      return to.path === '/admin/workbench' ? false : { path: '/admin/workbench' }
    }
    return true
  }

  if (to.meta.adminAuth) return true

  const session = useSessionStore()
  if (session.status === 'unknown' || session.status === 'loading') prefetchComponents(to)
  await session.ensureLoaded()

  if (access === 'user' && !session.loggedIn) {
    return { path: '/login', query: { redirect: to.fullPath } }
  }
  if (GUEST_ONLY.has(String(to.name)) && session.loggedIn) {
    return { path: '/hall' }
  }
  // 实名审核中（含待补充）可以先进「上架资产」填草稿（只存本浏览器，开通后自动回填），其余卖家页照旧回开通引导
  const kycWaiting = ['pending', 'need_more'].includes(String(session.account?.kyc_status ?? '').toLowerCase())
  if (to.meta.sellGate && session.loggedIn && !session.sellAccess && !(to.meta.sellDraft && kycWaiting)) {
    if (to.path === '/sell/new' || to.path === '/sell/platforms/import') {
      const model = typeof to.query.model === 'string' ? to.query.model : undefined
      const trial = typeof to.query.trial === 'string' ? to.query.trial : undefined
      return { path: '/sell', query: { entry: to.path === '/sell/new' ? 'single' : 'platform', model, trial } }
    }
    return { path: '/sell' }
  }
  return true
})

router.afterEach((to, _from, failure) => {
  endNav(to.path, to.redirectedFrom?.path)
  const title = to.name === 'sell-quality' && to.query.tab === 'logs' ? '成交明细' : to.meta.title
  document.title = title ? `${title} - SpeedToken` : 'SpeedToken'
  if (failure || !to.meta.workspace) return
  if (useSessionStore().loggedIn) useWorkbenchStore().enter(to.meta.workspace, to.fullPath)
})

// 懒加载页面代码失败（多为部署后旧文件已删）：整页重载到目标地址一次；短时间内重复失败则提示手动刷新
router.onError((err, to) => {
  endNav()
  if (!isChunkLoadError(err)) return
  const target = to?.fullPath ?? window.location.pathname + window.location.search
  if (shouldAutoReload(target, Date.now(), sessionStore())) {
    window.location.assign(target)
    return
  }
  notifyUpdated()
})

/** 「系统已更新，点此刷新」：自动重载已试过一次仍失败时给的手动入口 */
export function notifyUpdated() {
  Message.warning({
    id: 'st-chunk-updated',
    duration: 0,
    closable: true,
    content: () =>
      h('span', [
        '系统已更新，',
        h('a', { href: 'javascript:void 0', style: 'color: var(--st-primary)', onClick: () => window.location.reload() }, '点此刷新'),
      ]),
  })
}

/** 安全的回跳地址：只允许站内路径 */
export function safeRedirect(raw: unknown, fallback = '/hall'): string {
  const s = typeof raw === 'string' ? raw : ''
  return s.startsWith('/') && !s.startsWith('//') ? s : fallback
}
