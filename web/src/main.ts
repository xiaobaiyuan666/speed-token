import { createApp } from 'vue'
import { createPinia } from 'pinia'
import '@arco-design/web-vue/dist/arco.css'
import './styles/theme.css'
import './styles/shell.css'
import './styles/mobile.css'

import App from './App.vue'
import { notifyUpdated, router } from './router'
import { pendingPath } from './router/nav-progress'
import { sessionStore, shouldAutoReload } from './utils/chunk-reload'
import { setUnauthorizedHandler } from './api/http'
import { setErrorNavigator } from './api/error-toast'
import { useSessionStore } from './stores/session'
import { useAdminSessionStore } from './stores/admin-session'
import { installArco } from './plugins/arco'

const app = createApp(App)
const pinia = createPinia()

app.use(pinia)
app.use(router)
// Arco 组件与图标按需注册（见 plugins/arco-registry.ts）
installArco(app)

// 401：清会话并跳登录页（来源页写进 redirect）。游客可看的页面只清会话，不跳转。
setUnauthorizedHandler((scope) => {
  const current = router.currentRoute.value
  if (scope === 'admin') {
    useAdminSessionStore().clear()
    if (current.path !== '/admin/login') router.push({ path: '/admin/login', query: { redirect: current.fullPath } })
    return
  }
  useSessionStore().clear()
  if (current.meta.access === 'user') router.push({ path: '/login', query: { redirect: current.fullPath } })
})

// 页面里的懒加载（弹窗、图表等）因部署后旧文件已删而下载失败：整页重载当前地址一次，短时间内重复则提示手动刷新。
// 路由切换中的失败不在这里处理，交给 router.onError（重载到目标地址）。
window.addEventListener('vite:preloadError', (event) => {
  if (pendingPath.value !== null) return
  event.preventDefault()
  const here = window.location.pathname + window.location.search + window.location.hash
  if (shouldAutoReload(here, Date.now(), sessionStore())) window.location.reload()
  else notifyUpdated()
})

// 错误提示里的「去充值」「去实名」等按钮
setErrorNavigator((to) => void router.push(to))

app.mount('#app')
